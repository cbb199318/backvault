package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 编辑仓库时把目标目录 / 服务器改了：Inited 必须作废。
// 0.5.5 起「编辑保留 Inited」是无条件的，结果改了路径的仓库下次备份跳过 init，
// 直接报 repository does not exist: unable to open config file（用户实际报障）。
func TestEditRepoTargetChangeResetsInited(t *testing.T) {
	mux := setupOwnerTest(t)
	cfgMu.Lock()
	cfg.Repos = append(cfg.Repos, Repo{
		ID: "r-chg", Name: "已初始化", URI: "rclone:wd-chg:我的备份/飞牛nas", Cloud: "webdav",
		Remote: "wd-chg", DavURL: "https://dav.example.com", DavUser: "u", Inited: true, Owner: 1000,
	})
	cfgMu.Unlock()

	// 1) 只换目录：uri 子目录变了
	code, out := call(mux, "1000", true, "POST", "/api/repos",
		`{"id":"r-chg","name":"已初始化","uri":"我的备份/另一目录","cloud":"webdav","dav_url":"https://dav.example.com","dav_user":"u"}`)
	if code != 200 {
		t.Fatalf("编辑应当成功：%d %v", code, out)
	}
	cfgMu.Lock()
	rp := findRepo("r-chg")
	if rp == nil {
		cfgMu.Unlock()
		t.Fatal("仓库不见了")
	}
	if rp.URI != "rclone:wd-chg:我的备份/另一目录" {
		cfgMu.Unlock()
		t.Fatalf("URI 没按新目录重建：%s", rp.URI)
	}
	if rp.Inited {
		cfgMu.Unlock()
		t.Fatal("换了目录后 Inited 必须重置为 false，否则下次备份会跳过 init")
	}
	// 恢复成已初始化 + 原目录，接着测「只换服务器地址」
	*rp = Repo{ID: "r-chg", Name: "已初始化", URI: "rclone:wd-chg:我的备份/飞牛nas", Cloud: "webdav",
		Remote: "wd-chg", DavURL: "https://dav.example.com", DavUser: "u", Inited: true, Owner: 1000}
	cfgMu.Unlock()

	// 2) 目录没变，但 WebDAV 地址变了（同一远端名指向了另一台服务器）
	code, out = call(mux, "1000", true, "POST", "/api/repos",
		`{"id":"r-chg","name":"已初始化","uri":"我的备份/飞牛nas","cloud":"webdav","dav_url":"https://dav2.example.com","dav_user":"u"}`)
	if code != 200 {
		t.Fatalf("编辑应当成功：%d %v", code, out)
	}
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if rp := findRepo("r-chg"); rp == nil || rp.Inited {
		t.Fatalf("换了 WebDAV 地址后 Inited 必须重置为 false：%+v", rp)
	}
}

// 纯连接改了地址：挂在同一 rclone 远端下的子仓库实际也换了地方，init 状态同样作废
func TestEditConnTargetChangeResetsChildInited(t *testing.T) {
	mux := setupOwnerTest(t)
	cfgMu.Lock()
	cfg.Repos = append(cfg.Repos,
		Repo{ID: "r-conn", Name: "飞牛", URI: "rclone:wd-c:", Cloud: "webdav",
			Remote: "wd-c", DavURL: "https://dav.example.com", DavUser: "u", Inited: true, Owner: 1000},
		Repo{ID: "r-child", Name: "飞牛·我的备份", URI: "rclone:wd-c:我的备份", Cloud: "webdav",
			Remote: "wd-c", DavURL: "https://dav.example.com", DavUser: "u", Inited: true, Owner: 1000},
	)
	cfgMu.Unlock()

	code, out := call(mux, "1000", true, "POST", "/api/repos",
		`{"id":"r-conn","name":"飞牛","uri":"","cloud":"webdav","remote":"wd-c","dav_url":"https://dav2.example.com","dav_user":"u"}`)
	if code != 200 {
		t.Fatalf("编辑连接应当成功：%d %v", code, out)
	}
	cfgMu.Lock()
	defer cfgMu.Unlock()
	conn, child := findRepo("r-conn"), findRepo("r-child")
	if conn == nil || child == nil {
		t.Fatal("仓库记录丢失")
	}
	if !conn.Inited {
		t.Fatal("纯连接本身不需要 init，Inited 不应被清掉")
	}
	if child.Inited {
		t.Fatal("连接换了地址，子仓库的 Inited 必须作废")
	}
}

