package cloudsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// newTestServer 起一个指向临时目录的桥，返回 (baseURL, driver)。
func newTestServer(t *testing.T) (string, *LocalFS) {
	t.Helper()
	drv, err := NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Drivers: func(string) (Driver, error) { return drv, nil }}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts.URL, drv
}

func do(t *testing.T, method, url string, body []byte, hdr map[string]string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// 建库后五个目录都要出现，且重复建库不报错（幂等）。
func TestCreateRepo(t *testing.T) {
	base, _ := newTestServer(t)
	for i := 0; i < 2; i++ {
		resp := do(t, http.MethodPost, base+"/r1/?create=true", nil, nil)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("第 %d 次建库返回 %d", i+1, resp.StatusCode)
		}
	}
	for _, d := range RepoDirs {
		resp := do(t, http.MethodGet, base+"/r1/"+d+"/", nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("目录 %s 不存在: %d", d, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

// config 是单文件，不能当目录处理；HEAD 必须带 Content-Length。
func TestConfigRoundTrip(t *testing.T) {
	base, _ := newTestServer(t)
	do(t, http.MethodPost, base+"/r1/?create=true", nil, nil).Body.Close()

	resp := do(t, http.MethodHead, base+"/r1/config", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("还没写 config，HEAD 应该 404，实际 %d", resp.StatusCode)
	}

	content := []byte(`{"version":2,"id":"abc"}`)
	resp = do(t, http.MethodPost, base+"/r1/config", content, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("写 config 返回 %d", resp.StatusCode)
	}

	resp = do(t, http.MethodHead, base+"/r1/config", nil, nil)
	resp.Body.Close()
	if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(content)) {
		t.Fatalf("HEAD config 的 Content-Length = %q，期望 %d", got, len(content))
	}

	resp = do(t, http.MethodGet, base+"/r1/config", nil, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, content) {
		t.Fatalf("读回的 config 不一致: %q", got)
	}
}

// 关键回归：restic 的 openReader 会校验 206 响应
// resp.ContentLength == 请求区间长度，不等就报 416 partial out of bounds read。
// 所以这里必须验 Content-Length 精确等于区间长度，而不是整个文件大小。
func TestRangeReadHasExactContentLength(t *testing.T) {
	base, drv := newTestServer(t)
	do(t, http.MethodPost, base+"/r1/?create=true", nil, nil).Body.Close()

	payload := bytes.Repeat([]byte("0123456789"), 100) // 1000 字节
	if err := drv.Put(context.Background(), "data/pack1", bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatal(err)
	}

	resp := do(t, http.MethodGet, base+"/r1/data/pack1", nil, map[string]string{
		"Range":  "bytes=100-199",
		"Accept": ctV2,
	})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("应该 206，实际 %d", resp.StatusCode)
	}
	if resp.ContentLength != 100 {
		t.Fatalf("ContentLength = %d，期望 100（restic 会因此报 416）", resp.ContentLength)
	}
	if !bytes.Equal(body, payload[100:200]) {
		t.Fatalf("区间内容不对")
	}
	if cr := resp.Header.Get("Content-Range"); cr != "bytes 100-199/1000" {
		t.Fatalf("Content-Range = %q", cr)
	}
}

// 请求区间超出文件末尾时，按 HTTP 规范截断，且 Content-Length 要跟着截断后的长度走。
func TestRangeBeyondEOF(t *testing.T) {
	base, drv := newTestServer(t)
	do(t, http.MethodPost, base+"/r1/?create=true", nil, nil).Body.Close()
	_ = drv.Put(context.Background(), "data/p", strings.NewReader("0123456789"), 10)

	resp := do(t, http.MethodGet, base+"/r1/data/p", nil, map[string]string{"Range": "bytes=5-999"})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || resp.ContentLength != 5 {
		t.Fatalf("状态 %d ContentLength %d，期望 206 / 5", resp.StatusCode, resp.ContentLength)
	}
	if string(body) != "56789" {
		t.Fatalf("内容 %q", body)
	}
}

// v1 只回名字数组，v2 回 {name,size}；这是 restic 选择解析方式的依据。
func TestListVersions(t *testing.T) {
	base, drv := newTestServer(t)
	do(t, http.MethodPost, base+"/r1/?create=true", nil, nil).Body.Close()
	_ = drv.Put(context.Background(), "data/aaa", strings.NewReader("x"), 1)
	_ = drv.Put(context.Background(), "data/bbb", strings.NewReader("yy"), 2)

	resp := do(t, http.MethodGet, base+"/r1/data/", nil, nil)
	if got := resp.Header.Get("Content-Type"); got != ctV1 {
		t.Fatalf("v1 Content-Type = %q", got)
	}
	var v1 []string
	_ = json.NewDecoder(resp.Body).Decode(&v1)
	resp.Body.Close()
	if len(v1) != 2 {
		t.Fatalf("v1 列表长度 %d", len(v1))
	}

	resp = do(t, http.MethodGet, base+"/r1/data/", nil, map[string]string{"Accept": ctV2})
	if got := resp.Header.Get("Content-Type"); got != ctV2 {
		t.Fatalf("v2 Content-Type = %q", got)
	}
	var v2 []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&v2)
	resp.Body.Close()
	if len(v2) != 2 || v2[0].Size+v2[1].Size != 3 {
		t.Fatalf("v2 列表不对: %+v", v2)
	}
}

// 对象路径形如 keys/<hex>，含一个斜杠。曾经因为「含斜杠就当目录」导致
// POST 一律 405，restic init 卡在无限重试里。
func TestPostObjectWithSlashInName(t *testing.T) {
	base, _ := newTestServer(t)
	do(t, http.MethodPost, base+"/r1/?create=true", nil, nil).Body.Close()

	key := "2c439fe4dee5e00ffb05c21fd674f67e06b7b055ba7a69f164f8bbd78aa691b5"
	resp := do(t, http.MethodPost, base+"/r1/keys/"+key, []byte("keydata"), nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("POST keys/<name> 返回 %d，期望 200", resp.StatusCode)
	}

	resp = do(t, http.MethodGet, base+"/r1/keys/"+key, nil, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "keydata" {
		t.Fatalf("读回 %q", got)
	}
}

// 覆盖写：restic 会用同名再次 POST config / lock。
func TestOverwrite(t *testing.T) {
	base, _ := newTestServer(t)
	do(t, http.MethodPost, base+"/r1/?create=true", nil, nil).Body.Close()
	for _, s := range []string{"first", "second-longer"} {
		resp := do(t, http.MethodPost, base+"/r1/config", []byte(s), nil)
		resp.Body.Close()
	}
	resp := do(t, http.MethodGet, base+"/r1/config", nil, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "second-longer" {
		t.Fatalf("覆盖写失败: %q", got)
	}
}

// 删除不存在的对象要当成功：prune 会重试删除，返回 404 会让整个 prune 失败。
func TestDeleteMissingIsOK(t *testing.T) {
	base, _ := newTestServer(t)
	do(t, http.MethodPost, base+"/r1/?create=true", nil, nil).Body.Close()

	resp := do(t, http.MethodDelete, base+"/r1/data/nope", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("删不存在的对象返回 %d，期望 200", resp.StatusCode)
	}
}

// 未知仓库要 404，避免 multitenant 场景下串仓库。
func TestUnknownRepo(t *testing.T) {
	srv := &Server{Drivers: func(id string) (Driver, error) {
		if id != "r1" {
			return nil, ErrNotFound
		}
		d, _ := NewLocalFS(t.TempDir())
		return d, nil
	}}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := do(t, http.MethodGet, ts.URL+"/other/data/", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("未知仓库返回 %d，期望 404", resp.StatusCode)
	}
}
