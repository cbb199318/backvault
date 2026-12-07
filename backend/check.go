package main

// 仓库完整性体检（restic check）
//
// 备份「跑成功了」和「数据是好的」是两件事：
//   - 备份成功只说明这次写进去了，不代表之前的 index 没坏、pack 没丢
//   - 云盘会静默丢文件（同步冲突、容量策略、对象存储的最终一致性），
//     磁盘会掉块，这些只有真正读一遍结构才发现
//
// restic check 做的是：校验 index 与实际 pack 是否对得上、每棵树引用的 blob 是否存在、
// 快照是否完整。它不读全部数据（那要 --read-data，云盘上代价太大），
// 但足以发现「备份已经悄悄坏了」这种最要命的情况。
//
// 触发方式：
//   - 手动：仓库详情页「立即体检」
//   - 自动：每 7 天一次，凌晨 3 点后跑，遇到备份任务在跑就顺延

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// CheckResult 一次体检结果
type CheckResult struct {
	RepoID      string   `json:"repo_id"`
	RepoName    string   `json:"repo_name"`
	Trigger     string   `json:"trigger"` // manual | weekly
	StartedAt   string   `json:"started_at"`
	FinishedAt  string   `json:"finished_at,omitempty"`
	OK          bool     `json:"ok"`
	Running     bool     `json:"running"`
	DurationSec int      `json:"duration_sec"`
	Errors      []string `json:"errors,omitempty"`
	Summary     string   `json:"summary,omitempty"`
}

// checkStore 落盘结构：每个仓库只留最近一次，外加自动体检的时间戳
type checkStore struct {
	LastAutoAt string                  `json:"last_auto_at,omitempty"`
	Repos      map[string]*CheckResult `json:"repos"`
}

var checkMu sync.Mutex // 保护 store 读写与 running 集合

func checkStorePath() string { return filepath.Join(varDir(), "checks.json") }

func loadCheckStore() checkStore {
	st := checkStore{Repos: map[string]*CheckResult{}}
	data, err := os.ReadFile(checkStorePath())
	if err != nil {
		return st
	}
	if json.Unmarshal(data, &st) != nil || st.Repos == nil {
		return checkStore{Repos: map[string]*CheckResult{}}
	}
	return st
}

func saveCheckStore(st checkStore) {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := checkStorePath() + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, checkStorePath())
	}
}

// checkStale：Running 一直挂着说明上次没跑完（应用重启、断电、进程被杀）。
// 2 小时是最长超时，超过这个时间还在 "running" 一定是残留状态。
func checkStale(r *CheckResult) bool {
	if r == nil || !r.Running {
		return false
	}
	start, err := time.ParseInLocation("2006-01-02 15:04:05", r.StartedAt, time.Local)
	if err != nil {
		return true
	}
	return time.Since(start) > 2*time.Hour
}

// repoCheckResult：某个仓库最近一次体检结果（没有就返回 nil）
func repoCheckResult(repoID string) *CheckResult {
	checkMu.Lock()
	defer checkMu.Unlock()
	st := loadCheckStore()
	if r, ok := st.Repos[repoID]; ok {
		if checkStale(r) {
			// 别让界面一直卡在「正在体检」：说清上次没跑完，可以重来
			r.Running = false
			r.OK = false
			r.Summary = "上次体检没有正常结束（应用重启或被中断），可以重新体检"
		}
		return r
	}
	return nil
}

// startRepoCheck：异步开始一次体检。已经有在跑的就返回 false。
func startRepoCheck(repoID, trigger string) (bool, error) {
	cfgMu.Lock()
	rp := findRepo(repoID)
	var cp Repo
	if rp != nil {
		cp = *rp
	}
	cfgMu.Unlock()
	if rp == nil {
		return false, fmt.Errorf("仓库不存在")
	}

	checkMu.Lock()
	st := loadCheckStore()
	if cur, ok := st.Repos[repoID]; ok && cur.Running && !checkStale(cur) {
		checkMu.Unlock()
		return false, fmt.Errorf("这个仓库正在体检中，稍等一下")
	}
	now := time.Now().Format("2006-01-02 15:04:05")
	st.Repos[repoID] = &CheckResult{
		RepoID: cp.ID, RepoName: cp.Name, Trigger: trigger,
		StartedAt: now, Running: true, Summary: "正在体检…",
	}
	saveCheckStore(st)
	checkMu.Unlock()

	go func() {
		res := doRepoCheck(cp, trigger)
		checkMu.Lock()
		st := loadCheckStore()
		st.Repos[cp.ID] = &res
		if trigger == "weekly" {
			st.LastAutoAt = res.StartedAt
		}
		saveCheckStore(st)
		checkMu.Unlock()
		if !res.OK {
			go notifyCheckResult(res)
		}
	}()
	return true, nil
}

