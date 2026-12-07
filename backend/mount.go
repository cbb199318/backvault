package main

// 快照挂载浏览（restic mount）
//
// 还原时最烦的不是「有没有备份」，而是「我不知道要哪个文件」。快照页只能按时间看整体，
// 想找一个具体文件得先整份还原出来再翻。挂载之后，历史版本就是一个普通目录树
// （快照 ID/时间/路径），文件管理器、命令行、其他应用都能直接打开。
//
// 设计取舍：
//   - 只读挂载，绝不允许写入（restic mount 本身就是只读的）
//   - 一次挂载一个仓库；挂载点固定为 <挂载根>/<仓库ID>，仓库 ID 已做字符过滤
//   - ⚠️ 残留挂载点是最糟的失败模式：用户会以为盘坏了。所以
//     启动时先清一遍、退出时（SIGTERM/SIGINT）再清一遍、后台每 30 秒巡检一次，
//     进程死了但挂载还在就强制卸载。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// mountState 一个仓库的挂载状态（落盘，重启后靠它清理）
type mountState struct {
	RepoID    string `json:"repo_id"`
	RepoName  string `json:"repo_name"`
	Path      string `json:"path"`
	PID       int    `json:"pid"`
	StartedAt string `json:"started_at"`
}

type mountStore struct {
	Mounts map[string]*mountState `json:"mounts"`
}

var (
	mountMu    sync.Mutex
	mountProcs = map[string]*exec.Cmd{} // 只在内存里：进程句柄没法落盘
)

func mountStorePath() string { return filepath.Join(varDir(), "mounts.json") }

func loadMountStore() mountStore {
	st := mountStore{Mounts: map[string]*mountState{}}
	data, err := os.ReadFile(mountStorePath())
	if err != nil {
		return st
	}
	if json.Unmarshal(data, &st) != nil || st.Mounts == nil {
		return mountStore{Mounts: map[string]*mountState{}}
	}
	return st
}

func saveMountStore(st mountStore) {
	data, _ := json.MarshalIndent(st, "", "  ")
	tmp := mountStorePath() + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, mountStorePath())
	}
}

// mountRoot：挂载点的父目录。默认放应用数据目录；用户可以在设置里改成
// 已授权的共享目录，这样 NAS 文件管理器 / SMB 能直接看到历史版本。
func mountRoot() string {
	cfgMu.Lock()
	root := strings.TrimSpace(cfg.Settings.MountRoot)
	cfgMu.Unlock()
	if root == "" {
		return filepath.Join(varDir(), "mounts")
	}
	return filepath.Clean(root)
}

// safeMountName：仓库 ID 来自配置，理论上安全，但拼进路径前还是过滤一遍，
// 绝不允许 ".." 或斜杠把挂载点带到别处去。
func safeMountName(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	s := b.String()
	if s == "" {
		s = "repo"
	}
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

// fuseAvailable：这台机器能不能挂 FUSE。
// 飞牛自带 /dev/fuse 与 fusermount3；Docker 部署常缺 --device /dev/fuse，要明确告知。
func fuseAvailable() (bool, string) {
	if _, err := os.Stat("/dev/fuse"); err != nil {
		return false, "系统里没有 /dev/fuse（Docker 部署需要加 --device /dev/fuse --cap-add SYS_ADMIN）"
	}
	if p := fusermountPath(); p == "" {
		return false, "找不到 fusermount / fusermount3，无法卸载挂载点"
	}
	return true, ""
}

// fusermountPath：优先 fusermount3（fuse3），退回 fusermount
func fusermountPath() string {
	for _, name := range []string{"fusermount3", "fusermount"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		for _, dir := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
			p := filepath.Join(dir, name)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p
			}
		}
	}
	return ""
}

// isMountedIn：某个路径当前是否是一个挂载点（用挂载表判断，不看目录里有没有文件）
func isMountedIn(table []mountEntry, p string) bool {
	p = strings.TrimSuffix(filepath.Clean(p), "/")
	for _, m := range table {
		if strings.TrimSuffix(filepath.Clean(m.Point), "/") == p {
			return true
		}
	}
	return false
}

