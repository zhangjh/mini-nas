package service

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zhangjh/mini-nas/server/internal/model"
)

type fileLock struct {
	mu sync.RWMutex
}

// ErrMountNotFound 表示虚拟路径的第一段不是已注册的挂载点。
//
// 这是**调用方给错了路径**，不是服务端故障，API 层应映射成 400 而不是 500。
// 典型场景：客户端在根视图（此时没有选中任何挂载）直接上传或建目录，
// 传过来的路径不带挂载名前缀。
var ErrMountNotFound = errors.New("mount not found")

// virtualJoin 拼接虚拟路径。
//
// 虚拟路径是 API 契约的一部分，统一使用 "/"：客户端（Android/Web）传的是
// 正斜杠，容器内 filepath.Join 也是正斜杠，只有 Windows 开发环境会给出反斜杠。
// 用 path.Join 而非 filepath.Join 可让三种环境行为一致。
func virtualJoin(elem ...string) string {
	parts := make([]string, len(elem))
	for i, e := range elem {
		// filepath.Rel 在 Windows 下返回反斜杠，先归一化再拼接。
		parts[i] = filepath.ToSlash(e)
	}
	return path.Join(parts...)
}

// SkipIndex 提供「内容已去重、未落盘」的虚拟条目，用于补齐目录树视图。
//
// 去重跳过是服务端行为，文件系统上并不存在对应文件；如果 ListTree 不把它们
// 补进来，同步客户端在 manifest 为空时会把这些文件重传一遍。
type SkipIndex interface {
	ListSkips(prefix string) ([]model.DedupSkip, error)
	VerifySkipTarget(skip *model.DedupSkip) bool
}

type FileService struct {
	mountSvc  *MountService
	hostRoot  string // 宿主机根目录在容器内的映射路径，为空则直接用原始路径
	fileLocks sync.Map
	skipIndex SkipIndex
	// writeHook 在文件落盘后回调（语义索引的自动增量触发）。
	writeHook func(virtualPath string)
	// syncer 把「每文件 fsync」改为「按目录批量 syncfs」。
	syncer *writeSyncer
}

func NewFileService(mountSvc *MountService, hostRoot string) *FileService {
	return &FileService{
		mountSvc: mountSvc,
		hostRoot: hostRoot,
		syncer:   newWriteSyncer(defaultFsyncBatch),
	}
}

// SetFsyncBatch 设置上传提交后的批量刷盘间隔。
//
// d <= 0 表示关闭批量刷盘，完全交给操作系统回写（吞吐最高，但断电可能丢失
// 最近上传的文件）。默认 2s，见 defaultFsyncBatch。
func (s *FileService) SetFsyncBatch(d time.Duration) {
	s.syncer.setDelay(d)
}

// Close 停掉批量刷盘定时器，并把尚未刷盘的目录同步落盘。
func (s *FileService) Close() {
	s.syncer.close()
}

// SetSkipIndex 注入去重跳过记录的查询能力。未注入时 ListTree 只返回真实文件。
func (s *FileService) SetSkipIndex(idx SkipIndex) {
	s.skipIndex = idx
}

// SetWriteHook 注入落盘回调。未注入时写入不触发任何后续动作。
//
// 只在「内容可能变成新图片」的路径上调用（上传提交、复制、直写），
// 不在重命名/移动上调用：那两种操作不改内容，索引靠 RenamePath 跟随。
func (s *FileService) SetWriteHook(fn func(virtualPath string)) {
	s.writeHook = fn
}

func (s *FileService) notifyWrite(virtualPath string) {
	if s.writeHook != nil {
		s.writeHook(virtualPath)
	}
}

// hostPath 将宿主机路径映射为容器内实际路径
func (s *FileService) hostPath(path string) string {
	if s.hostRoot == "" {
		return path
	}
	return filepath.Join(s.hostRoot, path)
}

// mountPath 把挂载点下的相对路径解析为进程内可直接访问的绝对路径。
//
// 用户添加的挂载点指向宿主机路径，需叠加 HOST_ROOT；而本地挂载（默认上传目录）
// 本身就挂在容器内，叠加会得到 /host/data/files 这种不存在的路径。
func (s *FileService) mountPath(m *model.Mount, rel string) string {
	p := filepath.Join(m.Path, rel)
	if m.Local {
		return p
	}
	return s.hostPath(p)
}

