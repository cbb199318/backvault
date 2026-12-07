package main

import (
	"strings"
	"testing"
)

// 外接盘识别：认 /vol00/xxx 与 U 盘设备名，但不能把内置空间与云盘挂载点卷进来
func TestFilterExternal(t *testing.T) {
	table := []mountEntry{
		{Point: "/", FSType: "ext4", Device: "/dev/sda2"},
		{Point: "/boot/efi", FSType: "vfat", Device: "/dev/sda1"},
		{Point: "/vol1", FSType: "btrfs", Device: "/dev/mapper/x"},
		{Point: "/vol1/@appshare", FSType: "ext4", Device: "/dev/mapper/x"},
		{Point: "/vol02/1000-1-12bb5a1d", FSType: "fuse.rclone", Device: "ol:天翼云盘"}, // 云盘挂载点，不是外接盘
		{Point: "/vol00/My Passport", FSType: "ntfs3", Device: "/dev/sdb1", RO: true},
		{Point: "/mnt/usb", FSType: "exfat", Device: "/dev/sdc1"}, // 设备名判据兜底
	}
	got := filterExternal(table)
	if len(got) != 2 {
		t.Fatalf("期望 2 块外接盘，实际 %d：%+v", len(got), got)
	}
	names := []string{got[0].Point, got[1].Point}
	if names[0] != "/mnt/usb" || names[1] != "/vol00/My Passport" {
		t.Fatalf("过滤或排序不对：%v", names)
	}
	if !got[1].RO {
		t.Fatalf("只读标记丢了：%+v", got[1])
	}
}

// 只读要给出可执行的修法，不能只说「不可写」
func TestReadOnlyHint(t *testing.T) {
	cases := []struct {
		fs   string
		want []string
	}{
		{"ntfs3", []string{"chkdsk", "只读"}},
		{"ntfs", []string{"chkdsk"}},
		{"hfsplus", []string{"ext4", "exFAT"}},
		{"apfs", []string{"只能读"}},
		{"ext4", []string{"remount,rw"}},
	}
	for _, c := range cases {
		got := readOnlyHint(mountEntry{Point: "/vol00/x", FSType: c.fs, RO: true})
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Fatalf("%s 的提示缺少 %q：%s", c.fs, w, got)
			}
		}
	}
}

// 相邻同前缀目录不能误判成「在这块盘上」
func TestWithinRootBoundary(t *testing.T) {
	if !withinRoot("/vol00/MyPassport/backup", "/vol00/MyPassport") {
		t.Fatal("盘内子目录应判为在盘上")
	}
	if withinRoot("/vol00/MyPassport2/backup", "/vol00/MyPassport") {
		t.Fatal("相邻同前缀目录不能误判")
	}
}

// 挂载表解析：opts 里的 ro 要认出来，errors=remount-ro 不能误判成 ro
func TestMountROParse(t *testing.T) {
	for _, c := range []struct {
		opts string
		want bool
	}{
		{"rw,relatime", false},
		{"ro,relatime", true},
		{"rw,errors=remount-ro", false},
	} {
		ro := false
		for _, o := range strings.Split(c.opts, ",") {
			if o == "ro" {
				ro = true
			}
		}
		if ro != c.want {
			t.Fatalf("%s 期望 ro=%v，得到 %v", c.opts, c.want, ro)
		}
	}
}
