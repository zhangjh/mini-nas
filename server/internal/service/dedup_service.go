package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/zhangjh/mini-nas/server/internal/model"
	"github.com/zhangjh/mini-nas/server/internal/store"
)

// hashFlushBatch 是扫描阶段批量写入指纹表的条数。
const hashFlushBatch = 500

// DedupOptions 控制重复扫描的行为。
type DedupOptions struct {
	// LargeFileThreshold 已废弃，保留字段只为不破坏既有的字面量写法。
	LargeFileThreshold int64
	// PartialHashBytes 已废弃：预筛改用等距抽样（SamplePoints/SampleBytes）。
	PartialHashBytes int64
	// SamplePoints 抽样点数量。16 点 × 4KB = 64KB/文件，与「只读前 64KB」
	// 同量级，但覆盖整个文件——头部相同、中段不同的文件不会被误判成重复。
	SamplePoints int
	// SampleBytes 单个采样点读取的字节数。
	SampleBytes int64
	// MaxScanFiles 单次扫描的文件数量上限，超出则中止，避免拖垮设备。
	MaxScanFiles int
	// HashWorkers 并发哈希协程数。NAS 多为机械盘，2~4 比较合适。
	HashWorkers int
	// ExcludePaths 不参与扫描的绝对路径前缀（服务端自身数据目录等）。
	ExcludePaths []string
}

// DefaultDedupOptions 返回一组保守的默认值。
func DefaultDedupOptions() DedupOptions {
	return DedupOptions{
		LargeFileThreshold: 50 * 1024 * 1024,
		// 8KB 而非 64KB：/mnt/nas 走 ntfs-3g，blksize=4096，64KB 要 16 次
		// 4KB 请求，8KB 只要 2 次。整盘 IOPS 只有约 100，读的次数比读的量重要。
		PartialHashBytes: 8 * 1024,
		SamplePoints:     16,
		SampleBytes:      4 * 1024,
		MaxScanFiles:     500000,
		// ntfs-3g 是用户态 FUSE，单次请求延迟高，靠并发掩盖延迟比增加单次
		// 读量有效。8 是实测的拐点，再高收益递减且会和前台请求抢 IO。
		HashWorkers: 8,
	}
}

// ResolveMode 指定重复文件的处理方式。
type ResolveMode string

const (
	// ResolveHardlink 用硬链接合并：多个路径指向同一份数据，磁盘只占一份。
	ResolveHardlink ResolveMode = "hardlink"
	// ResolveDelete 把冗余副本移入回收站，可恢复。
	ResolveDelete ResolveMode = "delete"
	// ResolvePurge 直接删除，不进回收站。给「确认无疑、不想白占一份空间」
	// 的场景用：回收站要和源文件同挂载点才能秒移（见 moveToTrash），
	// 而直接删除只动元数据，在 ntfs-3g 上也是毫秒级。
	ResolvePurge ResolveMode = "purge"
)

// trashDirName 是挂载点内回收站的目录名。
//
// 不能把所有回收站都放在服务端数据目录（DataDir/trash）：容器里 /data 与
// /host 是两个独立挂载点，rename(2) 跨挂载点必然返回 EXDEV，哪怕底下是同一块
// 磁盘。这时 os.Rename 会失败，代码退化成整文件复制——50MB 实测 1 秒，
// 1.3GB 的视频就是 26 秒，一页 20 组足以让用户以为「删不动」。
//
// 所以跨挂载点时就地建隐藏回收站，与源文件同挂载点，rename 直接生效。
const trashDirName = ".mini-nas-trash"

// ResolveRequest 是一次清理请求。
type ResolveRequest struct {
	Keep    string      `json:"keep"`
	Remove  []string    `json:"remove"`
	Mode    ResolveMode `json:"mode"`
	Confirm bool        `json:"confirm"`
}

// ResolveFailure 记录单个文件处理失败的原因。
type ResolveFailure struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ResolveResult 是清理结果。
type ResolveResult struct {
	Mode       ResolveMode      `json:"mode"`
	Merged     []string         `json:"merged"`
	Failed     []ResolveFailure `json:"failed"`
	FreedBytes int64            `json:"freed_bytes"`
}

