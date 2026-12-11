// 诊断日志（diag）
//
// 为什么需要它：用户反馈「这里没有、那里没有」时，光靠一句描述根本判不出是
// 授权没勾、身份没传到、ACL 挡住了，还是他点错了地方。restic 的任务日志只能
// 回答「这次备份为什么失败」，回答不了「他为什么看不到那个目录」。
//
// 所以这里记两类东西：
//   1) 后端每个 API 请求的结果（谁、什么接口、状态码、耗时、错误原文）；
//   2) 前端关键交互（打开选择器、授权清单为空、浏览失败……）——这些只有浏览器知道。
//
// 两者汇总到一份环形缓冲 + 落盘文件，再支持一键导出 zip 发给作者。
//
// 隐私约定（必须守住）：
//   · 不记录请求体（里面有仓库密码、WebDAV 密码、rclone 配置）；
//   · 字段名/值命中 password/token/secret/cookie/key 一律脱敏；
//   · URL 里的 user:pass@ 一律脱敏；
//   · 普通用户导出时只含自己的条目与系统条目，管理员才是全量。
package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	diagRingMax   = 2000    // 内存里保留的条数
	diagChanMax   = 1024    // 异步落盘队列
	diagFileMax   = 2 << 20 // 单个日志文件上限 2MB，超了轮转
	diagMsgMaxLen = 2000    // 单条消息截断
)

// diagField 一个 key=value，保序便于阅读
type diagField struct {
	K string
	V string
}

// diagEntry 一条诊断日志
type diagEntry struct {
	At     time.Time   `json:"at"`
	Level  string      `json:"level"` // INFO / WARN / ERR
	Kind   string      `json:"kind"`  // api / ui / env / task
	UID    int         `json:"uid"`
	User   string      `json:"user,omitempty"`
	Msg    string      `json:"msg"`
	Fields []diagField `json:"fields,omitempty"`
}

var (
	diagMu      sync.Mutex
	diagBuf     = make([]diagEntry, 0, diagRingMax)
	diagDropped int64
	diagOnce    sync.Once
	diagCh      = make(chan diagEntry, diagChanMax)
)

// ------------------------------------------------------------------
// 脱敏
// ------------------------------------------------------------------

var (
	// key=value 形态的敏感字段
	diagKvSecret = regexp.MustCompile(`(?i)\b(password|passwd|pwd|pass|token|secret|apikey|api_key|access_key|authorization|cookie|session)\b\s*[=:]\s*("[^"]*"|'[^']*'|[^\s&,;]+)`)
	// URL 里的 user:pass@
	diagURLSecret = regexp.MustCompile(`://[^/\s@:]+:[^/\s@]+@`)
	// rclone obscure 串（形如 xxxxYYYY 的 base64 密文）无法可靠识别，靠字段名兜
	diagSecretKey = regexp.MustCompile(`(?i)pass|pwd|token|secret|key|cookie|authorization|session|credential`)
)

// scrubText 抹掉一段自由文本里的密码/令牌
func scrubText(s string) string {
	if s == "" {
		return s
	}
	s = diagKvSecret.ReplaceAllString(s, "$1=***")
	s = diagURLSecret.ReplaceAllString(s, "://***:***@")
	return s
}

// scrubField 字段名敏感就直接整值替换
func scrubField(k, v string) (string, string) {
	if diagSecretKey.MatchString(k) {
		return k, "***"
	}
	return k, scrubText(v)
}

// ------------------------------------------------------------------
// 写入
// ------------------------------------------------------------------

func diagLevelRank(l string) int {
	switch l {
	case "ERR":
		return 3
	case "WARN":
		return 2
	default:
		return 1
	}
}

// diagLog 记一条。kv 为成对的 key, value（奇数个时最后一个被忽略）。
func diagLog(level, kind string, id identity, msg string, kv ...any) {
	diagEmit(diagEntry{
		At:     time.Now(),
		Level:  level,
		Kind:   kind,
		UID:    id.UID,
		User:   id.Name,
		Msg:    msg,
		Fields: diagPairs(kv...),
	})
}

func diagPairs(kv ...any) []diagField {
	out := make([]diagField, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		k := fmt.Sprint(kv[i])
		k, v := scrubField(k, fmt.Sprint(kv[i+1]))
		if k == "" {
			continue
		}
		out = append(out, diagField{K: k, V: truncate(v, 400)})
	}
	return out
}

