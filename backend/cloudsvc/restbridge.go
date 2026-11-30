package cloudsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// REST 后端的 API 版本协商头，见 restic 文档「REST Backend」。
const (
	ctV1 = "application/vnd.x.restic.rest.v1"
	ctV2 = "application/vnd.x.restic.rest.v2"
)

// Server 把 Driver 按 restic 的 REST 后端协议暴露出去。
//
// 挂到 unix socket 上后，restic 这样用：
//
//	restic -r rest:http+unix:///run/backvault/bridge.sock:/<repoID>/ snapshots
//
// 路径第一段是仓库 ID，由 Drivers 回调解析；其余部分才是仓库内路径。
// 因此一个 socket 可以同时服务多个仓库（多个网盘、多个账号）。
type Server struct {
	// Drivers 按仓库 ID 返回对应驱动。找不到时返回错误，桥上回 404。
	Drivers func(repoID string) (Driver, error)
	// Concurrency 限制同时打到 driver 的请求数。网盘有限流，建议 2~4；
	// restic 默认会开 5 个连接。<=0 时取 5。
	Concurrency int
	// ListTTL 是目录列表的缓存时长。网盘列一次 data/ 可能要几十个请求，
	// 缓存能显著减少备份前置开销；写操作会立即失效对应目录。
	ListTTL time.Duration
	// Debug 打开后打印每个请求，排查协议问题时用。
	Debug bool

	sem   chan struct{}
	cache *listCache
	once  sync.Once
}

func (s *Server) init() {
	s.once.Do(func() {
		n := s.Concurrency
		if n <= 0 {
			n = 5
		}
		s.sem = make(chan struct{}, n)
		ttl := s.ListTTL
		if ttl <= 0 {
			ttl = 30 * time.Second
		}
		s.cache = newListCache(ttl)
	})
}

// Handler 返回可直接交给 http.Serve 的处理器。
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.init()
	rec := &statusRecorder{ResponseWriter: w, code: 200}
	w = rec
	if s.Debug {
		defer func() {
			log.Printf("bridge: %s %s → %d (%d B)",
				r.Method, r.URL.RequestURI(), rec.code, rec.written)
		}()
	}
	defer r.Body.Close()

	repoID, rest, err := splitRepoPath(r.URL.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	drv, err := s.Drivers(repoID)
	if err != nil {
		http.Error(w, "未知仓库: "+err.Error(), http.StatusNotFound)
		return
	}

	// 限流：拿不到槽位说明并发超了，restic 会重试
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-r.Context().Done():
		http.Error(w, "客户端取消", http.StatusRequestTimeout)
		return
	default:
		// 不阻塞等待，直接 429 让 restic 退避，避免请求堆积
		http.Error(w, "并发过高", http.StatusTooManyRequests)
		return
	}

	ctx := r.Context()
	switch {
	case rest == "" || rest == "/":
		s.handleRepoRoot(w, r, ctx, drv)
	case rest == "/config":
		s.handleConfig(w, r, ctx, drv)
	default:
		s.handleObject(w, r, ctx, drv, rest)
	}
}

// splitRepoPath 把 /<repoID>/data/xxx 拆成 ("repoID", "/data/xxx")。
func splitRepoPath(p string) (repoID, rest string, err error) {
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return "", "", errors.New("缺少仓库标识")
	}
	if i := strings.IndexByte(p, '/'); i >= 0 {
		return p[:i], "/" + p[i+1:], nil
	}
	return p, "", nil
}

// handleRepoRoot 处理 POST ?create=true（建库）和 DELETE（删库）。
func (s *Server) handleRepoRoot(w http.ResponseWriter, r *http.Request, ctx context.Context, drv Driver) {
	switch r.Method {
	case http.MethodPost:
		if r.URL.Query().Get("create") != "true" {
			http.Error(w, "只支持 create=true", http.StatusBadRequest)
			return
		}
		if err := drv.MkRepo(ctx); err != nil {
			writeErr(w, err)
			return
		}
		s.cache.invalidateAll()
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		if err := drv.DeleteRepo(ctx); err != nil {
			if errors.Is(err, ErrNotSupport) {
				http.Error(w, "服务端不支持删除仓库", http.StatusNotImplemented)
				return
			}
			writeErr(w, err)
			return
		}
		s.cache.invalidateAll()
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		// 少数客户端会列仓库根；给出顶层目录即可，不属于协议必需项
		w.Header().Set("Content-Type", ctV1)
		_ = json.NewEncoder(w).Encode(RepoDirs)
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost, http.MethodDelete)
	}
}

