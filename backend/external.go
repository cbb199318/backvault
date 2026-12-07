package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// ---------------------------------------------------------------------------
// 外接存储（U 盘 / 移动硬盘）
//
// 飞牛把外接盘挂在 /vol00/<卷标>，与内置存储空间的 /vol1/<uid> 完全不是一个层级：
// 外接盘没有「每个账号一个家目录」，只有一个卷标目录。
// 因此它既不在 probeVolumes() 的扫描范围里，也进不了 resolveSafePath() 的白名单，
// 而这两处正是普通用户「看不到、也建不了库」的原因。
//
// 这里的定位是：把外接盘当成「目的地专用」的独立入口，不扩大文件浏览器的可见范围
// （避免普通用户顺着外接盘看到别人的东西）。建仓库时只要路径落在这些挂载点下，
// 就认它是外接盘，不走「只能建在自己家目录里」那道限制。
// ---------------------------------------------------------------------------

// externalMountPrefixes：飞牛外接盘的挂载根。插多个盘时是 /vol00/盘1、/vol00/盘2。
// 这里同时兼容 /vol0，是因为早期固件用过这个名字。
var externalMountPrefixes = []string{"/vol00/", "/vol0/"}

var (
	reVol0x   = regexp.MustCompile(`^/vol0\d/`)
	reUSBDev  = regexp.MustCompile(`^/dev/sd[b-z]\d+$`)
	sysPrefix = []string{"/boot", "/var", "/etc", "/usr", "/proc", "/sys", "/run"}
)

// externalVol 一块外接存储，直接回给前端
type externalVol struct {
	Path      string `json:"path"`   // 挂载点，如 /vol00/MyPassport
	Label     string `json:"label"`  // 界面显示名，就是卷标
	FSType    string `json:"fstype"` // ntfs / exfat / ext4 / vfat ...
	Device    string `json:"device,omitempty"`
	RO        bool   `json:"ro"` // 只读挂载：不能当仓库
	FreeBytes int64  `json:"free_bytes"`
	Hint      string `json:"hint,omitempty"`    // 只读时给可操作的原因与修法
	FixCmd    string `json:"fix_cmd,omitempty"` // 修法里那条能直接执行的命令，界面上一键复制
	Err       string `json:"err,omitempty"`     // 能看见挂载点但读不到（权限），也要说出来
}

// externalMounts：当前挂着的所有外接盘挂载点
func externalMounts() []mountEntry {
	return filterExternal(readMounts())
}

// isExternalMount 判一块挂载是不是「插上来的盘」。
//
// 两条判据取并集：
//  1. 挂在 /vol00/xxx（或固件用过的 /vol0/xxx）下——飞牛的标准位置；
//  2. 设备名是 /dev/sd[b-z]N——U 盘 / 移动硬盘的典型命名（sda 是系统盘，排除）。
//
// FUSE 一律排除：飞牛自己的云盘挂载点（/vol02/...）也是 vol0x 开头，
// 但它是 rclone/OpenList 挂上来的网络盘，不是外接存储。
func isExternalMount(m mountEntry) bool {
	if strings.HasPrefix(m.FSType, "fuse") || strings.HasPrefix(m.FSType, "rclone") {
		return false
	}
	if reVol0x.MatchString(m.Point) {
		return true
	}
	if reUSBDev.MatchString(m.Device) {
		for _, p := range sysPrefix {
			if withinRoot(m.Point, p) {
				return false
			}
		}
		return true
	}
	return false
}

// filterExternal：从挂载表里挑出外接盘，单独拆出来是为了能测
func filterExternal(table []mountEntry) []mountEntry {
	var out []mountEntry
	for _, m := range table {
		if isExternalMount(m) {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Point < out[j].Point })
	return out
}

// listExternalVolumes 列外接盘。不做写探针：硬盘可能正在休眠，界面一打开就转起来不礼貌，
// 真能不能写等用户点「检测」时再验。
func listExternalVolumes() []externalVol {
	mounts := externalMounts()
	out := make([]externalVol, 0, len(mounts))
	for _, m := range mounts {
		v := externalVol{
			Path:      m.Point,
			Label:     filepath.Base(m.Point),
			FSType:    m.FSType,
			Device:    m.Device,
			RO:        m.RO,
			FreeBytes: freeBytes(m.Point),
		}
		if fi, err := os.Stat(m.Point); err != nil {
			// 盘挂着但读不到：多半是应用账号没有该目录权限。必须说出来，不能静默跳过，
			// 否则用户看到的是「插了盘但列表里没有」，无从下手。
			v.Err = "这块盘已挂载，但当前账号读不到它（" + err.Error() + "）；可在「应用设置 → 授权目录」里把该盘加入后重试"
		} else if !fi.IsDir() {
			v.Err = "挂载点不是目录，无法作为仓库位置"
		} else if m.RO {
			v.Hint = readOnlyHint(m)
			v.FixCmd = readOnlyFixCmd(m)
		}
		out = append(out, v)
	}
	return out
}

