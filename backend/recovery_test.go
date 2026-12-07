package main

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSafeFileName(t *testing.T) {
	cases := map[string]string{
		"客厅移动硬盘":              "客厅移动硬盘",
		`a/b\c:d*e?f"g<h>i|j`: "a-b-c-d-e-f-g-h-i-j",
		"   ":                 "仓库",
		"":                    "仓库",
		"..":                  "仓库",
	}
	for in, want := range cases {
		if got := safeFileName(in); got != want {
			t.Fatalf("safeFileName(%q)=%q，期望 %q", in, got, want)
		}
	}
	long := strings.Repeat("长", 60)
	if n := len([]rune(safeFileName(long))); n > 40 {
		t.Fatalf("长名字没截断：%d 字", n)
	}
}

func TestShQuote(t *testing.T) {
	if got := shQuote("abc"); got != "'abc'" {
		t.Fatalf("普通串引号不对：%s", got)
	}
	// 密码里有单引号时必须断开再拼，否则整行命令就废了
	if got := shQuote("a'b$c"); got != `'a'"'"'b$c'` {
		t.Fatalf("含单引号没转义：%s", got)
	}
}

func TestScriptsCarryEasyMode(t *testing.T) {
	rp := Repo{Name: "易用盘", URI: "/vol00/disk/repo", NoPassword: true}
	sh := repoScriptSh(rp, time.Now())
	if !strings.Contains(sh, "--insecure-no-password") {
		t.Fatal("易用模式的 shell 脚本缺 --insecure-no-password")
	}
	if !strings.Contains(sh, `export RESTIC_PASSWORD=""`) {
		t.Fatal("易用模式必须把密码显式置空")
	}
	cmd := repoScriptCmd(rp, time.Now())
	if !strings.Contains(cmd, "set \"RESTIC_FLAGS=--insecure-no-password\"") {
		t.Fatal("易用模式的 bat 缺标志")
	}
	// Windows 批处理必须是 CRLF，否则 cmd.exe 会把行尾吃掉导致语法错
	if strings.Count(cmd, "\r\n") < 10 || strings.Contains(strings.ReplaceAll(cmd, "\r\n", ""), "\n") {
		t.Fatal("bat 脚本必须是纯 CRLF")
	}

	pw := Repo{Name: "密码盘", URI: "/vol00/disk/p", Password: "a'b$c!d #1"}
	sh = repoScriptSh(pw, time.Now())
	if !strings.Contains(sh, `export RESTIC_PASSWORD='a'"'"'b$c!d #1'`) {
		t.Fatalf("密码没有正确转义：\n%s", sh)
	}
	if strings.Contains(sh, "--insecure-no-password") {
		t.Fatal("密码模式不该出现易用模式标志")
	}
	// % 在 bat 里是变量展开，必须写成 %%
	cmd = repoScriptCmd(Repo{Name: "x", URI: "/p", Password: "100%ok"}, time.Now())
	if !strings.Contains(cmd, "100%%ok") {
		t.Fatal("bat 里的 % 没有转义")
	}
}