// DedupService 负责内容去重的两条链路：
//
//   - 存量扫描：全库遍历，按「大小 → 部分哈希 → 全量哈希」三级收敛出重复组；
//   - 清理执行：把冗余副本合并为硬链接，或移入回收站。
//
// 上传路径的实时去重不在这里，由 HashService 直接支撑（见 api.Upload）。
type DedupService struct {
	db       *store.DB
	mountSvc *MountService
	hashSvc  *HashService
	opts     DedupOptions
	trashDir string

	mu      sync.Mutex
	running map[string]context.CancelFunc // jobID -> cancel
}

func NewDedupService(db *store.DB, mountSvc *MountService, hashSvc *HashService, opts DedupOptions, trashDir string) *DedupService {
	if opts.HashWorkers <= 0 {
		opts.HashWorkers = 8
	}
	if opts.SamplePoints <= 0 {
		opts.SamplePoints = 16
	}
	if opts.SampleBytes <= 0 {
		opts.SampleBytes = 4 * 1024
	}
	os.MkdirAll(trashDir, 0o755)
	return &DedupService{
		db:       db,
		mountSvc: mountSvc,
		hashSvc:  hashSvc,
		opts:     opts,
		trashDir: trashDir,
		running:  make(map[string]context.CancelFunc),
	}
}

// scanEntry 是扫描阶段收集到的候选文件。
type scanEntry struct {
	virtual string
	abs     string
	size    int64
	mtime   int64
}

// StartScan 启动一次存量扫描。roots 为空表示扫描全部挂载点。
//
// roots 是挂载点名或挂载点下的子路径，可同时传多个：用户按目录分范围扫描时，
// 分组结果必须一次算完——ReplaceGroups 是全量替换，分多次扫会互相覆盖。
//
// 同一时间只允许一个扫描任务：并发扫描会互相覆盖分组结果，且会把磁盘 IO 打满。
// 若已有任务在跑，直接返回该任务，调用方无需区分「新建」与「复用」。
func (s *DedupService) StartScan(roots []string) (*model.Job, error) {
	// 先解析范围再建任务：路径写错属于调用方错误，应该同步返回 400，
	// 而不是先落一个任务、再让它几毫秒后变成 FAILED。
	dirs, err := s.scanRoots(roots)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for jobID := range s.running {
		if job, err := s.db.GetJob(jobID); err == nil {
			return job, nil
		}
	}

	job := &model.Job{
		ID:        uuid.NewString(),
		Type:      "dedup_scan",
		State:     model.JobPending,
		Message:   "准备扫描",
		StartedAt: time.Now().UnixMilli(),
	}
	if _, err := s.db.CreateJob(*job); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.running[job.ID] = cancel

	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.running, job.ID)
			s.mu.Unlock()
			cancel()
		}()
		if err := s.runScan(ctx, job.ID, dirs); err != nil {
			// 主动取消不是故障：标记成 FAILED 会让界面弹「扫描失败」，
			// 而用户只是点了取消。
			if errors.Is(err, context.Canceled) {
				_ = s.db.SetJobState(job.ID, model.JobCanceled, "已取消")
				return
			}
			log.Printf("dedup scan %s failed: %v", job.ID, err)
			_ = s.db.FailJob(job.ID, err.Error())
		}
	}()

	return job, nil
}

