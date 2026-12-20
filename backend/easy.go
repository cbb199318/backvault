package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 易用模式：仓库不设密码（restic --insecure-no-password）
//
// restic 默认要求仓库必须有一个密码，密码用来解开 keys/ 里的那把主密钥。
// 密码留空时 restic 直接拒绝执行（an empty password is not allowed）。
// 0.17 起给了显式开关 --insecure-no-password：不设密码，但数据仍然加密。
//
// 对用户意味着什么：
//   · 不用记密码，也不会因为丢了密码而永远打不开自己的备份；
//   · 数据照样是加密的（keys/ 里那把钥匙用空口令包着），只把 data/ 拷走读不出明文；
//   · 任何机器装了 restic，加 --insecure-no-password 就能直接读——移动硬盘插到别人的
//     Windows / Mac 上也能打开。这是「易用模式」真正的价值，也是文案必须说清的界限：
//     不用密码 ≠ 明文。
//
// 对代码意味着什么：
//   · RESTIC_PASSWORD 必须为空。restic 明确禁止两者同时出现：
//     Fatal: --insecure-no-password must not be specified together with providing a password
//   · 每一条 restic 命令都要显式带上这个标志，没有环境变量可以偷懒
//     （实测 RESTIC_INSECURE_NO_PASSWORD=true 不生效）。
//   · 方向是单向的：易用模式能「设置密码」升级成密码模式（key add 一把新钥匙，
//     再删掉无密码那把）；密码模式不能降回易用模式——restic 不允许在没有密码的情况下
//     往仓库里写新钥匙（实测报 wrong password or no key found）。
// ---------------------------------------------------------------------------

// easyArgs：易用模式的仓库，每条 restic 命令都要补 --insecure-no-password。
// 重复调用安全（已经是易用模式标志时原样返回）。
func easyArgs(repo *Repo, args []string) []string {
	if repo == nil || !repo.NoPassword {
		return args
	}
	for _, a := range args {
		if a == "--insecure-no-password" {
			return args
		}
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, args...)
	return append(out, "--insecure-no-password")
}

// ---------------------------------------------------------------------------
// 易用模式 → 密码模式
// ---------------------------------------------------------------------------

// easyPromoteTimeout：升级密码要跑两条 restic 命令，云盘上可能慢，但不能无限等
const easyPromoteTimeout = 3 * time.Minute

type resticKey struct {
	Current bool   `json:"current"`
	ID      string `json:"id"`
	User    string `json:"userName"`
	Host    string `json:"hostName"`
	Created string `json:"created"`
}

// runResticWithStdin：跑一条 restic 命令，stdin 喂给 restic（key add 从终端读新密码）。
// 易用模式判断由调用方决定（这里显式传 repo，内部用 easyArgs 处理）。
func runResticWithStdin(repo *Repo, args []string, stdin string, logPath string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), easyPromoteTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath("restic"), easyArgs(repo, args)...)
	cmd.Env = resticCmdEnv(repo)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if logPath != "" {
		if lf, ferr := os.Create(logPath); ferr == nil {
			fmt.Fprintf(lf, "$ restic %s\n", strings.Join(args, " "))
			lf.Write(out.Bytes())
			lf.Write(errb.Bytes())
			lf.Close()
		}
	}
	text := strings.TrimSpace(out.String() + "\n" + errb.String())
	if ctx.Err() != nil {
		return text, fmt.Errorf("命令超时（%d 分钟）——云端可能不稳定，请稍后重试", int(easyPromoteTimeout.Minutes()))
	}
	return text, err
}

// setRepoPassword：把易用模式仓库升级成密码模式。步骤顺序不能反：
//  1. key add —— 这时无密码那把钥匙还在，能通过认证，新钥匙用新密码包起来；
//  2. 用新密码列出钥匙，删掉除了当前这把以外的所有钥匙（也就是那把无密码的）；
//  3. 两步都成功才改配置。
//
// 第 2 步失败时配置不动，用户重试是安全的：再 key add 一把，然后把非当前的都删掉，
// 上一轮残留的钥匙会一起被清掉，不会越试越多。
func setRepoPassword(repo *Repo, newPw string) error {
	if repo == nil || !repo.NoPassword {
		return fmt.Errorf("只有易用模式的仓库可以这样设置密码")
	}
	if len(strings.TrimSpace(newPw)) < 6 {
		return fmt.Errorf("密码至少 6 位")
	}
	lp := logDir() + "/promote-" + repo.ID + ".log"
	// restic key add 从终端读两遍新密码（可能要输三次，多给一行没坏处）
	in := newPw + "\n" + newPw + "\n" + newPw + "\n"
	if out, err := runResticWithStdin(repo, []string{"key", "add"}, in, lp); err != nil {
		return fmt.Errorf("添加新密码失败：%s", resticHumanErr(out, err))
	}

	// 用新密码认证，找出当前钥匙，删掉其余的
	withPw := *repo
	withPw.Password = newPw
	withPw.NoPassword = false
	out, err := runResticWithStdin(&withPw, []string{"key", "list", "--json"}, "", lp)
	if err != nil {
		return fmt.Errorf("新密码已添加，但读取钥匙列表失败：%s（重新点一次「设置密码」即可，重复操作是安全的）", resticHumanErr(out, err))
	}
	var keys []resticKey
	if err := json.Unmarshal([]byte(out), &keys); err != nil {
		return fmt.Errorf("新密码已添加，但钥匙列表看不懂：%v（重新点一次「设置密码」即可）", err)
	}
	cur := ""
	for _, k := range keys {
		if k.Current {
			cur = k.ID
		}
	}
	if cur == "" {
		return fmt.Errorf("新密码已添加，但没找到当前使用的钥匙（重新点一次「设置密码」即可）")
	}
	for _, k := range keys {
		if k.ID == cur {
			continue
		}
		if o, err := runResticWithStdin(&withPw, []string{"key", "remove", k.ID}, "", lp); err != nil {
			return fmt.Errorf("无密码的旧钥匙删除失败：%s（重新点一次「设置密码」即可）", resticHumanErr(o, err))
		}
	}
	return nil
}

