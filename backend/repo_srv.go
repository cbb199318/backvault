package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// SMB / SFTP 目的地
//
// 两种都不需要新引擎：rclone 自带 smb 与 sftp 后端，仓库 URI 仍然是
// rclone:<远端名>:<路径>，restic 那边完全无感。这里只负责把连接参数写进
// rclone.conf，并在保存前真跑一次 lsd 验证能连上。
// ---------------------------------------------------------------------------

// srvNormHost：去掉用户可能顺手粘进来的协议头、路径、端口
func srvNormHost(h string) string {
	h = strings.TrimSpace(h)
	h = strings.TrimPrefix(h, "smb://")
	h = strings.TrimPrefix(h, "sftp://")
	h = strings.TrimPrefix(h, "ssh://")
	if i := strings.IndexAny(h, "/"); i >= 0 {
		h = h[:i]
	}
	// host:port 形式：端口交给 SrvPort，避免 rclone 里出现两个端口
	if i := strings.LastIndex(h, ":"); i > 0 && !strings.Contains(h[i+1:], "]") {
		if _, err := strconv.Atoi(h[i+1:]); err == nil {
			h = h[:i]
		}
	}
	return strings.Trim(h, "[]")
}

func srvDefaultPort(cloud string) int {
	if cloud == "smb" {
		return 445
	}
	return 22
}

// srvKVs：把 Repo 里的连接参数转成 rclone.conf 的键值对。
// obscuredPass 为 true 时 SrvPass 已是密文（编辑旧仓库时由 unmaskPassword 带回来）。
func srvKVs(nr *Repo, obscuredPass bool) (string, [][2]string, error) {
	cloud := nr.Cloud
	if cloud != "smb" && cloud != "sftp" {
		return "", nil, fmt.Errorf("不支持的连接类型：%s", cloud)
	}
	host := srvNormHost(nr.SrvHost)
	if host == "" {
		return "", nil, fmt.Errorf("服务器地址必填")
	}
	port := nr.SrvPort
	if port == 0 {
		port = srvDefaultPort(cloud)
	}
	if port < 1 || port > 65535 {
		return "", nil, fmt.Errorf("端口不合法：%d", port)
	}
	user := strings.TrimSpace(nr.SrvUser)
	pass := nr.SrvPass
	if pass != "" && pass != "******" && !obscuredPass {
		if ob := rcloneObscure(pass); ob != "" {
			pass = ob
		}
	}
	if pass == "******" {
		pass = ""
	}

	remote := nr.Remote
	if remote == "" {
		remote = "srv-" + randomID()
	}

	if cloud == "smb" {
		if user == "" {
			return "", nil, fmt.Errorf("SMB 用户名必填")
		}
		kvs := [][2]string{
			{"type", "smb"},
			{"host", host},
			{"port", strconv.Itoa(port)},
			{"user", user},
			{"pass", pass},
		}
		return remote, kvs, nil
	}

	// SFTP
	keyFile := strings.TrimSpace(nr.SrvKeyFile)
	if user == "" {
		return "", nil, fmt.Errorf("SFTP 用户名必填")
	}
	if pass == "" && keyFile == "" {
		return "", nil, fmt.Errorf("SFTP 需要密码或私钥文件（二选一）")
	}
	if keyFile != "" {
		abs, err := filepath.Abs(keyFile)
		if err != nil || !fileExists(abs) {
			return "", nil, fmt.Errorf("私钥文件不存在：%s", keyFile)
		}
		keyFile = abs
	}
	kvs := [][2]string{
		{"type", "sftp"},
		{"host", host},
		{"port", strconv.Itoa(port)},
		{"user", user},
		{"pass", pass},
		// rclone 默认本来就不校验主机密钥，显式写 none 只为消掉每次连接的那条 NOTICE
		{"known_hosts_file", "none"},
	}
	if keyFile != "" {
		kvs = append(kvs, [2]string{"key_file", keyFile})
	}
	return remote, kvs, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// srvSubOf：取出远端内的路径。
// 编辑时 URI 形如 rclone:<远端>:<路径>；新建时前端直接把路径塞在 URI 里。
//
// SFTP 的绝对路径要保住开头的 /：rclone 把不带 / 的路径当作用户家目录的相对路径，
// 剪掉斜杠就会悄悄换个地方建仓库（/tmp/x → ~/tmp/x）。
func srvSubOf(uri, cloud string) string {
	raw := strings.TrimSpace(uri)
	if strings.HasPrefix(raw, "rclone:") {
		rest := strings.TrimPrefix(raw, "rclone:")
		if i := strings.Index(rest, ":"); i >= 0 {
			raw = rest[i+1:]
		} else {
			raw = ""
		}
	}
	abs := strings.HasPrefix(raw, "/")
	sub := strings.Trim(raw, "/")
	if cloud == "sftp" && abs {
		return "/" + sub
	}
	return sub
}

// cleanRcloneErr：rclone 的报错里混着时间戳和日志级别前缀，剥掉后拼成一句人看得懂的话。
// 有 ERROR/CRITICAL 行时只留这些——NOTICE 会先把 220 字的额度吃光，真正的错误被截掉。
func cleanRcloneErr(s string) string {
	var errs, rest []string
	seen := map[string]bool{}
	for _, line := range strings.Split(s, "\n") {
		l := strings.TrimSpace(line)
		if l == "" {
			continue
		}
		// "2026/11/30 16:12:15 " 前缀
		if len(l) > 20 && l[4] == '/' && l[7] == '/' && l[10] == ' ' {
			l = strings.TrimSpace(l[20:])
		}
		isErr := false
		for _, p := range []string{"CRITICAL:", "ERROR :", "ERROR:"} {
			if strings.HasPrefix(l, p) {
				l = strings.TrimSpace(strings.TrimPrefix(l, p))
				isErr = true
			}
		}
		for _, p := range []string{"NOTICE:", "INFO :"} {
			if strings.HasPrefix(l, p) {
				l = strings.TrimSpace(strings.TrimPrefix(l, p))
			}
		}
		if l == "" || seen[l] {
			continue
		}
		seen[l] = true
		if isErr {
			errs = append(errs, l)
		} else {
			rest = append(rest, l)
		}
	}
	pick := errs
	if len(pick) == 0 {
		pick = rest // 没有 ERROR 行（比如超时被 kill）：退回全部输出，总比空着强
	}
	out := strings.Join(pick, "；")
	r := []rune(out)
	if len(r) > 220 {
		out = string(r[:220]) + "…"
	}
	return out
}

// srvHint：把 rclone 的英文报错翻成能指导下一步的说法
func srvHint(raw string) string {
	l := strings.ToLower(raw)
	switch {
	case strings.Contains(l, "logon") || strings.Contains(l, "login") || strings.Contains(l, "authentication") || strings.Contains(l, "unable to authenticate"):
		return "账号或密码不对：" + raw
	case strings.Contains(l, "no such host") || strings.Contains(l, "server misbehaving"):
		return "域名解析失败，检查地址拼写：" + raw
	case strings.Contains(l, "connection refused") || strings.Contains(l, "i/o timeout") || strings.Contains(l, "no route to host"):
		return "连不上服务器，检查地址与端口：" + raw
	case strings.Contains(l, "doesn't exist") || strings.Contains(l, "directory not found") || strings.Contains(l, "not found"):
		return "路径或共享名不存在：" + raw
	}
	return raw
}

// removeRcloneSection：删除 rclone.conf 里的一个段落（测试用的临时远端要清掉）
func removeRcloneSection(name string) {
	path := filepath.Join(varDir(), "rclone.conf")
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var kept []string
	inTarget := false
	for _, line := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			inTarget = t == "["+name+"]"
			if inTarget {
				continue
			}
		}
		if !inTarget {
			kept = append(kept, line)
		}
	}
	_ = os.WriteFile(path, []byte(strings.TrimRight(strings.Join(kept, "\n"), "\n")+"\n"), 0o600)
}