// handleConfig 处理 config 这一个特例：它不是目录列表，是单个文件。
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request, ctx context.Context, drv Driver) {
	switch r.Method {
	case http.MethodHead:
		e, err := drv.Stat(ctx, "config")
		if err != nil {
			writeErr(w, err)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(e.Size, 10))
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		readObject(w, r, ctx, drv, "config")
	case http.MethodPost:
		if err := drv.Put(ctx, "config", r.Body, r.ContentLength); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		methodNotAllowed(w, http.MethodHead, http.MethodGet, http.MethodPost)
	}
}

// handleObject 处理 /{type}/ 列表与 /{type}/{name} 的读写删。
func (s *Server) handleObject(w http.ResponseWriter, r *http.Request, ctx context.Context, drv Driver, rest string) {
	rel := strings.TrimPrefix(rest, "/")
	// 只有末尾带斜杠才是目录请求。restic 的对象路径本身就是「type/name」，
	// 里面必然有一个斜杠，不能因为含斜杠就当成目录（否则 POST keys/xxx 会 405）。
	if rel == "" || strings.HasSuffix(rel, "/") {
		dir := strings.TrimSuffix(rel, "/")
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		s.listDir(w, r, ctx, drv, dir)
		return
	}

	switch r.Method {
	case http.MethodHead:
		e, err := drv.Stat(ctx, rel)
		if err != nil {
			writeErr(w, err)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(e.Size, 10))
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		readObject(w, r, ctx, drv, rel)
	case http.MethodPost:
		if err := drv.Put(ctx, rel, r.Body, r.ContentLength); err != nil {
			writeErr(w, err)
			return
		}
		s.cache.invalidate(parentOf(rel))
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		if err := drv.Delete(ctx, rel); err != nil {
			// 删除不存在的对象按成功处理：restic 的 prune 会重试删除，
			// 返回 404 会让整个 prune 失败，而结果其实已经达成
			if errors.Is(err, ErrNotFound) {
				w.WriteHeader(http.StatusOK)
				return
			}
			writeErr(w, err)
			return
		}
		s.cache.invalidate(parentOf(rel))
		w.WriteHeader(http.StatusOK)
	default:
		methodNotAllowed(w, http.MethodHead, http.MethodGet, http.MethodPost, http.MethodDelete)
	}
}

func (s *Server) listDir(w http.ResponseWriter, r *http.Request, ctx context.Context, drv Driver, dir string) {
	wantV2 := strings.Contains(r.Header.Get("Accept"), "rest.v2")

	entries, err := s.cache.get(dir, func() ([]Entry, error) {
		return drv.List(ctx, dir)
	})
	if err != nil {
		writeErr(w, err)
		return
	}

	if wantV2 {
		type itemV2 struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		}
		out := make([]itemV2, 0, len(entries))
		for _, e := range entries {
			if e.IsDir {
				continue
			}
			out = append(out, itemV2{Name: e.Name, Size: e.Size})
		}
		w.Header().Set("Content-Type", ctV2)
		_ = json.NewEncoder(w).Encode(out)
		return
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		names = append(names, e.Name)
	}
	w.Header().Set("Content-Type", ctV1)
	_ = json.NewEncoder(w).Encode(names)
}

// readObject 读单文件，支持 Range。restic 读 pack 头部时只取前几百字节，
// 走 Range 能省掉整包下载。
func readObject(w http.ResponseWriter, r *http.Request, ctx context.Context, drv Driver, path string) {
	off, length, partial, err := parseRange(r.Header.Get("Range"))
	if err != nil {
		log.Printf("bridge: Range 解析失败 %q → %v", r.Header.Get("Range"), err)
		w.Header().Set("Content-Range", "bytes */*")
		http.Error(w, "Range 不合法", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	rc, total, err := drv.Open(ctx, path, off, length)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	if partial {
		// off 为负是「最后 N 字节」，换算成真实起点
		start := off
		if start < 0 {
			start = total + start
			if start < 0 {
				start = 0
			}
		}
		end := total - 1
		if length >= 0 {
			end = start + length - 1
			if end >= total {
				end = total - 1
			}
		}
		n := end - start + 1
		if n < 0 {
			n = 0
		}
		// 必须显式给 Content-Length：restic 会校验
		// resp.ContentLength == 请求的区间长度，否则报 416「partial out of bounds read」。
		// 不设的话 Go 会退化成 chunked，ContentLength 变成 -1，必然失败。
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusPartialContent)
		if _, err := io.Copy(w, io.LimitReader(rc, n)); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("bridge: 写响应失败 %s: %v", path, err)
		}
		return
	}

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, io.LimitReader(rc, total)); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("bridge: 写响应失败 %s: %v", path, err)
	}
}

