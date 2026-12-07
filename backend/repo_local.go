package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ---------------------------------------------------------------------------
// 本机 / 外接硬盘作为备份目的地
//
// restic 原生带 local 后端，仓库 URI 就是一个绝对路径，不需要 rclone 中转，
// 也不产生任何网络开销。这是 3-2-1 策略里的「本地第二份」，也是唯一一种
// 「把硬盘拔下来插到别的机器上，restic -r /mnt/xxx 就能直接打开」的形态。
//
// 这里只负责三件事：路径合法、真的能写、别建在会挂死的挂载点上。
// ---------------------------------------------------------------------------

// localDenyPrefixes：绝对不该放备份仓库的系统位置
var localDenyPrefixes = []string{"/proc", "/sys", "/dev", "/run"}

// localCheck：一次目的地体检的结果，直接回给前端
type localCheck struct {
	Path      string `json:"path"`
	Exists    bool   `json:"exists"`
	IsDir     bool   `json:"is_dir"`
	Writable  bool   `json:"writable"`
	IsRepo    bool   `json:"is_repo"`    // 该目录里已经有 restic 仓库
	FreeBytes int64  `json:"free_bytes"` // 所在文件系统剩余空间
	FuseMount string `json:"fuse_mount,omitempty"`
	FuseType  string `json:"fuse_type,omitempty"`
	Err       string `json:"err,omitempty"`
	// FixCmd：Err 里那条能直接执行的修法命令（chown / remount / ntfsfix），界面上一键复制。
	// 为空表示这个问题没法靠一条命令解决（比如别人的旧仓库，首选是删掉重建）。
	FixCmd string `json:"fix_cmd,omitempty"`
}

// unescapeMount 处理 /proc/self/mounts 里的八进制转义（空格 \040 等）
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := parseOctal3(s[i+1 : i+4]); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseOctal3(s string) (int, error) {
	v := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '7' {
			return 0, fmt.Errorf("不是八进制")
		}
		v = v*8 + int(s[i]-'0')
	}
	return v, nil
}

// mountEntry 一条挂载记录
type mountEntry struct {
	Point  string
	FSType string
	Device string
	RO     bool // 挂载参数里带 ro：这块盘当前是只读的
}

// readMounts 读一次挂载表（目录列表要判很多条，不能每条都读一遍文件）
func readMounts() []mountEntry {
	data, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return nil
	}
	out := make([]mountEntry, 0, 32)
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		ro := false
		if len(f) >= 4 {
			// opts 形如 rw,relatime,uid=1000；按逗号切分后整体比较，避免把 errors=remount-ro 误判
			for _, o := range strings.Split(f[3], ",") {
				if o == "ro" {
					ro = true
					break
				}
			}
		}
		out = append(out, mountEntry{Point: unescapeMount(f[1]), FSType: f[2], Device: unescapeMount(f[0]), RO: ro})
	}
	return out
}

// mountFor：路径落在哪个挂载点上（取最长前缀匹配）
func mountFor(table []mountEntry, p string) (mountEntry, bool) {
	var best mountEntry
	found := false
	for _, m := range table {
		if !withinRoot(p, m.Point) {
			continue
		}
		if !found || len(m.Point) > len(best.Point) {
			best, found = m, true
		}
	}
	return best, found
}

// fuseIn：在给定的挂载表里找路径所属的挂载点；是 FUSE 就返回它
func fuseIn(table []mountEntry, p string) (mount, fstype string) {
	best := -1
	for _, m := range table {
		if !withinRoot(p, m.Point) {
			continue
		}
		if len(m.Point) > best {
			best = len(m.Point)
			mount, fstype = m.Point, m.FSType
		}
	}
	if strings.HasPrefix(fstype, "fuse") {
		return mount, fstype
	}
	return "", ""
}

// fuseMountOf：判断路径是否落在 FUSE 挂载（云盘挂载点）上，返回挂载点与文件系统类型。
//
// 为什么单独判：restic 直接往 FUSE 挂载的云盘里写仓库，遇到锁文件与随机写会挂死
// （OpenList / 115 那套已知坑）。这种路径只能当「备份源」，不能当「仓库目标」。
func fuseMountOf(p string) (mount, fstype string) {
	return fuseIn(readMounts(), p)
}

// nearestExistingDir：目标目录可能还没创建，往上找到第一个存在的目录
func nearestExistingDir(p string) string {
	dir := p
	for {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "/"
		}
		dir = parent
	}
}

// freeBytes：所在文件系统的剩余空间（Bavail × Bsize，跨平台都成立）
func freeBytes(p string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(p, &st); err != nil {
		return 0
	}
	return int64(float64(st.Bavail) * float64(st.Bsize))
}

