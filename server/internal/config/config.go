package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

type Config struct {
	Port      int             `json:"port"`
	DataDir   string          `json:"data_dir"`
	UploadDir string          `json:"upload_dir"`
	JWTSecret string          `json:"jwt_secret"`
	Dedup     DedupConfig     `json:"dedup"`
	Thumbnail ThumbnailConfig `json:"thumbnail"`
	Upload    UploadConfig    `json:"upload"`
	AI        AIConfig        `json:"ai"`
	HostRoot  string          `json:"-"` // 宿主机根目录在容器内的映射路径，通过环境变量 HOST_ROOT 设置
}

// UploadConfig 控制上传落盘时的持久化策略。
type UploadConfig struct {
	// FsyncBatchMS 是上传提交后的批量刷盘间隔（毫秒）。
	//
	// 默认 2000。早期实现每个文件写完立刻 fsync，同步大批文件时几乎全耗在
	// 单文件刷盘上；现在改为按目录定时 syncfs 批量刷盘。
	// 设为负数关闭批量刷盘，完全交给操作系统回写（吞吐最高，但断电可能丢失
	// 最近上传的文件）。
	FsyncBatchMS int `json:"fsync_batch_ms"`
}

// FsyncBatch 返回批量刷盘间隔。0 表示关闭。
func (c *Config) FsyncBatch() time.Duration {
	if c.Upload.FsyncBatchMS < 0 {
		return 0
	}
	return time.Duration(c.Upload.FsyncBatchMS) * time.Millisecond
}

func (u *UploadConfig) applyDefaults() {
	if u.FsyncBatchMS == 0 {
		u.FsyncBatchMS = 2000
	}
}

// DedupConfig 控制内容去重行为。
type DedupConfig struct {
	// Enabled 关闭后上传不做去重判定，存量扫描接口返回 503。
	Enabled bool `json:"enabled"`
	// SkipUploadDuplicate 上传命中已有内容时跳过写入（仅登记虚拟条目）。
	SkipUploadDuplicate bool `json:"skip_upload_duplicate"`
	// LargeFileThreshold 已废弃，保留只为兼容旧配置文件。
	//
	// 预筛阈值现在统一用 PartialHashBytes：只有「大于预筛窗口」的文件才值得
	// 两段式哈希。原先按 50MB 判断，导致 3MB 的照片全部走全量哈希，
	// 1.4 万张要读 40GB。
	LargeFileThreshold int64 `json:"large_file_threshold"`
	// PartialHashBytes 预筛窗口大小：只读文件前多少字节来缩小候选。
	//
	// 默认 8KB 而不是 64KB，是被 ntfs-3g 的 IOPS 逼出来的：/mnt/nas 是 NTFS
	// 经 fuseblk 挂载，blksize=4096，读 64KB 要拆成 16 次 4KB 请求，整盘实测
	// 约 100 IOPS。8KB 只需 2 次请求，速度差 8 倍。
	//
	// 调小只会让更多文件进阶段二（等距采样兜底），不会造成误判。
	PartialHashBytes int64 `json:"partial_hash_bytes"`
	// SamplePoints 去重扫描的抽样点数。0 取默认 16。
	SamplePoints int `json:"sample_points"`
	// SampleBytes 单个采样点读取的字节数。0 取默认 4096。
	//
	// 改动这两项会让已有抽样指纹失效，必须同时递增 service.SampleVersion，
	// 否则新旧指纹会被当成同一空间比较，产生假重复。
	SampleBytes int64 `json:"sample_bytes"`
	// MaxScanFiles 单次扫描文件数上限。
	MaxScanFiles int `json:"max_scan_files"`
	// HashWorkers 扫描阶段并发哈希协程数。
	HashWorkers int `json:"hash_workers"`
}

// ThumbnailConfig 控制缩略图生成与缓存。
type ThumbnailConfig struct {
	// MaxSize 缩略图长边上限。语义索引假定短边 >= 224，不要随意调小。
	MaxSize int `json:"max_size"`
	// JPEGQuality 缩略图编码质量。
	JPEGQuality int `json:"jpeg_quality"`
	// ValidateMtime 为 true 时，缓存比源文件旧即重新生成。
	// 关闭会让「同路径换内容」返回旧图，除非另有失效逻辑兜底。
	ValidateMtime bool `json:"validate_mtime"`
	// BackfillWorkers 批量补齐的并发数。实测 4 线程已接近 IO 瓶颈。
	BackfillWorkers int `json:"backfill_workers"`
	// PruneOrphans 补齐任务结束时顺带清理不再对应源文件的缓存。
	PruneOrphans bool `json:"prune_orphans"`
}

