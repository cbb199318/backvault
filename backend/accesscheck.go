package main

// 备份用户「可读性」自检
//
// 背景：应用从 0.5.0 起以应用用户（encbackup，uid 962）身份运行，而用户的历史文件
// 大多是 -rw------- 或只有 owner 有 ACL 授权。restic 对没变化的文件只 stat、不读内容，
// 所以权限问题会潜伏很久：直到某次有文件新增/改动，它以 exit code 3 暴露出来，
// 而界面只显示 "exit status 3"，用户完全不知道是哪个文件。
//
// 这里在启动时后台扫一遍任务的源目录，统计「当前用户读不了的文件」，在界面上提前提示，
// 而不是等 restic 报错。结果落盘缓存 12 小时，避免每次重启都全量扫盘。

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	accessCheckName    = "access-check.json"
	accessCheckTTL     = 12 * time.Hour // 同一结果复用 12 小时
	accessCheckMaxScan = 500000         // 单轮最多扫 50 万个文件
	accessCheckBudget  = 10 * time.Minute
	accessCheckSamples = 20
	accessReadOK       = 4 // R_OK
)

// AccessCheck：一次可读性自检的结果
type AccessCheck struct {
	CheckedAt  string   `json:"checked_at"`
	Scanned    int64    `json:"scanned"`
	Unreadable int64    `json:"unreadable"`
	Samples    []string `json:"samples,omitempty"`
	Truncated  bool     `json:"truncated,omitempty"` // 超出扫描上限/时限，结果不完整
	Running    bool     `json:"running,omitempty"`
	Skipped    string   `json:"skipped,omitempty"` // 跳过的原因（如以 root 运行）
	Error      string   `json:"error,omitempty"`
}

var (
	accessMu  sync.Mutex
	accessCur = AccessCheck{}
)

func accessCheckPath() string { return filepath.Join(varDir(), accessCheckName) }

func accessCheckSnapshot() AccessCheck {
	accessMu.Lock()
	defer accessMu.Unlock()
	return accessCur
}

// loadAccessCheck：读取上次结果（启动时先展示旧结果，再决定要不要重扫）
func loadAccessCheck() {
	data, err := os.ReadFile(accessCheckPath())
	if err != nil {
		return
	}
	var ac AccessCheck
	if json.Unmarshal(data, &ac) != nil {
		return
	}
	ac.Running = false
	accessMu.Lock()
	accessCur = ac
	accessMu.Unlock()
}

func saveAccessCheck(ac AccessCheck) {
	if data, err := json.MarshalIndent(ac, "", "  "); err == nil {
		_ = os.WriteFile(accessCheckPath(), data, 0o600)
	}
}

// startAccessCheck：后台跑一次自检。force=false 时若缓存未过期就跳过。
func startAccessCheck(force bool) {
	accessMu.Lock()
	if accessCur.Running {
		accessMu.Unlock()
		return
	}
	prev := accessCur
	accessMu.Unlock()

	if !force && prev.CheckedAt != "" {
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", prev.CheckedAt, time.Local); err == nil {
			if time.Since(t) < accessCheckTTL {
				return
			}
		}
	}

	go doAccessCheck()
}

func doAccessCheck() {
	accessMu.Lock()
	accessCur.Running = true
	accessMu.Unlock()

	res := AccessCheck{CheckedAt: time.Now().Format("2006-01-02 15:04:05")}
	defer func() {
		accessMu.Lock()
		accessCur = res
		accessMu.Unlock()
		saveAccessCheck(res)
	}()

	// root 看什么都可读，扫出来恒为 0，没有意义
	if os.Geteuid() == 0 {
		res.Skipped = "以 root 运行，权限自检不适用"
		return
	}

	roots := accessCheckRoots()
	if len(roots) == 0 {
		res.Skipped = "没有启用的备份任务"
		return
	}

	deadline := time.Now().Add(accessCheckBudget)
	var scanned, unreadable int64
	var samples []string
	truncated := false

	for _, root := range roots {
		if _, err := os.Stat(root); err != nil {
			continue
		}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				// 整个目录读不了：记下来（这本身也是备份会漏掉的东西）
				if len(samples) < accessCheckSamples {
					samples = append(samples, p)
				}
				unreadable++
				return nil
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			scanned++
			if scanned > accessCheckMaxScan || time.Now().After(deadline) {
				truncated = true
				return filepath.SkipAll
			}
			if syscall.Access(p, accessReadOK) != nil {
				unreadable++
				if len(samples) < accessCheckSamples {
					samples = append(samples, p)
				}
			}
			return nil
		})
		if err != nil {
			res.Error = err.Error()
		}
		if truncated {
			break
		}
	}

	res.Scanned = scanned
	res.Unreadable = unreadable
	res.Samples = samples
	res.Truncated = truncated
}

// accessCheckRoots：所有启用任务的源目录，去掉被父目录包含的子目录（避免重复扫）
func accessCheckRoots() []string {
	cfgMu.Lock()
	raw := make([]string, 0, len(cfg.Tasks))
	for _, t := range cfg.Tasks {
		if !t.Enabled {
			continue
		}
		for _, p := range t.Paths {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			raw = append(raw, filepath.Clean(p))
		}
	}
	cfgMu.Unlock()

	sort.Strings(raw)
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		covered := false
		for _, q := range out {
			if p == q || strings.HasPrefix(p, q+string(filepath.Separator)) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, p)
		}
	}
	return out
}

// accessCheckHandler：GET 查最近结果，POST 强制重扫
func accessCheckHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		startAccessCheck(true)
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	writeJSON(w, 200, accessCheckSnapshot())
}