// parseRange 解析单区间 Range 头。不支持多区间——restic 不会发。
func parseRange(h string) (off, length int64, partial bool, err error) {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0, -1, false, nil
	}
	if !strings.HasPrefix(h, "bytes=") {
		return 0, -1, false, fmt.Errorf("不支持的 Range: %s", h)
	}
	spec := strings.TrimPrefix(h, "bytes=")
	if strings.Contains(spec, ",") {
		return 0, -1, false, fmt.Errorf("不支持多区间: %s", h)
	}
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, -1, false, fmt.Errorf("Range 缺少 -: %s", h)
	}
	a, b := strings.TrimSpace(spec[:dash]), strings.TrimSpace(spec[dash+1:])
	if a == "" {
		// bytes=-512：最后 512 字节
		n, perr := strconv.ParseInt(b, 10, 64)
		if perr != nil || n <= 0 {
			return 0, -1, false, fmt.Errorf("Range 不合法: %s", h)
		}
		return -n, -1, true, nil // 负偏移交给 driver 处理，见下方的约定
	}
	start, perr := strconv.ParseInt(a, 10, 64)
	if perr != nil || start < 0 {
		return 0, -1, false, fmt.Errorf("Range 起点不合法: %s", h)
	}
	if b == "" {
		return start, -1, true, nil
	}
	end, perr := strconv.ParseInt(b, 10, 64)
	if perr != nil || end < start {
		return 0, -1, false, fmt.Errorf("Range 终点不合法: %s", h)
	}
	return start, end - start + 1, true, nil
}

func parentOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

func writeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, ErrAuth):
		http.Error(w, err.Error(), http.StatusUnauthorized)
	case errors.Is(err, ErrRateLimit):
		w.Header().Set("Retry-After", "5")
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	case errors.Is(err, ErrNotSupport):
		http.Error(w, err.Error(), http.StatusNotImplemented)
	case errors.Is(err, context.Canceled):
		http.Error(w, "客户端取消", http.StatusRequestTimeout)
	default:
		log.Printf("bridge: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func methodNotAllowed(w http.ResponseWriter, allow ...string) {
	w.Header().Set("Allow", strings.Join(allow, ", "))
	http.Error(w, "方法不支持", http.StatusMethodNotAllowed)
}

// statusRecorder 只为 Debug 模式记录响应码与写出字节数，
// 排查「客户端明明收到了响应却在重试」这类问题时必需。
type statusRecorder struct {
	http.ResponseWriter
	code    int
	written int64
}

func (s *statusRecorder) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	n, err := s.ResponseWriter.Write(b)
	s.written += int64(n)
	return n, err
}

// listCache 缓存目录列表。网盘列一次 data/ 可能要几十次分页请求，
// 而 restic 一次备份会列好几遍，缓存能把它从分钟级降回秒级。
type listCache struct {
	ttl  time.Duration
	mu   sync.Mutex
	data map[string]cacheItem
}

type cacheItem struct {
	entries []Entry
	at      time.Time
}

func newListCache(ttl time.Duration) *listCache {
	return &listCache{ttl: ttl, data: make(map[string]cacheItem)}
}

func (c *listCache) get(dir string, load func() ([]Entry, error)) ([]Entry, error) {
	c.mu.Lock()
	if it, ok := c.data[dir]; ok && time.Since(it.at) < c.ttl {
		c.mu.Unlock()
		return it.entries, nil
	}
	c.mu.Unlock()

	entries, err := load()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.data[dir] = cacheItem{entries: entries, at: time.Now()}
	c.mu.Unlock()
	return entries, nil
}

func (c *listCache) invalidate(dir string) {
	c.mu.Lock()
	delete(c.data, dir)
	c.mu.Unlock()
}

func (c *listCache) invalidateAll() {
	c.mu.Lock()
	c.data = make(map[string]cacheItem)
	c.mu.Unlock()
}
