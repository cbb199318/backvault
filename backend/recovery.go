package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 灾备恢复包
//
// 要回答的问题只有一个：**飞牛这台机器彻底坏了（或者你换了一台 NAS），怎么把备份里的
// 文件拿回来？** 论坛里这个话题的跟帖最多，而只给一句「用 restic 就能恢复」等于没答。
//
// 所以这里产出的东西必须能独立工作——不需要本应用、不需要飞牛、不需要记住任何命令：
//
//	恢复说明.txt   一步步的中文说明（含 restic / rclone 下载地址）
//	restore.sh     macOS / Linux 双击或 ./restore.sh 就能还原
//	restore.cmd    Windows 双击就能还原
//	rclone.conf    仓库在网盘上时才有（restic 靠它连到网盘）
//
// 两个使用方式：
//  1. 导出成 zip，自己存到别处（打印、U 盘、密码管理器）；
//  2. 直接写进仓库目录（仅本机 / 外接盘）——盘拔下来插到任何机器上，说明就在旁边。
//
// 仓库根目录放这些文件是安全的：restic 只认 config / data / index / keys / locks /
// snapshots，别的文件它不看（实测 `restic check` 仍然 no errors were found）。
// ---------------------------------------------------------------------------

// kitDirName：写进仓库目录时用的子目录名。单独一个文件夹，别把仓库根弄乱。
const kitDirName = "灾备恢复包"

// safeFileName：仓库名当文件名用。Windows 不允许的字符一并换掉，
// 中文保留（用户看得懂比什么都重要）。
func safeFileName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "仓库"
	}
	repl := strings.NewReplacer("/", "-", "\\", "-", ":", "-", "*", "-", "?", "-",
		"\"", "-", "<", "-", ">", "-", "|", "-", "\n", " ", "\r", " ", "\t", " ")
	s = repl.Replace(s)
	s = strings.Trim(s, ". -")
	if s == "" {
		return "仓库"
	}
	if len([]rune(s)) > 40 {
		s = string([]rune(s)[:40])
	}
	return s
}

// shQuote：把任意字符串安全地塞进单引号里（密码里常有 ! @ # 和引号）
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// batSet：Windows 批处理里 set "VAR=值" 对 & | > 等符号是安全的，
// 但 % 会被当变量展开，只能写成 %%。
func batValue(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

// needRclone：仓库走 rclone 时，脚本还得先把 rclone 装上
func needRclone(uri string) bool { return strings.HasPrefix(uri, "rclone:") }

// repoScriptSh：单个仓库的 Linux / macOS 还原脚本
func repoScriptSh(rp Repo, now time.Time) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# 量子密备 · 灾备恢复脚本\n")
	fmt.Fprintf(&b, "# 仓库：%s\n", rp.Name)
	fmt.Fprintf(&b, "# 生成时间：%s\n", now.Format("2006-01-02 15:04"))
	b.WriteString("#\n")
	b.WriteString("# 用法：\n")
	b.WriteString("#   ./restore.sh                 还原最近一次备份到 ./恢复\n")
	b.WriteString("#   ./restore.sh /Volumes/Backup  还原到指定目录\n")
	b.WriteString("#   ./restore.sh --list          只列出所有快照，不动文件\n")
	b.WriteString("#   ./restore.sh --snap <快照ID> <目录>   还原指定某一次\n")
	b.WriteString("#\n")
	b.WriteString("set -u\n\n")
	fmt.Fprintf(&b, "REPO=%s\n", shQuote(rp.URI))
	b.WriteString("export RESTIC_REPOSITORY=\"$REPO\"\n")
	if rp.NoPassword {
		b.WriteString("# 这个仓库是「易用模式」：没有密码，但数据仍然加密。\n")
		b.WriteString("export RESTIC_PASSWORD=\"\"\n")
		b.WriteString("RESTIC_FLAGS=\"--insecure-no-password\"\n")
	} else {
		fmt.Fprintf(&b, "export RESTIC_PASSWORD=%s\n", shQuote(rp.Password))
		b.WriteString("RESTIC_FLAGS=\"\"\n")
	}
	if needRclone(rp.URI) {
		b.WriteString("\n# 仓库在网盘上：restic 通过 rclone 连过去，配置文件就是同目录的 rclone.conf\n")
		b.WriteString("HERE=\"$(cd \"$(dirname \"$0\")\" && pwd)\"\n")
		b.WriteString("export RCLONE_CONFIG=\"$HERE/rclone.conf\"\n")
	}
	b.WriteString(`
die() { echo "✗ $*" >&2; exit 1; }

command -v restic >/dev/null 2>&1 || die "没有找到 restic。先装它：
  macOS   brew install restic
  Linux   sudo apt install restic   （或下二进制：https://github.com/restic/restic/releases）
  Windows 用同目录的 restore.cmd"

`)
	if needRclone(rp.URI) {
		b.WriteString(`command -v rclone >/dev/null 2>&1 || die "这个仓库在网盘上，需要 rclone：https://rclone.org/downloads/"
`)
	}

	b.WriteString(`
case "${1:-}" in
  --list)
    restic $RESTIC_FLAGS snapshots
    exit 0
    ;;
  --snap)
    [ -n "${2:-}" ] || die "用法：./restore.sh --snap <快照ID> <目录>"
    TARGET="${3:-./恢复}"
    restic $RESTIC_FLAGS restore "$2" --target "$TARGET"
    echo "✓ 已还原到 $TARGET"
    exit 0
    ;;
esac

TARGET="${1:-./恢复}"
echo "仓库： $RESTIC_REPOSITORY"
echo "目标： $TARGET"
echo
restic $RESTIC_FLAGS snapshots || die "列不出快照。看下面的「常见问题」，或把这段报错发给群主"
echo
echo "开始还原最近一次备份…"
restic $RESTIC_FLAGS restore latest --target "$TARGET" || die "还原失败。仓库是只读盘时可以试：restic restore latest --target \"$TARGET\" --no-lock"
echo
echo "✓ 完成：$TARGET"
`)
	return b.String()
}