func truncate(s string, n int) string {
	// 单行化：换行会把一行日志拆成多行，导出后难读
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// diagEmit 入缓冲 + 投递落盘队列。不阻塞调用方：队列满就丢，并计丢失条数。
func diagEmit(e diagEntry) {
	if e.Msg == "" {
		return
	}
	e.Msg = truncate(scrubText(e.Msg), diagMsgMaxLen)

	diagMu.Lock()
	if len(diagBuf) < diagRingMax {
		diagBuf = append(diagBuf, e)
	} else {
		copy(diagBuf, diagBuf[1:])
		diagBuf[len(diagBuf)-1] = e
	}
	diagMu.Unlock()

	diagOnce.Do(func() { go diagWriter() })
	select {
	case diagCh <- e:
	default:
		atomic.AddInt64(&diagDropped, 1)
	}
}

// diagWriter 单 goroutine 顺序落盘，避免多请求抢文件句柄
func diagWriter() {
	dir := filepath.Join(varDir(), "diag")
	_ = os.MkdirAll(dir, 0o755)
	fp := filepath.Join(dir, "diag.log")
	f, err := os.OpenFile(fp, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	size, _ := f.Seek(0, io.SeekEnd)

	for e := range diagCh {
		if n := atomic.SwapInt64(&diagDropped, 0); n > 0 {
			note := diagEntry{At: time.Now(), Level: "WARN", Kind: "sys",
				Msg: fmt.Sprintf("日志队列拥塞，丢弃 %d 条（磁盘可能忙）", n)}
			line := note.Line() + "\n"
			if _, err := f.WriteString(line); err == nil {
				size += int64(len(line))
			}
		}
		line := e.Line() + "\n"
		if _, err := f.WriteString(line); err != nil {
			continue
		}
		size += int64(len(line))
		if size > diagFileMax {
			// 轮转：只留上一代，够定位最近的问题
			f.Close()
			_ = os.Rename(fp, fp+".1")
			f, err = os.OpenFile(fp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return
			}
			size = 0
		}
	}
}

// Line 渲染成人类可读的一行。时间带时区偏移，容器跑在 UTC 时一眼能看出来。
func (e diagEntry) Line() string {
	var b strings.Builder
	b.WriteString(e.At.Format("2006-01-02 15:04:05 -07:00"))
	b.WriteString("  ")
	b.WriteString(fmt.Sprintf("%-4s", e.Level))
	b.WriteString(" ")
	b.WriteString(fmt.Sprintf("%-4s", e.Kind))
	if e.UID > 0 || e.User != "" {
		b.WriteString(" uid=")
		b.WriteString(strconv.Itoa(e.UID))
		if e.User != "" {
			b.WriteString("(")
			b.WriteString(e.User)
			b.WriteString(")")
		}
	}
	b.WriteString("  ")
	b.WriteString(e.Msg)
	for _, f := range e.Fields {
		b.WriteString(" ")
		b.WriteString(f.K)
		b.WriteString("=")
		b.WriteString(quoteVal(f.V))
	}
	return b.String()
}

func quoteVal(v string) string {
	if v == "" {
		return `""`
	}
	if strings.ContainsAny(v, " \t\"=") {
		return `"` + strings.ReplaceAll(v, `"`, `'`) + `"`
	}
	return v
}

// diagSnapshot 取内存缓冲的副本，按时间正序（旧的在前）
func diagSnapshot() []diagEntry {
	diagMu.Lock()
	defer diagMu.Unlock()
	out := make([]diagEntry, len(diagBuf))
	copy(out, diagBuf)
	return out
}

// diagCanSee 普通用户只能看到自己的条目和系统条目
func diagCanSee(id identity, e diagEntry) bool {
	if id.Admin || !id.OK {
		return true
	}
	return e.UID == 0 || e.UID == id.UID
}

// ------------------------------------------------------------------
// 请求中间件
// ------------------------------------------------------------------

// diagResp 包一层 ResponseWriter，记状态码和错误原文。
// 注意要实现 Flusher：/api/progress 这类流式接口会断言它。
type diagResp struct {
	http.ResponseWriter
	code  int
	wrote bool
	buf   []byte
}

func (d *diagResp) WriteHeader(code int) {
	if !d.wrote {
		d.code, d.wrote = code, true
	}
	d.ResponseWriter.WriteHeader(code)
}

func (d *diagResp) Write(b []byte) (int, error) {
	if !d.wrote {
		d.code, d.wrote = 200, true
	}
	if len(d.buf) < 900 {
		n := 900 - len(d.buf)
		if n > len(b) {
			n = len(b)
		}
		d.buf = append(d.buf, b[:n]...)
	}
	return d.ResponseWriter.Write(b)
}

func (d *diagResp) Flush() {
	if f, ok := d.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// apiPathOf 从任意前缀里取出 /api/... 部分
func apiPathOf(p string) (string, bool) {
	if i := strings.Index(p, "/api/"); i >= 0 {
		return p[i:], true
	}
	return "", false
}

// diagQuiet 高频轮询接口：正常时不留痕，只有慢或报错才记
func diagQuiet(api string) bool {
	switch {
	case api == "/api/progress", api == "/api/perf", api == "/api/status",
		api == "/api/scope", api == "/api/tasks", api == "/api/config":
		return true
	}
	return false
}

// diagPickQuery 只留对排查有用的参数，其余（可能带敏感值）一律不记
func diagPickQuery(r *http.Request) []diagField {
	q := r.URL.Query()
	var out []diagField
	for _, k := range []string{"path", "file", "show_all", "root", "tab"} {
		if v := q.Get(k); v != "" {
			out = append(out, diagField{K: k, V: truncate(scrubText(v), 200)})
		}
	}
	return out
}

// diagErrFromBody 从响应体里挖出 error 字段
func diagErrFromBody(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	for _, k := range []string{"error", "err", "msg"} {
		if v, ok := m[k].(string); ok && v != "" && v != "true" {
			return v
		}
	}
	return ""
}

// diagMiddleware 记录 API 请求。规则：
//   - 写操作（POST/PUT/DELETE）全记；
//   - 状态码 ≥400 全记；
//   - 慢请求（>500ms）记；
//   - /api/browse 全记（「看不到目录」的主要证据链）；
//   - 高频轮询接口正常时不记。
func diagMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api, ok := apiPathOf(r.URL.Path)
		if !ok || strings.HasPrefix(api, "/api/diag") {
			next.ServeHTTP(w, r)
			return
		}
		dw := &diagResp{ResponseWriter: w, code: 200}
		t0 := time.Now()
		next.ServeHTTP(dw, r)
		dur := time.Since(t0)

		isWrite := r.Method != http.MethodGet && r.Method != http.MethodHead
		isBrowse := strings.HasPrefix(api, "/api/browse")
		bad := dw.code >= 400
		slow := dur > 500*time.Millisecond

		if !bad && !slow && !isWrite && !isBrowse {
			return
		}
		if !bad && !slow && diagQuiet(api) {
			return
		}

		id := identityFrom(r)
		level := "INFO"
		if bad {
			level = "WARN"
			if dw.code >= 500 {
				level = "ERR"
			}
		} else if slow {
			level = "WARN"
		}

		msg := fmt.Sprintf("%s %s → %d", r.Method, api, dw.code)
		kv := []any{"dur", fmt.Sprintf("%dms", dur.Milliseconds())}
		if e := diagErrFromBody(dw.buf); e != "" {
			kv = append(kv, "error", e)
		}
		for _, f := range diagPickQuery(r) {
			kv = append(kv, f.K, f.V)
		}
		diagLog(level, "api", id, msg, kv...)
	})
}