// 恢复包的 zip 结构：说明在根，脚本按仓库分目录，.sh 带可执行位
func TestBuildRecoveryKitLayout(t *testing.T) {
	t.Setenv("TRIM_PKGVAR", t.TempDir())
	// rclone 仓库要能把对应段落带进包
	if err := os.WriteFile(filepath.Join(varDir(), "rclone.conf"),
		[]byte("[wd-test]\ntype = webdav\nurl = https://dav.example.com\nuser = u\npass = obscuredpw\n\n[other]\ntype = s3\naccess_key_id = SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgMu.Lock()
	old := cfg.Repos
	cfg.Repos = nil
	cfgMu.Unlock()
	defer func() {
		cfgMu.Lock()
		cfg.Repos = old
		cfgMu.Unlock()
	}()

	repos := []Repo{
		{ID: "r1", Name: "客厅移动硬盘", URI: "/vol00/disk/repo", Cloud: "local", NoPassword: true},
		{ID: "r2", Name: "我的网盘", URI: "rclone:wd-test:backup/restic", Cloud: "webdav", Password: "pw"},
	}
	tasks := []Task{{ID: "t1", Name: "照片", RepoID: "r1", Paths: []string{"/vol1/1000/photo"}}}

	data, err := buildRecoveryKit(repos, tasks)
	if err != nil {
		t.Fatalf("生成恢复包失败：%v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("产物不是合法 zip：%v", err)
	}
	found := map[string]*zip.File{}
	for _, f := range zr.File {
		found[f.Name] = f
	}
	for _, want := range []string{
		"恢复说明.txt",
		"仓库-客厅移动硬盘/restore.sh",
		"仓库-客厅移动硬盘/restore.cmd",
		"仓库-我的网盘/restore.sh",
		"仓库-我的网盘/rclone.conf",
	} {
		if found[want] == nil {
			t.Fatalf("包里缺少 %s，实际有：%v", want, keysOf(found))
		}
	}
	if found["仓库-客厅移动硬盘/restore.sh"].Mode()&0o111 == 0 {
		t.Fatal("restore.sh 没有可执行位，解压后 ./restore.sh 会 permission denied")
	}

	read := func(name string) string {
		rc, _ := found[name].Open()
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		return string(b)
	}
	// rclone.conf 只能带这个仓库用到的那一段，别把别的网盘 token 也带出去
	conf := read("仓库-我的网盘/rclone.conf")
	if !strings.Contains(conf, "[wd-test]") || strings.Contains(conf, "SECRET") {
		t.Fatalf("rclone.conf 段落不对：\n%s", conf)
	}
	readme := read("恢复说明.txt")
	if !strings.Contains(readme, "客厅移动硬盘") || !strings.Contains(readme, "--insecure-no-password") {
		t.Fatal("说明里没写到易用模式或仓库名")
	}
	if !strings.Contains(readme, "照片") {
		t.Fatal("说明里应列出这个仓库上跑的任务")
	}
}

func keysOf(m map[string]*zip.File) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// 真 restic + 真 bash：把恢复包写进仓库目录，然后像用户那样跑 restore.sh，
// 看文件能不能真的回来。这是 V-C2 唯一的验收方式——说明写得再好，跑不通等于没做。
func TestRecoveryKitRealRestore(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("没有 bash")
	}
	restic, err := exec.LookPath("restic")
	if err != nil {
		t.Skip("本机没有 restic")
	}
	eng := t.TempDir()
	if err := os.Symlink(restic, filepath.Join(eng, "restic")); err != nil {
		t.Skip("准备 engines 失败：", err)
	}
	t.Setenv("ENGINES_DIR", eng)
	varDir := t.TempDir()
	t.Setenv("TRIM_PKGVAR", varDir)
	t.Setenv("RESTIC_PASSWORD", "should-be-ignored")

	repoDir := t.TempDir()
	rp := Repo{ID: "kit1", Name: "灾备测试盘", Cloud: "local", LocalPath: repoDir, URI: repoDir, NoPassword: true}
	if res := initRepoTimeout(&rp, filepath.Join(varDir, "init.log"), 60*1e9); res.Err != nil {
		t.Fatalf("建库失败：%v", res.Err)
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("kit-restore-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runResticCapture(&rp, []string{"backup", src}, ""); err != nil {
		t.Fatalf("备份失败：%v", err)
	}

	kitDir, err := writeKitToRepo(rp)
	if err != nil {
		t.Fatalf("写入恢复包失败：%v", err)
	}
	out := filepath.Join(t.TempDir(), "restored")
	cmd := exec.Command("bash", filepath.Join(kitDir, "restore.sh"), out)
	cmd.Env = append(os.Environ(), "PATH="+eng+":"+os.Getenv("PATH"))
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restore.sh 跑失败：%v\n%s", err, b)
	}
	got, err := os.ReadFile(filepath.Join(out, src, "a.txt"))
	if err != nil {
		t.Fatalf("还原出来的文件不存在：%v\n脚本输出：\n%s", err, b)
	}
	if string(got) != "kit-restore-ok" {
		t.Fatalf("还原内容不对：%q", got)
	}
}
