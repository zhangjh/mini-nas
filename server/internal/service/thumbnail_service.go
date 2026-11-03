package service

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disintegration/imaging"
	"github.com/zhangjh/mini-nas/server/internal/imgcodec"
)

// videoExts 走 ffmpeg 抽帧的容器格式。
//
// 抽帧只能在服务端做：手机拍的 4K 素材普遍是 HEVC Main10，Chrome / Firefox
// 根本解不了码，前端 <video> 连首帧都显示不出来。ffmpeg 不受这个限制，
// 一份 HEVC 10bit 也能抽出正常的 JPEG。
var videoExts = map[string]bool{
	".mp4": true, ".m4v": true, ".mov": true, ".mkv": true, ".avi": true,
	".webm": true, ".wmv": true, ".flv": true, ".ts": true, ".m2ts": true,
	".mts": true, ".3gp": true, ".mpg": true, ".mpeg": true,
}

func isVideoPath(p string) bool {
	return videoExts[strings.ToLower(filepath.Ext(p))]
}

// videoSem 限制同时运行的 ffmpeg 进程数。
//
// 去重面板一页可能有几十个视频成员，懒加载会同时触发几十次抽帧请求。
// 不限流会把 CPU 打满，每个进程都变慢，反而更容易超时——4K 素材单帧解码
// 本来就不轻。2 个并发足够把等待压住，又不至于互相拖累。
var videoSem = make(chan struct{}, 2)

// ThumbnailService 负责生成与缓存图片缩略图。
//
// 缓存键取源路径的 SHA-1 前 20 位，而不是把路径里的分隔符替换成下划线。
// 后者有两个隐患：a/b.jpg 与 a_b.jpg 会映射到同一个键；深层路径扁平化后
// 可能超过文件名长度上限。
type ThumbnailService struct {
	CacheDir string
	MaxSize  int
	Quality  int
	// ValidateMtime 为 true 时，缓存文件比源文件旧即视为失效。
	// 关闭后只判断文件是否存在——同路径换内容会拿到旧图。
	ValidateMtime bool
}

func NewThumbnailService(cacheDir string) *ThumbnailService {
	os.MkdirAll(cacheDir, 0o755)
	return &ThumbnailService{
		CacheDir:      cacheDir,
		MaxSize:       320,
		Quality:       80,
		ValidateMtime: true,
	}
}

// CachePath 返回源文件对应的缓存路径。源路径应使用进程内可直接访问的绝对路径。
func (s *ThumbnailService) CachePath(srcPath string) string {
	sum := sha1.Sum([]byte(filepath.ToSlash(srcPath)))
	return filepath.Join(s.CacheDir, hex.EncodeToString(sum[:])[:20]+".jpg")
}

// Get 返回缩略图路径；缓存缺失或已过期时同步生成。
//
// 源文件不存在、扩展名不支持时返回空路径与 nil error——调用方据此返回 404，
// 而不是当作内部错误。
func (s *ThumbnailService) Get(srcPath string) (string, error) {
	if srcPath == "" {
		return "", nil
	}
	dst := s.CachePath(srcPath)
	if s.fresh(srcPath, dst) {
		return dst, nil
	}
	return s.generate(srcPath)
}

// fresh 判断缓存是否可直接使用。
func (s *ThumbnailService) fresh(srcPath, dst string) bool {
	srcInfo, err := os.Stat(srcPath)
	if err != nil || srcInfo.IsDir() {
		return false
	}
	dstInfo, err := os.Stat(dst)
	if err != nil {
		return false
	}
	if !s.ValidateMtime {
		return true
	}
	// 缓存一定在源文件之后写入，正常情况下 dst 更新。
	// 允许相等，避免同一秒内写入时反复重建。
	return !dstInfo.ModTime().Before(srcInfo.ModTime())
}