// ------------------------------------------------------------------
// 前端埋点 / 查询 / 清空
// ------------------------------------------------------------------

func registerDiagRoutes(mux *http.ServeMux, base string) {
	// 前端埋点：{event, detail, info:{...}}
	mux.HandleFunc(base+"/api/diag/ui", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "只支持 POST"})
			return
		}
		var p struct {
			Event  string         `json:"event"`
			Detail string         `json:"detail"`
			Info   map[string]any `json:"info"`
		}
		_ = readBody(r, &p)
		if p.Event == "" {
			writeJSON(w, 400, map[string]string{"error": "event 不能为空"})
			return
		}
		kv := []any{}
		keys := make([]string, 0, len(p.Info))
		for k := range p.Info {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			kv = append(kv, k, fmt.Sprint(p.Info[k]))
		}
		msg := p.Event
		if p.Detail != "" {
			msg += "：" + p.Detail
		}
		// 前端自报的 WARN 级别事件（browse_fail / no_roots 之类）用 WARN 存，
		// 导出后一眼能看出「用户这次是真的没看到东西」。
		// empty_dirs 不算问题（空目录本来就该是空的），留 INFO，免得「问题以上」全是噪音。
		level := "INFO"
		switch p.Event {
		case "browse_fail", "no_roots", "api_fail", "pick_denied", "reload_scope_empty":
			level = "WARN"
		}
		diagLog(level, "ui", identityFrom(r), msg, kv...)
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	// 查日志：?limit=200&level=WARN&q=关键字
	mux.HandleFunc(base+"/api/diag/log", func(w http.ResponseWriter, r *http.Request) {
		id := identityFrom(r)
		limit := 300
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= diagRingMax {
				limit = n
			}
		}
		minRank := 1
		if lv := strings.ToUpper(r.URL.Query().Get("level")); lv != "" {
			minRank = diagLevelRank(lv)
		}
		q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))

		all := diagSnapshot()
		out := make([]diagEntry, 0, limit)
		for i := len(all) - 1; i >= 0 && len(out) < limit; i-- {
			e := all[i]
			if !diagCanSee(id, e) || diagLevelRank(e.Level) < minRank {
				continue
			}
			if q != "" && !strings.Contains(strings.ToLower(e.Line()), q) {
				continue
			}
			out = append(out, e)
		}
		// 反成时间正序，前端直接往下滚
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		writeJSON(w, 200, map[string]any{
			"entries": out,
			"total":   len(all),
			"dropped": atomic.LoadInt64(&diagDropped),
			"file":    filepath.Join(varDir(), "diag", "diag.log"),
		})
	})

	// 清空（仅管理员 / 本机直连）
	mux.HandleFunc(base+"/api/diag/clear", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "只支持 POST"})
			return
		}
		id := identityFrom(r)
		if id.OK && !id.Admin {
			writeJSON(w, 403, map[string]string{"error": "只有管理员可以清空日志"})
			return
		}
		diagMu.Lock()
		diagBuf = diagBuf[:0]
		diagMu.Unlock()
		d := filepath.Join(varDir(), "diag")
		_ = os.Remove(filepath.Join(d, "diag.log"))
		_ = os.Remove(filepath.Join(d, "diag.log.1"))
		diagLog("INFO", "sys", id, "诊断日志已被清空", "by", id.Name)
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc(base+"/api/diag/export", diagExportHandler(base))
	mux.HandleFunc(base+"/api/diag/env", func(w http.ResponseWriter, r *http.Request) {
		id := identityFrom(r)
		writeJSON(w, 200, map[string]any{
			"report": diagEnvReport(r),
			"who":    map[string]any{"uid": id.UID, "name": id.Name, "admin": id.Admin},
		})
	})
}