// CancelScan 取消正在运行的扫描任务。
func (s *DedupService) CancelScan(jobID string) bool {
	s.mu.Lock()
	cancel, ok := s.running[jobID]
	s.mu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

// GetJob 读取扫描任务状态。
func (s *DedupService) GetJob(jobID string) (*model.Job, error) {
	return s.db.GetJob(jobID)
}

// ListJobs 列出最近的扫描任务。
func (s *DedupService) ListJobs(limit int) ([]model.Job, error) {
	return s.db.ListJobs("dedup_scan", limit)
}

// Stats 汇总重复分组与去重跳过的情况。
//
// 跳过统计走 VerifySkipTarget 校验后的口径：原件已被删除的悬空记录不计入，
// 否则「已节省字节」会在原件删掉之后永久虚高。
func (s *DedupService) Stats() (store.GroupStats, store.SkipStats, error) {
	g, err := s.db.GetGroupStats()
	if err != nil {
		return g, store.SkipStats{}, err
	}
	if s.hashSvc == nil {
		return g, store.SkipStats{}, nil
	}
	k, err := s.hashSvc.SkipStatsVerified()
	return g, k, err
}

// ListGroups 分页读取重复分组。
func (s *DedupService) ListGroups(page, pageSize int, minReclaim int64) ([]model.DupGroup, int, error) {
	return s.db.ListGroups(page, pageSize, minReclaim)
}

// runScan 是扫描主流程。
func (s *DedupService) runScan(ctx context.Context, jobID string, dirs []scanRoot) error {
	if err := s.db.SetJobState(jobID, model.JobRunning, "扫描目录"); err != nil {
		return err
	}

	// 分段计时。ntfs-3g 上各阶段耗时的量级差得很远（遍历分钟级、成组毫秒级），
	// 不打点就只能看到「整体慢」，没法判断该优化哪一段。
	started := time.Now()
	mark := func(stage string) {
		log.Printf("dedup scan %s: %s 完成，累计 %s",
			jobID, stage, time.Since(started).Round(time.Millisecond))
	}

	entries, err := s.collect(dirs, func(n int) {
		_ = s.db.UpdateJobProgress(jobID, int64(n), 0, fmt.Sprintf("已发现 %d 个文件", n))
	})
	if err != nil {
		return err
	}
	mark(fmt.Sprintf("目录遍历（%d 个文件）", len(entries)))
	if len(entries) > s.opts.MaxScanFiles {
		return fmt.Errorf("文件数量 %d 超过上限 %d，请缩小扫描范围", len(entries), s.opts.MaxScanFiles)
	}

	// ---- 同名同大小直接成组（零 IO）----
	//
	// 这是整个扫描能在 ntfs-3g 上跑得动的关键。
	//
	// /mnt/nas 是 NTFS 经 ntfs-3g 挂载（fuseblk, blksize=4096）：读 64KB 要拆成
	// 16 次 4KB 请求，实测整盘约 100 IOPS、不到 1MB/s。1.4 万个文件各读 64KB
	// 就是 22 万次 IO，几十分钟都跑不完。
	//
	// 而同步产生的重复文件名完全一致（IMG_0001.jpg 在两个目录各一份），按
	// basename + 大小分组就能直接定案，一个字节都不用读。这类占绝大多数。
	//
	// 代价：同名同大小但内容不同的文件会被判成重复。用户点清理前会看封面图
	// 核对，delete 模式还有回收站兜底，这个取舍是划算的。
	candidates := groupBySize(entries)
	var (
		sameName []model.DupGroup
		rest     []scanEntry
	)
	for _, group := range candidates {
		byName := make(map[string][]scanEntry, len(group))
		for _, e := range group {
			name := filepath.Base(e.virtual)
			byName[name] = append(byName[name], e)
		}
		for name, members := range byName {
			if len(members) >= 2 {
				sameName = append(sameName, newDupGroup("name:"+name, members))
				continue
			}
			rest = append(rest, members...)
		}
	}

	log.Printf("dedup scan %s: 同名组 %d 组覆盖 %d 个文件（零 IO），其余 %d 个需读盘",
		jobID, len(sameName), countMembers(sameName), len(rest))
	mark("同名分组")

	if len(sameName) == 0 && len(rest) == 0 {
		if err := s.db.ReplaceGroups(nil); err != nil {
			return err
		}
		return s.db.SetJobState(jobID, model.JobDone, "未发现大小相同的文件")
	}

	flat := rest
	if len(flat) == 0 {
		// 全是同名重复，不必读盘。
		sort.Slice(sameName, func(i, j int) bool {
			return sameName[i].Reclaimable > sameName[j].Reclaimable
		})
		if err := s.db.ReplaceGroups(sameName); err != nil {
			return err
		}
		return s.db.SetJobState(jobID, model.JobDone,
			fmt.Sprintf("扫描完成：%d 组重复，可释放 %s（同名直判，未读盘）",
				len(sameName), humanBytes(sumReclaimable(sameName))))
	}

	// ---- 阶段零：复用已落库的全量指纹 ----
	//
	// 上一轮扫描的阶段二已经把读过的文件全量 MD5 写进 file_hash，这里整批取
	// 回来复用，命中的文件完全不碰磁盘。这是「第二次扫描秒级完成」的关键：
	// 首次扫描的 IO 代价是逃不掉的，但没有任何理由每次都付一遍。
	//
	// 判据是「大小 + mtime」双一致。只比大小会漏掉同名同大小但内容被替换的
	// 情况；只比 mtime 会漏掉 touch 过但内容没变的文件——后者是保守方向，
	// 顶多多算一次，不会误判。
	_ = s.db.UpdateJobProgress(jobID, 0, int64(len(flat)), "读取已有指纹")

	paths := make([]string, len(flat))
	for i, e := range flat {
		paths[i] = e.virtual
	}
	cached, err := s.db.ListFileHashesByPaths(paths)
	if err != nil {
		// 缓存读不出来只退化到全量重算，不该让整次扫描失败。
		log.Printf("dedup scan %s: read cached hashes: %v", jobID, err)
		cached = nil
	}

	// byFingerprint 累积「预筛指纹 -> 成员」，是成组的第一来源。
	//
	// 缓存命中的文件与本次算出来的文件必须汇到同一个容器：A 命中缓存、
	// B 是新文件、两者内容相同，只有合并后才会成组。分两个 map 各算各的
	// 会让这层关系凭空消失。
	byFingerprint := make(map[string][]scanEntry)
	need := make([]scanEntry, 0, len(flat))
	for _, e := range flat {
		h, ok := cached[e.virtual]
		// 版本号必须一致：调整过采样参数后，旧指纹和新指纹属于不同的哈希
		// 空间，拿来比对会造出假重复。
		if ok && h.Size == e.size && h.MTime == e.mtime &&
			h.SampleVer == SampleVersion && h.SampleHash != "" {
			byFingerprint[h.SampleHash] = append(byFingerprint[h.SampleHash], e)
			continue
		}
		need = append(need, e)
	}
	reused := len(flat) - len(need)
	log.Printf("dedup scan %s: 候选 %d 个，复用指纹 %d 个，需读盘 %d 个",
		jobID, len(flat), reused, len(need))

	var (
		done     atomic.Int64
		totalNow atomic.Int64 // 阶段二会换一套分母，用原子量避免与上报协程竞态
		phase    atomic.Int32 // 1=前 64KB 预筛，2=等距采样确认
	)
	totalNow.Store(int64(len(need)))

	// 进度上报放在独立协程，按固定节拍写库。
	//
	// 之前是在哈希消费循环里直接调 report()：SQLite 一次提交实测 34ms，且要和
	// 页面请求抢写锁，实测把消费端拖到每 7 秒才处理一个文件——磁盘明明在读
	// 27MB/s，进度却几乎不动。上报是旁路信息，不能挂在数据通路上。
	//
	// 无条件启动：阶段一可能整个跳过（指纹全部命中缓存），但阶段二仍要跑，
	// 那时同样需要进度。
	stopReport := make(chan struct{})
	var stopOnce sync.Once
	stopReporting := func() { stopOnce.Do(func() { close(stopReport) }) }
	defer stopReporting()

	if len(need) > 0 {
		msg := "计算内容指纹"
		if reused > 0 {
			// 把复用数写进文案，否则用户看到分母突然从 13895 变成 500
			// 会以为是漏扫了文件。
			msg = fmt.Sprintf("计算内容指纹（已复用 %d 个指纹，无需读盘）", reused)
		}
		_ = s.db.UpdateJobProgress(jobID, 0, int64(len(need)), msg)
	}
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stopReport:
				return
			case <-t.C:
				den := totalNow.Load()
				if den <= 0 {
					// 分母为 0 时前端会算出 NaN，兜一个 1。
					den = 1
				}
				msg := fmt.Sprintf("计算内容指纹 %d/%d", done.Load(), den)
				if phase.Load() == 2 {
					msg = fmt.Sprintf("校验候选重复（等距采样）%d/%d", done.Load(), den)
				}
				_ = s.db.UpdateJobProgress(jobID, done.Load(), den, msg)
			}
		}
	}()

	// ---- 阶段一：前 64KB 顺序读 ----
	//
	// 为什么是「前 64KB」而不是「等距采样」：这一步对每个候选文件都要开一次
	// 读，IO 模式比算法更决定快慢。一次顺序读 64KB 只产生一个 IO；16 点采样
	// 是 16 次随机 seek，在 fuseblk / 机械盘上 IOPS 直接放大 16 倍——实测
	// 1.4 万文件的扫描从 25 秒涨到几分钟，就是这个原因。
	//
	// 采样留给阶段二：那里只剩少量真重复文件，随机 seek 的代价可以忽略。
	if len(need) > 0 {
		prefilter := s.groupByHash(ctx, need, func(e scanEntry) (string, error) {
			return PartialMD5(e.abs, s.opts.PartialHashBytes)
		}, &done)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// 落库供下次扫描复用。只写 sample_hash，绝不碰 md5 列——那一列是
		// 上传去重要用的全量指纹。
		now := time.Now().UnixMilli()
		pending := make([]model.FileHash, 0, hashFlushBatch)
		flush := func() {
			if len(pending) == 0 {
				return
			}
			if err := s.db.UpsertSampleHashes(pending); err != nil {
				log.Printf("persist prefilter hash: %v", err)
			}
			pending = pending[:0]
		}
		for hash, members := range prefilter {
			for _, m := range members {
				pending = append(pending, model.FileHash{
					Path:       m.virtual,
					Size:       m.size,
					MTime:      m.mtime,
					SampleHash: hash,
					SampleVer:  SampleVersion,
					ComputedAt: now,
				})
			}
			if len(pending) >= hashFlushBatch {
				flush()
			}
			byFingerprint[hash] = append(byFingerprint[hash], members...)
		}
		flush()
		mark(fmt.Sprintf("阶段一 前 %d 字节预筛（%d 个文件）", s.opts.PartialHashBytes, len(need)))
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// ---- 分流：装得下预筛窗口的组直接定案，其余进阶段二 ----
	//
	// 独立于 need 是否为空：指纹全部命中缓存时阶段一整个跳过，但缓存里存的
	// 同样是「前 64KB」指纹，一样需要抽样确认。否则第二次扫描会直接输出未经
	// 确认的分组，与第一次的结果对不上。
	final := make(map[string][]scanEntry, len(byFingerprint))
	var verify []scanEntry
	for hash, members := range byFingerprint {
		if len(members) < 2 {
			continue
		}
		// 装得下预筛窗口的文件，前 64KB 就是全文，不必再读一遍。
		if members[0].size <= s.opts.PartialHashBytes {
			final[hash] = members
			continue
		}
		verify = append(verify, members...)
	}

	// ---- 阶段二：等距采样确认 ----
	//
	// 只对「大小相同且前 64KB 也相同」的子集做。头部相同不代表全文相同
	// ——同一段视频的剪辑版就是这样，前 64KB 完全一致而中段不同。
	// 采样点散布在整个文件里，能把这批假重复筛掉。
	var confirmed []model.DupGroup
	if len(verify) > 0 {
		phase.Store(int32(2))
		done.Store(0)
		totalNow.Store(int64(len(verify)))
		_ = s.db.UpdateJobProgress(jobID, 0, int64(len(verify)), "校验候选重复（等距采样）")

		for hash, members := range s.groupByHash(ctx, verify, func(e scanEntry) (string, error) {
			return SampledMD5(e.abs, e.size, s.opts.SamplePoints, s.opts.SampleBytes)
		}, &done) {
			if len(members) < 2 {
				continue
			}
			confirmed = append(confirmed, newDupGroup(hash, members))
		}
		mark(fmt.Sprintf("阶段二 等距采样确认（%d 个文件）", len(verify)))
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	results := make([]model.DupGroup, 0, len(sameName)+len(final)+len(confirmed))
	results = append(results, sameName...)
	for hash, members := range final {
		results = append(results, newDupGroup(hash, members))
	}
	results = append(results, confirmed...)

	// 先停上报再写终态，否则最后一条「计算内容指纹 x/y」可能覆盖「完成，发现 N 组」。
	stopReporting()

	sort.Slice(results, func(i, j int) bool {
		return results[i].Reclaimable > results[j].Reclaimable
	})
	if err := s.db.ReplaceGroups(results); err != nil {
		return err
	}

	// 扫描顺带刷新了指纹表，下次扫描可直接复用。
	_ = s.db.UpdateJobProgress(jobID, totalNow.Load(), totalNow.Load(),
		fmt.Sprintf("完成，发现 %d 组重复", len(results)))
	return s.db.SetJobState(jobID, model.JobDone,
		fmt.Sprintf("扫描完成：%d 组重复，可释放 %s", len(results), humanBytes(sumReclaimable(results))))
}

// collect 遍历目标目录，返回大小大于 0 的候选文件。
//
// 服务端自身的缓存目录（缩略图、回收站、模型）必须排除，否则会把
// 自己产生的文件也算进重复统计。
func (s *DedupService) collect(scanDirs []scanRoot, onProgress func(int)) ([]scanEntry, error) {
	var (
		entries []scanEntry
		mu      sync.Mutex
	)

	for _, r := range scanDirs {
		walkErr := filepath.WalkDir(r.abs, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil // 忽略无权限等局部错误
			}
			if s.excluded(p) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				// 就地回收站不参与扫描：里面全是用户已经决定清理的副本，
				// 再扫进来会重新成组，而且会越积越多。
				if d.Name() == trashDirName {
					return filepath.SkipDir
				}
				return nil
			}

			info, err := d.Info()
			if err != nil || info.Size() <= 0 {
				return nil
			}

			rel, err := filepath.Rel(r.abs, p)
			if err != nil {
				return nil
			}

			mu.Lock()
			entries = append(entries, scanEntry{
				virtual: filepath.ToSlash(filepath.Join(r.name, rel)),
				abs:     p,
				size:    info.Size(),
				mtime:   info.ModTime().UnixMilli(),
			})
			n := len(entries)
			mu.Unlock()

			if onProgress != nil && n%500 == 0 {
				onProgress(n)
			}
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
	}

	return entries, nil
}

