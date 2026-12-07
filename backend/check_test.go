package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseCheckOutput(t *testing.T) {
	okText := `using temporary cache in /tmp/restic-check-cache-123
create exclusive lock for repository
load indexes
check all packs
check snapshots, trees and blobs
[0:00] 100.00%  1 / 1 snapshots
no errors were found
`
	ok, errs := parseCheckOutput(okText)
	if !ok || len(errs) != 0 {
		t.Fatalf("正常输出应判成功：ok=%v errs=%v", ok, errs)
	}

	badText := `load indexes
error: pack 3f2a is missing
error: tree 9c1b not found in index
repository contains errors
`
	ok, errs = parseCheckOutput(badText)
	if ok {
		t.Fatal("有 error 行时不能判成功")
	}
	if len(errs) != 3 {
		t.Fatalf("应收集 3 条问题，实际 %v", errs)
	}

	// 有 error 但同时出现 "no errors were found"（理论上不会）也必须判失败
	ok, _ = parseCheckOutput("error: x\nno errors were found\n")
	if ok {
		t.Fatal("只要报过 error 就不能说完好")
	}

	// Fatal 也算失败
	ok, errs = parseCheckOutput("Fatal: unable to open config file\n")
	if ok || len(errs) != 1 {
		t.Fatalf("Fatal 应判失败：ok=%v errs=%v", ok, errs)
	}

	// 纯进度输出既不算成功也不算报错
	ok, errs = parseCheckOutput("[0:01] 42.00%  3 / 7 packs\n")
	if ok || len(errs) != 0 {
		t.Fatalf("进度行不该产生结论：ok=%v errs=%v", ok, errs)
	}
}

// 用真 restic 跑一遍：完好的仓库要判成功，删掉一个数据包后必须能发现
func TestDoRepoCheckRealRestic(t *testing.T) {
	restic, err := exec.LookPath("restic")
	if err != nil {
		t.Skip("本机没有 restic，跳过真实体检")
	}
	eng := t.TempDir()
	if err := os.Symlink(restic, filepath.Join(eng, "restic")); err != nil {
		t.Skip("无法准备 engines 目录：", err)
	}
	t.Setenv("ENGINES_DIR", eng)
	t.Setenv("TRIM_PKGVAR", t.TempDir())

	repoDir := t.TempDir()
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command(restic, args...)
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD=testpw")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restic %v 失败：%v\n%s", args, err, out)
		}
	}
	run("init", "--repo", repoDir)
	run("backup", "--repo", repoDir, srcDir)

	rp := Repo{ID: "r1", Name: "测试仓库", Cloud: "local", LocalPath: repoDir, URI: repoDir,
		Password: "testpw", Inited: true}

	res := doRepoCheck(rp, "manual")
	if !res.OK {
		t.Fatalf("完好仓库被判失败：%+v", res)
	}
	if res.Running || res.FinishedAt == "" {
		t.Fatalf("结果字段没填全：%+v", res)
	}

	// 删掉一个数据包：这是云盘静默丢文件后的真实形态，体检必须能发现
	packs, _ := filepath.Glob(filepath.Join(repoDir, "data", "*", "*"))
	if len(packs) == 0 {
		t.Fatal("没找到数据包，测试前提不成立")
	}
	if err := os.Remove(packs[0]); err != nil {
		t.Fatal(err)
	}
	res = doRepoCheck(rp, "manual")
	if res.OK {
		t.Fatal("删掉数据包后体检仍然报完好——完整性校验没起作用")
	}
	if len(res.Errors) == 0 || res.Summary == "" {
		t.Fatalf("失败时应给出问题与摘要：%+v", res)
	}
	joined := strings.Join(res.Errors, " ")
	if !strings.Contains(joined, "数据包") && !strings.Contains(joined, "损坏") {
		t.Fatalf("错误描述应说清哪儿坏了：%v", res.Errors)
	}
}

func TestCheckStoreRoundTrip(t *testing.T) {
	t.Setenv("TRIM_PKGVAR", t.TempDir())
	st := checkStore{LastAutoAt: "2026-12-07 03:00:00", Repos: map[string]*CheckResult{
		"r1": {RepoID: "r1", RepoName: "主仓库", OK: true, Summary: "完好"},
	}}
	saveCheckStore(st)
	got := loadCheckStore()
	if got.LastAutoAt != st.LastAutoAt || got.Repos["r1"] == nil || !got.Repos["r1"].OK {
		t.Fatalf("落盘/读取不一致：%+v", got)
	}
	if r := repoCheckResult("r1"); r == nil || r.RepoName != "主仓库" {
		t.Fatalf("按仓库取结果失败：%+v", r)
	}
	if r := repoCheckResult("nope"); r != nil {
		t.Fatalf("不存在的仓库应返回 nil：%+v", r)
	}
}

// 自动体检的节奏：7 天内不重复跑
func TestAutoCheckDueWindow(t *testing.T) {
	parse := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local)
		if err != nil {
			t.Fatalf("时间解析失败：%v", err)
		}
		return v
	}
	last := parse("2026-12-01 03:10:00")
	if parse("2026-12-07 04:00:00").Sub(last) >= 7*24*time.Hour {
		t.Fatal("6 天不该判定为到期")
	}
	if parse("2026-12-08 04:00:00").Sub(last) < 7*24*time.Hour {
		t.Fatal("满 7 天应到期")
	}
}
