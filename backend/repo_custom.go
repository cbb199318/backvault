package main

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 自定义 rclone 远端（cloud = other）
//
// 前三类目的地（local / smb / sftp / webdav）都是「我们替用户拼一个段落」，
// 这一类的做法反过来：用户自己粘贴一段 rclone.conf（从别的机器上 `rclone config`
// 出来的，或网上抄的），我们只负责校验、落盘、拼 URI。
//
// 好处是覆盖面一下打开：rclone 支持多少家，这里就能接多少家——阿里云盘、
// OneDrive、B2、S3、Google Drive……都不用为每家写一遍代码，也不用等官方
// 开放平台审核（这正是 0.7.0 网盘直连的兜底方案）。
// ---------------------------------------------------------------------------

// 段落文本上限：某些后端（Google Drive）的 token 有几 KB，留够余量
const customConfMax = 32 << 10

// 远端名只允许这些字符：rclone 用它拼 URI（remote:path），混进空格、冒号、斜杠
// 或者以 - 开头都会改变命令行语义（甚至被当成 flag）
var customNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// parseRcloneSection 解析用户粘贴的 rclone.conf 片段。
//
// 宽容的地方：段名可省略（自动取名）、key 大小写不敏感、`key=value` 与
// `key = value` 等价、注释行与空行忽略。
// 严格的地方：只接受一个段落、必须有 type、不能有重复键、不能有解析不了的行——
// 与其让 rclone 在半夜三点拿着一份错配置去备份失败，不如保存的时候就拒绝。
func parseRcloneSection(text string) (string, [][2]string, error) {
	text = strings.TrimPrefix(text, "\ufeff")
	if len(text) > customConfMax {
		return "", nil, fmt.Errorf("配置太长（%d 字节），只支持粘贴一个远端段落", len(text))
	}
	var name string
	var kvs [][2]string
	seen := map[string]bool{}
	types := ""
	for i, line := range strings.Split(text, "\n") {
		n := i + 1
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, ";") {
			continue
		}
		if strings.HasPrefix(s, "[") {
			if !strings.HasSuffix(s, "]") {
				return "", nil, fmt.Errorf("第 %d 行的段名少了右方括号", n)
			}
			nm := strings.TrimSpace(s[1 : len(s)-1])
			if nm == "" {
				return "", nil, fmt.Errorf("第 %d 行的段名是空的", n)
			}
			if name != "" || len(kvs) > 0 {
				return "", nil, fmt.Errorf("一次只能粘贴一个远端，这里出现了第二个段落 [%s]", nm)
			}
			name = nm
			continue
		}
		j := strings.Index(s, "=")
		if j < 0 {
			return "", nil, fmt.Errorf("第 %d 行不是 key = value 的形式：%s", n, s)
		}
		k := strings.ToLower(strings.TrimSpace(s[:j]))
		v := strings.TrimSpace(s[j+1:])
		if k == "" {
			return "", nil, fmt.Errorf("第 %d 行的键名是空的", n)
		}
		if seen[k] {
			return "", nil, fmt.Errorf("键 %s 出现了两次（第 %d 行）", k, n)
		}
		seen[k] = true
		kvs = append(kvs, [2]string{k, v})
		if k == "type" {
			types = v
		}
	}
	if len(kvs) == 0 {
		return "", nil, fmt.Errorf("没读到任何配置项，请把 rclone.conf 里 [远端名] 那一整段粘贴进来")
	}
	if types == "" {
		if seen["type"] {
			return "", nil, fmt.Errorf("type 的值是空的——rclone 靠它判断这是哪一种存储，比如 type = sftp")
		}
		return "", nil, fmt.Errorf("缺少 type 行——rclone 靠它判断这是哪一种存储，比如 type = sftp")
	}
	if strings.ContainsAny(types, " \t") {
		return "", nil, fmt.Errorf("type 的值不合法：%s", types)
	}
	return name, kvs, nil
}

