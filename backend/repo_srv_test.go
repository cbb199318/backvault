package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSrvSubOf(t *testing.T) {
	cases := []struct{ uri, cloud, want string }{
		{"/tmp/x", "sftp", "/tmp/x"},
		{"tmp/x", "sftp", "tmp/x"},
		{"rclone:srv-1:/tmp/x", "sftp", "/tmp/x"},
		{"media/backup", "smb", "media/backup"},
		{"rclone:srv-1:media/backup", "smb", "media/backup"},
		{"rclone:wd-1:nas/video", "webdav", "nas/video"},
		{"rclone:srv-1:", "sftp", ""},
	}
	for _, c := range cases {
		if got := srvSubOf(c.uri, c.cloud); got != c.want {
			t.Fatalf("srvSubOf(%q,%q)=%q，期望 %q", c.uri, c.cloud, got, c.want)
		}
	}
}

func TestSrvNormHost(t *testing.T) {
	cases := map[string]string{
		"smb://192.168.1.2/share": "192.168.1.2",
		" sftp://nas.lan:2222/ ":  "nas.lan",
		"192.168.1.2:445":         "192.168.1.2",
		"nas.lan":                 "nas.lan",
	}
	for in, want := range cases {
		if got := srvNormHost(in); got != want {
			t.Fatalf("srvNormHost(%q)=%q，期望 %q", in, got, want)
		}
	}
}

func TestSrvKVsValidation(t *testing.T) {
	if _, _, err := srvKVs(&Repo{Cloud: "smb"}, false); err == nil {
		t.Fatal("缺 host 应当报错")
	}
	if _, _, err := srvKVs(&Repo{Cloud: "sftp", SrvHost: "h", SrvUser: "u"}, false); err == nil {
		t.Fatal("SFTP 既无密码又无密钥应当报错")
	}
	if _, _, err := srvKVs(&Repo{Cloud: "sftp", SrvHost: "h", SrvUser: "u", SrvKeyFile: "/nope/id"}, false); err == nil {
		t.Fatal("私钥文件不存在应当报错")
	}
}

func TestSrvKVsSmbSection(t *testing.T) {
	remote, kvs, err := srvKVs(&Repo{Cloud: "smb", SrvHost: "192.168.1.9", SrvUser: "u"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(remote, "srv-") {
		t.Fatalf("远端名应当带 srv- 前缀，得到 %q", remote)
	}
	m := map[string]string{}
	for _, kv := range kvs {
		m[kv[0]] = kv[1]
	}
	if m["type"] != "smb" || m["host"] != "192.168.1.9" || m["port"] != "445" {
		t.Fatalf("SMB 段落不对：%+v", m)
	}
}

func TestSrvKVsSftpSectionWithKey(t *testing.T) {
	key := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, kvs, err := srvKVs(&Repo{Cloud: "sftp", SrvHost: "h", SrvUser: "u", SrvKeyFile: key}, false)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, kv := range kvs {
		m[kv[0]] = kv[1]
	}
	if m["type"] != "sftp" || m["port"] != "22" || m["key_file"] != key {
		t.Fatalf("SFTP 段落不对：%+v", m)
	}
	if m["known_hosts_file"] != "none" {
		t.Fatalf("应当把主机密钥校验静音，得到 %q", m["known_hosts_file"])
	}
}

func TestCleanRcloneErr(t *testing.T) {
	in := "2026/11/30 16:12:15 ERROR : error listing: couldn't connect SMB: bad logon\n" +
		"2026/11/30 16:12:15 NOTICE: Failed to lsd with 2 errors\n"
	got := cleanRcloneErr(in)
	if strings.Contains(got, "2026/11/30") || strings.Contains(got, "ERROR :") {
		t.Fatalf("时间戳与级别前缀应当被剥掉：%q", got)
	}
	if !strings.Contains(got, "bad logon") {
		t.Fatalf("关键信息丢了：%q", got)
	}
	if h := srvHint(got); !strings.HasPrefix(h, "账号或密码不对") {
		t.Fatalf("应当认出是认证问题：%q", h)
	}
}