// generate 解码源文件并写入缓存，返回缓存路径。
func (s *ThumbnailService) generate(srcPath string) (string, error) {
	if isVideoPath(srcPath) {
		return s.generateVideo(srcPath)
	}
	if !imgcodec.Supports(srcPath) {
		return "", nil
	}

	img, err := imgcodec.DecodeFile(srcPath, s.MaxSize)
	if err != nil {
		return "", err
	}

	thumb := s.fit(img)
	dst := s.CachePath(srcPath)
	if err := s.writeJPEG(thumb, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// generateVideo 用 ffmpeg 抽一帧作为视频封面。
//
// -ss 放在 -i 之前是「输入定位」：直接 seek 到目标时间附近的关键帧再解码，
// 不必从头解整段。1.3GB 的 4K 素材也就几百毫秒，而不是几十秒。
func (s *ThumbnailService) generateVideo(srcPath string) (string, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		// 没装 ffmpeg 就当作不支持：调用方返回 404，前端退回播放按钮，
		// 不影响其他功能。
		return "", nil
	}

	videoSem <- struct{}{}
	defer func() { <-videoSem }()

	dst := s.CachePath(srcPath)
	tmp := dst + ".tmp"
	defer os.Remove(tmp)

	// 三档递进，从最快到最兼容：
	//   skip_frame nokey 只解关键帧，4K HEVC 实测 6.4s → 1.6s（快 4 倍）；
	//   但它依赖容器里有正常的关键帧索引，个别文件会解不出来；
	//   最后再退回从头解一帧，代价是慢，但基本不会失败。
	attempts := []struct {
		seek string
		skip bool
	}{
		{"1", true},  // 1 秒处，避开不少设备的开头黑场
		{"1", false}, // 同上，完整解码兜底
		{"0", false}, // 短片或索引损坏：从头来
	}

	var lastErr error
	for _, a := range attempts {
		if err := s.runFFmpeg(srcPath, tmp, a.seek, a.skip); err != nil {
			lastErr = err
			continue
		}
		// ffmpeg 偶尔会「成功」但写出 0 字节（seek 越界、容器索引损坏），
		// 这种结果当成失败，否则缓存里会留一张打不开的空图。
		if info, err := os.Stat(tmp); err != nil || info.Size() == 0 {
			lastErr = fmt.Errorf("ffmpeg 输出为空 (seek=%s skip=%v)", a.seek, a.skip)
			continue
		}
		if err := os.Rename(tmp, dst); err != nil {
			return "", err
		}
		return dst, nil
	}
	return "", fmt.Errorf("抽帧失败 %s: %w", srcPath, lastErr)
}

func (s *ThumbnailService) runFFmpeg(srcPath, dst, seek string, skipNonKey bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	size := s.MaxSize
	args := []string{"-nostdin", "-v", "error"}
	if skipNonKey {
		args = append(args, "-skip_frame", "nokey")
	}
	args = append(args,
		"-ss", seek,
		"-i", srcPath,
		"-frames:v", "1",
		"-vf", fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease", size, size),
		"-q:v", "4",
		"-f", "mjpeg", "-y", dst,
	)
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// fit 等比缩放到 MaxSize 见方的框内；已经足够小的图不放大。
func (s *ThumbnailService) fit(img image.Image) image.Image {
	b := img.Bounds()
	if b.Dx() <= s.MaxSize && b.Dy() <= s.MaxSize {
		return img
	}
	return imaging.Fit(img, s.MaxSize, s.MaxSize, imaging.Lanczos)
}

// writeJPEG 原子写入：先写临时文件再 rename，避免并发读到半截文件。
func (s *ThumbnailService) writeJPEG(img image.Image, dst string) error {
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := imaging.Encode(f, img, imaging.JPEG, imaging.JPEGQuality(s.Quality)); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Invalidate 删除某个源文件对应的缓存。
//
// 删除、改名、移动、覆盖上传之后都必须调用，否则缓存会继续指向旧内容。
func (s *ThumbnailService) Invalidate(srcPath string) {
	if srcPath == "" {
		return
	}
	os.Remove(s.CachePath(srcPath))
}

// InvalidateMany 批量失效，忽略不存在的条目。
func (s *ThumbnailService) InvalidateMany(srcPaths ...string) {
	for _, p := range srcPaths {
		s.Invalidate(p)
	}
}

// BackfillStats 汇总一次批量补齐的结果。
type BackfillStats struct {
	Total       int // 待检查的源文件数
	Generated   int // 实际生成的缩略图数
	Skipped     int // 缓存已新鲜的跳过数
	Failed      int // 解码或写盘失败数
	Unsupported int // 扩展名不支持
}

// Backfill 为一批源文件补齐缩略图。
//
// force 为 true 时忽略缓存是否新鲜，全部重建。progress 可为 nil，
// 每完成一个文件回调一次，由调用方决定上报频率。
func (s *ThumbnailService) Backfill(
	ctx context.Context,
	srcPaths []string,
	workers int,
	force bool,
	progress func(done, total int),
) BackfillStats {
	stats := BackfillStats{Total: len(srcPaths)}
	if workers <= 0 {
		workers = 4
	}

	var done, generated, skipped, failed, unsupported atomic.Int64
	jobs := make(chan string)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for src := range jobs {
				if ctx.Err() != nil {
					continue // 排空 channel，避免生产者阻塞
				}
				switch s.fillOne(src, force) {
				case fillGenerated:
					generated.Add(1)
				case fillSkipped:
					skipped.Add(1)
				case fillUnsupported:
					unsupported.Add(1)
				case fillFailed:
					failed.Add(1)
				}
				n := done.Add(1)
				if progress != nil {
					progress(int(n), len(srcPaths))
				}
			}
		}()
	}

	for _, p := range srcPaths {
		if ctx.Err() != nil {
			break
		}
		jobs <- p
	}
	close(jobs)
	wg.Wait()

	stats.Generated = int(generated.Load())
	stats.Skipped = int(skipped.Load())
	stats.Failed = int(failed.Load())
	stats.Unsupported = int(unsupported.Load())
	return stats
}

type fillResult int

const (
	fillSkipped fillResult = iota
	fillGenerated
	fillFailed
	fillUnsupported
)

func (s *ThumbnailService) fillOne(srcPath string, force bool) fillResult {
	if !imgcodec.Supports(srcPath) {
		return fillUnsupported
	}
	dst := s.CachePath(srcPath)
	if !force && s.fresh(srcPath, dst) {
		return fillSkipped
	}
	if _, err := s.generate(srcPath); err != nil {
		return fillFailed
	}
	return fillGenerated
}

// PruneOrphans 删除不再对应任何源文件的缓存，返回删除数量与释放字节数。
//
// keep 是需要保留的缓存文件名集合，由调用方遍历源文件后构造。
func (s *ThumbnailService) PruneOrphans(keep map[string]struct{}) (int, int64, error) {
	entries, err := os.ReadDir(s.CacheDir)
	if err != nil {
		return 0, 0, err
	}
	removed := 0
	var freed int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if _, ok := keep[e.Name()]; ok {
			continue
		}
		path := filepath.Join(s.CacheDir, e.Name())
		// 先取大小再删；Info 失败就当作 0 字节，不影响清理。
		var size int64
		if info, err := e.Info(); err == nil {
			size = info.Size()
		}
		if err := os.Remove(path); err == nil {
			removed++
			freed += size
		}
	}
	return removed, freed, nil
}