// safeAbs 把虚拟路径解析为可安全操作的绝对路径，并断言它仍落在挂载点内。
//
// 目前的路径规范化（splitPath 先做 Clean）已经让相对路径不可能包含 ".."，
// 但那是实现细节而不是接口契约。删除、改名、移动都是不可逆操作，所以在
// 真正落盘之前再做一次显式断言：一旦将来规范化逻辑被改动，越界请求会在这里
// 被拒绝（400），而不是落到 os.RemoveAll 上。
func (s *FileService) safeAbs(virtualPath string) (abs, rel string, err error) {
	mount, _, rel := s.mountSvc.ResolveMount(virtualPath)
	if mount == nil {
		return "", "", ErrMountNotFound
	}

	root := s.mountPath(mount, "")
	abs = s.mountPath(mount, rel)
	if !isWithin(root, abs) {
		return "", "", ErrPathEscape
	}
	return abs, rel, nil
}

// lockKey 返回用于文件锁的绝对路径键
func (s *FileService) lockKey(virtualPath string) string {
	mount, _, rel := s.mountSvc.ResolveMount(virtualPath)
	if mount == nil {
		return virtualPath
	}
	return s.mountPath(mount, rel)
}

func (s *FileService) RLockFile(virtualPath string) {
	key := s.lockKey(virtualPath)
	v, _ := s.fileLocks.LoadOrStore(key, &fileLock{})
	v.(*fileLock).mu.RLock()
}

func (s *FileService) RUnlockFile(virtualPath string) {
	key := s.lockKey(virtualPath)
	v, ok := s.fileLocks.Load(key)
	if !ok {
		return
	}
	v.(*fileLock).mu.RUnlock()
}

func (s *FileService) LockFile(virtualPath string) {
	key := s.lockKey(virtualPath)
	v, _ := s.fileLocks.LoadOrStore(key, &fileLock{})
	v.(*fileLock).mu.Lock()
}

func (s *FileService) UnlockFile(virtualPath string) {
	key := s.lockKey(virtualPath)
	v, ok := s.fileLocks.Load(key)
	if !ok {
		return
	}
	v.(*fileLock).mu.Unlock()
}

func (s *FileService) AbsPath(virtualPath string) string {
	mount, _, rel := s.mountSvc.ResolveMount(virtualPath)
	if mount == nil {
		return ""
	}
	return s.mountPath(mount, rel)
}

func (s *FileService) ListDir(virtualPath string, page, pageSize int, sortBy string, sortDesc bool) (*model.FileList, error) {
	if virtualPath == "" || virtualPath == "." {
		return s.listMounts(page, pageSize)
	}

	mount, mountName, rel := s.mountSvc.ResolveMount(virtualPath)
	if mount == nil {
		return nil, ErrMountNotFound
	}

	absDir := s.mountPath(mount, rel)
	return s.listDir(absDir, mountName, rel, page, pageSize, sortBy, sortDesc)
}

func (s *FileService) listMounts(page, pageSize int) (*model.FileList, error) {
	mounts := s.mountSvc.List()
	var items []model.FileInfo
	for _, m := range mounts {
		info, err := os.Stat(s.mountPath(&m, ""))
		if err != nil {
			continue
		}
		items = append(items, model.FileInfo{
			Name:    m.Name,
			Path:    m.Name,
			Size:    info.Size(),
			IsDir:   true,
			ModTime: info.ModTime().UnixMilli(),
			Mode:    info.Mode() | os.ModeDir,
		})
	}

	total := len(items)
	if pageSize > 0 {
		start := (page - 1) * pageSize
		if start > total {
			start = total
		}
		end := start + pageSize
		if end > total {
			end = total
		}
		items = items[start:end]
	}

	return &model.FileList{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		Path:     "",
	}, nil
}

