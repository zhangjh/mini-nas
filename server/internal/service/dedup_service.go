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
		PartialHashBytes:   64 * 1024,
		SamplePoints:       16,
		SampleBytes:        4 * 1024,
		MaxScanFiles:       500000,
		HashWorkers:        4,
	}
}

// ResolveMode 指定重复文件的处理方式。
type ResolveMode string

const (
	// ResolveHardlink 用硬链接合并：多个路径指向同一份数据，磁盘只占一份。
	ResolveHardlink ResolveMode = "hardlink"
	// ResolveDelete 把冗余副本移入回收站，可恢复。
	ResolveDelete ResolveMode = "delete"
)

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
		opts.HashWorkers = 4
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

	entries, err := s.collect(dirs, func(n int) {
		_ = s.db.UpdateJobProgress(jobID, int64(n), 0, fmt.Sprintf("已发现 %d 个文件", n))
	})
	if err != nil {
		return err
	}
	if len(entries) > s.opts.MaxScanFiles {
		return fmt.Errorf("文件数量 %d 超过上限 %d，请缩小扫描范围", len(entries), s.opts.MaxScanFiles)
	}

	candidates := groupBySize(entries)
	flat := make([]scanEntry, 0, len(entries))
	for _, group := range candidates {
		flat = append(flat, group...)
	}
	if len(flat) == 0 {
		if err := s.db.ReplaceGroups(nil); err != nil {
			return err
		}
		return s.db.SetJobState(jobID, model.JobDone, "未发现大小相同的文件")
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

	// byFingerprint 累积「抽样指纹 -> 成员」，是最终成组的唯一来源。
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
		totalNow atomic.Int64
	)
	totalNow.Store(int64(len(need)))

	// 进度上报放在独立协程，按固定节拍写库。
	//
	// 之前是在哈希消费循环里直接调 report()：SQLite 一次提交实测 34ms，且要和
	// 页面请求抢写锁，实测把消费端拖到每 7 秒才处理一个文件——磁盘明明在读
	// 27MB/s，进度却几乎不动。上报是旁路信息，不能挂在数据通路上。
	stopReport := make(chan struct{})
	var stopOnce sync.Once
	stopReporting := func() { stopOnce.Do(func() { close(stopReport) }) }
	defer stopReporting()

	// 全部命中缓存时不必起上报协程：没有读盘进度可报，剩下的成组是毫秒级。
	if len(need) > 0 {
		msg := "计算内容指纹"
		if reused > 0 {
			// 把复用数写进文案，否则用户看到分母突然从 13895 变成 500
			// 会以为是漏扫了文件。
			msg = fmt.Sprintf("计算内容指纹（已复用 %d 个指纹，无需读盘）", reused)
		}
		_ = s.db.UpdateJobProgress(jobID, 0, int64(len(need)), msg)
		go func() {
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for {
				select {
				case <-stopReport:
					return
				case <-t.C:
					_ = s.db.UpdateJobProgress(jobID, done.Load(), totalNow.Load(),
						fmt.Sprintf("计算内容指纹 %d/%d", done.Load(), totalNow.Load()))
				}
			}
		}()
	}

	// ---- 抽样指纹：对未命中的候选算等距采样指纹 ----
	//
	// 读取量与「只读前 64KB」同量级（16 × 4KB），但覆盖整个文件：一段 1GB
	// 视频若只有中段不同，只看头部的方案会把它判成重复，抽样不会。
	//
	// 这是**候选判据**，不是最终判据。零填充的稀疏文件、同模板生成的容器
	// 文件，采样点可能全都相同而内容不同，所以清理前还要过一遍全量 MD5
	// （见 Resolve）。
	if len(need) > 0 {
		sampled := s.groupByHash(ctx, need, func(e scanEntry) (string, error) {
			return SampledMD5(e.abs, e.size, s.opts.SamplePoints, s.opts.SampleBytes)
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
				log.Printf("persist sample_hash: %v", err)
			}
			pending = pending[:0]
		}
		for hash, members := range sampled {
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
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// 分母会是 0（全部命中缓存），进度条停在 0% 直到终态才跳满，观感像卡死。
	// 直接报满，反正接下来的成组是毫秒级。
	if len(need) == 0 {
		_ = s.db.UpdateJobProgress(jobID, int64(len(flat)), int64(len(flat)),
			fmt.Sprintf("指纹全部复用（%d 个），整理结果", reused))
	}

	results := make([]model.DupGroup, 0, len(byFingerprint))
	for hash, members := range byFingerprint {
		if len(members) < 2 {
			continue
		}
		results = append(results, newDupGroup(hash, members))
	}

	// 先停上报再写终态，否则最后一条「计算内容指纹 x/y」可能覆盖「完成，发现 N 组」。
	stopReporting()

	sort.Slice(results, func(i, j int) bool {
		return results[i].Reclaimable > results[j].Reclaimable
	})
	if err := s.db.ReplaceGroups(results); err != nil {
		return err
	}

	// 扫描顺带刷新了指纹表（见 runScan 的抽样段落），下次扫描可直接复用。
	//
	// 措辞里点明「清理前逐份全量校验」：扫描用的是抽样指纹，只是候选判据，
	// 不能让用户以为看到结果就已经逐字节确认过了。
	_ = s.db.UpdateJobProgress(jobID, totalNow.Load(), totalNow.Load(),
		fmt.Sprintf("完成，发现 %d 组重复", len(results)))
	return s.db.SetJobState(jobID, model.JobDone,
		fmt.Sprintf("扫描完成：%d 组重复，可释放 %s（清理前会逐份全量校验）",
			len(results), humanBytes(sumReclaimable(results))))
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
//   - **每个待清理文件都要与 keep 做全量 MD5 比对**，不一致直接跳过；
//   - 硬链接先在临时路径建链，成功后再原子替换，避免「先删后链失败」丢数据。
//
// 全量校验这一步不能省。扫描阶段用的是等距抽样指纹，只是「值得进一步确认」
// 的候选判据：零填充的稀疏文件、同模板生成的容器文件，采样点可能全都相同
// 而实际内容不同。抽样判错的代价是删掉一个并不重复的文件——hardlink 模式
// 下连回收站都救不回来，属于不可逆的数据损坏。
//
// 校验量等于用户这一次真正要清理的文件数，不是全库重复集，所以多花的几秒
// 与「扫描要快」的诉求并不冲突。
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
	if req.Mode != ResolveHardlink && req.Mode != ResolveDelete {
		return nil, fmt.Errorf("不支持的处理方式: %s", req.Mode)
	}

	keepAbs := s.hashSvc.AbsPathOf(req.Keep)
	if keepAbs == "" {
		return nil, fmt.Errorf("保留文件路径无效: %s", req.Keep)
	}
	if info, err := os.Stat(keepAbs); err != nil || info.IsDir() {
		return nil, fmt.Errorf("保留文件不存在: %s", req.Keep)
	}

	// 一次性把 keep 与全部 remove 的全量 MD5 算出来。keep 算失败就整体中止：
	// 没有基准，任何比对都没有意义，宁可什么都不做。
	targets := make([]string, 0, len(req.Remove)+1)
	targets = append(targets, req.Keep)
	for _, p := range req.Remove {
		if p != req.Keep {
			targets = append(targets, p)
		}
	}
	sums := s.fullMD5Batch(targets)

	keepSum, ok := sums[req.Keep]
	if !ok {
		return nil, fmt.Errorf("保留文件全量校验失败，已中止（未做任何改动）: %s", req.Keep)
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

		sum, ok := sums[p]
		if !ok {
			result.Failed = append(result.Failed, ResolveFailure{Path: p, Reason: "全量校验失败，已跳过"})
			continue
		}
		if sum != keepSum {
			result.Failed = append(result.Failed, ResolveFailure{
				Path:   p,
				Reason: "全量校验不一致：与保留文件内容并不相同，已跳过",
			})
			continue
		}

		size := info.Size()
		var opErr error
		switch req.Mode {
		case ResolveHardlink:
			opErr = hardlinkOver(keepAbs, abs)
		case ResolveDelete:
			opErr = s.moveToTrash(abs, p, ts)
		}
		if opErr != nil {
			result.Failed = append(result.Failed, ResolveFailure{Path: p, Reason: opErr.Error()})
			continue
		}

		result.Merged = append(result.Merged, p)
		if req.Mode == ResolveDelete {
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

// fullMD5Batch 并发计算一批虚拟路径的全量 MD5。
//
// 库里已有未过期全量指纹的直接复用——清理前校验与上传去重共用 md5 列，
// 同一份文件被校验过多次时不值得重复读盘。
//
// 失败或路径无效的文件不出现在返回值里，调用方据此跳过，不要用空串表示
// 失败（空串本身可能是合法指纹，区分不开）。
func (s *DedupService) fullMD5Batch(paths []string) map[string]string {
	out := make(map[string]string, len(paths))
	var mu sync.Mutex

	workers := s.opts.HashWorkers
	if workers <= 0 {
		workers = 4
	}

	jobs := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				abs := s.hashSvc.AbsPathOf(p)
				if abs == "" {
					continue
				}
				info, err := os.Stat(abs)
				if err != nil || info.IsDir() {
					continue
				}
				mtime := info.ModTime().UnixMilli()

				if h, err := s.db.GetFileHash(p); err == nil && h.MD5 != "" &&
					h.Size == info.Size() && h.MTime == mtime {
					mu.Lock()
					out[p] = h.MD5
					mu.Unlock()
					continue
				}

				sum, err := MD5File(abs)
				if err != nil {
					log.Printf("verify md5 %s: %v", p, err)
					continue
				}
				_ = s.db.UpsertFileHash(model.FileHash{
					Path:       p,
					Size:       info.Size(),
					MTime:      mtime,
					MD5:        sum,
					ComputedAt: time.Now().UnixMilli(),
				})
				mu.Lock()
				out[p] = sum
				mu.Unlock()
			}
		}()
	}

	for _, p := range paths {
		jobs <- p
	}
	close(jobs)
	wg.Wait()
	return out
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
func (s *DedupService) moveToTrash(abs, virtual, ts string) error {
	dst := filepath.Join(s.trashDir, ts, filepath.FromSlash(virtual))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(abs, dst); err == nil {
		return nil
	}
	// 跨文件系统时退化为复制后删除。
	if err := copyFile(abs, dst); err != nil {
		return err
	}
	return os.Remove(abs)
}

// newDupGroup 把同一指纹下的成员组装成一个重复组。
func newDupGroup(hash string, members []scanEntry) model.DupGroup {
	paths := make([]string, 0, len(members))
	for _, m := range members {
		paths = append(paths, m.virtual)
	}
	sort.Strings(paths)
	return model.DupGroup{
		ID:          uuid.NewString(),
		MD5:         hash,
		Size:        members[0].size,
		MemberCount: len(members),
		Reclaimable: members[0].size * int64(len(members)-1),
		CreatedAt:   time.Now().UnixMilli(),
		Members:     paths,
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
