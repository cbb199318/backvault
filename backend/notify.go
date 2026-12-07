package main

// 备份结果通知：任务跑完（成功 / 部分成功 / 失败）推一条消息出去。
//
// 为什么值得做：备份是「没人看就等于没做」的功能。飞牛的备份都在凌晨跑，
// 失败了用户第二天打开应用才知道，可能已经连着一周没备上。
//
// 三类渠道：
//   - webhook：POST 一段 JSON，给自建脚本 / n8n / Home Assistant 用
//   - smtp：邮件，最通用，不依赖任何 IM
//   - wecom / dingtalk / feishu：群机器人，国内用户最常用的那条路
//
// 两条铁律：
//  1. 通知失败绝不影响备份结果——所有发送都在独立 goroutine 里、带超时、只记日志
//  2. 密码类字段（SMTP 密码、机器人 secret）不回显给前端，编辑时留空表示不修改

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// notifyMask：密码类字段回显时的占位串
const notifyMask = "******"

// NotifyChannel 一个通知渠道
type NotifyChannel struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"` // webhook | smtp | wecom | dingtalk | feishu
	Enabled bool   `json:"enabled"`
	URL     string `json:"url,omitempty"`    // webhook / 群机器人地址
	Secret  string `json:"secret,omitempty"` // 钉钉加签密钥（可选）
	Host    string `json:"host,omitempty"`   // SMTP
	Port    int    `json:"port,omitempty"`
	User    string `json:"user,omitempty"`
	Pass    string `json:"pass,omitempty"` // 掩码回显
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Secure  string `json:"secure,omitempty"` // starttls（默认）| ssl | none
}

// NotifyEvents 哪几种结果要通知
type NotifyEvents struct {
	Success bool `json:"success"`
	Partial bool `json:"partial"`
	Fail    bool `json:"fail"`
}

// notice 一条待发送的通知
type notice struct {
	Event   string // success | partial | fail | check | test
	Title   string // 标题：备份成功 · 家庭照片
	Body    string // 正文（多行，IM 里直接显示）
	TaskID  string
	Task    string
	Status  string
	Message string
	Files   int64
	Bytes   int64
	Seconds int
	Repo    string
	Time    string
}

var notifyKinds = map[string]string{
	"webhook":  "Webhook",
	"smtp":     "邮件",
	"wecom":    "企业微信群机器人",
	"dingtalk": "钉钉群机器人",
	"feishu":   "飞书群机器人",
}

// normNotifyChan：把渠道配置收干净（端口默认值、邮件地址、类型校验）
func normNotifyChan(c NotifyChannel) NotifyChannel {
	c.ID = strings.TrimSpace(c.ID)
	c.Name = strings.TrimSpace(c.Name)
	c.Kind = strings.ToLower(strings.TrimSpace(c.Kind))
	c.URL = strings.TrimSpace(c.URL)
	c.Secret = strings.TrimSpace(c.Secret)
	c.Host = strings.TrimSpace(c.Host)
	c.User = strings.TrimSpace(c.User)
	c.From = strings.TrimSpace(c.From)
	c.To = strings.TrimSpace(c.To)
	c.Secure = strings.ToLower(strings.TrimSpace(c.Secure))
	if c.Kind == "smtp" {
		if c.Port <= 0 || c.Port > 65535 {
			c.Port = 465
		}
		if c.Secure == "" {
			// 465 是隐式 TLS，587/25 走 STARTTLS——按端口给默认值，用户可以改
			if c.Port == 465 {
				c.Secure = "ssl"
			} else {
				c.Secure = "starttls"
			}
		}
		if c.From == "" {
			c.From = c.User
		}
	} else {
		c.Port, c.Host, c.User, c.From, c.To, c.Secure = 0, "", "", "", "", ""
	}
	if c.Name == "" {
		c.Name = notifyKinds[c.Kind]
	}
	return c
}

// maskNotifyChans：给前端看的副本，密码与 secret 不落回响应
func maskNotifyChans(in []NotifyChannel) []NotifyChannel {
	out := make([]NotifyChannel, len(in))
	for i, c := range in {
		if c.Pass != "" {
			c.Pass = notifyMask
		}
		if c.Secret != "" {
			c.Secret = notifyMask
		}
		out[i] = c
	}
	return out
}

