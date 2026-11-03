package service

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/zhangjh/mini-nas/server/internal/model"
)

// legacyTrashLocation 是旧版统一回收站的展示名。
const legacyTrashLocation = "服务端数据目录"

// trashTSLayout 是回收站时间戳目录的命名格式。
const trashTSLayout = "20060102-150405"

// TrashService 管理清理动作产生的回收站。
//
// 回收站不是单一目录：为了让 rename 生效（跨挂载点会退化成整文件复制），
// 去重清理会在每个挂载点根目录下建 .mini-nas-trash。所以读取、恢复、清空
// 都必须遍历所有挂载点，再叠加旧版的统一目录（DataDir/trash）。
type TrashService struct {
	mountSvc  *MountService
	hashSvc   *HashService
	legacyDir string
}

func NewTrashService(mountSvc *MountService, hashSvc *HashService, legacyDir string) *TrashService {
	return &TrashService{mountSvc: mountSvc, hashSvc: hashSvc, legacyDir: legacyDir}
}

type trashRoot struct {
	Location string
	Dir      string
}

// roots 列出当前存在的所有回收站目录。
func (s *TrashService) roots() []trashRoot {
	var out []trashRoot
	for _, m := range s.mountSvc.List() {
		root := s.hashSvc.AbsPathOf(m.Name)
		if root == "" {
			continue
		}
		dir := filepath.Join(root, trashDirName)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			out = append(out, trashRoot{Location: m.Name, Dir: dir})
		}
	}
	if s.legacyDir != "" {
		if info, err := os.Stat(s.legacyDir); err == nil && info.IsDir() {
			out = append(out, trashRoot{Location: legacyTrashLocation, Dir: s.legacyDir})
		}
	}
	return out
}

// List 汇总所有回收站条目，按删除时间倒序。
func (s *TrashService) List() ([]model.TrashItem, error) {
	items := make([]model.TrashItem, 0, 64)

	for _, r := range s.roots() {
		batches, err := os.ReadDir(r.Dir)
		if err != nil {
			continue
		}
		for _, b := range batches {
			if !b.IsDir() {
				continue
			}
			deletedAt := parseTrashTS(b.Name())
			base := filepath.Join(r.Dir, b.Name())

			_ = filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				rel, relErr := filepath.Rel(base, p)
				if relErr != nil {
					return nil
				}
				info, infoErr := d.Info()
				if infoErr != nil {
					return nil
				}
				items = append(items, model.TrashItem{
					ID:        encodeTrashID(p),
					Virtual:   filepath.ToSlash(rel),
					Size:      info.Size(),
					DeletedAt: deletedAt,
					Location:  r.Location,
				})
				return nil
			})
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].DeletedAt != items[j].DeletedAt {
			return items[i].DeletedAt > items[j].DeletedAt
		}
		return items[i].Virtual < items[j].Virtual
	})
	return items, nil
}

// Stats 返回条目数与占用空间。
func (s *TrashService) Stats() (model.TrashStats, error) {
	items, err := s.List()
	if err != nil {
		return model.TrashStats{}, err
	}
	var st model.TrashStats
	st.Count = len(items)
	for _, it := range items {
		st.TotalSize += it.Size
	}
	return st, nil
}

// Restore 把条目移回删除前的虚拟路径。
//
// 目标位置已有同名文件时跳过而不是覆盖：用户可能删完之后又放了一份回去，
// 覆盖等于凭空丢数据。
func (s *TrashService) Restore(ids []string) *model.TrashResult {
	result := &model.TrashResult{}
	for _, id := range ids {
		abs, virtual, err := s.locate(id)
		if err != nil {
			result.Failed = append(result.Failed, model.TrashFailure{ID: id, Reason: err.Error()})
			continue
		}

		target := s.hashSvc.AbsPathOf(virtual)
		if target == "" {
			result.Failed = append(result.Failed, model.TrashFailure{ID: id, Path: virtual, Reason: "原路径已失效（挂载点可能被移除）"})
			continue
		}
		if _, err := os.Stat(target); err == nil {
			result.Failed = append(result.Failed, model.TrashFailure{ID: id, Path: virtual, Reason: "原位置已存在同名文件"})
			continue
		}

		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			result.Failed = append(result.Failed, model.TrashFailure{ID: id, Path: virtual, Reason: err.Error()})
			continue
		}
		if err := moveAcross(abs, target); err != nil {
			result.Failed = append(result.Failed, model.TrashFailure{ID: id, Path: virtual, Reason: err.Error()})
			continue
		}

		s.pruneEmptyParents(abs)
		_ = s.hashSvc.Forget(virtual)
		_ = s.hashSvc.ForgetSkip(virtual)
		result.Done = append(result.Done, id)
	}
	return result
}