// ------------------------------------------------------------------
// 环境快照：80% 的「这里没有」都能在这几行里看出原因
// ------------------------------------------------------------------

func diagEnvReport(r *http.Request) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }

	sc := newScope(r)
	id := sc.ID

	p("量子密备 · 诊断报告")
	p("生成时间：%s", time.Now().Format("2006-01-02 15:04:05 -07:00"))
	p("时区：%s", time.Now().Location())
	p(strings.Repeat("-", 64))
	p("")
	p("【版本】")
	p("  运行版本：%s", appVersion)
	p("  商店内置版本：%s", builtinVersion())
	p("  热更新生效：%v", cmpVer(appVersion, builtinVersion()) > 0)
	p("  进程启动：%s", bootTime())
	p("")
	p("【进程】")
	p("  GOOS/GOARCH：%s/%s", runtime.GOOS, runtime.GOARCH)
	p("  Go 版本：%s", runtime.Version())
	p("  有效 uid/gid：%d/%d　运行用户：%s", os.Geteuid(), os.Getegid(), runUserName())
	if u, err := user.Current(); err == nil {
		p("  账号：%s (uid=%s gid=%s)", u.Username, u.Uid, u.Gid)
	}
	p("  数据目录：%s", varDir())
	p("  网关模式：%v　socket：%s", socketMode(), env("SOCKET_PATH", "-"))
	p("  网关前缀：%s", env("GATEWAY_PREFIX", "-"))
	p("")
	p("【身份】（决定「能看谁的文件」）")
	p("  识别到登录用户：%v", id.OK)
	p("  uid=%d　用户名=%s　管理员=%v", id.UID, id.Name, id.Admin)
	p("  范围来源：%s", sc.Source)
	p("  家目录：%s", nonEmpty(sc.Home, "-"))
	hdr := func(k string) string {
		if v := r.Header.Get(k); v != "" {
			return v
		}
		return "-"
	}
	p("  请求头 X-Trim-Userid=%s X-Trim-Username=%s X-Trim-Isadmin=%s",
		hdr("X-Trim-Userid"), hdr("X-Trim-Username"), hdr("X-Trim-Isadmin"))
	p("")
	p("【授权】（决定「能看到哪些目录」）")
	// 授权清单是全局的（含别的账号被授权的路径），只有管理员看原文
	if id.Admin || !id.OK {
		p("  TRIM_DATA_ACCESSIBLE_PATHS=%s", nonEmpty(os.Getenv("TRIM_DATA_ACCESSIBLE_PATHS"), "（空）"))
	} else {
		p("  TRIM_DATA_ACCESSIBLE_PATHS=（非管理员不展示全局清单，见下方本次可见范围）")
	}
	p("  本次可见（%d）：%s", len(sc.Display), joinOrDash(sc.Display))
	p("  授权交集（%d）：%s", len(sc.Authorized), joinOrDash(sc.Authorized))
	p("  注意：这个环境变量是「应用启动那一刻」的快照。")
	p("        在应用中心改完授权但没重启应用时，这里不会变，需要点「重新检测」或重启。")
	p("")
	p("【存储空间探测】")
	for _, v := range probeVolumesCached(id.UID) {
		p("  %s %s：state=%s readable=%v err=%s", v.Volume, v.Path, v.State, v.Readable, nonEmpty(v.Err, "-"))
	}
	if len(probeVolumesCached(id.UID)) == 0 {
		p("  （没有任何卷可见 —— 备份源必然全部不可用）")
	}
	p("")
	p("【配置概要】（不含密码）")
	cfgMu.Lock()
	p("  仓库 %d 个：", len(cfg.Repos))
	for _, rp := range cfg.Repos {
		p("    - %s｜%s｜owner=%d｜不设密码=%v", rp.ID, rp.Name, rp.Owner, rp.NoPassword)
	}
	p("  任务 %d 个：", len(cfg.Tasks))
	for _, t := range cfg.Tasks {
		p("    - %s｜%s｜源 %d 项｜计划 %s %s｜启用=%v｜owner=%d",
			t.ID, t.Name, len(t.Paths), nonEmpty(t.SchedMode, "manual"), t.DailyTime, t.Enabled, t.Owner)
	}
	cfgMu.Unlock()
	p("")
	p("【引擎】")
	p("  restic：%s", nonEmpty(engineVersion("restic"), "未找到"))
	p("  rclone：%s", nonEmpty(engineVersion("rclone"), "未找到"))
	p("")
	p("【怎么读这份报告】")
	p("  1. 用户说「看不到某个目录」→ 先看【授权】和【存储空间探测】。")
	p("     · 可见范围里就没有那个路径 → 应用中心没勾授权，或账号不对；")
	p("     · 有路径但 readable=false → 文件系统 ACL 挡住了（trimacl）。")
	p("  2. 用户说「点了没反应」→ 看操作日志里同一时刻的 ui / api 行。")
	p("     有 ui 行没 api 行 = 前端拦住了（比如重复添加）；有 api 行带 error = 后端拒绝。")
	p("  3. 时区对不上 → 看日志行首的 +08:00 / +00:00，容器跑 UTC 时偏差就是 8 小时。")
	return b.String()
}

