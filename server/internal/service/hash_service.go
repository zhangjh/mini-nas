package service

import (
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/zhangjh/mini-nas/server/internal/model"
	"github.com/zhangjh/mini-nas/server/internal/store"
)

// 哈希缓冲区大小。NAS 场景多为顺序大文件读，256KB 能在吞吐与内存间取得平衡。
const hashBufferSize = 256 * 1024

// HashService 负责内容指纹的计算、持久化与去重判定。
//
// 路径一律使用虚拟路径（mount/rel），与 API 层保持一致；宿主机绝对路径
// 通过注入的 absPath 解析，避免把 HOST_ROOT 映射关系写进数据库。
type HashService struct {
	db      *store.DB
	absPath func(virtualPath string) string
}

func NewHashService(db *store.DB, absPath func(string) string) *HashService {
	return &HashService{db: db, absPath: absPath}
}

// MD5File 计算文件的完整 MD5。
func MD5File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return md5Reader(f, -1)
}

// PartialMD5 只计算文件前 n 字节的 MD5。
//
// 去重扫描已不再使用它：只看文件头会把「头部相同、中段不同」的文件误判成
// 重复（同一段视频的剪辑版、同模板导出的文档都符合这个特征），改用
// SampledMD5 做等距采样。保留此函数供需要严格「前 N 字节」语义的场合使用。
func PartialMD5(path string, n int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return md5Reader(f, n)
}

