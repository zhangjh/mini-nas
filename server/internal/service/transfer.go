package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrPathEscape 表示虚拟路径解析后越出了挂载点根目录。
//
// 正常路径不会走到这里（挂载点解析已挡住 ".."），它是一道面向未来的断言：
// 越界必须在这里失败，而不是让 os.RemoveAll 作用到挂载点之外。
var ErrPathEscape = errors.New("path escapes mount root")

// ConflictPolicy 决定目标目录已存在同名项时的处理方式。
//
// 批量搬运里「一个重名就整批失败」的体验很差，但静默覆盖又会造成数据丢失
// （os.Rename 在类 Unix 上直接覆盖目标，且不可恢复）。因此把选择权显式交给
// 调用方，缺省取最安全的 rename。
type ConflictPolicy string

const (
	// ConflictRename 自动追加序号（file (1).txt），双方数据都保留。
	ConflictRename ConflictPolicy = "rename"
	// ConflictSkip 跳过该条目，其余继续搬运。
	ConflictSkip ConflictPolicy = "skip"
	// ConflictOverwrite 用源覆盖目标。不可恢复，仅在调用方明确要求时使用。
	ConflictOverwrite ConflictPolicy = "overwrite"
)

// normalized 把非法/空值收敛到安全默认值。
func (p ConflictPolicy) normalized() ConflictPolicy {
	switch p {
	case ConflictSkip, ConflictOverwrite, ConflictRename:
		return p
	default:
		return ConflictRename
	}
}

// TransferStatus 单项搬运结果。
type TransferStatus string

const (
	StatusMoved   TransferStatus = "moved"
	StatusDeleted TransferStatus = "deleted"
	StatusSkipped TransferStatus = "skipped"
	StatusFailed  TransferStatus = "failed"
)

// TransferItem 描述批量操作中单个路径的结果。
//
// 移动、复制、删除共用这一结构：Source 是操作对象，Dest 只在产出新路径的
// 操作（移动/复制）里非空。
type TransferItem struct {
	Source string         `json:"source"`
	Dest   string         `json:"dest,omitempty"`
	Status TransferStatus `json:"status"`
	Reason string         `json:"reason,omitempty"`
}

// TransferReport 是批量搬运的逐项结果汇总。
//
// 批量操作天然是「部分成功」语义：某一项失败不该让整批回滚，也不能让调用方
// 以为全部成功。逐项返回比一句 error 更有用——前端能据此告诉用户
// 「成功 18 项，跳过 2 项（重名）」。
type TransferReport struct {
	Moved   int            `json:"moved"`
	Skipped int            `json:"skipped"`
	Failed  int            `json:"failed"`
	Items   []TransferItem `json:"items"`
}

// transferOp 是搬运方式。移动与复制的校验、冲突处理完全一致，只有最后
// 落地动作不同，用这个枚举把公共流程收敛到一处，避免两份几乎相同的实现漂移。
type transferOp string

const (
	opMove transferOp = "move"
	opCopy transferOp = "copy"
)

// transfer 把一批虚拟路径搬运到 destDir 下，逐项返回结果。
//
// 只有「目标目录本身不可用」（挂载点不存在、无法创建）才返回 error；
// 单项失败计入 report.Failed，不影响同批其他条目。
func (s *FileService) transfer(
	paths []string,
	destDir string,
	policy ConflictPolicy,
	op transferOp,
) (*TransferReport, error) {
	destAbs, _, err := s.safeAbs(destDir)
	if err != nil {
		return nil, fmt.Errorf("destination: %w", err)
	}
	if err := os.MkdirAll(destAbs, 0o755); err != nil {
		return nil, err
	}

	policy = policy.normalized()
	report := &TransferReport{Items: make([]TransferItem, 0, len(paths))}
	for _, p := range paths {
		item := s.transferOne(p, destDir, destAbs, policy, op)
		switch item.Status {
		case StatusMoved:
			report.Moved++
		case StatusSkipped:
			report.Skipped++
		default:
			report.Failed++
		}
		report.Items = append(report.Items, item)
	}
	return report, nil
}

