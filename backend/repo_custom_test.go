package main

import (
	"strings"
	"testing"
)

func TestParseRcloneSectionNormal(t *testing.T) {
	text := `# 从 NAS 上 rclone config 复制出来的
[sftp-thinkpad]
type = sftp
host = 192.168.31.9
user=backup
pass = 5Xc8vQ9mZkLbN2pR
`
	name, kvs, err := parseRcloneSection(text)
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if name != "sftp-thinkpad" {
		t.Fatalf("段名解析错：%q", name)
	}
	if len(kvs) != 4 {
		t.Fatalf("键数量不对：%d", len(kvs))
	}
	// key=value（无空格）也要认
	if kvs[2][0] != "user" || kvs[2][1] != "backup" {
		t.Fatalf("user 行解析错：%v", kvs[2])
	}
}

func TestParseRcloneSectionNoName(t *testing.T) {
	_, kvs, err := parseRcloneSection("type = s3\nprovider = Cloudflare\n")
	if err != nil {
		t.Fatalf("没有段名也应能解析：%v", err)
	}
	if len(kvs) != 2 || kvs[0][1] != "s3" {
		t.Fatalf("键值不对：%v", kvs)
	}
}

func TestParseRcloneSectionErrors(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"空文本", "   \n\n", "没读到任何配置项"},
		{"缺 type", "[x]\nhost = a\n", "缺少 type"},
		{"两个段", "[a]\ntype = s3\n[b]\ntype = s3\n", "只能粘贴一个远端"},
		{"没有等号", "[a]\ntype = s3\nhost a\n", "不是 key = value"},
		{"重复键", "[a]\ntype = s3\ntype = s3\n", "出现了两次"},
		{"段名少方括号", "[abc\ntype = s3\n", "少了右方括号"},
		{"值为空也算有键", "[a]\ntype =\n", "type 的值是空的"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := parseRcloneSection(c.in)
			if c.want == "" {
				if err != nil {
					t.Fatalf("type 为空不该在这里拦：%v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("应当报错，实际通过")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("报错文案不含「%s」：%v", c.want, err)
			}
		})
	}
}

func TestParseRcloneSectionTooLong(t *testing.T) {
	big := "[a]\ntype = s3\npass = " + strings.Repeat("x", customConfMax) + "\n"
	if _, _, err := parseRcloneSection(big); err == nil {
		t.Fatal("超长配置应当被拒绝")
	}
}

func TestCustomRemoteName(t *testing.T) {
	cases := map[string]string{
		"aliyun-drive": "aliyun-drive",
		"my_sftp":      "my_sftp",
		"ol":           "", // 内置 OpenList 中转名，不能撞
		"wd-abc123":    "",
		"srv-abc":      "",
		"我的网盘":         "",
		"has space":    "",
	}
	for in, want := range cases {
		got := customRemoteName(in)
		if want == "" {
			if !strings.HasPrefix(got, "cus-") {
				t.Fatalf("%q 应当回落到 cus- 前缀，实际 %q", in, got)
			}
			continue
		}
		if got != want {
			t.Fatalf("%q 应保留，实际 %q", in, got)
		}
	}
}

func TestCustomSubOf(t *testing.T) {
	cases := map[string]string{
		"rclone:cus-ab12:backup/nas": "backup/nas",
		"rclone:cus-ab12:":           "",
		// 前导 / 表示远端根，不能剪（SFTP 会变成相对家目录）
		"/backup/nas/": "/backup/nas",
		"backup":       "backup",
		"/":            "",
	}
	for in, want := range cases {
		if got := customSubOf(in); got != want {
			t.Fatalf("%q → %q，期望 %q", in, got, want)
		}
	}
}

func TestCustomDefaultName(t *testing.T) {
	kvs := [][2]string{{"type", "s3"}}
	if got := customDefaultName(kvs, "bucket/backup"); got != "自定义·backup" {
		t.Fatalf("带路径时应当用目录名：%q", got)
	}
	if got := customDefaultName(kvs, ""); got != "自定义·s3" {
		t.Fatalf("无路径时应当用类型：%q", got)
	}
}

func TestCustomConfHint(t *testing.T) {
	// 明文密码是自定义远端最常见的失败：rclone 只收 obscure 后的密文
	if got := customConfHint("Failed to decrypt password: illegal base64 data"); !strings.Contains(got, "转成密文") {
		t.Fatalf("明文密码应当给出转密文的指引：%q", got)
	}
	if got := customConfHint("input too short when revealing password - is it obscured?"); !strings.Contains(got, "转成密文") {
		t.Fatalf("rclone 实际报的这句也要认出来：%q", got)
	}
	if got := customConfHint("didn't find section in config file"); !strings.Contains(got, "认不出这个配置段") {
		t.Fatalf("缺段应当提示检查 type：%q", got)
	}
}