type scanRoot struct {
	name string
	abs  string
}

// scanRoots 把用户选择的虚拟路径解析为可遍历的绝对目录。
//
// 空列表表示全部挂载点。子路径（如 "照片/2021"）也支持：ResolveMount
// 返回挂载名与相对路径，两者拼回去就是该子目录的虚拟前缀。
func (s *DedupService) scanRoots(roots []string) ([]scanRoot, error) {
	if len(roots) == 0 {
		mounts := s.mountSvc.List()
		if len(mounts) == 0 {
			return nil, fmt.Errorf("没有可扫描的挂载点")
		}
		out := make([]scanRoot, 0, len(mounts))
		for _, m := range mounts {
			abs := s.hashSvc.AbsPathOf(m.Name)
			if abs == "" {
				continue
			}
			if info, err := os.Stat(abs); err != nil || !info.IsDir() {
				continue
			}
			out = append(out, scanRoot{name: m.Name, abs: abs})
		}
		return out, nil
	}

	out := make([]scanRoot, 0, len(roots))
	for _, root := range roots {
		root = strings.Trim(strings.TrimSpace(root), "/")
		if root == "" {
			continue
		}
		abs := s.hashSvc.AbsPathOf(root)
		if abs == "" {
			return nil, fmt.Errorf("路径不存在: %s", root)
		}
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("目录不可用: %s", root)
		}
		mount, _, _ := s.mountSvc.ResolveMount(root)
		if mount == nil {
			return nil, fmt.Errorf("挂载点不存在: %s", root)
		}
		out = append(out, scanRoot{name: root, abs: abs})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("没有可扫描的目录")
	}
	return out, nil
}