// customRemoteName：把用户段落名规整成可用的远端名；不合格就新生成一个。
// 不用段名的原始值（可能是中文、带空格），rclone 的 URI 语法撑不住。
func customRemoteName(want string) string {
	if customNameRe.MatchString(want) && want != "ol" && !strings.HasPrefix(want, "wd-") &&
		!strings.HasPrefix(want, "srv-") && !strings.HasPrefix(want, "cus-") && !strings.HasPrefix(want, "bvtmp-") {
		return want
	}
	return "cus-" + randomID()
}

// removableRemoteName：这个段能不能随仓库一起删。
// [ol] 是用户在 OpenList 里自己配的（天翼/115 共用），永远不归我们管；
// 其余段名都存在仓库的 remote 字段里，是本应用写进 rclone.conf 的
// （wd- / srv- / cus- 是自动生成的，其他是用户粘贴段落时自带的段名）。
func removableRemoteName(name string) bool {
	return name != "" && name != "ol"
}

// remoteInUse：还有别的仓库在用这个段吗。调用方不要持有 cfgMu。
func remoteInUse(name string) bool {
	if name == "" {
		return false
	}
	cfgMu.Lock()
	defer cfgMu.Unlock()
	for i := range cfg.Repos {
		if cfg.Repos[i].Remote == name {
			return true
		}
	}
	return false
}

// customRemoteTaken：这个远端名是否已经被别的仓库占了。// 占了就加后缀，不能顶掉别人的配置段（两个仓库共用一个段会互相改参数）。
func customRemoteTaken(name, selfID string) bool {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	for i := range cfg.Repos {
		if cfg.Repos[i].ID != selfID && cfg.Repos[i].Remote == name {
			return true
		}
	}
	return false
}

// customSubOf：取出远端内的路径。
// 编辑时 URI 形如 rclone:<远端>:<路径>；新建时前端直接把路径塞在 URI 里。
//
// 这里刻意不 Trim 掉开头斜杠：rclone 的 `remote:path` 里前导 / 表示「远端根」，
// 不带 / 表示「相对该后端的默认目录」（SFTP 是用户家目录）。剪掉就悄悄换了地方，
// 表现是「路径不存在」——和当年 SMB/SFTP 那个坑一模一样。
func customSubOf(uri string) string {
	raw := strings.TrimSpace(uri)
	if strings.HasPrefix(raw, "rclone:") {
		rest := strings.TrimPrefix(raw, "rclone:")
		if i := strings.Index(rest, ":"); i >= 0 {
			raw = rest[i+1:]
		} else {
			raw = ""
		}
	}
	raw = strings.TrimSpace(raw)
	for strings.HasSuffix(raw, "/") && len(raw) > 1 {
		raw = raw[:len(raw)-1]
	}
	if raw == "/" {
		return ""
	}
	return raw
}

// customDefaultName：没填连接名称时，按「目录名 → 存储类型」给个能认出来的名字
func customDefaultName(kvs [][2]string, sub string) string {
	t := ""
	for _, kv := range kvs {
		if kv[0] == "type" {
			t = kv[1]
		}
	}
	if sub != "" {
		last := sub
		if i := strings.LastIndex(sub, "/"); i >= 0 {
			last = sub[i+1:]
		}
		return "自定义·" + last
	}
	if t == "" {
		t = "rclone"
	}
	return "自定义·" + t
}

// customConfHint：把 rclone 对自定义远端的常见报错翻成能指导下一步的说法。
// 这里的坑比 SMB/SFTP 多得多——最典型的是把明文密码粘进 pass。
func customConfHint(raw string) string {
	l := strings.ToLower(raw)
	switch {
	case strings.Contains(l, "is it obscured") || strings.Contains(l, "input too short when revealing") ||
		strings.Contains(l, "failed to decrypt") || (strings.Contains(l, "base64") && strings.Contains(l, "password")):
		return "pass 里存的是明文，rclone 要的是密文。点「转成密文」把明文转一下再保存：" + raw
	case strings.Contains(l, "didn't find section") || strings.Contains(l, "didn't find type"):
		return "rclone 认不出这个配置段，检查 type 拼写（官方列表见 rclone.org/overview）：" + raw
	case strings.Contains(l, "unable to authenticate") || strings.Contains(l, "invalid_grant") ||
		strings.Contains(l, "token expired") || strings.Contains(l, "unauthorized"):
		return "授权已失效，重新登录一次（token 过期后要在有浏览器的机器上重新授权）：" + raw
	case strings.Contains(l, "no such host") || strings.Contains(l, "server misbehaving"):
		return "域名解析失败：" + raw
	case strings.Contains(l, "connection refused") || strings.Contains(l, "i/o timeout") || strings.Contains(l, "no route to host"):
		return "连不上服务器：" + raw
	case strings.Contains(l, "quota") || strings.Contains(l, "insufficient storage"):
		return "云盘空间不够或超出配额：" + raw
	case strings.Contains(l, "not found") || strings.Contains(l, "doesn't exist"):
		return "路径不存在：" + raw
	}
	return raw
}