// repoSetPasswordHandler：POST /api/repos/{id}/set-password { password }
// 易用模式仓库「升级」成密码模式。密码模式的仓库调这个接口会被拒绝：
// restic 不支持在没有密码的情况下再往仓库里写新钥匙。
func repoSetPasswordHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "只支持 POST"})
		return
	}
	id := strings.TrimSuffix(afterMarker(r.URL.Path, "/api/repos/"), "/set-password")
	if id == "" {
		writeJSON(w, 400, map[string]string{"error": "缺少仓库 ID"})
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := readBody(r, &in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "参数错误"})
		return
	}
	cfgMu.Lock()
	rp := findRepo(id)
	var cp Repo
	if rp != nil {
		cp = *rp
	}
	cfgMu.Unlock()
	if rp == nil {
		writeJSON(w, 404, map[string]string{"error": "仓库不存在"})
		return
	}
	if !cp.NoPassword {
		writeJSON(w, 400, map[string]string{"error": "这个仓库已经有密码了。密码模式不能改成不设密码——restic 不允许没有密码时往仓库里写新钥匙；反过来想换密码也不支持，restic 本身也不提供改密码的操作"})
		return
	}
	if err := setRepoPassword(&cp, in.Password); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	cfgMu.Lock()
	if lr := findRepo(id); lr != nil {
		lr.Password = in.Password
		lr.NoPassword = false
	}
	err := saveConfig()
	cfgMu.Unlock()
	if err != nil {
		// 钥匙已经换成密码了，但配置没写下去：下次启动仍按易用模式跑会报错。
		// 这种状态必须说清楚，让用户重试一次（重试是安全的：key add 会再建一把，
		// 然后删掉其余所有钥匙）。
		writeJSON(w, 500, map[string]string{"error": "密码已写入仓库，但保存配置失败：" + err.Error() + "。请再点一次「设置密码」"})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "password": in.Password})
}

// resticHumanErr：把 restic 的英文错误翻成一句能看懂的话，翻不了就原样带出最后一行
func resticHumanErr(out string, err error) string {
	s := strings.ToLower(out)
	switch {
	case strings.Contains(s, "repository does not exist"):
		return "云端仓库不存在（目录被清空或路径变了）"
	case strings.Contains(s, "wrong password"):
		return "密码不对"
	case strings.Contains(s, "no key found"):
		return "仓库里找不到可用钥匙"
	case strings.Contains(s, "read-only file system"):
		return "仓库所在的盘是只读的，先把它改成可写"
	case strings.Contains(s, "permission denied"):
		return "没有写权限（目录属主可能还是别的机器的账号）"
	case strings.Contains(s, "context deadline exceeded"):
		return "超时，网络或云盘没响应"
	}
	if err != nil {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			l := strings.TrimSpace(lines[i])
			if l != "" && !strings.HasPrefix(l, "Fatal: ") {
				return l
			}
			if strings.HasPrefix(l, "Fatal: ") {
				return strings.TrimPrefix(l, "Fatal: ")
			}
		}
		return err.Error()
	}
	return ""
}

// ---------------------------------------------------------------------------
// 界面文案
// ---------------------------------------------------------------------------

// easyModeHint：易用模式开关下面那句话。必须让人一眼看到「仍然加密」，
// 否则用户会以为自己在做明文备份，反过来也要说清「谁拿到盘谁就能读」。
func easyModeHint() string {
	return "不设密码：数据仍然是加密的，只是解开它的钥匙不带口令。" +
		"好处是不用记密码、换台电脑装上 restic 加 --insecure-no-password 就能直接读；" +
		"代价是谁拿到这块盘（或这个仓库）谁就能读。适合放在家里的备份盘，不适合放在公用网盘。"
}

// easyModeShort：列表 / 详情里一行说明
func easyModeShort() string { return "易用模式 · 不设密码（数据仍加密）" }
