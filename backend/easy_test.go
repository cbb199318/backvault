package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEasyArgs(t *testing.T) {
	// 普通仓库：一个参数都不能多
	normal := &Repo{Password: "x"}
	if got := easyArgs(normal, []string{"snapshots"}); len(got) != 1 || got[0] != "snapshots" {
		t.Fatalf("普通仓库不该被加参数：%v", got)
	}
	// 易用模式：末尾补标志
	easy := &Repo{NoPassword: true}
	got := easyArgs(easy, []string{"snapshots", "--json"})
	if len(got) != 3 || got[2] != "--insecure-no-password" {
		t.Fatalf("易用模式应补 --insecure-no-password：%v", got)
	}
	// 已经带过就不要重复（readArgs 与调用点都会过一遍）
	got = easyArgs(easy, []string{"ls", "--no-lock", "--insecure-no-password"})
	n := 0
	for _, a := range got {
		if a == "--insecure-no-password" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("标志重复了：%v", got)
	}
	// nil 不炸
	if got := easyArgs(nil, []string{"a"}); len(got) != 1 {
		t.Fatalf("nil 仓库应原样返回：%v", got)
	}
}

// 易用模式下密码必须是空的：宿主机残留的 RESTIC_PASSWORD 不能漏进子进程
func TestResticCmdEnvStripsInheritedPassword(t *testing.T) {
	t.Setenv("RESTIC_PASSWORD", "leaked-from-host")
	t.Setenv("RESTIC_REPOSITORY", "/should/not/leak")
	t.Setenv("TRIM_PKGVAR", t.TempDir())

	easy := &Repo{URI: "/tmp/x", NoPassword: true}
	env := resticCmdEnv(easy)
	pw, repo := "", ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "RESTIC_PASSWORD=") {
			pw = strings.TrimPrefix(kv, "RESTIC_PASSWORD=")
		}
		if strings.HasPrefix(kv, "RESTIC_REPOSITORY=") {
			repo = strings.TrimPrefix(kv, "RESTIC_REPOSITORY=")
		}
	}
	if pw != "" {
		t.Fatalf("易用模式下密码必须为空，实际 %q", pw)
	}
	if repo != "/tmp/x" {
		t.Fatalf("仓库地址应来自配置，实际 %q", repo)
	}

	// 普通仓库：密码照常带上，继承的同名变量被覆盖
	normal := &Repo{URI: "/tmp/y", Password: "realpw"}
	env = resticCmdEnv(normal)
	pw = ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "RESTIC_PASSWORD=") {
			pw = strings.TrimPrefix(kv, "RESTIC_PASSWORD=")
		}
	}
	if pw != "realpw" {
		t.Fatalf("普通仓库应带配置里的密码，实际 %q", pw)
	}
}

// 用真 restic 走一遍易用模式全流程：不设密码建库 → 备份能跑 → 设置密码 →
// 之后必须用密码才能读，不带密码直接读必须失败。
func TestEasyModeRealRestic(t *testing.T) {
	restic, err := exec.LookPath("restic")
	if err != nil {
		t.Skip("本机没有 restic，跳过")
	}
	eng := t.TempDir()
	if err := os.Symlink(restic, filepath.Join(eng, "restic")); err != nil {
		t.Skip("无法准备 engines 目录：", err)
	}
	t.Setenv("ENGINES_DIR", eng)
	varDir := t.TempDir()
	t.Setenv("TRIM_PKGVAR", varDir)
	t.Setenv("RESTIC_PASSWORD", "") // 别让环境里的密码干扰

	repoDir := t.TempDir()
	rp := Repo{ID: "easy1", Name: "易用模式仓库", Cloud: "local", LocalPath: repoDir, URI: repoDir, NoPassword: true}

	// 1) 走应用自己的 init（必须自动带上 --insecure-no-password）
	res := initRepoTimeout(&rp, filepath.Join(varDir, "init.log"), 60*1e9)
	if res.Err != nil {
		t.Fatalf("易用模式建库失败：%v / %s", res.Err, res.ErrOutput)
	}

	// 2) 备份能跑：写一个文件，用应用的参数构造
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "hello.txt"), []byte("easy-mode"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runResticCapture(&rp, []string{"backup", src}, "")
	if err != nil {
		t.Fatalf("易用模式备份失败：%v", err)
	}
	if !strings.Contains(string(out), "snapshot") {
		t.Fatalf("备份输出没有 snapshot，可能没真的备上：%s", out)
	}

	// 3) 不带标志、直接读：必须失败（否则「不设密码」是无意义的摆设）
	cmd := exec.Command(restic, "snapshots", "--repo", repoDir, "--json")
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD=")
	if o, e := cmd.CombinedOutput(); e == nil {
		t.Fatalf("不加 --insecure-no-password 竟然能读，restic 行为变了？%s", o)
	}

	// 4) 设置密码 → 升级为密码模式
	if err := setRepoPassword(&rp, "newpass123"); err != nil {
		t.Fatalf("设置密码失败：%v", err)
	}
	up := *&rp
	up.NoPassword = false
	up.Password = "newpass123"
	out, err = runResticCapture(&up, []string{"snapshots", "--json"}, "")
	if err != nil {
		t.Fatalf("设置密码后应能用新密码读：%v", err)
	}
	if !strings.Contains(string(out), "short_id") {
		t.Fatalf("读到的快照列表不对：%s", out)
	}
	// 无密码那把钥匙必须已经被删掉
	cmd = exec.Command(restic, "snapshots", "--repo", repoDir, "--json", "--insecure-no-password")
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD=")
	if o, e := cmd.CombinedOutput(); e == nil {
		t.Fatalf("旧的无密码钥匙还在，仓库并没有真的受密码保护：%s", o)
	}
}

// 密码模式的仓库不允许调用设置密码（restic 也不支持）
func TestSetPasswordRejectsPasswordRepo(t *testing.T) {
	rp := &Repo{Password: "already"}
	if err := setRepoPassword(rp, "newpass123"); err == nil {
		t.Fatal("已经设过密码的仓库不该再允许设置")
	}
	if err := setRepoPassword(&Repo{NoPassword: true}, "123"); err == nil {
		t.Fatal("密码太短应被拒绝")
	}
}