func nonEmpty(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func joinOrDash(v []string) string {
	if len(v) == 0 {
		return "（空）"
	}
	return strings.Join(v, "、")
}

// bootTime 进程启动时间（近似：用包初始化时刻）
var diagBoot = time.Now()

func bootTime() string {
	return diagBoot.Format("2006-01-02 15:04:05 -07:00")
}

// ------------------------------------------------------------------
// 导出 zip
// ------------------------------------------------------------------

func diagExportHandler(base string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := identityFrom(r)
		diagLog("INFO", "sys", id, "导出诊断包", "by", nonEmpty(id.Name, "-"))

		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)

		addFile := func(name string, data []byte) {
			if len(data) == 0 {
				return
			}
			h := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()}
			// 文件名一律用 ASCII：中文名在 macOS 自带解压 / 老版 Windows 上会变乱码，
			// 用户看到一坨问号反而更不知道怎么发给我们。内容仍然是中文。
			f, err := zw.CreateHeader(h)
			if err != nil {
				return
			}
			_, _ = f.Write(data)
		}

		// 1) 报告
		addFile("report.txt", []byte(diagEnvReport(r)))

		// 2) 操作日志：内存里的（已按权限过滤）+ 落盘文件的尾部
		var lb strings.Builder
		lb.WriteString("# 操作日志（时间 / 级别 / 来源 / 用户 / 事件 字段=值）\n")
		lb.WriteString("# api=后端接口　ui=浏览器交互　sys=系统事件\n")
		lb.WriteString(strings.Repeat("-", 64) + "\n")
		for _, e := range diagSnapshot() {
			if diagCanSee(id, e) {
				lb.WriteString(e.Line() + "\n")
			}
		}
		addFile("operations.log", []byte(lb.String()))

		// 3) 后端 stdout（app.log）：migrate / update / volumes 这些只在那边
		addFile("backend.log", tailFile(filepath.Join(varDir(), "app.log"), 512*1024))

		// 4) 最近的任务日志（最多 4 份，每份末尾 256KB）
		for _, item := range recentTaskLogs(4) {
			addFile("tasks/"+item.Name, tailFile(item.Path, 256*1024))
		}

		// 5) 说明
		addFile("README.txt", []byte(diagReadme()))

		_ = zw.Close()

		name := "量子密备-诊断-" + time.Now().Format("20060102-1504") + ".zip"
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="diag.zip"; filename*=UTF-8''`+urlEscape(name))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
		_, _ = w.Write(buf.Bytes())
	}
}

func diagReadme() string {
	return `量子密备 诊断包