// readOnlyHint：只读的成因与修法。按文件系统给不同建议——只说「目录不可写」用户没法动。
func readOnlyHint(m mountEntry) string {
	fs := strings.ToLower(m.FSType)
	switch {
	case strings.HasPrefix(fs, "ntfs"):
		return "这块盘以只读方式挂载。NTFS 盘在 Windows 上开了「快速启动」、或上次是直接拔线的，会留下「未正常卸载」标记，系统为保护数据自动降级为只读。修法：接回 Windows 跑一次 chkdsk /f，或在本机卸载后执行 ntfsfix -d 再重新挂载。"
	case fs == "hfsplus" || fs == "hfs" || fs == "apfs":
		return "这块盘是 " + m.FSType + " 格式，Linux 只能读不能写，无法存放加密仓库。修法：把盘重新格式化成 ext4 或 exFAT（会清空原有数据）。"
	default:
		return "这块盘以只读方式挂载（" + m.FSType + "）。可先尝试重新挂载为读写：umount 后 mount -o remount,rw " + m.Point + "；仍然不行就检查盘的写保护开关或文件系统错误。"
	}
}

// readOnlyFixCmd：只读挂载能给的「一行命令」，没有就返回空。
// 只给真正能执行的那一条：NTFS 修标记、或者 remount 成读写。
// HFS / APFS 在 Linux 上根本写不了，唯一出路是重新格式化，那是删数据的操作，
// 不能做成一个按钮，只能写在提示文字里让用户自己想清楚。
func readOnlyFixCmd(m mountEntry) string {
	fs := strings.ToLower(m.FSType)
	switch {
	case strings.HasPrefix(fs, "ntfs"):
		if m.Device != "" {
			return "sudo ntfsfix -d " + shellQuote(m.Device)
		}
		return ""
	case fs == "hfsplus" || fs == "hfs" || fs == "apfs":
		return ""
	}
	return "sudo mount -o remount,rw " + shellQuote(m.Point)
}

// isExternalPath：路径是否落在外接盘上
func isExternalPath(p string) bool {
	for _, m := range externalMounts() {
		if withinRoot(p, m.Point) {
			return true
		}
	}
	return false
}

// isReadOnlyFS：目标所在挂载点是否只读（不看返回码，直接看挂载参数）
func isReadOnlyFS(p string) (mountEntry, bool) {
	if m, ok := mountFor(readMounts(), p); ok && m.RO {
		return m, true
	}
	return mountEntry{}, false
}

// externalVolumesHandler：GET /api/external-volumes
// 界面上「外接存储」下拉与只读提示都靠它。
func externalVolumesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]string{"error": "只支持 GET"})
		return
	}
	vols := listExternalVolumes()
	writeJSON(w, 200, map[string]any{"vols": vols})
}

// writeErrHint：把「目录不可写」翻译成用户能动手的结论。
// EROFS / 只读挂载 / 权限不足要分开说，否则用户只会反复重试。
func writeErrHint(p string, err error) string {
	if m, ro := isReadOnlyFS(p); ro {
		return "目录不可写：" + readOnlyHint(m)
	}
	switch {
	case errors.Is(err, syscall.EROFS):
		return "目录不可写：这个文件系统是只读的（Read-only file system）。如果这是外接硬盘，多半是盘被只读挂载了，先按提示检查盘的写保护或文件系统。"
	case errors.Is(err, syscall.ENOSPC):
		return "目录不可写：磁盘已满"
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return repoPermHint(p)
	}
	return "目录不可写：" + err.Error()
}

// writeFixCmd：writeErrHint 那句提示里对应的「一行命令」，给界面做一键复制。
// 提示文字里已经写了命令，但夹在一整段话里复制不出来，用户得自己挑——这一步能省掉。
func writeFixCmd(p string, err error) string {
	if m, ro := isReadOnlyFS(p); ro {
		return readOnlyFixCmd(m)
	}
	switch {
	case errors.Is(err, syscall.EROFS):
		return ""
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return chownCmd(p)
	}
	return ""
}
