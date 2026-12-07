package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ---------------------------------------------------------------------------
// 只读仓库上的读操作：补 --no-lock
//
// restic 的每一条命令——包括 snapshots / ls / restore 这些只读命令——默认都会先在
// 仓库的 locks/ 里建一个锁文件，跑完再删掉。仓库落在只读位置时，读命令也会直接失败：
//
//	unable to create lock in backend: open /vol00/xxx/locks/ab…-tmp-1: read-only file system
//
// 常见三种只读：① U 盘/移动硬盘的写保护开关；② NTFS 因未正常卸载被系统降级为只读；
// ③ 盘从别的 NAS 上拔下来，目录属主还是原机器账号。前两种是挂载参数 ro，
// 第三种挂载是 rw 但目录本身写不进去。
//
// restic 为此提供 --no-lock：完全不建锁。它只对读命令有意义——备份 / forget / prune / init
// 加了也照样写不进去，所以这里只覆盖读路径，写路径必须老实报错，不能假装成功。
//
// 用户视角：盘被改成只读（比如拔下来前手滑开了写保护），历史快照照样能看、能挑单个文件还原。
// ---------------------------------------------------------------------------

// localRepoPath：仓库在本机 / 外接盘上的绝对路径。网络仓库（rclone）返回空。
func localRepoPath(repo *Repo) string {
	if repo == nil || repo.Cloud != "local" {
		return ""
	}
	p := strings.TrimSpace(repo.LocalPath)
	if p == "" {
		p = strings.TrimSpace(repo.URI)
	}
	if !filepath.IsAbs(p) {
		return ""
	}
	return filepath.Clean(p)
}

// repoIsReadOnly：仓库现在是否只能读。第二个返回值是给人看的原因。
//
// 判两次是因为两种只读的成因不同：挂载参数 ro（写保护、文件系统降级）看挂载表就知道，
// 而「rw 但目录属主是别人」只能问权限位。syscall.Access 比真写一个探针文件便宜得多，
// 不会因为用户打开一次快照列表就把休眠的硬盘唤醒。
func repoIsReadOnly(repo *Repo) (bool, string) {
	p := localRepoPath(repo)
	if p == "" {
		return false, ""
	}
	if m, ro := isReadOnlyFS(p); ro {
		return true, "仓库所在的盘是只读挂载（" + m.FSType + "）"
	}
	dir := p
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		dir = nearestExistingDir(p)
	}
	if err := syscall.Access(dir, 2 /* W_OK */); err != nil {
		return true, "当前账号对仓库目录没有写权限"
	}
	return false, ""
}

// readArgs：给只读命令补 --no-lock（仓库可写时原样返回，不加任何参数）。
//
// 不用「所有读命令一律 --no-lock」：仓库可写时 restic 的锁能挡住两个任务同时动同一个仓库，
// 这个保护不该为了省事丢掉。
func readArgs(repo *Repo, args ...string) []string {
	ro, _ := repoIsReadOnly(repo)
	if !ro {
		return args
	}
	for _, a := range args {
		if a == "--no-lock" {
			return args
		}
	}
	return append(args, "--no-lock")
}