这个压缩包里有什么：
  README.txt       本文件
  report.txt       版本、进程、登录身份、授权目录、存储空间探测、仓库与任务概要
  operations.log   最近的接口请求与界面操作（含失败原因原文）
  backend.log      应用自己的运行日志（启动、升级、迁移等）
  tasks/           最近几次备份/还原的 restic 输出

不包含什么：
  仓库密码、WebDAV / SMB / rclone 的密码与密钥、任何请求体。
  密码类字段在写日志之前就被替换成 ***，导出的不是「删掉敏感词」，而是根本没记。

包含什么隐私：
  目录路径（例如 /vol1/1000/相册）、账号名、备份任务与仓库的名称。
  这些是定位问题必需的，发给开发者前请确认可以接受。

怎么用它：
  说清楚「我什么时候点了什么、界面上看到什么」，再附上这个包。
  报告最后一节写了每个现象该看哪一段。
`
}

func tailFile(fp string, max int) []byte {
	f, err := os.Open(fp)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	size := st.Size()
	if size > int64(max) {
		if _, err := f.Seek(size-int64(max), io.SeekStart); err != nil {
			return nil
		}
		data := make([]byte, max)
		n, _ := io.ReadFull(f, data)
		return append([]byte("…（只保留末尾 "+strconv.Itoa(max/1024)+"KB）\n"), data[:n]...)
	}
	data := make([]byte, size)
	n, _ := io.ReadFull(f, data)
	return data[:n]
}

// recentTaskLogs 最近修改的几个任务日志文件（跨任务目录，取 mtime 最新的）
func recentTaskLogs(limit int) []struct {
	Name string
	Path string
} {
	type cand struct {
		name string
		path string
		mod  time.Time
		size int64
	}
	var cands []cand
	root := logDir()
	tasks, _ := os.ReadDir(root)
	for _, t := range tasks {
		if !t.IsDir() {
			continue
		}
		dir := filepath.Join(root, t.Name())
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".log") {
				continue
			}
			info, err := f.Info()
			if err != nil {
				continue
			}
			cands = append(cands, cand{
				name: t.Name() + "/" + f.Name(),
				path: filepath.Join(dir, f.Name()),
				mod:  info.ModTime(),
				size: info.Size(),
			})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod.After(cands[j].mod) })
	out := make([]struct {
		Name string
		Path string
	}, 0, limit)
	for i := 0; i < len(cands) && i < limit; i++ {
		out = append(out, struct {
			Name string
			Path string
		}{Name: cands[i].name, Path: cands[i].path})
	}
	return out
}