// repoScriptCmd：Windows 批处理。刻意不用 PowerShell——双击 .ps1 会被执行策略拦住，
// 而「飞牛坏了」这种时候不该再让用户去改策略。
func repoScriptCmd(rp Repo, now time.Time) string {
	var b strings.Builder
	b.WriteString("@echo off\r\n")
	b.WriteString("chcp 65001 >nul\r\n")
	b.WriteString("setlocal\r\n")
	b.WriteString("rem 量子密备 · 灾备恢复脚本（Windows）\r\n")
	fmt.Fprintf(&b, "rem 仓库：%s\r\n", strings.ReplaceAll(rp.Name, "\r", ""))
	fmt.Fprintf(&b, "rem 生成时间：%s\r\n", now.Format("2006-01-02 15:04"))
	b.WriteString("rem 用法：双击即可还原到本目录下的「恢复」文件夹；也可在命令行里传目标目录：\r\n")
	b.WriteString("rem   restore.cmd D:\\backup\r\n\r\n")
	fmt.Fprintf(&b, "set \"RESTIC_REPOSITORY=%s\"\r\n", batValue(rp.URI))
	if rp.NoPassword {
		b.WriteString("rem 易用模式：没有密码，但数据仍然加密\r\n")
		b.WriteString("set \"RESTIC_PASSWORD=\"\r\n")
		b.WriteString("set \"RESTIC_FLAGS=--insecure-no-password\"\r\n")
	} else {
		fmt.Fprintf(&b, "set \"RESTIC_PASSWORD=%s\"\r\n", batValue(rp.Password))
		b.WriteString("set \"RESTIC_FLAGS=\"\r\n")
	}
	if needRclone(rp.URI) {
		b.WriteString("rem 仓库在网盘上，需要同目录的 rclone.conf 和已安装的 rclone\r\n")
		b.WriteString("set \"RCLONE_CONFIG=%~dp0rclone.conf\"\r\n")
	}
	b.WriteString("\r\n")
	b.WriteString("set \"TARGET=%~1\"\r\n")
	b.WriteString("if \"%TARGET%\"==\"\" set \"TARGET=恢复\"\r\n")
	b.WriteString("\r\n")
	b.WriteString("where restic >nul 2>nul\r\n")
	b.WriteString("if errorlevel 1 (\r\n")
	b.WriteString("  echo [X] 没有找到 restic。\r\n")
	b.WriteString("  echo     下载地址：https://github.com/restic/restic/releases\r\n")
	b.WriteString("  echo     下载 restic_x.x.x_windows_amd64.zip，解压后把 restic.exe 放到 PATH 里，\r\n")
	b.WriteString("  echo     或者把它复制到本文件旁边再运行一次。\r\n")
	b.WriteString("  pause\r\n")
	b.WriteString("  exit /b 1\r\n")
	b.WriteString(")\r\n")
	b.WriteString("\r\n")
	b.WriteString("echo 仓库：%RESTIC_REPOSITORY%\r\n")
	b.WriteString("echo 目标：%TARGET%\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("restic %RESTIC_FLAGS% snapshots\r\n")
	b.WriteString("if errorlevel 1 (\r\n")
	b.WriteString("  echo [X] 列不出快照，看同目录的恢复说明.txt\r\n")
	b.WriteString("  pause\r\n")
	b.WriteString("  exit /b 1\r\n")
	b.WriteString(")\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("echo 开始还原最近一次备份...\r\n")
	b.WriteString("restic %RESTIC_FLAGS% restore latest --target \"%TARGET%\"\r\n")
	b.WriteString("if errorlevel 1 (\r\n")
	b.WriteString("  echo [X] 还原失败\r\n")
	b.WriteString(") else (\r\n")
	b.WriteString("  echo.\r\n")
	b.WriteString("  echo [OK] 已还原到 %TARGET%\r\n")
	b.WriteString(")\r\n")
	b.WriteString("pause\r\n")
	return b.String()
}

// kitReadme：整个恢复包的门面。假设读者手里只有这些文件，没有本应用。
func kitReadme(repos []Repo, tasks []Task, now time.Time) string {
	var b strings.Builder
	b.WriteString("量子密备 · 灾备恢复说明\n")
	b.WriteString("=====================================================================\n\n")
	fmt.Fprintf(&b, "生成时间：%s\n", now.Format("2006-01-02 15:04"))
	if appVersion != "" && appVersion != "unknown" {
		fmt.Fprintf(&b, "应用版本：%s\n", appVersion)
	}
	b.WriteString("\n")

	b.WriteString("这份文件是干什么的\n")
	b.WriteString("---------------------------------------------------------------------\n")
	b.WriteString("假设飞牛这台机器彻底坏了、系统重装了、或者你换了一台 NAS——用这些文件，\n")
	b.WriteString("在任何一台电脑上都能把备份里的文件拿回来。不需要装飞牛，也不需要装量子密备。\n\n")
	b.WriteString("备份本身是 restic 仓库（restic 是一个开源的加密备份工具）。这些文件只是\n")
	b.WriteString("把「仓库在哪、密码是什么、怎么下工具、敲哪几条命令」写清楚了。\n\n")

	b.WriteString("一、先装 restic（唯一的必装项）\n")
	b.WriteString("---------------------------------------------------------------------\n")
	b.WriteString("下载地址：https://github.com/restic/restic/releases\n")
	b.WriteString("官方说明：https://restic.net/#installation\n\n")
	b.WriteString("  Windows  下 restic_x.x.x_windows_amd64.zip，解压得到 restic.exe，\n")
	b.WriteString("           放到 C:\\Windows 或者和本文件放一起\n")
	b.WriteString("  macOS    brew install restic\n")
	b.WriteString("  Linux    sudo apt install restic     （或直接用官方二进制）\n\n")
	if hasRcloneRepo(repos) {
		b.WriteString("仓库在网盘上的话，还需要 rclone：https://rclone.org/downloads/\n")
		b.WriteString("同目录的 rclone.conf 里有连网盘的配置，脚本会自动用它。\n\n")
	}

	b.WriteString("二、仓库清单\n")
	b.WriteString("---------------------------------------------------------------------\n\n")
	if len(repos) == 0 {
		b.WriteString("（还没有仓库）\n\n")
	}
	for i, rp := range repos {
		cloud := cloudNames[rp.Cloud]
		if cloud == "" {
			cloud = rp.Cloud
		}
		fmt.Fprintf(&b, "%d. %s（%s）\n", i+1, rp.Name, cloud)
		fmt.Fprintf(&b, "   仓库地址：%s\n", rp.URI)
		if rp.NoPassword {
			b.WriteString("   密码    ：没有（易用模式）。数据仍然加密，只是钥匙不带口令。\n")
			b.WriteString("             所有 restic 命令后面要加 --insecure-no-password\n")
		} else {
			fmt.Fprintf(&b, "   密码    ：%s\n", rp.Password)
		}
		if rp.DavURL != "" {
			fmt.Fprintf(&b, "   WebDAV  ：%s（账号 %s）\n", rp.DavURL, rp.DavUser)
		}
		var used []string
		for _, t := range tasks {
			if t.RepoID == rp.ID {
				used = append(used, t.Name+"（"+strings.Join(t.Paths, "、")+"）")
			}
		}
		if len(used) > 0 {
			fmt.Fprintf(&b, "   备份内容：%s\n", strings.Join(used, "；"))
		}
		fmt.Fprintf(&b, "   对应脚本：%s/\n\n", "仓库-"+safeFileName(rp.Name))
	}

	b.WriteString("三、怎么把文件拿回来\n")
	b.WriteString("---------------------------------------------------------------------\n\n")
	b.WriteString("最简单：进对应仓库的文件夹，\n")
	b.WriteString("  Windows     双击 restore.cmd\n")
	b.WriteString("  macOS/Linux ./restore.sh            （还原到当前目录下的「恢复」文件夹）\n")
	b.WriteString("              ./restore.sh --list     （先看看有哪些快照）\n")
	b.WriteString("              ./restore.sh /目标目录    （还原到指定位置）\n\n")
	b.WriteString("脚本做的其实就是下面几条命令，想自己敲也可以：\n\n")
	b.WriteString("  export RESTIC_REPOSITORY='仓库地址'\n")
	b.WriteString("  export RESTIC_PASSWORD='密码'          # 易用模式的仓库不要设这句\n")
	b.WriteString("  restic snapshots                       # 列出所有备份时间点\n")
	b.WriteString("  restic restore latest --target ./恢复    # 取回最近一次\n")
	b.WriteString("  # 易用模式要在每条命令后加 --insecure-no-password\n\n")

	if hasRcloneRepo(repos) {
		b.WriteString("仓库在网盘上（地址以 rclone: 开头）的额外一步：\n")
		b.WriteString("  export RCLONE_CONFIG=./rclone.conf\n")
		b.WriteString("如果 rclone.conf 里的远端指向的是 NAS 上的 OpenList（内网 IP），新环境要先把\n")
		b.WriteString("对应的网盘重新挂到 OpenList，或者直接用 rclone 配一遍那个网盘。\n\n")
	}

	b.WriteString("四、常见问题\n")
	b.WriteString("---------------------------------------------------------------------\n")
	b.WriteString("· wrong password or no key found\n")
	b.WriteString("    密码不对。注意易用模式的仓库不能设 RESTIC_PASSWORD，要加 --insecure-no-password。\n")
	b.WriteString("· unable to create lock … read-only file system / permission denied\n")
	b.WriteString("    仓库所在的盘是只读的（写保护开关、NTFS 没正常卸载、目录属主是别的机器的账号）。\n")
	b.WriteString("    只读盘上照样能还原，命令后面加 --no-lock 即可：\n")
	b.WriteString("    restic restore latest --target ./恢复 --no-lock\n")
	b.WriteString("· 仓库地址打不开（404 / no such host）\n")
	b.WriteString("    网盘仓库要先用 rclone 连上；本地盘要确认挂载路径（Windows 是 D:\\ 这种盘符）。\n")
	b.WriteString("· 只想拿回某一个文件\n")
	b.WriteString("    restic ls latest | grep 文件名   先找到路径，再\n")
	b.WriteString("    restic restore latest --target ./恢复 --include /原路径/文件名\n\n")

	b.WriteString("五、安全提醒\n")
	b.WriteString("---------------------------------------------------------------------\n")
	if hasPlainRepo(repos) {
		b.WriteString("这份文件里有仓库密码（或说明仓库没有密码），谁拿到谁就能读你的备份。\n")
	} else {
		b.WriteString("这份文件里有仓库密码，谁拿到谁就能读你的备份。\n")
	}
	b.WriteString("请存在 NAS 以外的地方（U 盘、密码管理器、打印一份锁抽屉），不要传回网盘。\n")
	return b.String()
}

func hasRcloneRepo(repos []Repo) bool {
	for _, r := range repos {
		if needRclone(r.URI) {
			return true
		}
	}
	return false
}

func hasPlainRepo(repos []Repo) bool {
	for _, r := range repos {
		if r.NoPassword {
			return true
		}
	}
	return false
}

// rcloneConfFor：仓库走 rclone 时，把对应的段落取出来给脚本用。
//
// 只取这个仓库真正用到的那一段，别把别的网盘 token 一起带出去。
// 直接读 rclone.conf 而不是走 usedRcloneSectionsLocked：后者是「配置里所有仓库用到
// 的段」，单仓库导出或刚导入时容易漏，还会多拿一次锁。
func rcloneConfFor(rp Repo) string {
	if !needRclone(rp.URI) {
		return ""
	}
	name := remoteOfURI(rp.URI)
	if name == "" {
		name = rp.Remote
	}
	if name == "" {
		return ""
	}
	kvs, ok := readRcloneSections()[name]
	if !ok {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\n", name)
	for _, kv := range kvs {
		fmt.Fprintf(&b, "%s = %s\n", kv[0], kv[1])
	}
	return b.String()
}

// buildRecoveryKit：把一个或多个仓库打成一个 zip。
// 结构：恢复说明.txt + 仓库-<名字>/{restore.sh, restore.cmd, rclone.conf}
func buildRecoveryKit(repos []Repo, tasks []Task) ([]byte, error) {
	now := time.Now()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	add := func(name, content string, mode os.FileMode) error {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(mode)
		h.Modified = now
		w, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		_, err = w.Write([]byte(content))
		return err
	}

	if err := add("恢复说明.txt", kitReadme(repos, tasks, now), 0o644); err != nil {
		return nil, err
	}
	for _, rp := range repos {
		dir := "仓库-" + safeFileName(rp.Name) + "/"
		if err := add(dir+"restore.sh", repoScriptSh(rp, now), 0o755); err != nil {
			return nil, err
		}
		if err := add(dir+"restore.cmd", repoScriptCmd(rp, now), 0o644); err != nil {
			return nil, err
		}
		if conf := rcloneConfFor(rp); conf != "" {
			if err := add(dir+"rclone.conf", conf, 0o600); err != nil {
				return nil, err
			}
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeKitToRepo：把恢复包写进仓库目录（仅本机 / 外接盘）。
// 盘拔下来插到任何机器上，说明就在仓库旁边——这才是「盘还在就能救」的意思。
func writeKitToRepo(rp Repo) (string, error) {
	dir := localRepoPath(&rp)
	if dir == "" {
		return "", fmt.Errorf("只有本机 / 外接盘上的仓库可以直接写入；网盘仓库请用「下载恢复包」")
	}
	now := time.Now()
	outDir := filepath.Join(dir, kitDirName)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", fmt.Errorf("创建目录失败：%v", err)
	}
	files := map[string]string{
		"恢复说明.txt":    kitReadme([]Repo{rp}, nil, now),
		"restore.sh":  repoScriptSh(rp, now),
		"restore.cmd": repoScriptCmd(rp, now),
	}
	if conf := rcloneConfFor(rp); conf != "" {
		files["rclone.conf"] = conf
	}
	for name, content := range files {
		mode := os.FileMode(0o644)
		if name == "restore.sh" {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(outDir, name), []byte(content), mode); err != nil {
			return "", fmt.Errorf("写入 %s 失败：%v", name, err)
		}
	}
	return outDir, nil
}

// ---------------------------------------------------------------------------
// 接口
// ---------------------------------------------------------------------------

// recoveryKitHandler：POST /api/repos/{id}/recovery-kit?write=1
// write=1 写进仓库目录；否则直接下载这个仓库的 zip。
func repoRecoveryKitHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(afterMarker(r.URL.Path, "/api/repos/"), "/recovery-kit")
	if id == "" {
		writeJSON(w, 400, map[string]string{"error": "缺少仓库 ID"})
		return
	}
	cfgMu.Lock()
	rp := findRepo(id)
	var cp Repo
	var tasks []Task
	if rp != nil {
		cp = *rp
		for _, t := range cfg.Tasks {
			if t.RepoID == id {
				tasks = append(tasks, t)
			}
		}
	}
	cfgMu.Unlock()
	if rp == nil {
		writeJSON(w, 404, map[string]string{"error": "仓库不存在"})
		return
	}

	if r.Method == http.MethodPost {
		dir, err := writeKitToRepo(cp)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "dir": dir})
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	data, err := buildRecoveryKit([]Repo{cp}, tasks)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "生成恢复包失败：" + err.Error()})
		return
	}
	name := "量子密备-灾备恢复包-" + safeFileName(cp.Name) + "-" + time.Now().Format("20060102") + ".zip"
	attachment(w, name, "application/zip")
	_, _ = w.Write(data)
}

// buildAllRecoveryKit：设置页「导出恢复包」用，一次把所有仓库打进去。
func buildAllRecoveryKit() ([]byte, error) {
	cfgMu.Lock()
	repos := append([]Repo(nil), cfg.Repos...)
	tasks := append([]Task(nil), cfg.Tasks...)
	cfgMu.Unlock()
	return buildRecoveryKit(repos, tasks)
}