// Purge 彻底删除条目，不可恢复。
func (s *TrashService) Purge(ids []string) *model.TrashResult {
	result := &model.TrashResult{}
	for _, id := range ids {
		abs, virtual, err := s.locate(id)
		if err != nil {
			result.Failed = append(result.Failed, model.TrashFailure{ID: id, Reason: err.Error()})
			continue
		}
		if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
			result.Failed = append(result.Failed, model.TrashFailure{ID: id, Path: virtual, Reason: err.Error()})
			continue
		}
		s.pruneEmptyParents(abs)
		result.Done = append(result.Done, id)
	}
	return result
}

// Empty 清空全部回收站，返回删除的文件数与释放字节数。
func (s *TrashService) Empty() (int, int64, error) {
	stats, _ := s.Stats()

	var firstErr error
	for _, r := range s.roots() {
		batches, err := os.ReadDir(r.Dir)
		if err != nil {
			continue
		}
		for _, b := range batches {
			// 只删时间戳批次目录，回收站根本身留着，后续清理继续可用。
			if err := os.RemoveAll(filepath.Join(r.Dir, b.Name())); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return stats.Count, stats.TotalSize, firstErr
}

// locate 把条目标识还原成绝对路径与原虚拟路径。
//
// 虚拟路径取自 <回收站根>/<时间戳>/ 之后的部分，所以恢复时不依赖任何
// 客户端传来的路径，构造 ID 也无法越界到回收站之外。
func (s *TrashService) locate(id string) (abs, virtual string, err error) {
	abs, err = decodeTrashID(id)
	if err != nil {
		return "", "", err
	}

	for _, r := range s.roots() {
		if !isWithin(r.Dir, abs) {
			continue
		}
		rel, relErr := filepath.Rel(r.Dir, abs)
		if relErr != nil {
			continue
		}
		parts := strings.SplitN(filepath.ToSlash(rel), "/", 2)
		if len(parts) != 2 || parts[1] == "" {
			return "", "", fmt.Errorf("回收站条目结构异常")
		}
		if info, statErr := os.Stat(abs); statErr != nil || info.IsDir() {
			return "", "", fmt.Errorf("文件已不存在")
		}
		return abs, parts[1], nil
	}
	return "", "", fmt.Errorf("条目不在回收站内")
}

// pruneEmptyParents 自底向上删掉已经空掉的目录，避免回收站里堆满空壳。
// 遇到非空目录立即停止；只在所属回收站根之内向上走，不会碰到挂载点本身。
func (s *TrashService) pruneEmptyParents(abs string) {
	dir := filepath.Dir(abs)
	for _, r := range s.roots() {
		if !isWithin(r.Dir, dir) {
			continue
		}
		for dir != r.Dir {
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) > 0 {
				return
			}
			if os.Remove(dir) != nil {
				return
			}
			dir = filepath.Dir(dir)
		}
		return
	}
}

// moveAcross 优先 rename，跨挂载点时退化为复制后删源。
func moveAcross(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := copyFile(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

func encodeTrashID(abs string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(abs))
}

func decodeTrashID(id string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil || len(b) == 0 {
		return "", fmt.Errorf("无效的条目标识")
	}
	return string(b), nil
}

func parseTrashTS(name string) int64 {
	t, err := time.ParseInLocation(trashTSLayout, name, time.Local)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}
