package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckLocalRepoRejectsRelativeAndEmpty(t *testing.T) {
	if got := checkLocalRepo(""); got.Err == "" {
		t.Fatal("空路径应当被拒绝")
	}
	if got := checkLocalRepo("backup/repo"); got.Err == "" {
		t.Fatal("相对路径应当被拒绝")
	}
}

func TestCheckLocalRepoRejectsSystemDirs(t *testing.T) {
	for _, p := range []string{"/proc/x", "/sys/foo", "/dev/shm", "/run/tmp"} {
		if got := checkLocalRepo(p); got.Err == "" {
			t.Fatalf("%s 是系统目录，应当被拒绝", p)
		}
	}
}

func TestCheckLocalRepoDetectsWritableAndRepo(t *testing.T) {
	dir := t.TempDir()
	got := checkLocalRepo(dir)
	if got.Err != "" {
		t.Fatalf("临时目录应当可用，得到错误：%s", got.Err)
	}
	if !got.Exists || !got.IsDir || !got.Writable {
		t.Fatalf("应当识别为已存在且可写：%+v", got)
	}
	if got.IsRepo {
		t.Fatal("空目录不该被认成 restic 仓库")
	}
	if got.FreeBytes <= 0 {
		t.Fatalf("剩余空间应当为正数，得到 %d", got.FreeBytes)
	}

	// 造一个 restic 仓库的最小痕迹：config + data/
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := checkLocalRepo(dir); !got.IsRepo {
		t.Fatal("已有 config + data 的目录应当被认成 restic 仓库")
	}
}

func TestCheckLocalRepoMissingDirIsWritableViaParent(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "a", "b")
	got := checkLocalRepo(child)
	if got.Err != "" {
		t.Fatalf("父目录可写时，不存在的子目录应当允许创建，得到错误：%s", got.Err)
	}
	if got.Exists {
		t.Fatal("目录还没创建，Exists 应当为 false")
	}
	if !got.Writable {
		t.Fatal("应当预判为可创建")
	}
	if _, err := os.Stat(child); err == nil {
		t.Fatal("体检不该真的创建目录")
	}
}

func TestCheckLocalRepoFileIsNotDir(t *testing.T) {
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := checkLocalRepo(f); got.Err == "" {
		t.Fatal("指向普通文件时应当报错")
	}
}

func TestUnescapeMount(t *testing.T) {
	if got := unescapeMount(`/vol1/my\040disk`); got != "/vol1/my disk" {
		t.Fatalf("八进制转义未还原：%q", got)
	}
	if got := unescapeMount("/vol1/plain"); got != "/vol1/plain" {
		t.Fatalf("无反斜杠时不该改动：%q", got)
	}
}