func (s *FileService) listDir(absDir, mountName, rel string, page, pageSize int, sortBy string, sortDesc bool) (*model.FileList, error) {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, err
	}

	var files []model.FileInfo
	for _, entry := range entries {
		// 就地回收站不出现在目录列表里：它是去重清理的内部目录，
		// 让用户在文件管理器里直接翻进去删东西，会绕过回收站语义。
		if entry.IsDir() && entry.Name() == trashDirName {
			continue
		}
		// 正在上传的暂存文件同理：它还不是用户的数据，出现在列表里
		// 只会让人以为同步出了重复文件。
		if !entry.IsDir() && IsUploadStage(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		virtualPath := virtualJoin(mountName, rel, entry.Name())
		files = append(files, model.FileInfo{
			Name:    entry.Name(),
			Path:    virtualPath,
			Size:    info.Size(),
			IsDir:   entry.IsDir(),
			ModTime: info.ModTime().UnixMilli(),
			Mode:    info.Mode(),
		})
	}

	sort.Slice(files, func(i, j int) bool {
		if files[i].IsDir != files[j].IsDir {
			return files[i].IsDir
		}
		var less bool
		switch sortBy {
		case "size":
			less = files[i].Size < files[j].Size
		case "time":
			less = files[i].ModTime < files[j].ModTime
		default:
			less = strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name)
		}
		if sortDesc {
			return !less
		}
		return less
	})

	total := len(files)
	if pageSize > 0 {
		start := (page - 1) * pageSize
		if start > total {
			start = total
		}
		end := start + pageSize
		if end > total {
			end = total
		}
		files = files[start:end]
	}

	virtualBase := virtualJoin(mountName, rel)
	return &model.FileList{
		Items:    files,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		Path:     virtualBase,
	}, nil
}

func (s *FileService) GetFileInfo(virtualPath string) (*model.FileInfo, error) {
	if virtualPath == "" || virtualPath == "." {
		return &model.FileInfo{
			Name:  "根目录",
			Path:  "",
			IsDir: true,
		}, nil
	}

	mount, _, rel := s.mountSvc.ResolveMount(virtualPath)
	if mount == nil {
		return nil, ErrMountNotFound
	}
	abs := s.mountPath(mount, rel)
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}

	return &model.FileInfo{
		Name:    info.Name(),
		Path:    virtualPath,
		Size:    info.Size(),
		IsDir:   info.IsDir(),
		ModTime: info.ModTime().UnixMilli(),
		Mode:    info.Mode(),
	}, nil
}

