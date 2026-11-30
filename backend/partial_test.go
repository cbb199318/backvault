package main

import (
	"strings"
	"testing"
	"time"
)

// restic exit 3 的日志形态：summary 生成了快照，但中间有 error 事件指向读不了的文件。
// 期望：判为 partial（而不是失败），并把文件名带出来。
func TestParseLogSummaryPartial(t *testing.T) {
	log := strings.Join([]string{
		`$ restic backup --json /vol1/1000/资料`,
		`{"message_type":"status","percent_done":0.5,"total_files":100,"files_done":50,"total_bytes":1000,"bytes_done":500,"seconds_elapsed":10,"error_count":1}`,
		`{"message_type":"error","error":{"message":"open /vol1/1000/资料/a.png: permission denied"},"during":"archival","item":"/vol1/1000/资料/a.png"}`,
		`{"message_type":"summary","snapshot_id":"971a6a47aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","total_files_processed":100,"total_bytes_processed":1000,"total_duration":12.5,"backup_start":"2026-11-22T16:53:02Z","backup_end":"2026-11-22T16:53:15Z"}`,
		`{"message_type":"exit_error","code":3,"message":"Warning: at least one source file could not be read"}`,
	}, "\n")

	s := parseLogSummary([]byte(log), false, time.Time{})
	if s.Status != "partial" {
		t.Fatalf("Status = %q, want partial", s.Status)
	}
	if len(s.Unreadable) != 1 || s.Unreadable[0] != "/vol1/1000/资料/a.png" {
		t.Fatalf("Unreadable = %v", s.Unreadable)
	}
	if !strings.Contains(s.OneLine, "部分成功") || !strings.Contains(s.OneLine, "1 个文件无法读取") {
		t.Fatalf("OneLine = %q", s.OneLine)
	}
}

// exit 1 之类仍然算失败；没有 summary 的 exit 3（比如仓库不可写）也算失败。
func TestParseLogSummaryFailed(t *testing.T) {
	cases := map[string]string{
		"exit1": `{"message_type":"summary","total_files_processed":10}
{"message_type":"exit_error","code":1,"message":"unable to create lock in backend: 500"}`,
		"exit3-no-summary": `{"message_type":"exit_error","code":3,"message":"Warning: at least one source file could not be read"}`,
	}
	for name, log := range cases {
		if s := parseLogSummary([]byte(log), false, time.Time{}); s.Status != "failed" {
			t.Fatalf("%s: Status = %q, want failed", name, s.Status)
		}
	}
}

// 正常完成：summary + 无 exit_error
func TestParseLogSummarySuccess(t *testing.T) {
	log := `{"message_type":"summary","snapshot_id":"abcd1234","total_files_processed":10,"total_bytes_processed":100,"total_duration":1.2,"backup_start":"2026-11-22T16:53:02Z","backup_end":"2026-11-22T16:53:03Z"}`
	if s := parseLogSummary([]byte(log), false, time.Time{}); s.Status != "success" {
		t.Fatalf("Status = %q, want success", s.Status)
	}
}

func TestPermissionDeniedPath(t *testing.T) {
	if p, ok := permissionDeniedPath("open /vol1/1000/资料/a.png: permission denied"); !ok || p != "/vol1/1000/资料/a.png" {
		t.Fatalf("got %q %v", p, ok)
	}
	if _, ok := permissionDeniedPath("Fatal: unable to open config file: permission denied"); ok {
		t.Fatal("不应把整句当成路径")
	}
}

func TestUnreadableSummary(t *testing.T) {
	if got := unreadableSummary(nil); !strings.Contains(got, "无法读取") {
		t.Fatalf("got %q", got)
	}
	got := unreadableSummary([]string{"/a", "/b", "/c", "/d"})
	if !strings.Contains(got, "4 个文件") || !strings.Contains(got, "等 4 个") {
		t.Fatalf("got %q", got)
	}
}