func (s *DedupService) excluded(abs string) bool {
	for _, p := range s.opts.ExcludePaths {
		if p == "" {
			continue
		}
		if abs == p || strings.HasPrefix(abs, p+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// groupByHash 并发计算指纹并按指纹分组。
//
// hashOf 决定用哪种指纹（抽样、部分、全量）。传函数而不是布尔开关，是因为
// 三种指纹的语义差异很大，`groupByHash(..., false, ...)` 这种调用点读起来
// 完全看不出在用哪个算法。
//
// 落库不在这里做：抽样指纹和全量 MD5 要写不同的列，由调用方按语义决定。
func (s *DedupService) groupByHash(ctx context.Context, entries []scanEntry, hashOf func(scanEntry) (string, error), done *atomic.Int64) map[string][]scanEntry {
	type result struct {
		hash  string
		entry scanEntry
	}

	jobs := make(chan scanEntry)
	results := make(chan result, s.opts.HashWorkers*2)

	var wg sync.WaitGroup
	for i := 0; i < s.opts.HashWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range jobs {
				sum, err := hashOf(e)
				if err != nil {
					log.Printf("hash %s: %v", e.abs, err)
					continue
				}
				results <- result{hash: sum, entry: e}
			}
		}()
	}

	go func() {
		defer close(jobs)
		for _, e := range entries {
			select {
			case <-ctx.Done():
				return
			case jobs <- e:
			}
		}
	}()

	go func() {
		wg.Wait()
		close(results)
	}()

	out := make(map[string][]scanEntry)
	for r := range results {
		out[r.hash] = append(out[r.hash], r.entry)
		if done != nil {
			done.Add(1)
		}
	}
	return out
}

// Resolve 执行清理：把 remove 中的文件合并到 keep，或移入回收站。
//
// 安全约束：
//   - 必须显式 confirm；
//   - keep 必须存在且不在 remove 中；
//   - 硬链接先在临时路径建链，成功后再原子替换，避免「先删后链失败」丢数据。
//
// 这里**不做全量 MD5 复核**，判定完全依赖扫描阶段的抽样指纹。
//
// 这是一个明确的取舍：抽样判错的代价，delete 模式下有回收站兜底（可按原
// 虚拟路径恢复），且用户点确认前会看封面图核对；换来的是清理一批大文件时
// 不必再把它们整份读一遍。复核量等于本次要删的文件数，对几百 MB 的视频
// 副本就是几十秒的等待，用户已明确表示不接受。
//
// 前提是「重复大多来自不同时期同步产生的同名文件」——这类文件是真重复，
// 抽样指纹足以判定。若将来要支持「内容相近但不相同」的清理场景，必须把
// 复核加回来：零填充的稀疏文件、同模板生成的容器文件，采样点可能全都相同
// 而内容不同，hardlink 模式下误判不可恢复。
func (s *DedupService) Resolve(req ResolveRequest) (*ResolveResult, error) {
	if !req.Confirm {
		return nil, fmt.Errorf("需要确认后才能执行清理")
	}
	if req.Keep == "" || len(req.Remove) == 0 {
		return nil, fmt.Errorf("必须指定保留文件与待清理文件")
	}
	if req.Mode == "" {
		req.Mode = ResolveHardlink
	}
	if req.Mode != ResolveHardlink && req.Mode != ResolveDelete && req.Mode != ResolvePurge {
		return nil, fmt.Errorf("不支持的处理方式: %s", req.Mode)
	}

	keepAbs := s.hashSvc.AbsPathOf(req.Keep)
	if keepAbs == "" {
		return nil, fmt.Errorf("保留文件路径无效: %s", req.Keep)
	}
	if info, err := os.Stat(keepAbs); err != nil || info.IsDir() {
		return nil, fmt.Errorf("保留文件不存在: %s", req.Keep)
	}

	result := &ResolveResult{Mode: req.Mode}
	ts := time.Now().Format("20060102-150405")

	for _, p := range req.Remove {
		if p == req.Keep {
			result.Failed = append(result.Failed, ResolveFailure{Path: p, Reason: "不能清理保留文件本身"})
			continue
		}
		abs := s.hashSvc.AbsPathOf(p)
		if abs == "" {
			result.Failed = append(result.Failed, ResolveFailure{Path: p, Reason: "路径无效"})
			continue
		}
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			result.Failed = append(result.Failed, ResolveFailure{Path: p, Reason: "文件不存在"})
			continue
		}
		size := info.Size()

		var opErr error
		switch req.Mode {
		case ResolveHardlink:
			opErr = hardlinkOver(keepAbs, abs)
		case ResolveDelete:
			opErr = s.moveToTrash(abs, p, ts)
		case ResolvePurge:
			opErr = os.Remove(abs)
		}
		if opErr != nil {
			result.Failed = append(result.Failed, ResolveFailure{Path: p, Reason: opErr.Error()})
			continue
		}

		result.Merged = append(result.Merged, p)
		if req.Mode == ResolveDelete || req.Mode == ResolvePurge {
			result.FreedBytes += size
			_ = s.hashSvc.Forget(p)
		}
		_ = s.hashSvc.ForgetSkip(p)
	}

	if len(result.Merged) > 0 {
		if err := s.db.RemoveGroupsContaining(result.Merged); err != nil {
			log.Printf("remove groups after resolve: %v", err)
		}
	}
	return result, nil
}