// 「repository does not exist」要翻成人话，而不是把 restic 原文糊在结果卡片上
func TestRepoMissingErrorIsHumanized(t *testing.T) {
	raw := "Fatal: repository does not exist: unable to open config file: <config/> does not exist\n" +
		"Is there a repository at the following location?\nrclone:wd-ce3bf297c5f5:我的备份/飞牛nas\n"
	if !isRepoMissingLog(raw) {
		t.Fatal("应识别为仓库不存在")
	}
	if got := cloudAuthHint(raw); got != repoMissingHint {
		t.Fatalf("任务失败消息应翻译成提示，实际 %q", got)
	}
	if got := friendlyErr(strings.ReplaceAll(raw, "\n", " ")); got != repoMissingHint {
		t.Fatalf("结果卡片文案应翻译成提示，实际 %q", got)
	}
	if got := friendlyErr("Fatal: unable to open config file: permission denied"); strings.Contains(got, "没有找到仓库") {
		t.Fatalf("权限错误不该被误判成仓库不存在：%q", got)
	}
}

// 用假 restic 跑 runTask：init 失败后 Inited 必须保持 false，
// 否则下一次备份会跳过 init，直接报 repository does not exist。
func TestRunTaskInitFailureKeepsInitedFalse(t *testing.T) {
	eng := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = init ]; then echo \"Fatal: create key in repository failed: 404 Not Found\" >&2; exit 1; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(eng, "restic"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENGINES_DIR", eng)
	t.Setenv("TRIM_PKGVAR", t.TempDir())

	cfgMu.Lock()
	oldCfg := cfg
	cfg = &Config{
		Repos: []Repo{{ID: "r-x", Name: "x", URI: "rclone:wd-x:我的备份/飞牛nas", Cloud: "webdav",
			Remote: "wd-x", Password: "pw", Inited: false, Owner: 1000}},
		Tasks: []Task{{ID: "t-x", Name: "x", RepoID: "r-x", Paths: []string{"/vol1/1000/a"}, Owner: 1000}},
	}
	tk := cfg.Tasks[0]
	cfgMu.Unlock()
	t.Cleanup(func() {
		cfgMu.Lock()
		cfg = oldCfg
		cfgMu.Unlock()
	})

	if err := runTask(&tk); err == nil {
		t.Fatal("init 失败时 runTask 应当返回错误")
	}
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if rp := findRepo("r-x"); rp == nil || rp.Inited {
		t.Fatalf("init 失败后 Inited 必须仍是 false：%+v", rp)
	}
	if lt := findTask("t-x"); lt == nil || lt.LastStatus != "failed" || !strings.Contains(lt.LastMessage, "仓库初始化失败") {
		t.Fatalf("任务应记录初始化失败：%+v", lt)
	}
}

// 仓库在云端不见时（Inited=true 但远端没有 config）：报错翻成人话，同时把 Inited 作废，
// 下一次备份会先重新 init，而不是永远复读同一条错。
func TestRunTaskRepoMissingResetsInited(t *testing.T) {
	eng := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = backup ]; then\n" +
		"  echo 'Fatal: repository does not exist: unable to open config file: <config/> does not exist' >&2\n" +
		"  echo 'Is there a repository at the following location?' >&2\n" +
		"  echo 'rclone:wd-x:我的备份/飞牛nas' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(eng, "restic"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENGINES_DIR", eng)
	t.Setenv("TRIM_PKGVAR", t.TempDir())

	cfgMu.Lock()
	oldCfg := cfg
	cfg = &Config{
		Repos: []Repo{{ID: "r-x", Name: "x", URI: "rclone:wd-x:我的备份/飞牛nas", Cloud: "webdav",
			Remote: "wd-x", Password: "pw", Inited: true, Owner: 1000}},
		Tasks: []Task{{ID: "t-x", Name: "x", RepoID: "r-x", Paths: []string{"/vol1/1000/a"}, Owner: 1000}},
	}
	tk := cfg.Tasks[0]
	cfgMu.Unlock()
	t.Cleanup(func() {
		cfgMu.Lock()
		cfg = oldCfg
		cfgMu.Unlock()
	})

	if err := runTask(&tk); err == nil {
		t.Fatal("备份失败时 runTask 应当返回错误")
	}
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if rp := findRepo("r-x"); rp == nil || rp.Inited {
		t.Fatalf("仓库不存在时 Inited 应被作废，等下次重新 init：%+v", rp)
	}
	if lt := findTask("t-x"); lt == nil || lt.LastStatus != "failed" || lt.LastMessage != repoMissingHint {
		t.Fatalf("失败消息应翻成人话：%+v", lt)
	}
}