// unmountPath：强制卸载。fusermount 失败再退回 umount -l，
// 目标是「一定不要让用户看到一个空目录却以为数据没了」。
func unmountPath(p string) error {
	if p == "" {
		return nil
	}
	if !isMountedIn(readMounts(), p) {
		return nil
	}
	var lastErr error
	if fm := fusermountPath(); fm != "" {
		// -z：先 detach 再慢慢释放，避免进程卡在读写上导致卸载失败
		if out, err := exec.Command(fm, "-u", "-z", p).CombinedOutput(); err != nil {
			lastErr = fmt.Errorf("%s: %v %s", fm, err, strings.TrimSpace(string(out)))
		}
	}
	if !isMountedIn(readMounts(), p) {
		return nil
	}
	if out, err := exec.Command("umount", "-l", p).CombinedOutput(); err != nil {
		lastErr = fmt.Errorf("umount -l: %v %s", err, strings.TrimSpace(string(out)))
	}
	if isMountedIn(readMounts(), p) {
		if lastErr == nil {
			lastErr = fmt.Errorf("挂载点仍然存在")
		}
		return fmt.Errorf("卸载 %s 失败：%v", p, lastErr)
	}
	return nil
}

// mountWait：等挂载生效的最长时间。测试里会调小
var mountWait = 20 * time.Second