// mergeNotifyChans：保存时把掩码换回原值（用户没改密码就沿用）
func mergeNotifyChans(in, old []NotifyChannel) []NotifyChannel {
	prev := map[string]NotifyChannel{}
	for _, c := range old {
		prev[c.ID] = c
	}
	out := make([]NotifyChannel, 0, len(in))
	for _, c := range in {
		c = normNotifyChan(c)
		if c.ID == "" {
			c.ID = "nc" + strconv.FormatInt(time.Now().UnixNano(), 36)
		}
		if p, ok := prev[c.ID]; ok {
			if c.Pass == notifyMask || (c.Kind == "smtp" && c.Pass == "") {
				c.Pass = p.Pass
			}
			if c.Secret == notifyMask {
				c.Secret = p.Secret
			}
		}
		if c.Pass == notifyMask {
			c.Pass = ""
		}
		if c.Secret == notifyMask {
			c.Secret = ""
		}
		out = append(out, c)
	}
	return out
}

// eventWanted：这种结果要不要发
func eventWanted(ev NotifyEvents, status string) bool {
	switch status {
	case "success":
		return ev.Success
	case "partial":
		return ev.Partial
	case "failed", "fail":
		return ev.Fail
	}
	return false
}

// ---------------------------------------------------------------------------
// 文案
// ---------------------------------------------------------------------------

// buildTaskNotice：把任务状态翻成一条人话通知
func buildTaskNotice(t Task, repoName string) notice {
	at := t.LastDoneAt
	if at == "" {
		at = t.LastRunAt
	}
	n := notice{
		TaskID: t.ID, Task: t.Name, Status: t.LastStatus, Message: t.LastMessage,
		Files: t.LastFiles, Bytes: t.LastBytes, Seconds: t.LastDuration, Repo: repoName, Time: at,
	}
	switch t.LastStatus {
	case "success":
		n.Event = "success"
		n.Title = "备份成功 · " + t.Name
	case "partial":
		n.Event = "partial"
		n.Title = "备份部分成功 · " + t.Name
	case "failed":
		n.Event = "fail"
		n.Title = "备份失败 · " + t.Name
	case "stopped":
		n.Event = "stopped"
		n.Title = "备份已停止 · " + t.Name
	default:
		n.Event = t.LastStatus
		n.Title = "备份结束 · " + t.Name
	}

	var b strings.Builder
	b.WriteString(n.Title)
	b.WriteString("\n")
	if n.Message != "" {
		b.WriteString(n.Message)
		b.WriteString("\n")
	}
	if n.Event == "success" || n.Event == "partial" {
		if n.Files > 0 || n.Seconds > 0 {
			b.WriteString(fmt.Sprintf("%s 个文件 / %s", formatInt(n.Files), humanBytes(n.Bytes)))
			if n.Seconds > 0 {
				b.WriteString(" · 耗时 " + humanDur(float64(n.Seconds)))
			}
			b.WriteString("\n")
		}
	}
	if n.Repo != "" {
		b.WriteString("目的地：" + n.Repo + "\n")
	}
	if n.Time != "" {
		b.WriteString("时间：" + n.Time + "\n")
	}
	if n.Event == "fail" {
		b.WriteString(retryHint(t.LastMessage))
	}
	n.Body = strings.TrimRight(b.String(), "\n")
	return n
}

// retryHint：失败时给一句「下一步做什么」，比只报错误码有用得多
func retryHint(msg string) string {
	l := strings.ToLower(msg)
	switch {
	case strings.Contains(l, "permission denied") || strings.Contains(l, "无法读取") || strings.Contains(msg, "部分文件"):
		return "下一步：到「应用中心 → 量子密备 → 授权目录」把备份源目录加入授权，或在任务里排除这些目录。"
	case strings.Contains(l, "405") || strings.Contains(l, "method not allowed"):
		return "下一步：115 经 OpenList 代理时容易出现 405，重启 OpenList 后重试；也可把数据块大小调到 32–64 MiB 减少写入请求。"
	case strings.Contains(l, "wrong password") || strings.Contains(l, "no key found"):
		return "下一步：仓库密码不对，检查目的地配置里的加密密码。"
	case strings.Contains(l, "no space") || strings.Contains(l, "enospc"):
		return "下一步：目的地空间不足，清理或换一个仓库。"
	case strings.Contains(l, "timeout") || strings.Contains(l, "connection") || strings.Contains(l, "no such host"):
		return "下一步：网络或云盘不可达，确认 NAS 能上网后手动重跑一次。"
	case strings.Contains(l, "unable to create lock") || strings.Contains(l, "already locked"):
		return "下一步：仓库被占用或目录不可写，稍后重试；持续出现就把目录权限改给应用账号。"
	}
	return "下一步：打开应用查看这次任务的日志，处理后可手动重跑。"
}