// AIConfig 控制语义检索与索引。
type AIConfig struct {
	// Enabled 为 false 时完全不加载模型，检索接口返回 503。
	Enabled bool `json:"enabled"`
	// ModelDir 是模型产物目录（含 meta.json / vocab.txt / 两个 onnx）。
	// 留空表示 <data_dir>/models/<model_id>；相对路径先按工作目录、再按
	// 数据目录解析，因此同一份配置在本地开发和容器里都能命中。
	ModelDir string `json:"model_dir"`
	// ModelID 是向量归属标识。换模型不删旧向量，靠它隔离，可平滑切换/回滚。
	ModelID string `json:"model_id"`
	// Device 支持 GPU / CPU。GPU 不可用时自动降级并打 WARN（慢 6 倍，必须可见）。
	Device string `json:"device"`
	// Provider 选择 GPU 执行后端：auto / openvino / cuda / cpu。
	// auto 会在运行时依次尝试当前镜像支持的后端，失败则降级到 CPU；
	// openvino 面向 Intel iGPU/CPU，cuda 面向 NVIDIA GPU（镜像需按后端构建）。
	Provider string `json:"provider"`
	// Precision 仅 OpenVINO GPU 生效，FP16 实测余弦 0.99999。
	Precision string `json:"precision"`
	// ORTLib 是 libonnxruntime.so 的绝对路径；为空时走系统动态库搜索路径。
	ORTLib string `json:"ort_lib"`
	// Threads 是会话内并行度。CPU 侧加线程反而更慢，默认 1。
	Threads int `json:"threads"`
	// BatchSize 是落库批量。
	BatchSize int `json:"batch_size"`
	// ThrottleMS 是每张图推理后的休眠，给 Web 请求让路。
	ThrottleMS int `json:"throttle_ms"`
	// PreferThumbnail 优先用缩略图索引（零信息损失，快 24 倍）。
	PreferThumbnail bool `json:"prefer_thumbnail"`
	// WritebackThumbnail 解原图的顺便回写缩略图缓存。
	WritebackThumbnail bool `json:"writeback_thumbnail"`
	// SelfTest 启动时用 golden.npz 对拍，失败则拒绝启用。
	SelfTest bool `json:"selftest"`
	// TextCacheSize 是查询向量 LRU 容量。
	TextCacheSize int            `json:"text_cache_size"`
	Search        AISearchConfig `json:"search"`
	Extensions    []string       `json:"extensions"`
	// AutoIndex 为 true 时，文件落盘后自动排一次增量索引。
	AutoIndex bool `json:"auto_index"`
	// AutoIndexDelay 是自动索引的静默窗口（秒）。同步大批文件时窗口内只触发一次。
	AutoIndexDelay int `json:"auto_index_delay"`
}

// AISearchConfig 是检索默认值与分数阈值。
//
// 图文余弦与图图余弦分布完全不同：图图相似 0.85+ 才算同款，图文匹配的绝对值
// 则集中得多，阈值必须分开配置。
//
// 图文阈值 0.38 来自真机实测（13,978 张照片库，CN-CLIP ViT-B/16 + OpenVINO GPU）：
//
//	真实命中（"海边日落"）      top-1 0.437  top-25 0.420
//	库中不存在（"雪山顶上的企鹅"）top-1 0.379  top-25 0.353
//	库中不存在（"航空母舰"）     top-1 0.402
//
// 注意这与早期设计里按 OpenAI CLIP 经验估的「0.20~0.35、无关 <0.10」相差很大，
// 那个区间从未在本模型上实测过。0.18 会让完全不相关的查询也返回整页结果。
// 排序是可靠的，绝对分数不可靠，所以阈值只能卡在负样本最高分之上。
type AISearchConfig struct {
	DefaultLimit  int     `json:"default_limit"`
	TextMinScore  float64 `json:"text_min_score"`
	ImageMinScore float64 `json:"image_min_score"`
}

// DefaultAIExtensions 是参与索引的图片扩展名。
func DefaultAIExtensions() []string {
	return []string{".jpg", ".jpeg", ".png", ".webp", ".bmp", ".gif", ".heic", ".heif"}
}

