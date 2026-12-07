package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"encbackup-server/cloudsvc"
)

// bridge: 仓库要翻译成 unix socket 上的 REST 地址，且 socket 必须真的在监听。
func TestRepoResticURIBridge(t *testing.T) {
	root := t.TempDir()
	drv, err := cloudsvc.NewLocalFS(root)
	if err != nil {
		t.Fatal(err)
	}
	id := "r-test-1"
	if err := registerBridgeDriver(id, drv); err != nil {
		t.Fatal(err)
	}
	defer func() {
		unregisterBridgeDriver(id)
		bridgeMgr.close()
	}()

	repo := &Repo{ID: id, URI: bridgeScheme + id}
	got := repoResticURI(repo)

	if !strings.HasPrefix(got, "rest:http+unix://") {
		t.Fatalf("应翻译为 rest:http+unix://，实际 %q", got)
	}
	if !strings.HasSuffix(got, ":/"+id+"/") {
		t.Fatalf("结尾应是 :/<repoID>/，实际 %q", got)
	}
	if _, err := os.Stat(bridgeMgr.sockPath()); err != nil {
		t.Fatalf("socket 文件不存在：%v", err)
	}
	// socket 路径必须短：AF_UNIX 的 sun_path 只有 104 / 108 字节
	if n := len(bridgeMgr.sockPath()); n > 100 {
		t.Fatalf("socket 路径过长（%d 字节）：%s", n, bridgeMgr.sockPath())
	}
}

// 本地路径与 rclone: 必须原样透传，不能因为加了翻译层改变既有行为。
func TestRepoResticURIPassthrough(t *testing.T) {
	cases := []string{
		"/vol1/1000/backup/repo",
		"rclone:ol:量子密备/repo",
		"rclone:smb:share/backup",
	}
	for _, uri := range cases {
		if got := repoResticURI(&Repo{URI: uri}); got != uri {
			t.Errorf("repoResticURI(%q) = %q，期望原样返回", uri, got)
		}
	}
	if got := repoResticURI(nil); got != "" {
		t.Errorf("nil 仓库应返回空串，实际 %q", got)
	}
}

// 未注册 driver 时不伪造地址：宁可让 restic 报 unknown backend，也不要静默指到别处。
func TestRepoResticURINoDriver(t *testing.T) {
	repo := &Repo{URI: bridgeScheme + "never-registered"}
	if got := repoResticURI(repo); got != repo.URI {
		t.Fatalf("无 driver 时应返回原值，实际 %q", got)
	}
}

func TestIsBridgeRepo(t *testing.T) {
	if !isBridgeRepo(&Repo{URI: "bridge:abc"}) {
		t.Error("bridge: 前缀应识别为网盘仓库")
	}
	if isBridgeRepo(&Repo{URI: "bridgeX:abc"}) {
		t.Error("前缀必须完整匹配 bridge:")
	}
	if isBridgeRepo(&Repo{URI: "rclone:ol:x"}) {
		t.Error("rclone 仓库不是桥仓库")
	}
	if isBridgeRepo(nil) {
		t.Error("nil 不应识别为桥仓库")
	}
}

// 端到端：用真正的 restic 走一遍 init → backup → check --read-data → restore → forget --prune。
// 这是整条网盘直连链路的回归测试——协议层换驱动也不该坏。
// 机器上没有 restic 就跳过（CI 里可能没装）。
func TestBridgeEndToEndWithRestic(t *testing.T) {
	resticBin, err := exec.LookPath("restic")
	if err != nil {
		t.Skip("未找到 restic，跳过端到端测试")
	}

	repoRoot := t.TempDir()
	drv, err := cloudsvc.NewLocalFS(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	id := "r-e2e"
	if err := registerBridgeDriver(id, drv); err != nil {
		t.Fatal(err)
	}
	defer func() {
		unregisterBridgeDriver(id)
		bridgeMgr.close()
	}()

	repo := &Repo{ID: id, URI: bridgeScheme + id, Password: "e2e-pass"}
	uri := repoResticURI(repo)
	env := resticCmdEnv(repo)

	run := func(args ...string) string {
		t.Helper()
		full := append([]string{"-r", uri}, args...)
		cmd := exec.Command(resticBin, full...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("restic %s 失败：%v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}

	run("init")

	src := t.TempDir()
	payload := make([]byte, 1<<20) // 1 MiB 随机内容，确保不被当成稀疏/重复数据
	for i := range payload {
		payload[i] = byte(i*7 + 13)
	}
	srcFile := filepath.Join(src, "payload.bin")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	run("backup", src, "--pack-size", "4")

	if out := run("check", "--read-data"); !strings.Contains(out, "no errors were found") {
		t.Fatalf("校验未通过：%s", out)
	}

	dst := t.TempDir()
	run("restore", "latest", "--target", dst)

	restored := filepath.Join(dst, strings.TrimPrefix(srcFile, "/"))
	got, err := os.ReadFile(restored)
	if err != nil {
		t.Fatalf("读还原文件失败：%v", err)
	}
	if len(got) != len(payload) {
		t.Fatalf("还原大小 %d，期望 %d", len(got), len(payload))
	}
	for i := range payload {
		if got[i] != payload[i] {
			t.Fatalf("第 %d 字节不一致", i)
		}
	}

	// forget --prune 会走删除路径，覆盖 driver 的 Delete
	run("forget", "--keep-last", "1", "--prune")
	if out := run("snapshots"); !strings.Contains(out, "1 snapshots") {
		t.Fatalf("快照数不符：%s", out)
	}
}
