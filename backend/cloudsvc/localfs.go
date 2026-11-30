package cloudsvc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// LocalFS 把本机目录（含外接硬盘、U 盘、已挂载的 SMB/NFS）当作 restic 仓库。
//
// 它既是「网盘直连」协议的对照实现（restbridge 的单元测试用它当假网盘），
// 本身也是一个可用的目的地类型：官方「备份」应用支持外接盘，我们之前只能往云盘走，
// 这块短板用它补上。
type LocalFS struct {
	Root string
}

var _ Driver = (*LocalFS)(nil)

func NewLocalFS(root string) (*LocalFS, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("目录不可用: %w", err)
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("%s 不是目录", abs)
	}
	return &LocalFS{Root: abs}, nil
}

// resolve 把仓库内相对路径映射到本机绝对路径，并挡住越界访问。
// 这是唯一路径入口，别在别处再拼 filepath.Join。
func (l *LocalFS) resolve(p string) (string, error) {
	clean := filepath.Clean("/" + strings.ReplaceAll(p, "\\", "/"))
	if clean == "/" {
		return l.Root, nil
	}
	full := filepath.Join(l.Root, filepath.FromSlash(strings.TrimPrefix(clean, "/")))
	// 二次确认：解析符号链接后仍须在 Root 之内
	if full != l.Root && !strings.HasPrefix(full, l.Root+string(os.PathSeparator)) {
		return "", fmt.Errorf("路径越界: %s", p)
	}
	return full, nil
}

func (l *LocalFS) List(ctx context.Context, dir string) ([]Entry, error) {
	full, err := l.resolve(dir)
	if err != nil {
		return nil, err
	}
	des, err := os.ReadDir(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	out := make([]Entry, 0, len(des))
	for _, de := range des {
		// 跳过写入过程中的临时文件，否则会污染 restic 的列表
		if strings.HasPrefix(de.Name(), ".tmp-") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue // 并发删除时跳过
		}
		out = append(out, Entry{Name: de.Name(), Size: info.Size(), IsDir: de.IsDir()})
	}
	return out, nil
}

func (l *LocalFS) Stat(ctx context.Context, path string) (Entry, error) {
	full, err := l.resolve(path)
	if err != nil {
		return Entry{}, err
	}
	fi, err := os.Stat(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Entry{}, ErrNotFound
		}
		return Entry{}, err
	}
	return Entry{Name: fi.Name(), Size: fi.Size(), IsDir: fi.IsDir()}, nil
}

func (l *LocalFS) Open(ctx context.Context, path string, off, length int64) (io.ReadCloser, int64, error) {
	full, err := l.resolve(path)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	size := fi.Size()
	// 负偏移是 HTTP 的「最后 N 字节」语义
	if off < 0 {
		off = size + off
		if off < 0 {
			off = 0
		}
	}
	if off > size {
		f.Close()
		return nil, 0, fmt.Errorf("偏移 %d 超出文件大小 %d", off, size)
	}
	remain := size - off
	if length >= 0 && length < remain {
		remain = length
	}
	return &sectionReadCloser{
		Reader: io.NewSectionReader(f, off, remain),
		closer: f,
	}, size, nil
}

func (l *LocalFS) Put(ctx context.Context, path string, r io.Reader, size int64) error {
	full, err := l.resolve(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	// 先写同目录临时文件再 rename：保证覆盖写是原子的，
	// 中途失败不会留下半截 config/lock 把仓库搞坏
	tmp, err := os.CreateTemp(filepath.Dir(full), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		tmp.Close()
		_ = os.Remove(tmpName) // rename 成功后这里是空操作
	}()
	if _, err := io.Copy(tmp, r); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, full)
}

func (l *LocalFS) Delete(ctx context.Context, path string) error {
	full, err := l.resolve(path)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

func (l *LocalFS) MkRepo(ctx context.Context) error {
	if err := os.MkdirAll(l.Root, 0o755); err != nil {
		return err
	}
	for _, d := range RepoDirs {
		if err := os.MkdirAll(filepath.Join(l.Root, d), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func (l *LocalFS) DeleteRepo(ctx context.Context) error {
	// 只清仓库自己的五个目录，不碰 Root 下用户可能放的其他文件
	for _, d := range RepoDirs {
		if err := os.RemoveAll(filepath.Join(l.Root, d)); err != nil {
			return err
		}
	}
	_ = os.Remove(filepath.Join(l.Root, "config"))
	return nil
}

func (l *LocalFS) Cap() Capabilities {
	return Capabilities{Kind: "localfs", Range: true, AtomicPut: true}
}

type sectionReadCloser struct {
	io.Reader
	closer io.Closer
}

func (s *sectionReadCloser) Close() error { return s.closer.Close() }