// ---------------------------------------------------------------------------
// 发送
// ---------------------------------------------------------------------------

var notifyHTTP = &http.Client{Timeout: 12 * time.Second}

// notifyLog：通知结果单独记一份日志，出问题时不用翻备份日志
func notifyLog(format string, a ...any) {
	p := filepath.Join(logDir(), "notify.log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
}

// sendNotice：发给所有启用的渠道。逐条发、互不影响，返回成功数与失败原因。
func sendNotice(s Settings, n notice) (ok int, errs []string) {
	chans := s.NotifyChans
	if len(chans) == 0 {
		return 0, nil
	}
	for _, c := range chans {
		if !c.Enabled {
			continue
		}
		c = normNotifyChan(c)
		var err error
		switch c.Kind {
		case "webhook":
			err = sendWebhook(c, n)
		case "wecom":
			err = sendWecom(c, n)
		case "dingtalk":
			err = sendDingtalk(c, n)
		case "feishu":
			err = sendFeishu(c, n)
		case "smtp":
			err = sendSMTP(c, n.Title, n.Body)
		default:
			err = fmt.Errorf("未知渠道类型 %q", c.Kind)
		}
		if err != nil {
			msg := fmt.Sprintf("%s：%v", c.Name, wrapChanErr(c, err))
			notifyLog("失败 %s", msg)
			errs = append(errs, msg)
			continue
		}
		ok++
		notifyLog("成功 %s（%s）→ %s", c.Name, c.Kind, n.Event)
	}
	return ok, errs
}

// shouldNotify：全局开关 + 事件开关
func shouldNotify(s Settings, status string) bool {
	return s.NotifyEnabled && eventWanted(s.NotifyEvents, status)
}

// notifyTaskResult：任务跑完后异步发通知。永不阻塞、永不返回错误。
func notifyTaskResult(taskID string) {
	cfgMu.Lock()
	var t Task
	found := false
	for i := range cfg.Tasks {
		if cfg.Tasks[i].ID == taskID {
			t = cfg.Tasks[i]
			found = true
			break
		}
	}
	s := normSettings(cfg.Settings)
	repoName := ""
	if rp := findRepo(t.RepoID); rp != nil {
		repoName = rp.Name
	}
	cfgMu.Unlock()
	if !found || !shouldNotify(s, t.LastStatus) {
		return
	}
	sendNotice(s, buildTaskNotice(t, repoName))
}

// sendTestNotice：设置页「发送测试」用，同步执行好在界面上直接看到结果
func sendTestNotice(c NotifyChannel) error {
	c = normNotifyChan(c)
	n := notice{
		Event: "test",
		Title: "测试通知 · 量子密备",
		Body: "这是一条测试通知。收到它说明这个渠道配置正确，之后备份成功/失败都会按你的设置推到这里。\n时间：" +
			time.Now().Format("2006-01-02 15:04:05"),
	}
	switch c.Kind {
	case "webhook":
		return wrapChanErr(c, sendWebhook(c, n))
	case "wecom":
		return wrapChanErr(c, sendWecom(c, n))
	case "dingtalk":
		return wrapChanErr(c, sendDingtalk(c, n))
	case "feishu":
		return wrapChanErr(c, sendFeishu(c, n))
	case "smtp":
		return wrapChanErr(c, sendSMTP(c, n.Title, n.Body))
	}
	return fmt.Errorf("未知渠道类型 %q", c.Kind)
}

// wrapChanErr：给失败信息加上渠道名与人话原因，界面上直接能看懂
func wrapChanErr(c NotifyChannel, err error) error {
	if err == nil {
		return nil
	}
	kind := notifyKinds[c.Kind]
	if kind == "" {
		kind = c.Kind
	}
	return fmt.Errorf("%s：%s", kind, friendlyNetErr(err))
}

// ---------------------------------------------------------------------------
// 各渠道实现
// ---------------------------------------------------------------------------

// hookPayload：webhook 的 JSON 结构。字段名保持稳定，方便用户写脚本对接。
type hookPayload struct {
	App         string `json:"app"`
	Event       string `json:"event"`
	Title       string `json:"title"`
	Message     string `json:"message"`
	Body        string `json:"body"`
	TaskID      string `json:"task_id,omitempty"`
	Task        string `json:"task,omitempty"`
	Status      string `json:"status,omitempty"`
	Repo        string `json:"repo,omitempty"`
	Files       int64  `json:"files,omitempty"`
	Bytes       int64  `json:"bytes,omitempty"`
	DurationSec int    `json:"duration_sec,omitempty"`
	Time        string `json:"time,omitempty"`
}

func newHookPayload(n notice) hookPayload {
	return hookPayload{
		App: "encbackup", Event: n.Event, Title: n.Title, Message: n.Message, Body: n.Body,
		TaskID: n.TaskID, Task: n.Task, Status: n.Status, Repo: n.Repo,
		Files: n.Files, Bytes: n.Bytes, DurationSec: n.Seconds, Time: n.Time,
	}
}

// friendlyNetErr：把 Go 的网络错误翻成用户能判断的话。
// 原样抛 "dial tcp 127.0.0.1:465: connect: connection refused" 对普通用户等于没说。
func friendlyNetErr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	l := strings.ToLower(s)
	switch {
	case strings.Contains(l, "connection refused"):
		return "连接被拒绝：地址或端口不对，或者对方没开这个服务"
	case strings.Contains(l, "no such host"):
		return "域名解析失败：服务器地址拼错了，或这台 NAS 上不了外网"
	case strings.Contains(l, "i/o timeout") || strings.Contains(l, "deadline exceeded"):
		return "连接超时：网络不通，或被防火墙拦了"
	case strings.Contains(l, "certificate") || strings.Contains(l, "x509"):
		return "证书校验失败：自签证书的服务器可以把加密方式改成「不加密」再试"
	case strings.Contains(l, "authentication") || strings.Contains(l, "535") || strings.Contains(l, "530"):
		return "登录被拒：账号或授权码不对（QQ / 163 邮箱要用授权码，不是登录密码）"
	case strings.Contains(l, "errcode") || strings.Contains(l, "code "):
		return s
	}
	return s
}

