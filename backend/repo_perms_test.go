package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 2026-12-07 用户实测日志：外接盘上的仓库属于别的 UID，建不了锁
const realLockDenied = `unable to create lock in backend: open /vol00/ST4000VN008-2DR166/TS564_Photos/locks/93069305cfefd1e789273c8c734d8ca7bfac26df04fb856b02f7e4917e6cf286-tmp-2017873935: permission denied`

func TestFriendlyErrLockPermission(t *testing.T) {
	got := friendlyErr(realLockDenied)
	if got == "仓库被锁定，请稍后重试" || got == "仓库正被另一个任务占用，请稍后重试" {
		t.Fatalf("权限导致的建锁失败被误判成锁占用：%s", got)
	}
	if !contains(got, "chown") {
		t.Fatalf("提示里应给出可执行的修法，实际：%s", got)
	}
}

func TestFriendlyErrRealLockConflict(t *testing.T) {
	got := friendlyErr("unable to create lock in backend: repository is already locked exclusively by PID 123")
	if !contains(got, "稍后重试") {
		t.Fatalf("真正的锁占用应提示稍后重试，实际：%s", got)
	}
}

func TestFriendlyErrReadOnlyLock(t *testing.T) {
	got := friendlyErr(`unable to create lock in backend: open /vol00/disk/locks/abc: read-only file system`)
	if contains(got, "稍后重试") {
		t.Fatalf("只读盘不该提示稍后重试：%s", got)
	}
}

func TestIsLockConflict(t *testing.T) {
	cases := []struct {
		out  string
		want bool
	}{
		{realLockDenied, false},                // 权限问题，不该触发 unlock 重试
		{"Fatal: unable to create lock", true}, // 未知原因，按锁冲突试一次无妨
		{"repository is already locked", true}, // 真空锁
		{"open x: read-only file system", false},
	}
	for _, c := range cases {
		if got := isLockConflict(c.out); got != c.want {
			t.Errorf("isLockConflict(%q) = %v, want %v", c.out, got, c.want)
		}
	}
}

func TestPermissionDeniedPathSkipsRepoInternals(t *testing.T) {
	// 仓库自己的锁写不进去，不能算成「源文件读不了」
	line := "open /vol00/ST4000VN008-2DR166/TS564_Photos/locks/93069305cfefd1e789273c8c734d8ca7bfac26df04fb856b02f7e4917e6cf286-tmp-2017873935: permission denied"
	if p, ok := permissionDeniedPath(line); ok {
		t.Fatalf("仓库内部路径被误认成源文件：%s", p)
	}
	// 真正的源文件读不了，仍要报出来
	if p, ok := permissionDeniedPath("open /vol1/1000/TS564/旅行记录/IMG_0001.JPG: permission denied"); !ok {
		t.Fatal("源文件读失败没被识别")
	} else if p != "/vol1/1000/TS564/旅行记录/IMG_0001.JPG" {
		t.Fatalf("路径解析错误：%s", p)
	}
}

func TestIsResticInternalPath(t *testing.T) {
	cases := map[string]bool{
		"/repo/locks/93069305cfefd1e789273c8c734d8ca7bfac26df04fb856b02f7e4917e6cf286-tmp-1": true,
		"/repo/data/93069305cfefd1e789273c8c734d8ca7bfac26df04fb856b02f7e4917e6cf286":        true,
		"/repo/index/93069305cfefd1e789273c8c734d8ca7bfac26df04fb856b02f7e4917e6cf286":       true,
		"/repo/locks/short":              false, // 不像对象名
		"/vol1/1000/资料/data/2026/照片.jpg": false, // 用户自己的 data 目录
		"/vol1/1000/资料/IMG_0001.JPG":     false,
	}
	for p, want := range cases {
		if got := isResticInternalPath(p); got != want {
			t.Errorf("isResticInternalPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// makeFakeRepo：造一个最小的 restic 仓库结构（config 文件 + data/locks 目录）
func makeFakeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(`{"version":2}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"data", "locks", "index", "snapshots", "keys"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// 目录里已有仓库但写不进去 → 要指出「这是别人的库」，并把「删掉重建」作为首选解法
func TestCheckLocalRepoForeignRepo(t *testing.T) {
	dir := makeFakeRepo(t)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Skip("当前环境无法改目录权限")
	}
	defer os.Chmod(dir, 0o755)

	res := checkLocalRepo(dir)
	if res.Writable {
		t.Skip("以特权账号运行，写探针测不出权限差异")
	}
	if !res.IsRepo {
		t.Fatal("应识别出目录里已有仓库")
	}
	if !contains(res.Err, "已经有一个加密备份库") {
		t.Fatalf("应提示这是别人的库，实际：%s", res.Err)
	}
	if !contains(res.Err, "删掉") {
		t.Fatalf("应把「删掉重建」作为首选解法，实际：%s", res.Err)
	}
}

// 空目录但写不进去 → 走权限提示，给出 chown 命令
func TestCheckLocalRepoEmptyNotWritable(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Skip("当前环境无法改目录权限")
	}
	defer os.Chmod(dir, 0o755)

	res := checkLocalRepo(dir)
	if res.Writable {
		t.Skip("以特权账号运行，写探针测不出权限差异")
	}
	if contains(res.Err, "已经有一个加密备份库") {
		t.Fatalf("空目录不该说成已有仓库：%s", res.Err)
	}
	if !contains(res.Err, "chown") {
		t.Fatalf("应给出可执行的修法，实际：%s", res.Err)
	}
}