// hardlinkOver 让 dst 变成 src 的硬链接。
//
// 先在 dst 同目录建临时链接再 rename 覆盖，保证任何一步失败都不会
// 破坏 dst 原有数据（跨文件系统、文件系统不支持硬链接时会在此失败）。
func hardlinkOver(src, dst string) error {
	tmp := dst + ".mininas-link.tmp"
	_ = os.Remove(tmp)

	if err := os.Link(src, tmp); err != nil {
		return fmt.Errorf("创建硬链接失败（可能跨文件系统或文件系统不支持）: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换文件失败: %w", err)
	}
	return nil
}

// moveToTrash 把文件移入回收站，保留原虚拟路径结构便于恢复。
//
// 优先放服务端数据目录下的统一回收站。但容器里 /data 与 /host 是两个独立
// 挂载点，rename(2) 只要跨挂载点就返回 EXDEV，哪怕底下是同一块磁盘
// （实测 st_dev 相同，inode 却变了，说明走的是复制）。这时改到源文件所在
// 挂载点内建 .mini-nas-trash——同挂载点内 rename 只动元数据，1.3GB 的
// 视频也是毫秒级。
//
// 只有就地 rename 也失败时才退化为复制后删源：慢，但至少不丢文件。
func (s *DedupService) moveToTrash(abs, virtual, ts string) error {
	rel := filepath.FromSlash(virtual)

	dst := filepath.Join(s.trashDir, ts, rel)
	err := renameInto(abs, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}

	if root := s.mountRootOf(virtual); root != "" {
		local := filepath.Join(root, trashDirName, ts, rel)
		if err := renameInto(abs, local); err == nil {
			return nil
		}
	}

	if err := copyFile(abs, dst); err != nil {
		return err
	}
	return os.Remove(abs)
}