func (a *AIConfig) applyDefaults() {
	if a.ModelID == "" {
		a.ModelID = "cn-clip-vit-b16"
	}
	if a.Device == "" {
		a.Device = "GPU"
	}
	if a.Provider == "" {
		a.Provider = "auto"
	}
	if a.Precision == "" {
		a.Precision = "FP16"
	}
	if a.Threads <= 0 {
		a.Threads = 1
	}
	if a.BatchSize <= 0 {
		a.BatchSize = 64
	}
	if a.TextCacheSize <= 0 {
		a.TextCacheSize = 256
	}
	if a.Search.DefaultLimit <= 0 {
		a.Search.DefaultLimit = 50
	}
	if a.Search.TextMinScore <= 0 {
		a.Search.TextMinScore = 0.38
	}
	if a.Search.ImageMinScore <= 0 {
		a.Search.ImageMinScore = 0.75
	}
	if len(a.Extensions) == 0 {
		a.Extensions = DefaultAIExtensions()
	}
	if a.AutoIndexDelay <= 0 {
		a.AutoIndexDelay = 30
	}
}

func (c *Config) ThumbCacheDir() string {
	return filepath.Join(c.DataDir, "thumb_cache")
}

// TrashDir 是清理动作的回收站目录。删除的冗余副本会按原虚拟路径存放，
// 以便误操作后恢复。
func (c *Config) TrashDir() string {
	return filepath.Join(c.DataDir, "trash")
}

func (c *Config) DBPath() string {
	return filepath.Join(c.DataDir, "db")
}

func Load(path string) (*Config, error) {
	cfg := &Config{
		Port:    8080,
		DataDir: "./data",
		// 去重默认开启：布尔零值是 false，无法区分「未配置」，因此先在
		// 反序列化前置位，配置文件显式写 false 时才会被覆盖。
		Dedup: DedupConfig{
			Enabled:             true,
			SkipUploadDuplicate: true,
		},
		// 同理：ValidateMtime 的零值是 false，但正确行为是 true。
		// 先在反序列化前置位，配置文件显式写 false 才会被覆盖。
		Thumbnail: ThumbnailConfig{
			MaxSize:         320,
			JPEGQuality:     80,
			ValidateMtime:   true,
			BackfillWorkers: 4,
			PruneOrphans:    true,
		},
		// 语义检索默认开启：模型缺失时会在启动阶段降级为 503 并打日志，
		// 而不是让整个服务起不来。
		AI: AIConfig{
			Enabled:            true,
			ModelID:            "cn-clip-vit-b16",
			Device:             "GPU",
			Precision:          "FP16",
			Threads:            1,
			BatchSize:          64,
			PreferThumbnail:    true,
			WritebackThumbnail: true,
			SelfTest:           true,
			TextCacheSize:      256,
			AutoIndex:          true,
			AutoIndexDelay:     30,
			Search: AISearchConfig{
				DefaultLimit:  50,
				TextMinScore:  0.38,
				ImageMinScore: 0.75,
			},
			Extensions: DefaultAIExtensions(),
		},
	}

	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	}

	if cfg.UploadDir == "" {
		cfg.UploadDir = filepath.Join(cfg.DataDir, "files")
	}
	if cfg.JWTSecret == "" {
		cfg.JWTSecret = generateRandomString(32)
		log.Println("Generated new JWT secret")
	}

	cfg.Dedup.applyDefaults()
	cfg.Upload.applyDefaults()
	cfg.AI.applyDefaults()

	cfg.HostRoot = os.Getenv("HOST_ROOT")

	cfg.EnsureDirs()
	return cfg, nil
}

// applyDefaults 补齐去重配置的缺省值。
//
// 布尔字段无法区分「未配置」与「显式关闭」，因此 enabled 的默认开启通过
// 「整段配置缺失」判断：配置文件里没有 dedup 字段时才启用。
func (d *DedupConfig) applyDefaults() {
	if d.LargeFileThreshold <= 0 {
		d.LargeFileThreshold = 50 * 1024 * 1024
	}
	if d.PartialHashBytes <= 0 {
		d.PartialHashBytes = 8 * 1024
	}
	if d.SamplePoints <= 0 {
		d.SamplePoints = 16
	}
	if d.SampleBytes <= 0 {
		d.SampleBytes = 4 * 1024
	}
	if d.MaxScanFiles <= 0 {
		d.MaxScanFiles = 500000
	}
	if d.HashWorkers <= 0 {
		d.HashWorkers = 8
	}
}

func (c *Config) Save(path string) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func (c *Config) EnsureDirs() {
	dirs := []string{c.DataDir, c.UploadDir, c.ThumbCacheDir(), c.DBPath(), c.TrashDir()}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0755); err != nil {
			log.Fatalf("Failed to create directory %s: %v", d, err)
		}
	}
}

func generateRandomString(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
