package main

import "testing"

func TestNormalizePackSize(t *testing.T) {
	cases := map[int]int{
		0: 0, 1: 4, 4: 4, 16: 16, 32: 32, 64: 64, 128: 128, 256: 128, -5: 0,
	}
	for in, want := range cases {
		if got := normalizePackSize(in); got != want {
			t.Errorf("normalizePackSize(%d) = %d, want %d", in, got, want)
		}
	}
}

// hasPair：args 里是否有 "flag value" 这一对
func hasPair(args []string, flag, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == val {
			return true
		}
	}
	return false
}

func TestBuildBackupArgsPackSize(t *testing.T) {
	// 设了值就带上
	args := buildBackupArgs(&Task{Paths: []string{"/vol1/1000/a"}, PackSize: 64})
	if !hasPair(args, "--pack-size", "64") {
		t.Fatalf("未带 --pack-size 64：%v", args)
	}
	// 0 表示用 restic 默认，不能传（否则 16 会被写死，restic 以后改默认值就骗了）
	args = buildBackupArgs(&Task{Paths: []string{"/vol1/1000/a"}})
	for _, a := range args {
		if a == "--pack-size" {
			t.Fatalf("未设置时不该出现 --pack-size：%v", args)
		}
	}
	// 越界值要被夹住，不能把非法参数丢给 restic
	args = buildBackupArgs(&Task{Paths: []string{"/vol1/1000/a"}, PackSize: 999})
	if !hasPair(args, "--pack-size", "128") {
		t.Fatalf("越界值未夹到 128：%v", args)
	}
}
