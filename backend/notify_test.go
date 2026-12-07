package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestBuildTaskNoticeSuccess(t *testing.T) {
	n := buildTaskNotice(Task{
		Name: "家庭照片", LastStatus: "success", LastDoneAt: "2026-12-07 03:12:00",
		LastFiles: 1234, LastBytes: 12 * 1024 * 1024, LastDuration: 200,
	}, "115 网盘")
	if n.Event != "success" {
		t.Fatalf("事件应为 success：%s", n.Event)
	}
	for _, want := range []string{"家庭照片", "1,234 个文件", "115 网盘", "03:12"} {
		if !strings.Contains(n.Body, want) {
			t.Fatalf("正文缺少 %q：\n%s", want, n.Body)
		}
	}
	if strings.Contains(n.Body, "下一步") {
		t.Fatal("成功通知不该带重试建议")
	}
}

func TestBuildTaskNoticeFailHasNextStep(t *testing.T) {
	n := buildTaskNotice(Task{
		Name: "文档", LastStatus: "failed",
		LastMessage: "unable to create lock in backend: ... permission denied",
	}, "")
	if n.Event != "fail" || !strings.HasPrefix(n.Title, "备份失败") {
		t.Fatalf("失败事件不对：%+v", n)
	}
	if !strings.Contains(n.Body, "下一步") {
		t.Fatalf("失败通知必须给下一步：\n%s", n.Body)
	}
	if !strings.Contains(n.Body, "授权目录") {
		t.Fatalf("权限类失败应指向授权目录：\n%s", n.Body)
	}
}

func TestRetryHintCoversKnownCauses(t *testing.T) {
	cases := map[string]string{
		"405 Method Not Allowed":             "OpenList",
		"wrong password":                     "密码",
		"no space left on device":            "空间",
		"context deadline exceeded: timeout": "网络",
		"unable to create lock in backend":   "仓库",
		"some totally unknown failure xyz":   "日志",
	}
	for msg, want := range cases {
		if got := retryHint(msg); !strings.Contains(got, want) {
			t.Fatalf("%q → %q，应包含 %q", msg, got, want)
		}
	}
}

func TestEventWanted(t *testing.T) {
	ev := NotifyEvents{Success: false, Partial: true, Fail: true}
	if eventWanted(ev, "success") {
		t.Fatal("没勾成功就不该发成功通知")
	}
	if !eventWanted(ev, "partial") || !eventWanted(ev, "failed") {
		t.Fatal("勾了部分成功/失败应发")
	}
	if eventWanted(ev, "stopped") {
		t.Fatal("手动停止不该发通知")
	}
}

func TestNormNotifyChanDefaults(t *testing.T) {
	c := normNotifyChan(NotifyChannel{Kind: "smtp", Host: "smtp.qq.com", User: "a@qq.com"})
	if c.Port != 465 || c.Secure != "ssl" {
		t.Fatalf("SMTP 默认应是 465/ssl：%+v", c)
	}
	if c.From != "a@qq.com" {
		t.Fatalf("发件人默认用账号：%+v", c)
	}
	if c.Name == "" {
		t.Fatal("没填名字应给个默认名")
	}
	c2 := normNotifyChan(NotifyChannel{Kind: "smtp", Host: "h", Port: 587})
	if c2.Secure != "starttls" {
		t.Fatalf("587 默认 STARTTLS：%+v", c2)
	}
	// 非邮件渠道不该残留邮件字段
	c3 := normNotifyChan(NotifyChannel{Kind: "wecom", URL: "https://x", Host: "h", Port: 25, To: "a@b"})
	if c3.Host != "" || c3.Port != 0 || c3.To != "" {
		t.Fatalf("机器人渠道不该带 SMTP 字段：%+v", c3)
	}
}

func TestNotifyChanMaskAndMerge(t *testing.T) {
	old := []NotifyChannel{{ID: "a", Kind: "smtp", Pass: "realpass"}}
	masked := maskNotifyChans(old)
	if masked[0].Pass != notifyMask {
		t.Fatalf("回显必须掩码：%+v", masked[0])
	}
	// 前端原样回传掩码 → 保留原密码
	got := mergeNotifyChans(masked, old)
	if got[0].Pass != "realpass" {
		t.Fatalf("掩码应还原成原密码：%+v", got[0])
	}
	// 用户改了新密码
	got = mergeNotifyChans([]NotifyChannel{{ID: "a", Kind: "smtp", Pass: "newpass"}}, old)
	if got[0].Pass != "newpass" {
		t.Fatalf("新密码应写进去：%+v", got[0])
	}
	// 新渠道必须拿到 ID
	got = mergeNotifyChans([]NotifyChannel{{Kind: "webhook", URL: "https://x"}}, nil)
	if got[0].ID == "" {
		t.Fatal("新渠道应自动分配 ID")
	}
}