// rcloneTestHandler：POST /api/rclone-test
//
// 两种用法：
//   - 带 conf_text：把粘贴的段落写成临时远端，跑一次 lsd，测完删掉（新建时的预检）
//   - 不带 conf_text：用已保存的 remote 跑 lsd（编辑时的复查）
//
// 无论哪种都不猜「配置对不对」——直接让 rclone 去连，连不上就如实说。
func rcloneTestHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "只支持 POST"})
		return
	}
	var req struct {
		ConfText string `json:"conf_text"`
		Remote   string `json:"remote"`
		Path     string `json:"path"`
	}
	if err := readBody(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "参数错误"})
		return
	}

	remote := ""
	// 路径保留前导 /（见 customSubOf 的说明），只把尾部斜杠去掉
	sub := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	if strings.TrimSpace(req.ConfText) != "" {
		name, kvs, err := parseRcloneSection(req.ConfText)
		if err != nil {
			writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		_ = name
		remote = "bvtmp-" + randomID()[:8]
		if err := writeRcloneSection(remote, kvs); err != nil {
			writeJSON(w, 200, map[string]any{"ok": false, "error": "写入 rclone 配置失败：" + err.Error()})
			return
		}
		defer removeRcloneSection(remote)
	} else {
		remote = strings.TrimSpace(req.Remote)
		if !customNameRe.MatchString(remote) {
			writeJSON(w, 200, map[string]any{"ok": false, "error": "远端名不合法"})
			return
		}
		if _, ok := readRcloneSections()[remote]; !ok {
			writeJSON(w, 200, map[string]any{"ok": false, "error": "本地找不到这个远端的配置，请重新粘贴配置段"})
			return
		}
	}

	target := remote + ":" + sub
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath("rclone"), "lsd", target, "--max-depth", "1")
	cmd.Env = rcloneEnv()
	out, cerr := cmd.CombinedOutput()
	if cerr != nil {
		if ctx.Err() != nil {
			writeJSON(w, 200, map[string]any{"ok": false, "error": "连接超时（30 秒）：网盘没响应，或者地址/端口不通"})
			return
		}
		raw := cleanRcloneErr(string(out))
		writeJSON(w, 200, map[string]any{"ok": false, "error": customConfHint(raw)})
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

// obscureHandler：POST /api/rclone-obscure
//
// rclone.conf 里所有 password 类型的字段都必须是 `rclone obscure` 之后的密文。
// 用户在飞牛上没有终端，跑的又是应用内置的 rclone，让他自己去 obscure 不现实，
// 所以把这个能力开成接口，前端一键把明文换成密文。
func obscureHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 400, map[string]string{"error": "只支持 POST"})
		return
	}
	var req struct {
		Plain string `json:"plain"`
	}
	if err := readBody(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "参数错误"})
		return
	}
	plain := req.Plain
	if plain == "" {
		writeJSON(w, 400, map[string]string{"error": "密码不能为空"})
		return
	}
	if len(plain) > 4096 {
		writeJSON(w, 400, map[string]string{"error": "密码太长了"})
		return
	}
	ob := rcloneObscure(plain)
	if ob == "" {
		writeJSON(w, 500, map[string]string{"error": "rclone 没能生成密文，可能是引擎文件缺失"})
		return
	}
	writeJSON(w, 200, map[string]string{"obscured": ob})
}