// srvTestHandler：POST /api/srv-test
// 把参数写成一个临时远端，跑 rclone lsd 看能不能列目录，然后删掉临时段落。
// 直接拿真引擎试，比猜「配置对不对」可靠。
func srvTestHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "只支持 POST"})
		return
	}
	var nr Repo
	if err := readBody(r, &nr); err != nil {
		writeJSON(w, 400, map[string]string{"error": "参数错误"})
		return
	}
	var sub string
	if v := strings.TrimSpace(nr.SrvShare); v != "" {
		sub = strings.Trim(v, "/")
	}
	if v := strings.TrimSpace(nr.LocalPath); v != "" { // 复用字段传「测试路径」
		sub = strings.Trim(v, "/")
	}

	remote, kvs, err := srvKVs(&nr, false)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	remote = "bvtmp-" + randomID()[:8]
	if err := writeRcloneSection(remote, kvs); err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": "写入 rclone 配置失败：" + err.Error()})
		return
	}
	defer removeRcloneSection(remote)

	target := remote + ":" + sub
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath("rclone"), "lsd", target, "--max-depth", "1")
	cmd.Env = rcloneEnv()
	out, cerr := cmd.CombinedOutput()
	if cerr != nil {
		if ctx.Err() != nil {
			writeJSON(w, 200, map[string]any{"ok": false, "error": "连接超时（25 秒）：地址或端口可能不通"})
			return
		}
		raw := cleanRcloneErr(string(out))
		writeJSON(w, 200, map[string]any{"ok": false, "error": srvHint(raw)})
		return
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "dirs": n})
}