// doRepoCheck：同步跑一次 restic check。
// 超时给到 2 小时：云盘上把 index 与所有 pack 头读一遍可能很久，
// 但绝不能用 runResticCapture 那个 4 分钟的超时——那会稳定误报失败。
func doRepoCheck(rp Repo, trigger string) CheckResult {
	res := CheckResult{
		RepoID: rp.ID, RepoName: rp.Name, Trigger: trigger,
		StartedAt: time.Now().Format("2006-01-02 15:04:05"),
	}
	start := time.Now()
	_ = os.MkdirAll(logDir(), 0o755)
	lp := filepath.Join(logDir(), "check-"+rp.ID+".log")
	lf, _ := os.Create(lp)
	if lf != nil {
		defer lf.Close()
	}

	args := readArgs(&rp, "check")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath("restic"), args...)
	cmd.Env = append(os.Environ(), resticEnv(&rp)...)
	// restic 把 "error: ..." 写到 stderr，只抓 stdout 会漏掉全部问题描述。
	// ⚠️ 两个流必须用各自的 buffer：os/exec 是两条协程并行写目标，
	// 共用同一个 bytes.Buffer 会丢字（曾经因此把「仓库损坏」判成「详情见日志」）。
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	if lf != nil {
		cmd.Stderr = io.MultiWriter(lf, &errBuf)
		fmt.Fprintf(lf, "$ restic %s\n", strings.Join(args, " "))
	} else {
		cmd.Stderr = &errBuf
	}
	err := cmd.Run()

	text := outBuf.String() + "\n" + errBuf.String()
	res.FinishedAt = time.Now().Format("2006-01-02 15:04:05")
	res.DurationSec = int(time.Since(start).Seconds())
	res.Running = false

	if ctx.Err() == context.DeadlineExceeded {
		res.OK = false
		res.Errors = []string{"体检超时（2 小时）——云端可能不稳定，或仓库太大，稍后重试"}
		res.Summary = "超时"
		return res
	}
	res.OK, res.Errors = parseCheckOutput(text)
	if err != nil && res.OK {
		// 输出说没事但进程非 0：以退出码为准，别给假安心
		res.OK = false
		res.Errors = append(res.Errors, "restic 退出码非 0："+err.Error())
	}
	if res.OK {
		res.Summary = fmt.Sprintf("索引、数据包、快照结构均完好（%s）", humanDur(float64(res.DurationSec)))
	} else if len(res.Errors) == 0 {
		res.Errors = []string{"体检失败，详情见 logs/check-" + rp.ID + ".log"}
	}
	if !res.OK {
		n := len(res.Errors)
		if n > 2 {
			n = 2
		}
		head := strings.Join(res.Errors[:n], "；")
		if len(res.Errors) > n {
			head += fmt.Sprintf(" 等 %d 处", len(res.Errors))
		}
		if len([]rune(head)) > 90 {
			head = string([]rune(head)[:90]) + "…"
		}
		res.Summary = head
	}
	return res
}

// parseCheckOutput：从 restic check 的输出里判断结论，并翻译成人话。
//
// 成功时最后一行固定是 "no errors were found"；出错时 stderr 里是一堆英文：
//
//	pack 165adc6d…: does not exist
//	error for tree 64e8786a:
//	  ReadFull(<data/165adc6dab>): open …: no such file or directory
//	The repository is damaged and must be repaired. Please follow …
//	Fatal: repository contains errors
//
// 直接把原文甩给用户等于没说，所以这里只留「哪儿坏了」：
// 丢的是哪个数据包、哪棵目录树读不出来。排查细节看日志。
func parseCheckOutput(text string) (bool, []string) {
	lines := strings.Split(text, "\n")
	ok := false
	var errs []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for _, e := range errs {
			if e == s {
				return
			}
		}
		errs = append(errs, s)
	}
	const damaged = "仓库有损坏：restic 校验时发现索引与实际数据对不上"
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		switch {
		case strings.Contains(line, "no errors were found"):
			ok = true
		case strings.Contains(line, "The repository is damaged"),
			line == "repository contains errors":
			add(damaged)
		case strings.HasPrefix(line, "error for tree"):
			id := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(line, "error for tree")), ":")
			reason := ""
			for j := i + 1; j < len(lines) && j <= i+4; j++ {
				t := strings.TrimSpace(lines[j])
				if t == "" {
					continue
				}
				if strings.Contains(t, "no such file") || strings.Contains(t, "does not exist") {
					reason = "（数据包文件不存在）"
				}
				break
			}
			add("目录树 " + shortID(id) + " 读不出来" + reason)
		case strings.HasPrefix(line, "pack ") && strings.Contains(line, "does not exist"):
			f := strings.Fields(line)
			id := ""
			if len(f) > 1 {
				id = strings.TrimSuffix(f[1], ":")
			}
			add("数据包 " + shortID(id) + " 不存在")
		case strings.HasPrefix(line, "Fatal:"), strings.HasPrefix(line, "fatal:"):
			msg := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "Fatal:"), "fatal:"))
			if strings.Contains(msg, "repository contains errors") {
				add(damaged)
				continue
			}
			add(msg)
		case strings.HasPrefix(line, "error:"):
			add(strings.TrimSpace(strings.TrimPrefix(line, "error:")))
		case strings.Contains(line, "not found in index"), strings.Contains(line, "Duplicate ID"):
			add(line)
		}
	}
	if len(errs) > 0 {
		ok = false
	}
	return ok, errs
}

