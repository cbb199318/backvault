// Package cloudsvc 是「网盘直连」的接入层。
//
// 设计要点：restic 的 REST 后端协议只有 10 个端点，本质上是
// 「列目录 / 读 / 写 / 删 / 探测存在」五个原语。任何能提供这五个原语的存储
// （本地目录、115、夸克、天翼、WebDAV……）都可以接进来，restic 侧零改动。
//
//	UI 扫码 → 各家 driver（登录态、token 刷新、分页、分片）
//	              ↓  五个原语
//	         restbridge（把原语按 restic REST 协议暴露出去）
//	              ↓  unix socket
//	         restic -r rest:http+unix:///path/bridge.sock:/<repoID>/
//
// 这样不再需要 rclone，也不需要 OpenList 或任何 FUSE 挂载。
package cloudsvc

import (
	"context"
	"errors"
	"io"
)

// 仓库内的固定目录，与 restic 的布局一致。
var RepoDirs = []string{"data", "keys", "locks", "snapshots", "index"}

// 常见错误。driver 应尽量把上游错误映射到这几类，
// 好让 restbridge 决定返回 404 / 401 / 5xx，也让上层能给出可操作的提示。
var (
	ErrNotFound   = errors.New("cloudsvc: 对象不存在")
	ErrAuth       = errors.New("cloudsvc: 授权失效，需要重新登录")
	ErrRateLimit  = errors.New("cloudsvc: 被限流")
	ErrNotSupport = errors.New("cloudsvc: 该存储不支持此操作")
)

// Entry 是目录项或文件。IsDir 用于 List 时区分。
type Entry struct {
	Name  string
	Size  int64
	IsDir bool
}

// Driver 是各家存储必须实现的五个原语。
//
// 实现约定：
//   - path 一律用 / 分隔，相对仓库根，例如 "data/ab12…"、"config"
//   - path 里不会出现 ".." 或绝对路径，调用方已校验
//   - Put 必须保证「要么完整写入，要么失败」，不允许留下半截文件
//     （网盘应先传到临时名再改名，或依赖分片上传的原子提交）
//   - Put 对已存在的同名对象是覆盖语义，restic 依赖这一点写 config 和 lock
//   - Open 的 off=0、length=-1 表示整份读取；网盘应把 length 映射到 Range 请求，
//     否则读 pack 头部会变成整包下载
type Driver interface {
	// List 返回 dir 下的直接子项，不递归。dir 为空表示仓库根。
	List(ctx context.Context, dir string) ([]Entry, error)
	// Stat 返回单个对象的信息；不存在时返回 ErrNotFound。
	Stat(ctx context.Context, path string) (Entry, error)
	// Open 读取对象的一段。length < 0 表示读到结尾；off < 0 表示「最后 |off| 字节」。
	// 第二个返回值是对象总大小，用来填 206 的 Content-Range——
	// 让 driver 一次请求就给出大小，避免网盘上 Range 读变成「Stat + Get」两次往返。
	Open(ctx context.Context, path string, off, length int64) (io.ReadCloser, int64, error)
	// Put 写入对象，size < 0 表示长度未知。
	Put(ctx context.Context, path string, r io.Reader, size int64) error
	// Delete 删除对象；不存在时返回 ErrNotFound。
	Delete(ctx context.Context, path string) error
	// MkRepo 初始化仓库目录结构，已存在时也应成功（幂等）。
	MkRepo(ctx context.Context) error
	// DeleteRepo 删除整个仓库，不支持时返回 ErrNotSupport。
	DeleteRepo(ctx context.Context) error
	// Cap 返回能力描述，用于 UI 提示和上层选择策略。
	Cap() Capabilities
}

// Capabilities 描述 driver 的能力差异，避免上层靠类型断言猜。
type Capabilities struct {
	// Kind 是驱动标识：localfs / 115 / quark / tianyi / webdav …
	Kind string
	// Range 支持按字节区间读取。不支持时 ReadPack 会退化为整份下载。
	Range bool
	// AtomicPut 支持原子覆盖写。不支持时 restbridge 会拒绝写已存在对象，
	// 避免半截文件破坏仓库。
	AtomicPut bool
	// MaxObjectSize 单文件上限（字节），0 表示未知。
	MaxObjectSize int64
	// RateLimit 每秒请求数上限，0 表示未知。restbridge 据此限制并发。
	RateLimit int
}
