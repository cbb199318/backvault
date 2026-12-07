package main

// ---------------------------------------------------------------------------
// 网盘直连：把 cloudsvc 的 REST 桥接进主进程（路线图 E1）
//
// 应用内部用 `bridge:<repoID>` 表示「仓库在某个网盘驱动后面」，restic 那边看到的是
// 本机一个 unix socket 上的 REST 服务：
//
//	Repo.URI = "bridge:r3f9a1"
//	         ↓ resticEnv() 翻译
//	RESTIC_REPOSITORY=rest:http+unix:///tmp/bv-bridge-3f9a1c2d.sock:/r3f9a1/
//	         ↓
//	cloudsvc.Server（进程内）→ Driver（115 / 夸克 / 天翼）
//
// 为什么不用 TCP：不占端口、不暴露到局域网、天然只有本机可访问，也就不需要密码。
// 为什么不用 FUSE：挂载点残留是最糟的失败模式（用户会以为盘坏了），而 REST 桥
// 只是普通 HTTP 请求，进程退出就没了，没有需要清理的残留状态。
//
// 这个文件只做三件事：管 socket 的生命周期、维护 repoID → Driver 的映射、
// 把 bridge: 翻译成 restic 认识的地址。各家的登录态、分页、分片全在 driver 里。

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"encbackup-server/cloudsvc"
)

// bridgeScheme 是应用内部仓库地址的前缀。restic 不认识它，必须翻译后才能交给 restic。
const bridgeScheme = "bridge:"

// isBridgeRepo：这个仓库是否走进程内桥（网盘直连），而不是本地路径 / rclone。
func isBridgeRepo(repo *Repo) bool {
	return repo != nil && strings.HasPrefix(repo.URI, bridgeScheme)
}

// bridgeRepoID 取出 bridge: 后面的仓库标识。
func bridgeRepoID(repo *Repo) string {
	if !isBridgeRepo(repo) {
		return ""
	}
	return strings.TrimPrefix(repo.URI, bridgeScheme)
}

// bridgeManager 持有 socket、HTTP 服务和驱动表。
//
// 惰性启动：没有任何网盘仓库时完全不占资源，第一个 driver 注册时才监听 socket。
// 注册是并发安全的，因为备份任务可能同时开跑。
type bridgeManager struct {
	mu      sync.Mutex
	drivers map[string]cloudsvc.Driver
	ln      net.Listener
	srv     *http.Server
	sock    string
}

var bridgeMgr = &bridgeManager{drivers: make(map[string]cloudsvc.Driver)}

// bridgeSocketPath 选出 socket 路径。
//
// 必须短：AF_UNIX 的 sun_path 只有 104 字节（macOS）/ 108 字节（Linux），而飞牛上
// 的应用数据目录形如 /vol1/@appdata/量子密备/var，再加上中文按 UTF-8 算 3 字节一字，
// 直接放进去很容易超限，报错还极难懂（bind: invalid argument）。
// 放 /tmp 并带上按数据目录算出的短哈希，既够短，又能让开发机和正式环境各用各的 socket。
func bridgeSocketPath() string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(varDir()))
	return filepath.Join("/tmp", fmt.Sprintf("bv-bridge-%08x.sock", h.Sum32()))
}

// registerBridgeDriver 把一个仓库接到某个 driver 上，并按需启动 socket。
func registerBridgeDriver(repoID string, drv cloudsvc.Driver) error {
	if strings.TrimSpace(repoID) == "" {
		return errors.New("仓库标识为空")
	}
	if drv == nil {
		return errors.New("驱动为空")
	}
	if err := bridgeMgr.start(); err != nil {
		return err
	}
	bridgeMgr.mu.Lock()
	bridgeMgr.drivers[repoID] = drv
	bridgeMgr.mu.Unlock()
	return nil
}

// unregisterBridgeDriver 断开一个仓库。没有在跑的备份时调用即可。
func unregisterBridgeDriver(repoID string) {
	bridgeMgr.mu.Lock()
	delete(bridgeMgr.drivers, repoID)
	bridgeMgr.mu.Unlock()
}

// start 启动 socket（幂等）。残留的 socket 文件先删掉——上一次进程被 kill 或
// 断电时来不及清理，留着会让 Listen 报 address already in use。
func (m *bridgeManager) start() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ln != nil {
		return nil
	}
	sock := bridgeSocketPath()
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("启动网盘桥失败（%s）：%w", sock, err)
	}
	// 只有本机当前用户能连；备份进程和本进程是同一个用户
	_ = os.Chmod(sock, 0o600)

	srv := &cloudsvc.Server{
		Drivers: func(repoID string) (cloudsvc.Driver, error) {
			m.mu.Lock()
			drv, ok := m.drivers[repoID]
			m.mu.Unlock()
			if !ok {
				return nil, fmt.Errorf("未知网盘仓库 %q", repoID)
			}
			return drv, nil
		},
		Concurrency: 3, // 网盘有限流，比 restic 默认的 5 个连接更保守
		ListTTL:     30 * time.Second,
	}
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 30 * time.Second}

	m.ln = ln
	m.srv = hs
	m.sock = sock
	go func() {
		_ = hs.Serve(ln) // 关闭时返回 ErrServerClosed，属正常
	}()
	return nil
}

// close 停掉桥并删除 socket 文件。应用退出时调用。
func (m *bridgeManager) close() {
	m.mu.Lock()
	hs, ln, sock := m.srv, m.ln, m.sock
	m.srv, m.ln, m.sock = nil, nil, ""
	m.mu.Unlock()
	if hs != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = hs.Shutdown(ctx)
	}
	if ln != nil {
		_ = ln.Close()
	}
	if sock != "" {
		_ = os.Remove(sock)
	}
}

// sockPath 返回当前 socket 路径，未启动时返回空串（供日志排查）。
func (m *bridgeManager) sockPath() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sock
}

// repoResticURI 把仓库地址翻译成 restic 能直接用的形式。
//
// 这是全应用唯一的翻译点：resticEnv 里 RESTIC_REPOSITORY 只从这里取，
// 所以新增一种后端只需要在这一处加分支，不会漏掉某条命令。
// 本地路径与 rclone: 原样返回，行为与直连之前完全一致。
func repoResticURI(repo *Repo) string {
	if repo == nil {
		return ""
	}
	if !isBridgeRepo(repo) {
		return repo.URI
	}
	id := bridgeRepoID(repo)
	sock := bridgeMgr.sockPath()
	if sock == "" {
		// 没注册过 driver 就来取地址，说明上层漏了注册。
		// 返回原值也没用（restic 会报 unknown backend），不如让错误显式暴露。
		return repo.URI
	}
	return "rest:http+unix://" + sock + ":/" + id + "/"
}
