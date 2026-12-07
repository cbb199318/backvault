package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// 只读仓库上的读命令必须补 --no-lock：不补的话连快照列表都打不开，
// 用户在只读盘上「还原单个文件」这条唯一的救命路就断了。

func TestLocalRepoPathOnlyForLocal(t *testing.T) {
	if got := localRepoPath(&Repo{Cloud: "y115", URI: ":s3:x"}); got != "" {
		t.Fatalf("网络仓库不该有本地路径，实际：%s", got)
	}
	if got := localRepoPath(&Repo{Cloud: "local", URI: "/vol00/disk"}); got != "/vol00/disk" {
		t.Fatalf("URI 兜底失败：%s", got)
	}
	if got := localRepoPath(&Repo{Cloud: "local", LocalPath: "/vol1/1000/bk"}); got != "/vol1/1000/bk" {
		t.Fatalf("LocalPath 优先失败：%s", got)
	}
	if got := localRepoPath(&Repo{Cloud: "local", URI: "relative/path"}); got != "" {
		t.Fatalf("相对路径不该当仓库路径：%s", got)
	}
}

func TestRepoIsReadOnlyByPermBits(t *testing.T) {
	dir := t.TempDir()
	repo := &Repo{Cloud: "local", LocalPath: dir}
	if ro, _ := repoIsReadOnly(repo); ro {
		t.Fatal("可写目录被误判为只读")
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Skip("chmod 不支持：", err)
	}
	defer os.Chmod(dir, 0o755)
	if err := syscall.Access(dir, 2); err == nil {
		t.Skip("当前身份不受权限位限制（多半是 root），跳过")
	}
	ro, why := repoIsReadOnly(repo)
	if !ro {
		t.Fatal("chmod 555 的仓库应判为只读")
	}
	if why == "" {
		t.Fatal("只读应给出原因，不能空着")
	}
}

func TestReadArgsNoLockOnlyWhenReadOnly(t *testing.T) {
	dir := t.TempDir()
	writable := &Repo{Cloud: "local", LocalPath: dir}
	args := readArgs(writable, "snapshots", "--json")
	for _, a := range args {
		if a == "--no-lock" {
			t.Fatal("仓库可写时不该加 --no-lock：锁能挡住两个任务同时动一个仓库")
		}
	}

	remote := &Repo{Cloud: "y115", URI: ":s3:https://x"}
	if got := readArgs(remote, "snapshots", "--json"); len(got) != 2 {
		t.Fatalf("网络仓库不该被追加参数：%v", got)
	}

	if err := os.Chmod(dir, 0o555); err != nil {
		t.Skip("chmod 不支持：", err)
	}
	defer os.Chmod(dir, 0o755)
	if err := syscall.Access(dir, 2); err == nil {
		t.Skip("当前身份不受权限位限制（多半是 root），跳过")
	}
	got := readArgs(writable, "snapshots", "--json")
	if len(got) != 3 || got[2] != "--no-lock" {
		t.Fatalf("只读仓库应补 --no-lock，实际：%v", got)
	}
	// 已经带了不能重复加
	got = readArgs(writable, "snapshots", "--json", "--no-lock")
	n := 0
	for _, a := range got {
		if a == "--no-lock" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("--no-lock 重复：%v", got)
	}
}

// 用户日志里的真实一行：命令要写成能直接粘的，不能带 <仓库目录> 占位符
func TestFriendlyErrUsesConcreteRepoDir(t *testing.T) {
	got := friendlyErr(realLockDenied)
	if strings.Contains(got, "<仓库目录>") {
		t.Fatalf("能拿到路径时不该留占位符：%s", got)
	}
	if !strings.Contains(got, "/vol00/ST4000VN008-2DR166/TS564_Photos") {
		t.Fatalf("提示里应给出真实仓库目录：%s", got)
	}
	if !strings.Contains(got, "chown") {
		t.Fatalf("提示里应给出 chown：%s", got)
	}
}

func TestRepoDirFromLockErr(t *testing.T) {
	cases := []struct{ in, want string }{
		{realLockDenied, "/vol00/ST4000VN008-2DR166/TS564_Photos"},
		{`open /vol1/1000/my backup/index/ab: permission denied`, "/vol1/1000/my backup"},
		{`repository is already locked exclusively by PID 1`, ""},
		{`Fatal: unable to create lock`, ""},
	}
	for _, c := range cases {
		if got := repoDirFromLockErr(c.in); got != c.want {
			t.Fatalf("%q → %q，期望 %q", c.in, got, c.want)
		}
	}
}

func TestChownCmdQuoting(t *testing.T) {
	plain := chownCmd("/vol00/disk")
	if strings.Contains(plain, "'") {
		t.Fatalf("普通路径不该加引号：%s", plain)
	}
	if !strings.HasSuffix(plain, "/vol00/disk") {
		t.Fatalf("命令末尾应是路径：%s", plain)
	}
	quoted := chownCmd("/vol00/my disk")
	if !strings.Contains(quoted, "'/vol00/my disk'") {
		t.Fatalf("含空格的路径必须加引号：%s", quoted)
	}
}

// 一键复制的命令：权限问题给 chown，只读挂载给 remount，其余不给（别造一条假命令）
func TestWriteFixCmd(t *testing.T) {
	dir := t.TempDir()
	if got := writeFixCmd(dir, syscall.EACCES); !strings.Contains(got, "chown") {
		t.Fatalf("权限不足应给 chown，实际：%q", got)
	}
	if got := writeFixCmd(dir, syscall.ENOSPC); got != "" {
		t.Fatalf("磁盘满没有一行命令能解决，不该给：%q", got)
	}
}

func TestReadOnlyFixCmd(t *testing.T) {
	ntfs := mountEntry{Point: "/vol00/disk", FSType: "ntfs3", Device: "/dev/sdb1"}
	if got := readOnlyFixCmd(ntfs); !strings.Contains(got, "ntfsfix") || !strings.Contains(got, "/dev/sdb1") {
		t.Fatalf("NTFS 应给 ntfsfix 并带设备名：%q", got)
	}
	ext := mountEntry{Point: "/vol00/disk", FSType: "ext4"}
	if got := readOnlyFixCmd(ext); !strings.Contains(got, "remount,rw") {
		t.Fatalf("其他文件系统应给 remount：%q", got)
	}
	apfs := mountEntry{Point: "/vol00/disk", FSType: "apfs"}
	if got := readOnlyFixCmd(apfs); got != "" {
		t.Fatalf("APFS 在 Linux 上写不了，只能重格式化，不该给命令：%q", got)
	}
}

// 体检结果里的 fix_cmd 要跟着 Err 一起出来，前端才有按钮可点
func TestCheckLocalRepoProvidesFixCmd(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "locked")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0o555); err != nil {
		t.Skip("chmod 不支持：", err)
	}
	defer os.Chmod(sub, 0o755)
	if err := syscall.Access(sub, 2); err == nil {
		t.Skip("当前身份不受权限位限制（多半是 root），跳过")
	}
	chk := checkLocalRepo(sub)
	if chk.Err == "" {
		t.Fatal("不可写目录应报错")
	}
	if !strings.Contains(chk.FixCmd, "chown") {
		t.Fatalf("应在 fix_cmd 里给出 chown，实际：%q", chk.FixCmd)
	}
	if !strings.Contains(chk.FixCmd, sub) {
		t.Fatalf("fix_cmd 应带真实路径，实际：%q", chk.FixCmd)
	}
}
