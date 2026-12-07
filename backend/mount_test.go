package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSafeMountName(t *testing.T) {
	cases := map[string]string{
		"repo-1":                "repo-1",
		"../../etc":             "etc",
		"a/b/c":                 "abc",
		"":                      "repo",
		"中文仓库":                  "repo",
		strings.Repeat("x", 60): strings.Repeat("x", 40),
	}
	for in, want := range cases {
		if got := safeMountName(in); got != want {
			t.Fatalf("safeMountName(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestIsMountedIn(t *testing.T) {
	table := []mountEntry{
		{Point: "/", FSType: "ext4"},
		{Point: "/vol1/1000/mnt", FSType: "fuse.restic"},
	}
	if !isMountedIn(table, "/vol1/1000/mnt") {
		t.Fatal("应识别为挂载点")
	}
	if !isMountedIn(table, "/vol1/1000/mnt/") {
		t.Fatal("末尾斜杠不该影响判断")
	}
	if isMountedIn(table, "/vol1/1000/mnt/sub") {
		t.Fatal("子目录不是挂载点")
	}
	if isMountedIn(table, "/vol1/1000") {
		t.Fatal("父目录不是挂载点")
	}
}

func TestUnmountPathNotMountedIsNoop(t *testing.T) {
	dir := t.TempDir()
	if err := unmountPath(dir); err != nil {
		t.Fatalf("没挂载的目录卸载应直接返回 nil：%v", err)
	}
	if err := unmountPath(""); err != nil {
		t.Fatalf("空路径应直接返回 nil：%v", err)
	}
}

// 断电/升级后残留的状态记录必须被清掉，且目录要删干净
func TestCleanupMountsRemovesStaleState(t *testing.T) {
	varDir := t.TempDir()
	t.Setenv("TRIM_PKGVAR", varDir)
	stale := filepath.Join(varDir, "mounts", "r1")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	st := mountStore{Mounts: map[string]*mountState{
		"r1": {RepoID: "r1", RepoName: "主仓库", Path: stale, PID: 999999},
	}}
	data, _ := json.Marshal(st)
	if err := os.WriteFile(mountStorePath(), data, 0o600); err != nil {
		t.Fatal(err)
	}

	cleanupMounts()

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("残留挂载点目录应被删除：%v", err)
	}
	if got := loadMountStore(); len(got.Mounts) != 0 {
		t.Fatalf("状态文件应被清空：%+v", got.Mounts)
	}
}

// listMounts：目录还在但没挂载 → 记录要被判为失效并清掉
func TestListMountsDropsDeadRecord(t *testing.T) {
	varDir := t.TempDir()
	t.Setenv("TRIM_PKGVAR", varDir)
	p := filepath.Join(varDir, "mounts", "r2")
	_ = os.MkdirAll(p, 0o755)
	st := mountStore{Mounts: map[string]*mountState{
		"r2": {RepoID: "r2", Path: p, PID: 999999},
	}}
	data, _ := json.Marshal(st)
	_ = os.WriteFile(mountStorePath(), data, 0o600)

	if got := listMounts(); len(got) != 0 {
		t.Fatalf("没挂上的记录不该出现在列表里：%+v", got)
	}
	if got := loadMountStore(); len(got.Mounts) != 0 {
		t.Fatalf("失效记录应被清掉：%+v", got.Mounts)
	}
}

// 没有 FUSE 的机器（含 Docker 部署）要明确说清怎么办，而不是挂个空目录
func TestStartMountWithoutFuse(t *testing.T) {
	if ok, _ := fuseAvailable(); ok {
		t.Skip("这台机器有 FUSE，跳过缺失分支")
	}
	varDir := t.TempDir()
	t.Setenv("TRIM_PKGVAR", varDir)
	cfgMu.Lock()
	cfg.Repos = []Repo{{ID: "r1", Name: "主仓库", Cloud: "local", LocalPath: varDir, URI: varDir, Password: "x"}}
	cfg.Settings = Settings{}
	cfgMu.Unlock()
	defer func() {
		cfgMu.Lock()
		cfg.Repos = nil
		cfgMu.Unlock()
	}()

	_, err := startMount("r1")
	if err == nil {
		t.Fatal("没有 FUSE 时不该成功")
	}
	msg := err.Error()
	if !strings.Contains(msg, "fuse") && !strings.Contains(msg, "FUSE") {
		t.Fatalf("错误信息应点明 FUSE 的问题：%s", msg)
	}
}

func TestMountRootDefaultAndCustom(t *testing.T) {
	varDir := t.TempDir()
	t.Setenv("TRIM_PKGVAR", varDir)
	cfgMu.Lock()
	cfg.Settings = Settings{}
	cfgMu.Unlock()
	if got := mountRoot(); got != filepath.Join(varDir, "mounts") {
		t.Fatalf("默认挂载根不对：%s", got)
	}
	cfgMu.Lock()
	cfg.Settings.MountRoot = "/vol1/1000/历史版本/"
	cfgMu.Unlock()
	if got := mountRoot(); got != "/vol1/1000/历史版本" {
		t.Fatalf("自定义挂载根应清理成干净路径：%s", got)
	}
	defer func() {
		cfgMu.Lock()
		cfg.Settings = Settings{}
		cfgMu.Unlock()
	}()
}

func TestLastLines(t *testing.T) {
	s := "a\nb\nc\nd\ne\nf\ng\n"
	if got := lastLines(s, 3); got != "e / f / g" {
		t.Fatalf("取最后 3 行失败：%q", got)
	}
	if got := lastLines("only", 3); got != "only" {
		t.Fatalf("单行应原样返回：%q", got)
	}
}