// transferOne 处理单个路径。任何可预期的失败都折叠成 failed 结果而非 error，
// 以免一个坏路径中断整批操作。
func (s *FileService) transferOne(
	srcVirtual, destDir, destAbs string,
	policy ConflictPolicy,
	op transferOp,
) TransferItem {
	item := TransferItem{Source: srcVirtual}

	srcAbs, rel, err := s.safeAbs(srcVirtual)
	switch {
	case errors.Is(err, ErrMountNotFound):
		return item.fail("源路径不属于任何挂载点")
	case errors.Is(err, ErrPathEscape):
		return item.fail("源路径越出了挂载点范围")
	case err != nil:
		return item.fail(err.Error())
	}
	if rel == "" || rel == "." {
		return item.fail("不能搬运挂载点本身")
	}

	info, err := os.Stat(srcAbs)
	if err != nil {
		return item.fail("源路径不存在")
	}

	// 目录不能搬进自己内部：os.Rename 只会返回一句 EINVAL，这里提前拦下
	// 给出可读原因。判定用绝对路径，避免虚拟路径与挂载点前缀不一致。
	if info.IsDir() && isWithin(srcAbs, destAbs) {
		return item.fail("不能把目录移动到其自身或子目录内")
	}

	if op == opMove && filepath.Dir(srcAbs) == filepath.Clean(destAbs) {
		item.Status = StatusSkipped
		item.Reason = "已在目标目录"
		return item
	}

	finalDst, skip, err := resolveConflict(filepath.Join(destAbs, filepath.Base(rel)), policy)
	if err != nil {
		return item.fail("无法准备目标路径：" + err.Error())
	}
	if skip {
		item.Status = StatusSkipped
		item.Reason = "目标已存在同名项"
		return item
	}

	if op == opMove {
		err = movePath(srcAbs, finalDst)
	} else {
		err = copyPath(srcAbs, finalDst)
	}
	if err != nil {
		return item.fail(err.Error())
	}

	item.Status = StatusMoved
	item.Dest = virtualJoin(destDir, filepath.Base(finalDst))
	if op == opCopy {
		// 复制会产出新内容，需要触发语义索引；移动不改内容，靠 RenamePath 跟随。
		s.notifyWrite(item.Dest)
	}
	return item
}

func (it TransferItem) fail(reason string) TransferItem {
	it.Status = StatusFailed
	it.Reason = reason
	return it
}

// resolveConflict 处理目标同名项，返回最终落点与「是否跳过」。
func resolveConflict(dst string, policy ConflictPolicy) (string, bool, error) {
	_, err := os.Lstat(dst)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return dst, false, nil
		}
		return dst, false, err
	}

	switch policy {
	case ConflictSkip:
		return dst, true, nil
	case ConflictOverwrite:
		// 先删后写：Windows 上 os.Rename 目标存在即失败，覆盖语义必须显式删除。
		if err := os.RemoveAll(dst); err != nil {
			return dst, false, err
		}
		return dst, false, nil
	default:
		return uniquePath(dst), false, nil
	}
}

// uniquePath 生成不冲突的落点：file.txt → file (1).txt → file (2).txt …
func uniquePath(dst string) string {
	dir, base := filepath.Split(dst)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 1; i <= 999; i++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
	}
	return dst
}

// movePath 优先用 rename（同文件系统内原子、零拷贝），跨文件系统时退化为
// 「复制 + 删除源」。
//
// 挂载点可以指向宿主机任意目录，两个挂载点位于不同分区/磁盘是常见情况，
// 此时 os.Rename 返回 EXDEV。不做回退的话用户只会看到一句「移动失败」，
// 而这恰恰是家用 NAS 上最典型的场景（系统盘 + 数据盘）。
func movePath(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := copyPath(src, dst); err != nil {
		os.RemoveAll(dst) // 半成品不留在目标目录
		return err
	}
	return os.RemoveAll(src)
}

// isWithin 判断 target 是否等于 base 或位于 base 之下。
func isWithin(base, target string) bool {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	if base == target {
		return true
	}
	return strings.HasPrefix(target, base+string(filepath.Separator))
}
