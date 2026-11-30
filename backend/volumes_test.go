package main

import (
	"os"
	"path/filepath"
	"testing"
)

// issue #3：多存储空间时「存储空间2」静默消失。这些用例锁住探测结论的分支，
// 避免以后改动 homeDirsFor 时又把它变回「什么都看不到、也没有原因」。

func TestVolLabelFor(t *testing.T) {
	cases := map[string]string{
		"/vol1":  "存储空间1",
		"/vol9":  "存储空间9",
		"/vol02": "云存储", // 飞牛云存储的 fuse 挂载，两位编号
		"/data":  "存储空间",
	}
	for in, want := range cases {
		if got := volLabelFor(in); got != want {
			t.Errorf("volLabelFor(%q)=%q，期望 %q", in, got, want)
		}
	}
}

func TestProbeVolume(t *testing.T) {
	base := t.TempDir()

	// 这块盘不存在 → 调用方应跳过（不报错、不刷日志）
	if _, ok := probeVolume(filepath.Join(base, "vol9"), 1000); ok {
		t.Fatal("不存在的卷应返回 ok=false")
	}

	// 卷在，家目录也在
	vol1 := filepath.Join(base, "vol1")
	if err := os.MkdirAll(filepath.Join(vol1, "1000", "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	v, ok := probeVolume(vol1, 1000)
	if !ok || v.State != "ok" || !v.Readable {
		t.Fatalf("期望 ok 且可读，得到 ok=%v %+v", ok, v)
	}
	if v.Volume != "存储空间1" {
		t.Fatalf("标签错误：%q", v.Volume)
	}

	// 卷在，但这个账号在上面没有家目录
	vol2 := filepath.Join(base, "vol2")
	if err := os.MkdirAll(vol2, 0o755); err != nil {
		t.Fatal(err)
	}
	v, ok = probeVolume(vol2, 1000)
	if !ok || v.State != "no_home" {
		t.Fatalf("期望 no_home，得到 ok=%v %+v", ok, v)
	}
	if v.Err == "" {
		t.Fatal("no_home 应带原因")
	}

	// 家目录位置被同名文件占住
	vol3 := filepath.Join(base, "vol3")
	if err := os.MkdirAll(vol3, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vol3, "1000"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	v, ok = probeVolume(vol3, 1000)
	if !ok || v.State != "not_dir" {
		t.Fatalf("期望 not_dir，得到 ok=%v %+v", ok, v)
	}
}

func TestProbeVolumeUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 会绕过目录权限，跳过")
	}
	vol := filepath.Join(t.TempDir(), "vol1")
	home := filepath.Join(vol, "1000")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o755) })

	// Stat 过了（父目录可遍历）不代表读得了，这种情况必须标成不可读并给原因
	v, ok := probeVolume(vol, 1000)
	if !ok || v.State != "ok" || v.Readable {
		t.Fatalf("期望 ok 但不可读，得到 ok=%v %+v", ok, v)
	}
	if v.Err == "" {
		t.Fatal("不可读时应给出原因")
	}
}

func TestHomeDirsForSkipsDeniedVolumes(t *testing.T) {
	// uid<=0（Docker / 裸端口部署）不做探测，避免把宿主机目录误当用户家目录
	if got := probeVolumes(0); got != nil {
		t.Fatalf("uid=0 应返回 nil，得到 %+v", got)
	}
}

// 「重新检测」靠它判断要不要提示「有变化」，比较必须覆盖全部字段
func TestSameProbes(t *testing.T) {
	a := []volumeProbe{
		{Volume: "存储空间1", Path: "/vol1/1000", State: "ok", Readable: true},
		{Volume: "存储空间2", Path: "/vol2/1000", State: "denied", Err: "读不了"},
	}
	b := append([]volumeProbe(nil), a...)
	if !sameProbes(a, b) {
		t.Fatal("完全相同的探测结果应判为一致")
	}
	if sameProbes(a, a[:1]) {
		t.Fatal("数量不同应判为不一致")
	}
	b[1].Readable = true
	if sameProbes(a, b) {
		t.Fatal("readable 变了应判为不一致")
	}
	b[1] = a[1]
	b[1].Err = ""
	if sameProbes(a, b) {
		t.Fatal("err 变了应判为不一致")
	}
	if !sameProbes(nil, nil) {
		t.Fatal("nil 与 nil 应一致")
	}
}

// 授权目录只认平台启动时注入的快照：查询接口（psql）对第三方应用用户不可用，
// 所以这里锁住「读不到就是空、绝不放大范围」的行为。
func TestAuthorizedPathsOnlyUsesEnvSnapshot(t *testing.T) {
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", "/vol1/1000/下载:/vol1/1000/相册")
	got := authorizedPaths()
	want := []string{"/vol1/1000/下载", "/vol1/1000/相册"}
	if len(got) != len(want) {
		t.Fatalf("得到 %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("得到 %v，期望 %v", got, want)
		}
	}

	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", "")
	if got := authorizedPaths(); len(got) != 0 {
		t.Fatalf("没有快照时应返回空，得到 %v", got)
	}

	// 相对路径 / 空项必须被丢掉，避免把奇怪的字符串当成授权根
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", "relative/path::/vol1/1000/资料")
	if got := authorizedPaths(); len(got) != 1 || got[0] != "/vol1/1000/资料" {
		t.Fatalf("非法项未过滤：%v", got)
	}
}