// startMount：挂一个仓库，等它真的挂上再返回
func startMount(repoID string) (*mountState, error) {
	if ok, why := fuseAvailable(); !ok {
		return nil, fmt.Errorf("%s", why)
	}
	cfgMu.Lock()
	rp := findRepo(repoID)
	var cp Repo
	if rp != nil {
		cp = *rp
	}
	cfgMu.Unlock()
	if rp == nil {
		return nil, fmt.Errorf("仓库不存在")
	}

	mountMu.Lock()
	defer mountMu.Unlock()
	st := loadMountStore()
	if cur, ok := st.Mounts[repoID]; ok {
		// 进程还活着且挂载点还在 → 直接返回，重复点不该起第二个进程
		if procAlive(cur.PID) && isMountedIn(readMounts(), cur.Path) {
			return cur, nil
		}
		// 残留状态：先清掉再重新挂
		_ = unmountPath(cur.Path)
		delete(st.Mounts, repoID)
		saveMountStore(st)
	}

	root := mountRoot()
	point := filepath.Join(root, safeMountName(repoID))
	if err := os.MkdirAll(point, 0o755); err != nil {
		return nil, fmt.Errorf("创建挂载点失败：%v", err)
	}
	// 目录非空时 restic 会拒绝挂载；顺手把上次留下的空壳清干净
	if ents, err := os.ReadDir(point); err == nil && len(ents) > 0 && !isMountedIn(readMounts(), point) {
		for _, e := range ents {
			_ = os.RemoveAll(filepath.Join(point, e.Name()))
		}
	}

	_ = os.MkdirAll(logDir(), 0o755)
	lp := filepath.Join(logDir(), "mount-"+safeMountName(repoID)+".log")
	lf, _ := os.Create(lp)
	if lf != nil {
		defer lf.Close()
	}

	args := easyArgs(&cp, readArgs(&cp, "mount", point))
	cmd := exec.Command(binPath("restic"), args...)
	cmd.Env = resticCmdEnv(&cp)
	if lf != nil {
		cmd.Stdout = lf
		cmd.Stderr = lf
		fmt.Fprintf(lf, "$ restic %s\n", strings.Join(args, " "))
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 restic mount 失败：%v", err)
	}
	// 进程退出后必须有人 Wait，否则变僵尸
	go func() {
		_ = cmd.Wait()
		mountMu.Lock()
		if cur, ok := mountProcs[repoID]; ok && cur == cmd {
			delete(mountProcs, repoID)
		}
		mountMu.Unlock()
	}()

	// 等挂载真正生效：restic 要先读快照索引，云盘上可能要几秒
	deadline := time.Now().Add(mountWait)
	for time.Now().Before(deadline) {
		if isMountedIn(readMounts(), point) {
			ms := &mountState{
				RepoID: cp.ID, RepoName: cp.Name, Path: point,
				PID: cmd.Process.Pid, StartedAt: time.Now().Format("2006-01-02 15:04:05"),
			}
			st.Mounts[repoID] = ms
			saveMountStore(st)
			mountProcs[repoID] = cmd
			return ms, nil
		}
		if !procAlive(cmd.Process.Pid) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	// 没挂上：把进程收掉并给出人话原因
	_ = cmd.Process.Kill()
	reason := fmt.Sprintf("%d 秒内没有挂载成功", int(mountWait.Seconds()))
	if b, err := os.ReadFile(lp); err == nil {
		tail := lastLines(string(b), 6)
		if tail != "" {
			reason += "；restic 输出：" + tail
		}
	}
	_ = os.Remove(point)
	return nil, fmt.Errorf("%s", reason)
}

// stopMount：卸载并清理挂载点
func stopMount(repoID string) error {
	mountMu.Lock()
	if cmd, ok := mountProcs[repoID]; ok {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		delete(mountProcs, repoID)
	}
	st := loadMountStore()
	ms := st.Mounts[repoID]
	delete(st.Mounts, repoID)
	saveMountStore(st)
	mountMu.Unlock()

	if ms == nil {
		return nil
	}
	// 给 restic 1 秒优雅退出，它自己会卸载
	for i := 0; i < 5; i++ {
		if !isMountedIn(readMounts(), ms.Path) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := unmountPath(ms.Path); err != nil {
		return err
	}
	_ = os.Remove(ms.Path)
	return nil
}

// listMounts：当前挂载状态（顺手把已失效的标出来并清理掉）
func listMounts() []*mountState {
	mountMu.Lock()
	defer mountMu.Unlock()
	st := loadMountStore()
	table := readMounts()
	out := make([]*mountState, 0, len(st.Mounts))
	changed := false
	for id, ms := range st.Mounts {
		if !isMountedIn(table, ms.Path) {
			// 进程没了、挂载也没了：就是个残留记录，清掉
			delete(st.Mounts, id)
			changed = true
			continue
		}
		out = append(out, ms)
	}
	if changed {
		saveMountStore(st)
	}
	return out
}

// cleanupMounts：启动与退出时各跑一次。
// 断电重启后 /proc 里的挂载已经没了，但目录还在、状态文件还在——必须收干净。
func cleanupMounts() {
	mountMu.Lock()
	st := loadMountStore()
	mountMu.Unlock()
	for id, ms := range st.Mounts {
		if ms.PID > 0 && procAlive(ms.PID) {
			if p, err := os.FindProcess(ms.PID); err == nil {
				_ = p.Signal(syscall.SIGTERM)
			}
		}
		_ = unmountPath(ms.Path)
		_ = os.Remove(ms.Path)
		delete(st.Mounts, id)
	}
	mountMu.Lock()
	saveMountStore(st)
	mountMu.Unlock()
}

// mountWatchdog：每 30 秒看一眼，进程死了但挂载还挂着就强制卸载。
// 这是「残留挂载点」这条失败路径的最后一道防线。
func mountWatchdog() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for range t.C {
		mountMu.Lock()
		st := loadMountStore()
		table := readMounts()
		var fix []*mountState
		for _, ms := range st.Mounts {
			if isMountedIn(table, ms.Path) && !procAlive(ms.PID) {
				fix = append(fix, ms)
			}
		}
		mountMu.Unlock()
		for _, ms := range fix {
			notifyLog("restic mount 进程已退出但挂载还在，强制卸载 %s", ms.Path)
			_ = unmountPath(ms.Path)
			_ = os.Remove(ms.Path)
			mountMu.Lock()
			st := loadMountStore()
			delete(st.Mounts, ms.RepoID)
			saveMountStore(st)
			mountMu.Unlock()
		}
	}
}

// handleShutdown：应用被停掉 / 升级重启时先把挂载卸干净。
// 不这么做的话，restic 进程会被一起带走，而挂载点留在系统里——
// 用户再打开文件管理器看到一个空目录，会以为备份没了。
func handleShutdown() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	<-ch
	cleanupMounts()
	bridgeMgr.close() // 收回网盘桥的 socket，避免下次启动撞上残留文件
	os.Exit(0)
}

// procAlive：进程是否还活着（signal 0 只探测不投递）
func procAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

// lastLines：取日志最后几行，塞进错误信息里（太长用户不看）
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, " / "))
}

// ---------------------------------------------------------------------------
// HTTP
// ---------------------------------------------------------------------------

// mountsHandler：GET /api/mounts
func mountsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	ok, why := fuseAvailable()
	writeJSON(w, 200, map[string]any{
		"mounts": listMounts(), "fuse_ok": ok, "fuse_hint": why, "root": mountRoot(),
	})
}

// repoMountHandler：POST /api/repos/{id}/mount 与 /api/repos/{id}/unmount
func repoMountHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "只支持 POST"})
		return
	}
	path := r.URL.Path
	unmount := strings.HasSuffix(path, "/unmount")
	suffix := "/mount"
	if unmount {
		suffix = "/unmount"
	}
	id := strings.TrimSuffix(afterMarker(path, "/api/repos/"), suffix)
	if unmount {
		if err := stopMount(id); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	ms, err := startMount(id)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "mount": ms})
}