func sendWebhook(c NotifyChannel, n notice) error {
	if c.URL == "" {
		return fmt.Errorf("没有填 Webhook 地址")
	}
	data, err := json.Marshal(newHookPayload(n))
	if err != nil {
		return err
	}
	return postJSON(c.URL, data)
}

// postJSON：统一 POST + 状态码检查，避免五个渠道各写一遍
func postJSON(u string, body []byte) error {
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "encbackup/"+appVersion)
	resp, err := notifyHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	buf := make([]byte, 2048)
	k, _ := resp.Body.Read(buf)
	text := strings.TrimSpace(string(buf[:k]))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if k > 0 {
			return fmt.Errorf("HTTP %d：%s", resp.StatusCode, text)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// 企微/钉钉/飞书都是 200 里带 errcode，HTTP 层面看不出来
	var r struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		Code    int    `json:"code"`
		Msg     string `json:"msg"`
		Status  int    `json:"StatusCode"`
	}
	if json.Unmarshal(buf[:k], &r) == nil {
		if r.ErrCode != 0 {
			return fmt.Errorf("errcode %d：%s", r.ErrCode, r.ErrMsg)
		}
		if r.Code != 0 {
			return fmt.Errorf("code %d：%s", r.Code, r.Msg)
		}
		if r.Status != 0 {
			return fmt.Errorf("StatusCode %d", r.Status)
		}
	}
	return nil
}

// 群机器人一律用 text：markdown 在企微里转发到微信会露原始符号，text 最稳。
func sendWecom(c NotifyChannel, n notice) error {
	if c.URL == "" {
		return fmt.Errorf("没有填机器人地址")
	}
	body, _ := json.Marshal(map[string]any{
		"msgtype": "text",
		"text":    map[string]string{"content": n.Body},
	})
	return postJSON(c.URL, body)
}