// notifyCheckResult：体检发现问题时推到通知渠道。
// 复用「失败」那个开关——对用户来说「备份出问题了」就是一件事，不该再学一个新开关。
func notifyCheckResult(res CheckResult) {
	cfgMu.Lock()
	s := normSettings(cfg.Settings)
	cfgMu.Unlock()
	if !s.NotifyEnabled || !s.NotifyEvents.Fail {
		return
	}
	var b strings.Builder
	b.WriteString("仓库体检失败 · " + res.RepoName + "\n")
	if res.Summary != "" {
		b.WriteString(res.Summary + "\n")
	}
	for i, e := range res.Errors {
		if i >= 5 {
			b.WriteString("…\n")
			break
		}
		b.WriteString("· " + e + "\n")
	}
	b.WriteString("下一步：先别删仓库。到应用里看这次体检日志（logs/check-" + res.RepoID + ".log）；" +
		"如果只是个别 pack 缺失，未受影响的快照仍可还原，尽早把重要数据取出来。\n")
	b.WriteString("时间：" + res.FinishedAt)
	sendNotice(s, notice{
		Event: "check", Title: "仓库体检失败 · " + res.RepoName, Body: b.String(),
		Repo: res.RepoName, Time: res.FinishedAt, Status: "failed",
	})
}

// checkScheduler：每 7 天自动体检一次，凌晨 3 点之后开工。
// 不做成每个仓库一个定时器：仓库数量少，串行跑更省带宽，也不会几个 check 同时压垮云盘。
func checkScheduler() {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	for {
		runAutoCheckIfDue()
		<-ticker.C
	}
}

func runAutoCheckIfDue() {
	now := time.Now()
	// 只在凌晨 3:00–6:00 这一个窗口跑：白天体检会和用户的备份抢带宽，
	// 而且云盘盘上跑一遍 check 可能要几十分钟。错过窗口就等第二天。
	if now.Hour() < 3 || now.Hour() >= 6 {
		return
	}
	stateMu.Lock()
	busy := running != ""
	stateMu.Unlock()
	if busy {
		return // 有备份在跑，等下一轮
	}

	checkMu.Lock()
	st := loadCheckStore()
	last, _ := time.ParseInLocation("2006-01-02 15:04:05", st.LastAutoAt, time.Local)
	if last.IsZero() {
		// 全新安装 / 刚升上来：不在第一时间把所有仓库全检一遍（云盘上这一下可能很贵），
		// 记个时间点，7 天后再开始自动体检。
		st.LastAutoAt = now.Format("2006-01-02 15:04:05")
		saveCheckStore(st)
		checkMu.Unlock()
		return
	}
	if now.Sub(last) < 7*24*time.Hour {
		checkMu.Unlock()
		return
	}
	// 记下时间再放锁：避免两台并发时同一轮跑两遍
	st.LastAutoAt = now.Format("2006-01-02 15:04:05")
	saveCheckStore(st)
	checkMu.Unlock()

	cfgMu.Lock()
	repos := append([]Repo(nil), cfg.Repos...)
	cfgMu.Unlock()
	for _, rp := range repos {
		if rp.ID == "" || rp.URI == "" {
			continue
		}
		startRepoCheck(rp.ID, "weekly")
		// 串行：等这个跑完再下一个，避免同时开几个 check 打满云盘
		for {
			time.Sleep(5 * time.Second)
			cur := repoCheckResult(rp.ID)
			if cur == nil || !cur.Running {
				break
			}
		}
	}
}

// ---------------------------------------------------------------------------
// HTTP
// ---------------------------------------------------------------------------

// repoCheckHandler：GET 查最近一次结果 / POST 开始体检
func repoCheckHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(afterMarker(r.URL.Path, "/api/repos/"), "/check")
	switch r.Method {
	case http.MethodGet:
		cfgMu.Lock()
		rp := findRepo(id)
		name := ""
		if rp != nil {
			name = rp.Name
		}
		cfgMu.Unlock()
		res := repoCheckResult(id)
		if res == nil {
			writeJSON(w, 200, map[string]any{"repo_id": id, "repo_name": name, "none": true})
			return
		}
		writeJSON(w, 200, res)
	case http.MethodPost:
		if !adminOnly(w, r) {
			return
		}
		started, err := startRepoCheck(id, "manual")
		if err != nil {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": started})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}
