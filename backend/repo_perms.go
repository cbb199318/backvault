package main

import (
	"fmt"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
)

// 这一组函数只解决一件事：仓库目录本身写不进去时，别把原因说错。
//
// 真实案例（2026-12-07 用户日志）：外接硬盘 /vol00/ST4000VN008-2DR166/TS564_Photos
// 是别的机器上建的仓库，目录属于另一个 UID。应用以专用账号 encbackup 运行，能读不能写，
// restic 建不了锁 → "unable to create lock in backend: open .../locks/xxx-tmp-xx: permission denied"。
// 旧逻辑把它归成「仓库被锁定，请稍后重试」，用户会一直等一个永远不会来的成功。

// repoPermHint 仓库目录不可写时给用户看的话。
// 与 permHint 的区别：那条讲「读不到要备份的文件，去授权目录」，解决不了仓库写不进去。
//
// dir 为空时给的是带占位符的通用写法（日志里拿不到路径的场合）。
// 能拿到真实目录就写成可直接粘贴执行的命令——原来一律写 <仓库目录>，
// 用户复制过去还得自己填路径，等于没帮上。
func repoPermHint(dir string) string {
	u := appUser()
	cmd := chownCmd(dir)
	if dir == "" {
		cmd = "sudo chown -R " + u + ":" + u + " <仓库目录>"
	}
	return fmt.Sprintf("仓库目录对应用账号不可写：加密仓库必须能在该目录里创建 locks/ 与 index/。"+
		"这个目录的属主不是 %s（外接硬盘常从别的机器上拔下来，文件主人还是原机器的账号）。"+
		"在 NAS 终端执行 %s 后重试，或在这块盘上新建一个目录再选。",
		u, cmd)
}

// chownCmd：把目录改给应用账号的一行命令（界面上「一键复制」的就是它）
func chownCmd(dir string) string {
	u := appUser()
	return "sudo chown -R " + u + ":" + u + " " + shellQuote(dir)
}

// shellQuote：只含安全字符就不加引号（方便用户肉眼核对路径），否则单引号包起来
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '/', r == '.', r == '_', r == '-', r == '@', r == '+', r == ':':
		default:
			safe = false
		}
		if !safe {
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// reLockRepoDir：restic 建锁 / 建索引失败时报的路径形如
// open /vol00/disk/locks/9306…-tmp-2017873935: permission denied
// 取仓库根目录用（去掉最后的目录名与对象名）。
// 路径里可能有空格（外接盘卷标带空格很常见），所以不能用 [^\s]+ 去卡；
// 但必须要求紧跟一个 /，否则 "create lock in backend: open /…" 会从 create 就开始匹配。
var reLockRepoDir = regexp.MustCompile(`(?:open|create|mkdir) (/.*?)/(?:locks|index|data|snapshots|keys)/[^:]+:`)

// repoDirFromLockErr：从 restic 的失败信息里把仓库目录捞出来，好把提示写成可执行命令
func repoDirFromLockErr(msg string) string {
	if m := reLockRepoDir.FindStringSubmatch(msg); len(m) == 2 {
		return m[1]
	}
	return ""
}

// foreignRepoHint 目录里已经有仓库、但当前账号写不进去时的提示。
//
// 实测场景（2026-12-07 用户）：盘从威联通 TS-564 上拔下来插到飞牛，
// 仓库连同 locks/ 一起带过来了，属主是原机器的账号，encbackup 能读不能写。
// 用户最后的解法是「删掉这个目录，让应用重建」——对没有历史数据要救的人来说这就是最优解，
// 所以提示要把这条放在前面，chown 只作为「库里还有要保留的备份」时的备选。
func foreignRepoHint(dir string) string {
	u := appUser()
	return fmt.Sprintf("这个目录里已经有一个加密备份库，但当前账号（%s）只有读权限。"+
		"多半是这块盘从别的 NAS 上拔下来时，把原来的仓库一起带过来了。"+
		"如果库里没有要保留的备份，删掉这个目录、让应用重新建一个就行；"+
		"如果里面还有要留的备份，先在 NAS 终端执行 %s 再重试。",
		u, chownCmd(dir))
}

// repoReadOnlyHint 仓库所在文件系统只读时的提示
func repoReadOnlyHint() string {
	return "仓库所在的盘是只读挂载，写不进锁文件和索引。请先确认盘的写保护开关已关闭、" +
		"文件系统没有未正常卸载标记（NTFS 需在 Windows 上 chkdsk 修复）后再试。"
}

// appUser 当前进程的运行账号名，用于给出可直接复制的 chown 命令
func appUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "encbackup"
}

// isLockConflict：这次失败到底是「仓库被别的任务占着」，还是「根本写不进去」。
// 两种情况 restic 都会报 unable to create lock，但处理方式完全相反：
// 前者等一等就好，后者要改目录权限。混在一起会导致白跑一次 unlock + 误导性提示。
func isLockConflict(out string) bool {
	if strings.Contains(out, "permission denied") || strings.Contains(out, "read-only file system") {
		return false
	}
	return strings.Contains(out, "already locked") || strings.Contains(out, "unable to create lock")
}

// isResticInternalPath：路径是否落在 restic 仓库的内部目录里（locks/ data/ index/ snapshots/ keys/）。
// 仓库不可写时 restic 会打 "open <仓库>/locks/<id>-tmp-<n>: permission denied"，
// 这不是「用户的源文件读不了」，不能混进 unreadable 列表，
// 否则界面会显示「无法读取 1 个文件：/vol00/.../locks/…」，把人引到源文件的权限上去查。
func isResticInternalPath(p string) bool {
	dir := strings.ToLower(filepath.Base(filepath.Dir(p)))
	switch dir {
	case "locks", "data", "index", "snapshots", "keys":
		return looksLikeResticObject(filepath.Base(p))
	}
	return false
}

// looksLikeResticObject：restic 的对象名是 64 位十六进制，锁文件后面再接 -tmp-<随机数>
func looksLikeResticObject(name string) bool {
	if len(name) < 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := name[i]
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !ok {
			return false
		}
	}
	return true
}