func sendFeishu(c NotifyChannel, n notice) error {
	if c.URL == "" {
		return fmt.Errorf("没有填机器人地址")
	}
	body, _ := json.Marshal(map[string]any{
		"msg_type": "text",
		"content":  map[string]string{"text": n.Body},
	})
	return postJSON(c.URL, body)
}

func sendDingtalk(c NotifyChannel, n notice) error {
	if c.URL == "" {
		return fmt.Errorf("没有填机器人地址")
	}
	u := c.URL
	// 钉钉可选「加签」：机器人开了安全设置里的「加签」就必须带 timestamp + sign，
	// 否则报 310000 sign not match，用户很难自己看出原因。
	if c.Secret != "" {
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		mac := hmac.New(sha256.New, []byte(c.Secret))
		mac.Write([]byte(ts + "\n" + c.Secret))
		sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + "timestamp=" + ts + "&sign=" + url.QueryEscape(sign)
	}
	body, _ := json.Marshal(map[string]any{
		"msgtype": "text",
		"text":    map[string]string{"content": n.Body},
	})
	return postJSON(u, body)
}

// buildMail：拼一封 UTF-8 纯文本邮件。正文与主题都 base64，
// 免得中文在 8bit 通道里被某些收件服务器改坏。
func buildMail(from, to, subject, body string) []byte {
	var b bytes.Buffer
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("Subject: =?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(subject)) + "?=\r\n")
	b.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	if enc != "" {
		b.WriteString(enc + "\r\n")
	}
	return b.Bytes()
}

func sendSMTP(c NotifyChannel, subject, body string) error {
	if c.Host == "" {
		return fmt.Errorf("没有填 SMTP 服务器")
	}
	to := splitAddrs(c.To)
	if len(to) == 0 {
		return fmt.Errorf("没有填收件人")
	}
	from := c.From
	if from == "" {
		from = c.User
	}
	msg := buildMail(from, strings.Join(to, ", "), subject, body)
	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	implicitTLS := c.Secure == "ssl" || c.Port == 465

	var conn net.Conn
	var err error
	if implicitTLS {
		conn, err = tls.DialWithDialer(&net.Dialer{Timeout: 15 * time.Second}, "tcp", addr,
			&tls.Config{ServerName: c.Host})
	} else {
		conn, err = net.DialTimeout("tcp", addr, 15*time.Second)
	}
	if err != nil {
		return fmt.Errorf("连不上 %s：%v", addr, err)
	}
	defer conn.Close()

	cl, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		return err
	}
	defer cl.Close()
	if !implicitTLS && c.Secure != "none" {
		if ok, _ := cl.Extension("STARTTLS"); ok {
			if err := cl.StartTLS(&tls.Config{ServerName: c.Host}); err != nil {
				return err
			}
		}
	}
	if c.User != "" {
		if err := cl.Auth(smtp.PlainAuth("", c.User, c.Pass, c.Host)); err != nil {
			return fmt.Errorf("登录失败：%v", err)
		}
	}
	if err := cl.Mail(from); err != nil {
		return err
	}
	for _, a := range to {
		if err := cl.Rcpt(a); err != nil {
			return err
		}
	}
	w, err := cl.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return cl.Quit()
}

// splitAddrs：收件人支持逗号 / 分号 / 空白分隔
func splitAddrs(s string) []string {
	f := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t'
	})
	out := make([]string, 0, len(f))
	for _, a := range f {
		if a != "" {
			out = append(out, a)
		}
	}
	return out
}

// notifyTestHandler：POST /api/notify/test {channel}
func notifyTestHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "只支持 POST"})
		return
	}
	if !adminOnly(w, r) {
		return
	}
	var c NotifyChannel
	if err := readBody(r, &c); err != nil {
		writeJSON(w, 400, map[string]string{"error": "参数错误"})
		return
	}
	// 前端拿到的是掩码，测试时要用真实密码
	cfgMu.Lock()
	for _, old := range cfg.Settings.NotifyChans {
		if old.ID != "" && old.ID == c.ID {
			if c.Pass == notifyMask || c.Pass == "" {
				c.Pass = old.Pass
			}
			if c.Secret == notifyMask || c.Secret == "" {
				c.Secret = old.Secret
			}
			break
		}
	}
	cfgMu.Unlock()
	if err := sendTestNotice(c); err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