// md5Reader 计算 r 的 MD5；limit <= 0 表示读到 EOF。
func md5Reader(r io.Reader, limit int64) (string, error) {
	h := md5.New()
	buf := make([]byte, hashBufferSize)

	var (
		total int64
	)
	for {
		readSize := len(buf)
		if limit > 0 {
			remaining := limit - total
			if remaining <= 0 {
				break
			}
			if int64(readSize) > remaining {
				readSize = int(remaining)
			}
		}

		n, err := r.Read(buf[:readSize])
		if n > 0 {
			h.Write(buf[:n])
			total += int64(n)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// MD5Bytes 计算字节切片的 MD5。
func MD5Bytes(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

// SampleVersion 是预筛指纹的算法版本。
//
// 语义是「sample_hash 列里存的是哪种指纹」，不是「抽样算法的版本」。
// 调整算法（换成前 N 字节、改采样点数、改单点字节数）都必须递增：旧指纹和
// 新指纹属于不同的哈希空间，混在一起比较会造出假重复。落库时随指纹一起存，
// 版本不符的记录直接作废重算。
//
// 版本历史：
//
//	1  等距采样 16×4KB（已废弃：每个文件 16 次随机 seek，在 fuseblk 上
//	   IOPS 放大 16 倍，1.4 万文件的扫描从 25 秒退化到几分钟）
//	2  前 64KB 顺序读（当前）。一次 IO 完成预筛，抽样下沉到阶段二
const SampleVersion = 2

// SampledMD5 用等距多点采样计算文件指纹。
//
// 用途是**阶段二确认**，不是全量预筛：每个文件要 16 次随机 seek，在 fuseblk /
// 机械盘上 IOPS 是顺序读的 16 倍。只对「大小相同且前 64KB 也相同」的少量
// 候选调用，代价可以忽略；对全库调用会让扫描慢一个数量级。
//
// 相比「只读前 N 字节」，采样覆盖整个文件：一段 1GB 视频在头部完全相同、
// 只有中段不同的情况下，只看头部的方案会把它们判成重复，等距采样则不会。
//
// 采样点包含其在文件中的偏移，指纹因此隐含「这些字节来自哪里」，人为构造
// 相同指纹的难度不低于直接碰撞 MD5。
func SampledMD5(path string, size int64, points int, chunk int64) (string, error) {
	if points < 2 {
		points = 2
	}
	if chunk <= 0 {
		chunk = 4096
	}

	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	// 文件装得下全部采样窗口时，采样就是全量，没必要再 seek 一遍。
	if size <= int64(points)*chunk {
		return md5Reader(f, -1)
	}

	h := md5.New()
	buf := make([]byte, chunk)
	var offBuf [8]byte

	// 末点强制对齐到文件尾：等距取整会让最后一个采样点落在 size-2*chunk
	// 附近，尾部那一块反而永远采不到，而文件尾部恰恰是最容易看出差异的地方。
	step := (size - chunk) / int64(points-1)

	for i := 0; i < points; i++ {
		off := int64(i) * step
		if i == points-1 {
			off = size - chunk
		}
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return "", err
		}
		n, err := io.ReadFull(f, buf)
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return "", err
		}

		binary.BigEndian.PutUint64(offBuf[:], uint64(off))
		h.Write(offBuf[:])
		h.Write(buf[:n])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Record 写入某个虚拟路径的内容指纹。
func (s *HashService) Record(virtualPath, md5 string, size, mtime int64) error {
	return s.db.UpsertFileHash(model.FileHash{
		Path:       virtualPath,
		Size:       size,
		MTime:      mtime,
		MD5:        md5,
		ComputedAt: time.Now().UnixMilli(),
	})
}

// FindDuplicate 判断给定内容是否已存在，返回既有文件的虚拟路径。
//
// 仅凭数据库记录不足以下结论：文件可能已被外部删除，因此这里会校验
// 目标文件仍然存在且大小一致，避免把上传引向一个不存在的「原件」。
func (s *HashService) FindDuplicate(md5sum string, size int64, excludePath string) (string, bool) {
	path, err := s.db.FindByMD5(md5sum, size, excludePath)
	if err != nil {
		return "", false
	}

	abs := s.absPath(path)
	if abs == "" {
		return "", false
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() || info.Size() != size {
		// 记录已过期，顺手清理，避免后续反复命中脏数据。
		_ = s.db.DeleteFileHash(path)
		return "", false
	}
	return path, true
}

// HashOf 返回某个虚拟路径的内容指纹，缓存未命中时现算并落库。
func (s *HashService) HashOf(virtualPath string) (*model.FileHash, error) {
	if h, err := s.db.GetFileHash(virtualPath); err == nil {
		return h, nil
	}

	abs := s.absPath(virtualPath)
	if abs == "" {
		return nil, fmt.Errorf("path not resolved: %s", virtualPath)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}

	sum, err := MD5File(abs)
	if err != nil {
		return nil, err
	}
	h := model.FileHash{
		Path:       virtualPath,
		Size:       info.Size(),
		MTime:      info.ModTime().UnixMilli(),
		MD5:        sum,
		ComputedAt: time.Now().UnixMilli(),
	}
	if err := s.db.UpsertFileHash(h); err != nil {
		return nil, err
	}
	return &h, nil
}

// Forget 在文件被删除或改名后清除其指纹。
func (s *HashService) Forget(virtualPath string) error {
	return s.db.DeleteFileHash(virtualPath)
}

// ForgetUnder 清除某个虚拟目录下所有指纹。
func (s *HashService) ForgetUnder(prefix string) error {
	return s.db.DeleteFileHashUnder(prefix)
}

// ---- 去重跳过记录 ----

// RecordSkip 记录一次跳过写入。
func (s *HashService) RecordSkip(virtualPath, md5sum string, size, mtime int64, duplicateOf string) error {
	return s.db.RecordSkip(model.DedupSkip{
		Path:        virtualPath,
		MD5:         md5sum,
		Size:        size,
		MTime:       mtime,
		DuplicateOf: duplicateOf,
		CreatedAt:   time.Now().UnixMilli(),
	})
}

// ForgetSkip 删除跳过记录。
func (s *HashService) ForgetSkip(virtualPath string) error {
	return s.db.DeleteSkip(virtualPath)
}

// Skip 读取单条跳过记录。
func (s *HashService) Skip(virtualPath string) (*model.DedupSkip, error) {
	return s.db.GetSkip(virtualPath)
}

// ListSkips 列出某虚拟目录下的跳过记录。
func (s *HashService) ListSkips(prefix string) ([]model.DedupSkip, error) {
	return s.db.ListSkipsUnder(prefix)
}

// SkipStats 汇总跳过记录。
func (s *HashService) SkipStats() (store.SkipStats, error) {
	return s.db.GetSkipStats()
}

// ListSkipsVerified 列出跳过记录，并剔除原件已消失的悬空条目。
//
// 裸的 ListSkips 会把悬空记录一并返回：原件被删除后，那条「已去重未落盘」
// 的登记就没有任何意义了，对外展示会让用户以为文件还在。
// ListTree 自己会做这层校验，但 API 与统计如果直接用裸查询就会虚高。
func (s *HashService) ListSkipsVerified(prefix string) ([]model.DedupSkip, error) {
	skips, err := s.db.ListSkipsUnder(prefix)
	if err != nil {
		return nil, err
	}
	out := skips[:0]
	for i := range skips {
		if s.VerifySkipTarget(&skips[i]) {
			out = append(out, skips[i])
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// SkipStatsVerified 只统计原件仍然存在的跳过记录。
//
// 「节省空间」这个数字只有在原件还在时才成立——原件删了，当初省下的字节
// 就已经真的省下来了，不该再算进待复用统计里。
func (s *HashService) SkipStatsVerified() (store.SkipStats, error) {
	skips, err := s.db.ListSkipsUnder("")
	if err != nil {
		return store.SkipStats{}, err
	}
	var st store.SkipStats
	for i := range skips {
		if !s.VerifySkipTarget(&skips[i]) {
			continue
		}
		st.Count++
		st.Bytes += skips[i].Size
	}
	return st, nil
}

// VerifySkipTarget 校验跳过记录指向的原件是否仍然存在。
//
// 原件被删除后，跳过记录就成了悬空引用——此时该路径既没有真实文件，
// 也无法再复用原件，必须让上层知道需要重新上传。
func (s *HashService) VerifySkipTarget(skip *model.DedupSkip) bool {
	abs := s.absPath(skip.DuplicateOf)
	if abs == "" {
		return false
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() || info.Size() != skip.Size {
		return false
	}
	return true
}

// AbsPathOf 暴露路径解析，供扫描等需要直接读文件的地方使用。
func (s *HashService) AbsPathOf(virtualPath string) string {
	return s.absPath(virtualPath)
}