func TestSendWebhookPayload(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	n := buildTaskNotice(Task{Name: "照片", LastStatus: "success", LastFiles: 10, LastBytes: 2048}, "外接硬盘")
	if err := sendWebhook(NotifyChannel{Kind: "webhook", URL: srv.URL}, n); err != nil {
		t.Fatal(err)
	}
	if got["app"] != "encbackup" || got["event"] != "success" || got["task"] != "照片" {
		t.Fatalf("webhook 字段不对：%v", got)
	}
	if got["bytes"].(float64) != 2048 {
		t.Fatalf("字节数没带上：%v", got)
	}
}

func TestSendWecomPayload(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()
	if err := sendWecom(NotifyChannel{Kind: "wecom", URL: srv.URL}, notice{Body: "你好"}); err != nil {
		t.Fatal(err)
	}
	if got["msgtype"] != "text" {
		t.Fatalf("企微应发 text（markdown 转到微信会露符号）：%v", got)
	}
	text := got["text"].(map[string]any)
	if text["content"] != "你好" {
		t.Fatalf("正文不对：%v", got)
	}
}

func TestSendFeishuPayload(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer srv.Close()
	if err := sendFeishu(NotifyChannel{Kind: "feishu", URL: srv.URL}, notice{Body: "你好"}); err != nil {
		t.Fatal(err)
	}
	if got["msg_type"] != "text" {
		t.Fatalf("飞书应发 msg_type=text：%v", got)
	}
}

func TestSendDingtalkSign(t *testing.T) {
	var q url.Values
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.Query()
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	secret := "SEC0123456789"
	if err := sendDingtalk(NotifyChannel{Kind: "dingtalk", URL: srv.URL, Secret: secret}, notice{Body: "hi"}); err != nil {
		t.Fatal(err)
	}
	ts := q.Get("timestamp")
	if ts == "" {
		t.Fatal("钉钉加签必须带 timestamp")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "\n" + secret))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if q.Get("sign") != want {
		t.Fatalf("签名不对：%q != %q", q.Get("sign"), want)
	}
	if got["msgtype"] != "text" {
		t.Fatalf("钉钉应发 text：%v", got)
	}
}

// 企微/钉钉/飞书失败时 HTTP 也是 200，只有 errcode 能看出来——不能当成功
func TestPostJSONDetectsErrcode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":93000,"errmsg":"invalid webhook url"}`))
	}))
	defer srv.Close()
	if err := postJSON(srv.URL, []byte(`{}`)); err == nil {
		t.Fatal("errcode 非 0 必须报错，否则用户以为发出去了")
	}
}

func TestBuildMailEncodesChinese(t *testing.T) {
	msg := string(buildMail("me@x.com", "you@y.com", "备份失败 · 照片", "三行\n正文"))
	if !strings.Contains(msg, "Subject: =?UTF-8?B?") {
		t.Fatalf("主题应 base64 编码：%s", msg)
	}
	if !strings.Contains(msg, "Content-Type: text/plain; charset=UTF-8") {
		t.Fatalf("缺少 Content-Type：%s", msg)
	}
	// 主题能解回原文
	line := ""
	for _, l := range strings.Split(msg, "\r\n") {
		if strings.HasPrefix(l, "Subject: ") {
			line = strings.TrimSuffix(strings.TrimPrefix(l, "Subject: =?UTF-8?B?"), "?=")
		}
	}
	dec, err := base64.StdEncoding.DecodeString(line)
	if err != nil || string(dec) != "备份失败 · 照片" {
		t.Fatalf("主题解码失败：%q %v", string(dec), err)
	}
}

func TestSplitAddrs(t *testing.T) {
	got := splitAddrs("a@x.com, b@y.com;c@z.com  d@w.com")
	if len(got) != 4 {
		t.Fatalf("应收件人 4 个：%v", got)
	}
}

func TestShouldNotify(t *testing.T) {
	s := normSettings(Settings{})
	if shouldNotify(s, "failed") {
		t.Fatal("默认总开关是关的，不该发")
	}
	s.NotifyEnabled = true
	if !shouldNotify(s, "failed") {
		t.Fatal("默认只在失败时通知")
	}
	if shouldNotify(s, "success") {
		t.Fatal("没勾成功不该发")
	}
}