// probeWritable：真的写一个临时文件再删掉。只 stat 权限位不可靠
// （ACL、只读挂载、配额满都能骗过 mode 检查）。
func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".bv-write-test-")
	if err != nil {
		return err
	}
	name := f.Name()
	_, werr := f.Write([]byte("ok"))
	cerr := f.Close()
	_ = os.Remove(name)
	if werr != nil {
		return werr
	}
	return cerr
}

// isResticRepo：目录里是否已有 restic 仓库（config 文件 + data 目录）
func isResticRepo(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "config")); err != nil {
		return false
	}
	fi, err := os.Stat(filepath.Join(dir, "data"))
	return err == nil && fi.IsDir()
}

// checkLocalRepo：目的地体检。不创建任何东西，只回答「能不能在这儿建仓库」。
func checkLocalRepo(p string) localCheck {
	out := localCheck{}
	p = strings.TrimSpace(p)
	if p == "" {
		out.Err = "路径不能为空"
		return out
	}
	if !filepath.IsAbs(p) {
		out.Err = "请填绝对路径，例如 /vol1/1000/backup"
		return out
	}
	if strings.Contains(p, "\x00") {
		out.Err = "路径包含非法字符"
		return out
	}
	clean := filepath.Clean(p)
	out.Path = clean

	for _, deny := range localDenyPrefixes {
		if withinRoot(clean, deny) {
			out.Err = "这个位置是系统目录，不能存放备份仓库：" + deny
			return out
		}
	}

	// 云盘挂载点：能读不能写仓库
	if mp, ft := fuseMountOf(clean); mp != "" {
		out.FuseMount, out.FuseType = mp, ft
		out.Err = "这里是云存储挂载点（" + mp + "），restic 直接写会卡死；只能作为备份来源"
		return out
	}

	if fi, err := os.Stat(clean); err == nil {
		out.Exists = true
		out.IsDir = fi.IsDir()
		if !out.IsDir {
			out.Err = "这个路径不是目录"
			return out
		}
		out.IsRepo = isResticRepo(clean)
		if err := probeWritable(clean); err != nil {
			// 目录里已经有一个仓库、但当前账号写不进去：这是「别人的仓库」，不是普通权限问题。
			// 最典型是把别的 NAS 的盘拔过来直接插上，仓库连同 locks/ 一起来了，属主还是原机器账号。
			if out.IsRepo {
				out.Err = foreignRepoHint(clean)
			} else {
				out.Err = writeErrHint(clean, err)
				out.FixCmd = writeFixCmd(clean, err)
			}
			return out
		}
		out.Writable = true
	} else if !os.IsNotExist(err) {
		out.Err = "无法访问该路径：" + err.Error()
		return out
	} else {
		// 目录还不存在：看最近的已存在父目录能不能写
		parent := nearestExistingDir(clean)
		if err := probeWritable(parent); err != nil {
			out.Err = "上级目录不可写（" + parent + "）：" + strings.TrimPrefix(writeErrHint(parent, err), "目录不可写：")
			out.FixCmd = writeFixCmd(parent, err)
			return out
		}
		out.Writable = true
	}
	out.FreeBytes = freeBytes(nearestExistingDir(clean))
	return out
}

// prepareLocalRepo：校验 + 建目录 + 再确认可写，返回最终路径。
// 只给管理员（或本机直连）用；普通用户被限制在自己的可见范围内。
func prepareLocalRepo(r *http.Request, p string) (string, localCheck, error) {
	chk := checkLocalRepo(p)
	if chk.Err != "" {
		return "", chk, fmt.Errorf("%s", chk.Err)
	}
	sc := newScope(r)
	// 外接盘是「插在机器上的物理设备」，不属于任何账号的家目录，也没有按账号分目录，
	// 所以普通用户建库时不适用「只能建在自己家目录里」这条限制（否则插盘等于白插）。
	if restricted(sc.ID) && !isExternalPath(chk.Path) {
		inside := false
		for _, root := range sc.Roots {
			if withinRoot(chk.Path, root) {
				inside = true
				break
			}
		}
		if !inside {
			return "", chk, fmt.Errorf("普通用户只能把仓库建在自己的目录里（%s），或改选外接存储", strings.Join(sc.Display, "、"))
		}
	}
	if err := os.MkdirAll(chk.Path, 0o700); err != nil {
		return "", chk, fmt.Errorf("创建目录失败：%v", err)
	}
	if err := probeWritable(chk.Path); err != nil {
		return "", chk, fmt.Errorf("%s", writeErrHint(chk.Path, err))
	}
	chk.Exists, chk.IsDir, chk.Writable = true, true, true
	chk.IsRepo = isResticRepo(chk.Path)
	chk.FreeBytes = freeBytes(chk.Path)
	return chk.Path, chk, nil
}

// localCheckHandler：POST /api/local-check { path }
// 界面上「检测」按钮用，让用户在保存前就知道这个目录行不行。
func localCheckHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "只支持 POST"})
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := readBody(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "参数错误"})
		return
	}
	writeJSON(w, 200, checkLocalRepo(req.Path))
}