// ListTree recursively walks the directory at virtualPath and returns all
// files (not directories) with their virtual paths and sizes. Used by the
// Android sync client to skip files that already exist on the server when
// the local manifest is empty (e.g., first sync, or task recreated).
//
// 内容去重命中时服务端不落盘，磁盘上并没有对应文件，因此这里会把
// dedup_skip 中的虚拟条目一并返回（携带原始大小）。客户端现有的
// 「路径 + 大小一致则跳过」逻辑无需改动即可避免重传。
//
// If the directory does not exist yet, an empty slice is returned (nothing
// has been synced yet).
func (s *FileService) ListTree(virtualPath string) ([]model.FileInfo, error) {
	mount, mountName, rel := s.mountSvc.ResolveMount(virtualPath)
	if mount == nil {
		return nil, ErrMountNotFound
	}

	absDir := s.mountPath(mount, rel)

	// seen 只用于给下面的 dedup_skip 条目去重。未注入 skipIndex 时没人读它，
	// 而大库下单是这张 map 就要几十万次插入 + 几十 MB 内存，故按需分配。
	var seen map[string]struct{}
	if s.skipIndex != nil {
		seen = make(map[string]struct{})
	}

	var files []model.FileInfo

	if _, err := os.Stat(absDir); err == nil {
		// WalkDir 直接复用 ReadDir 拿到的类型信息，目录条目不再额外 Lstat。
		// 文件仍需一次 Info() 取大小与 mtime（getdents 不返回这些），
		// 所以收益主要在目录密集的树上，不是数量级的改善。
		walkErr := filepath.WalkDir(absDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // skip unreadable entries
			}
			if d.IsDir() {
				if d.Name() == trashDirName {
					return filepath.SkipDir
				}
				return nil
			}
			// 尚未 Commit 的暂存文件不是远端已有文件，不能出现在给同步客户端
			// 的比对结果里，否则客户端会把它当成「已存在」而跳过真正的文件。
			if IsUploadStage(d.Name()) {
				return nil
			}
			relToWalk, err := filepath.Rel(absDir, p)
			if err != nil {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil // 遍历期间被删除，跳过即可
			}
			virtualFile := virtualJoin(mountName, rel, relToWalk)
			if seen != nil {
				seen[virtualFile] = struct{}{}
			}
			files = append(files, model.FileInfo{
				Name:    info.Name(),
				Path:    virtualFile,
				Size:    info.Size(),
				IsDir:   false,
				ModTime: info.ModTime().UnixMilli(),
				Mode:    info.Mode(),
			})
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	// 补入去重跳过的虚拟条目。
	if s.skipIndex != nil {
		base := virtualJoin(mountName, rel)
		skips, err := s.skipIndex.ListSkips(base)
		if err == nil {
			for i := range skips {
				skip := &skips[i]
				if _, ok := seen[skip.Path]; ok {
					continue
				}
				// 原件已消失的跳过记录不可再用，跳过以免误导客户端。
				if !s.skipIndex.VerifySkipTarget(skip) {
					continue
				}
				files = append(files, model.FileInfo{
					Name:    filepath.Base(skip.Path),
					Path:    skip.Path,
					Size:    skip.Size,
					IsDir:   false,
					ModTime: skip.MTime,
					Mode:    0644,
				})
			}
		}
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// MatchNameSize 在 virtualPath 下递归比对「文件名 + 大小」，回传命中项的下标。
//
// 同步客户端要判断「这份文件远端有没有」，早先是把整棵目录树拉回去自己比。
// 那棵树与远端文件数同阶（每项还带 path/mtime/mode），慢速链路上是纯浪费：
// 待传的文件通常远少于远端已有文件。这里改成客户端把「文件名 + 大小」发上来，
// 服务端走一遍目录只回传命中项的下标——回传方向走的是 NAS 上行（家宽最窄的
// 一段），所以只回 int 而不是「文件名 + 大小」，命中率高时能省一个数量级。
//
// 命中判定与 Tree 保持一致：过滤暂存文件与回收站目录，并把去重跳过的虚拟
// 条目算作「存在」，否则那些被去重的照片会被当成远端没有而反复重传。
func (s *FileService) MatchNameSize(virtualPath string, want []model.MatchHit) ([]int, error) {
	mount, mountName, rel := s.mountSvc.ResolveMount(virtualPath)
	if mount == nil {
		return nil, ErrMountNotFound
	}

	// 按文件名建索引：绝大多数条目在「名字不在请求里」这一步就被排除，
	// 不必再 stat 取大小——目录遍历的主要开销正是每个文件的 stat。
	// 同名同大小在请求里重复出现时只保留第一个下标，客户端是按集合用的。
	indexByName := make(map[string][]int, len(want))
	for i, f := range want {
		if f.Name == "" {
			continue
		}
		indexByName[f.Name] = append(indexByName[f.Name], i)
	}

	hits := make([]int, 0, len(want))
	if len(indexByName) == 0 {
		return hits, nil
	}

	seen := make(map[int]struct{}, len(want))
	add := func(name string, size int64) {
		indexes, ok := indexByName[name]
		if !ok {
			return
		}
		for _, i := range indexes {
			if want[i].Size != size {
				continue
			}
			if _, dup := seen[i]; dup {
				return
			}
			seen[i] = struct{}{}
			hits = append(hits, i)
			return
		}
	}

	absDir := s.mountPath(mount, rel)
	if _, err := os.Stat(absDir); err == nil {
		walkErr := filepath.WalkDir(absDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // skip unreadable entries
			}
			if d.IsDir() {
				if d.Name() == trashDirName {
					return filepath.SkipDir
				}
				return nil
			}
			if IsUploadStage(d.Name()) {
				return nil
			}
			if _, ok := indexByName[d.Name()]; !ok {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil // 遍历期间被删除，跳过即可
			}
			add(info.Name(), info.Size())
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	// 去重跳过：这些文件的内容仍在（原始副本在别处），对同步而言就是「已有」。
	// 与 ListTree 一致，先按名字与大小筛一遍再校验原件，避免为每条记录 Lstat。
	if s.skipIndex != nil {
		if skips, err := s.skipIndex.ListSkips(virtualJoin(mountName, rel)); err == nil {
			for i := range skips {
				name := filepath.Base(skips[i].Path)
				if _, ok := indexByName[name]; !ok {
					continue
				}
				if !s.skipIndex.VerifySkipTarget(&skips[i]) {
					continue
				}
				add(name, skips[i].Size)
			}
		}
	}

	return hits, nil
}

func (s *FileService) Mkdir(virtualPath string) error {
	abs, _, err := s.safeAbs(virtualPath)
	if err != nil {
		return err
	}
	return os.MkdirAll(abs, 0755)
}

// ErrMountRootProtected 表示试图删除挂载点根目录本身。
//
// 根视图列出的每一行都是一个挂载点，前端把它当普通目录渲染了删除按钮；
// 若不拦截，path="files" 会解析到挂载目录的绝对路径并整棵 RemoveAll，
// 相当于把整个挂载盘清空。
var ErrMountRootProtected = errors.New("cannot delete a mount root")

func (s *FileService) Delete(virtualPath string) error {
	abs, rel, err := s.safeAbs(virtualPath)
	if err != nil {
		return err
	}
	if rel == "" || rel == "." {
		return ErrMountRootProtected
	}
	return os.RemoveAll(abs)
}

// DeleteReport 是批量删除的逐项结果汇总。
//
// 计数结构与移动保持一致（部分成功语义），但字段名用 deleted：
// 「删除成功」和「移动成功」在调用方看来是两件事，混用会让前端提示变含糊。
type DeleteReport struct {
	Deleted int            `json:"deleted"`
	Skipped int            `json:"skipped"`
	Failed  int            `json:"failed"`
	Items   []TransferItem `json:"items"`
}

// DeleteMany 批量删除虚拟路径，逐项返回结果。
//
// 单项失败不中断整批。不存在的路径记为 skipped 而非 failed：重复删除的
// 期望结果本来就是「它不在了」，报错只会让批量操作看起来失败。
func (s *FileService) DeleteMany(paths []string) *DeleteReport {
	report := &DeleteReport{Items: make([]TransferItem, 0, len(paths))}
	for _, p := range paths {
		item := TransferItem{Source: p}
		abs, rel, err := s.safeAbs(p)

		switch {
		case errors.Is(err, ErrMountNotFound):
			item.Status, item.Reason = StatusFailed, "路径不属于任何挂载点"
		case errors.Is(err, ErrPathEscape):
			item.Status, item.Reason = StatusFailed, "路径越出了挂载点范围"
		case err != nil:
			item.Status, item.Reason = StatusFailed, err.Error()
		case rel == "" || rel == ".":
			item.Status, item.Reason = StatusFailed, "不能删除挂载点本身"
		default:
			if _, statErr := os.Lstat(abs); statErr != nil {
				item.Status, item.Reason = StatusSkipped, "路径不存在"
			} else if rmErr := os.RemoveAll(abs); rmErr != nil {
				item.Status, item.Reason = StatusFailed, rmErr.Error()
			} else {
				item.Status = StatusDeleted
			}
		}

		switch item.Status {
		case StatusDeleted:
			report.Deleted++
		case StatusSkipped:
			report.Skipped++
		default:
			report.Failed++
		}
		report.Items = append(report.Items, item)
	}
	return report
}

func (s *FileService) Rename(oldPath, newPath string) error {
	oldAbs, oldRel, err := s.safeAbs(oldPath)
	if err != nil {
		return err
	}
	newAbs, newRel, err := s.safeAbs(newPath)
	if err != nil {
		return err
	}
	if oldRel == "" || newRel == "" {
		return ErrMountRootProtected
	}

	os.MkdirAll(filepath.Dir(newAbs), 0755)
	return os.Rename(oldAbs, newAbs)
}

// Move 把一批虚拟路径移动到 destDir，返回逐项结果。
//
// 只有目标目录不可用才返回 error；单个条目失败体现在 report 里，
// 调用方（API 层）据此继续做指纹/缩略图/索引的失效处理。
func (s *FileService) Move(paths []string, destDir string, policy ConflictPolicy) (*TransferReport, error) {
	return s.transfer(paths, destDir, policy, opMove)
}

// Copy 把一批虚拟路径复制到 destDir。
//
// 保持历史语义（同名覆盖、遇到错误即中止）以兼容既有客户端；
// 需要逐项结果或别的冲突策略时直接用 transfer。
func (s *FileService) Copy(srcPaths []string, destDir string) error {
	report, err := s.transfer(srcPaths, destDir, ConflictOverwrite, opCopy)
	if err != nil {
		return err
	}
	for _, item := range report.Items {
		if item.Status == StatusFailed {
			return errors.New(item.Reason)
		}
	}
	return nil
}

func (s *FileService) WriteFile(virtualPath string, reader io.Reader) (int64, error) {
	abs, _, err := s.safeAbs(virtualPath)
	if err != nil {
		return 0, err
	}

	dir := filepath.Dir(abs)
	os.MkdirAll(dir, 0755)

	// 写锁：防止并发读取读到不完整文件
	s.LockFile(virtualPath)
	defer s.UnlockFile(virtualPath)

	tmpPath := fmt.Sprintf("%s.tmp.%d", abs, time.Now().UnixNano())
	f, err := os.Create(tmpPath)
	if err != nil {
		return 0, err
	}

	written, err := io.Copy(f, reader)
	if err != nil {
		f.Close()
		os.Remove(tmpPath)
		return 0, err
	}
	f.Close()

	if err := os.Rename(tmpPath, abs); err != nil {
		os.Remove(tmpPath)
		return 0, err
	}
	s.notifyWrite(virtualPath)
	return written, nil
}

// PendingWrite 是一次已落盘到临时文件、但尚未提交到目标路径的上传。
//
// 引入它的目的是让上传路径可以在「写完整个文件」之后再决定是否落盘：
// 内容去重需要完整 MD5，而 MD5 只有读完全部字节才能算出。把「暂存」与
// 「提交」拆开，就能在不重复读流的前提下做去重判定。
type PendingWrite struct {
	svc         *FileService
	virtualPath string
	absPath     string
	tmpPath     string
	MD5         string
	Size        int64
}

// UploadStagePrefix 是分片上传在目标目录内使用的暂存文件名前缀。
//
// 暂存文件必须与目标文件同目录：Complete 用 os.Rename 原子落盘，跨文件系统
// 会直接失败（EXDEV）——用户挂载点可能是另一块盘，而 data/uploads 一定不是。
// 代价是它出现在用户能看到的地方，所以列表 / 树 / 搜索都把它过滤掉。
const UploadStagePrefix = ".mininas-upload-"

// IsUploadStage 判断文件名是否是分片上传的暂存文件。
func IsUploadStage(name string) bool {
	return strings.HasPrefix(name, UploadStagePrefix) && strings.HasSuffix(name, ".part")
}

// UploadStagePath 返回目标文件同目录下的暂存文件路径，并按需创建目录。
func (s *FileService) UploadStagePath(virtualPath, fileName string) (string, error) {
	abs, _, err := s.safeAbs(virtualPath)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return filepath.Join(dir, fileName), nil
}

// StageFromExisting 把一个已经写好的暂存文件包装成待提交的上传。
//
// 分片上传把每个分片按偏移直写进暂存文件，因此落盘时只需要过一次 MD5
// （一次顺序读），不再像 StageFile 那样把整份内容重写一遍——慢盘上省掉的
// 是整个文件大小的写入量，对大视频尤其明显。
func (s *FileService) StageFromExisting(virtualPath, tmpPath string) (*PendingWrite, error) {
	abs, _, err := s.safeAbs(virtualPath)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(tmpPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	digest := md5.New()
	n, err := io.Copy(digest, f)
	if err != nil {
		return nil, err
	}
	if n != info.Size() {
		return nil, fmt.Errorf("stage file truncated: read %d of %d", n, info.Size())
	}

	return &PendingWrite{
		svc:         s,
		virtualPath: virtualPath,
		absPath:     abs,
		tmpPath:     tmpPath,
		MD5:         hex.EncodeToString(digest.Sum(nil)),
		Size:        n,
	}, nil
}

// StageFile 把 reader 的内容写入目标路径同目录下的临时文件，并计算 MD5。
func (s *FileService) StageFile(virtualPath string, reader io.Reader) (*PendingWrite, error) {
	abs, _, err := s.safeAbs(virtualPath)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
		return nil, err
	}

	tmpPath := fmt.Sprintf("%s.tmp.%d", abs, time.Now().UnixNano())
	f, err := os.Create(tmpPath)
	if err != nil {
		return nil, err
	}

	digest := md5.New()
	written, copyErr := io.Copy(io.MultiWriter(f, digest), reader)
	// 不在这里 f.Sync()：逐文件强制刷盘是同步任务的主要瓶颈。内容提交
	// （rename）后由 syncer 按目录批量 syncfs，见 PendingWrite.Commit。
	closeErr := f.Close()

	if copyErr != nil {
		os.Remove(tmpPath)
		return nil, copyErr
	}
	if closeErr != nil {
		os.Remove(tmpPath)
		return nil, closeErr
	}

	return &PendingWrite{
		svc:         s,
		virtualPath: virtualPath,
		absPath:     abs,
		tmpPath:     tmpPath,
		MD5:         hex.EncodeToString(digest.Sum(nil)),
		Size:        written,
	}, nil
}

// Commit 把临时文件原子地移动到目标路径。
func (p *PendingWrite) Commit() error {
	p.svc.LockFile(p.virtualPath)
	defer p.svc.UnlockFile(p.virtualPath)

	if err := os.Rename(p.tmpPath, p.absPath); err != nil {
		os.Remove(p.tmpPath)
		return err
	}
	p.tmpPath = ""
	// 登记目标目录，由后台按批 syncfs，避免每个文件各自阻塞一次刷盘。
	p.svc.syncer.mark(filepath.Dir(p.absPath))
	p.svc.notifyWrite(p.virtualPath)
	return nil
}

// Discard 丢弃暂存内容。已提交或已丢弃时是空操作。
func (p *PendingWrite) Discard() {
	if p.tmpPath == "" {
		return
	}
	os.Remove(p.tmpPath)
	p.tmpPath = ""
}

func (s *FileService) OpenFile(virtualPath string) (*os.File, error) {
	mount, _, rel := s.mountSvc.ResolveMount(virtualPath)
	if mount == nil {
		return nil, ErrMountNotFound
	}
	return os.Open(s.mountPath(mount, rel))
}

// Exists 判断虚拟路径是否对应一个已存在的普通文件。
func (s *FileService) Exists(virtualPath string) bool {
	mount, _, rel := s.mountSvc.ResolveMount(virtualPath)
	if mount == nil {
		return false
	}
	info, err := os.Stat(s.mountPath(mount, rel))
	return err == nil && !info.IsDir()
}

// Search 按文件名做包含匹配。virtualPath 为空表示全局搜索：遍历所有挂载点，
// 而不是从宿主根目录开始扫全盘；非空则只搜该挂载点内对应子目录。
func (s *FileService) Search(q string, virtualPath string) []model.FileInfo {
	type searchRoot struct {
		dir       string // 实际遍历的绝对路径
		mountName string
		base      string // 遍历起点相对挂载点根目录的路径
	}

	var roots []searchRoot
	if virtualPath != "" {
		mount, _, rel := s.mountSvc.ResolveMount(virtualPath)
		if mount == nil {
			return nil
		}
		roots = append(roots, searchRoot{
			dir:       s.mountPath(mount, rel),
			mountName: mount.Name,
			base:      rel,
		})
	} else {
		for _, m := range s.mountSvc.List() {
			mount := m
			roots = append(roots, searchRoot{
				dir:       s.mountPath(&mount, ""),
				mountName: mount.Name,
			})
		}
	}

	// 全局搜索跨多个挂载点，结果上限放宽一些；目录内搜索保持原有限制。
	limit := 100
	if virtualPath == "" {
		limit = 200
	}

	qLower := strings.ToLower(q)
	seen := make(map[string]bool)
	var results []model.FileInfo

	for _, root := range roots {
		filepath.Walk(root.dir, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			// 就地回收站（去重清理时建在挂载点内的 .mini-nas-trash）不参与搜索：
			// 里面全是用户已经决定清理的副本，搜出来只会让人以为没删干净。
			if info.IsDir() && info.Name() == trashDirName {
				return filepath.SkipDir
			}
			if !info.IsDir() && IsUploadStage(info.Name()) {
				return nil
			}
			if !strings.Contains(strings.ToLower(info.Name()), qLower) {
				return nil
			}

			relPath, err := filepath.Rel(root.dir, p)
			if err != nil {
				return nil
			}
			vp := filepath.Join(root.mountName, root.base, relPath)
			// 挂载点嵌套时会遍历到重复文件，按虚拟路径去重。
			if seen[vp] {
				return nil
			}
			seen[vp] = true
			results = append(results, model.FileInfo{
				Name:    info.Name(),
				Path:    vp,
				Size:    info.Size(),
				IsDir:   info.IsDir(),
				ModTime: info.ModTime().UnixMilli(),
				Mode:    info.Mode(),
			})

			if len(results) >= limit {
				return filepath.SkipAll
			}
			return nil
		})
		if len(results) >= limit {
			break
		}
	}

	return results
}

func copyPath(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(src, path)
			target := filepath.Join(dst, rel)
			if info.IsDir() {
				return os.MkdirAll(target, 0755)
			}
			return copyFile(path, target)
		})
	}
	return copyFile(src, dst)
}

func copyFile(src, dst string) error {
	r, err := os.Open(src)
	if err != nil {
		return err
	}
	defer r.Close()

	w, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer w.Close()

	_, err = io.Copy(w, r)
	return err
}
