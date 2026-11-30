package main

import (
	"reflect"
	"testing"
)

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// 默认关闭增量优化：不吃 --ignore-ctime，其余参数保持不变
func TestBackupArgsDefault(t *testing.T) {
	tk := &Task{ID: "task-abc", Paths: []string{"/vol1/1000/相册", "/vol1/1000/资料"},
		Excludes: []string{"**/*.tmp", ""}}
	got := buildBackupArgs(tk)
	want := []string{"backup", "--json", "--tag", "task:task-abc",
		"/vol1/1000/相册", "/vol1/1000/资料", "--exclude", "**/*.tmp"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("默认参数不符\n got=%v\nwant=%v", got, want)
	}
	if hasArg(got, "--ignore-ctime") {
		t.Fatal("未开启时不应出现 --ignore-ctime")
	}
}

// 开启增量优化：追加 --ignore-ctime，且不重复
func TestBackupArgsIgnoreCtime(t *testing.T) {
	tk := &Task{ID: "task-abc", Paths: []string{"/vol1/1000/相册"}, IgnoreCtime: true}
	got := buildBackupArgs(tk)
	if !hasArg(got, "--ignore-ctime") {
		t.Fatalf("开启后缺少 --ignore-ctime: %v", got)
	}
	n := 0
	for _, a := range got {
		if a == "--ignore-ctime" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("--ignore-ctime 应只出现一次，实际 %d 次", n)
	}
	// 路径与标签仍在
	if !hasArg(got, "task:task-abc") || !hasArg(got, "/vol1/1000/相册") {
		t.Fatalf("tag/paths 丢失: %v", got)
	}
}

// 无 ID 的任务（历史遗留）不打 tag
func TestBackupArgsNoID(t *testing.T) {
	got := buildBackupArgs(&Task{Paths: []string{"/data"}})
	if hasArg(got, "--tag") {
		t.Fatalf("空 ID 不应带 --tag: %v", got)
	}
	if !reflect.DeepEqual(got, []string{"backup", "--json", "/data"}) {
		t.Fatalf("参数不符: %v", got)
	}
}