// renameInto 建好父目录后 rename。
func renameInto(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Rename(src, dst)
}

// mountRootOf 返回虚拟路径所属挂载点在进程内的绝对根。
//
// 用 AbsPathOf 减去相对路径得到，而不是拼 HOST_ROOT：本地挂载（默认上传
// 目录）本身就挂在容器内，再叠 HOST_ROOT 会得到不存在的路径。
func (s *DedupService) mountRootOf(virtual string) string {
	abs := s.hashSvc.AbsPathOf(virtual)
	if abs == "" {
		return ""
	}
	_, _, rel := s.mountSvc.ResolveMount(virtual)
	if rel == "" {
		return abs
	}
	root := strings.TrimSuffix(abs, string(filepath.Separator)+filepath.FromSlash(rel))
	if root == "" || root == abs {
		return ""
	}
	return root
}

// newDupGroup 把同一指纹下的成员组装成一个重复组。
//
// 成员按路径字典序排列，Members 与 MemberInfos 必须同序——前者给清理接口用，
// 后者给界面渲染用，顺序不一致会让「保留哪一份」的默认值指到别的文件。
func newDupGroup(hash string, members []scanEntry) model.DupGroup {
	sorted := make([]scanEntry, len(members))
	copy(sorted, members)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].virtual < sorted[j].virtual })

	paths := make([]string, 0, len(sorted))
	infos := make([]model.DupMember, 0, len(sorted))
	for _, m := range sorted {
		paths = append(paths, m.virtual)
		infos = append(infos, model.DupMember{Path: m.virtual, MTime: m.mtime})
	}
	return model.DupGroup{
		ID:          uuid.NewString(),
		MD5:         hash,
		Size:        sorted[0].size,
		MemberCount: len(sorted),
		Reclaimable: sorted[0].size * int64(len(sorted)-1),
		CreatedAt:   time.Now().UnixMilli(),
		Members:     paths,
		MemberInfos: infos,
	}
}

func groupBySize(entries []scanEntry) [][]scanEntry {
	bySize := make(map[int64][]scanEntry, len(entries)/2)
	for _, e := range entries {
		bySize[e.size] = append(bySize[e.size], e)
	}

	out := make([][]scanEntry, 0, len(bySize))
	for _, group := range bySize {
		if len(group) >= 2 {
			out = append(out, group)
		}
	}
	// 大组优先，让用户更早看到收益最大的结果。
	sort.Slice(out, func(i, j int) bool {
		return len(out[i])*int(out[i][0].size) > len(out[j])*int(out[j][0].size)
	})
	return out
}

func sumReclaimable(groups []model.DupGroup) int64 {
	var total int64
	for _, g := range groups {
		total += g.Reclaimable
	}
	return total
}

// countMembers 统计一组重复分组覆盖的文件数。
func countMembers(groups []model.DupGroup) int {
	n := 0
	for _, g := range groups {
		n += g.MemberCount
	}
	return n
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	value := float64(n)
	for _, u := range units {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.1f %s", value, u)
		}
	}
	return fmt.Sprintf("%.1f EB", value/unit)
}