// Ensure 强制重建并返回缓存路径，用于调试与自检。
func (s *ThumbnailService) Ensure(srcPath string) (string, error) {
	if srcPath == "" {
		return "", fmt.Errorf("empty path")
	}
	return s.generate(srcPath)
}

// Lookup 只在缓存已新鲜时返回路径，**不触发任何生成**。
//
// 索引流水线需要区分「直接用缩略图」与「解原图并回写」：若这里走 Get，
// 缺缓存时 Get 会先解一次原图生成缩略图，索引侧再解一次缩略图，
// 一张图要付两次解码成本。
func (s *ThumbnailService) Lookup(srcPath string) (string, bool) {
	if srcPath == "" {
		return "", false
	}
	dst := s.CachePath(srcPath)
	if s.fresh(srcPath, dst) {
		return dst, true
	}
	return "", false
}

// WriteFrom 用已解码的图像直接写缓存，避免再次解码。
//
// 语义索引在缩略图缺失时会解码原图；同一张图再解一次只为生成缩略图
// 是纯浪费（12MP 一次 17~400ms，取决于解码后端），所以索引侧把解好的
// image.Image 交回来，由这里做缩放与编码。
func (s *ThumbnailService) WriteFrom(img image.Image, srcPath string) (string, error) {
	if img == nil || srcPath == "" {
		return "", fmt.Errorf("empty image or path")
	}
	dst := s.CachePath(srcPath)
	if err := s.writeJPEG(s.fit(img), dst); err != nil {
		return "", err
	}
	return dst, nil
}
