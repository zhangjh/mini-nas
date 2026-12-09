package api

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	vpath "path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/zhangjh/mini-nas/server/internal/config"
	"github.com/zhangjh/mini-nas/server/internal/model"
	"github.com/zhangjh/mini-nas/server/internal/service"
)

// PUT-based chunked upload protocol used by the Android sync client.
//
// 相比「一次 POST 整包」，这条路解决三件事：
//  1. Cloudflare 免费/Pro 对单个请求体有 100MB 上限，大视频整包上传必然失败；
//  2. 高 RTT 链路上单条 TCP 流填不满带宽，多分片并行才能把链路跑满；
//  3. 断线不必从头再来——服务端按 upload_id 记住哪些分片已经落盘。
//
// 分片直接按偏移写进目标目录里的暂存文件（WriteAt），Complete 只顺序读
// 一遍算 MD5 再 rename。旧做法是「每个分片一个文件 + Complete 时拼成一份」，
// 等于每个字节写两次盘；在慢盘和 NTFS 上这部分开销和网络一样可观。
//
// 状态全部落在磁盘上：meta.json 记录会话元信息，done-NNNNNN 空文件记录
// 已完成分片。进程重启后按文件名重建即可，不需要额外的内存状态。
const (
	defaultChunkSize int64 = 8 << 20
	minChunkSize     int64 = 1 << 20
	maxChunkSize     int64 = 32 << 20
	uploadTTL              = 24 * time.Hour
)

var uploadIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

type UploadHandler struct {
	fileSvc  *service.FileService
	hashSvc  *service.HashService
	dedupCfg config.DedupConfig
	dataDir  string
}

func NewUploadHandler(
	fileSvc *service.FileService,
	hashSvc *service.HashService,
	dedupCfg config.DedupConfig,
	dataDir string,
) *UploadHandler {
	return &UploadHandler{
		fileSvc:  fileSvc,
		hashSvc:  hashSvc,
		dedupCfg: dedupCfg,
		dataDir:  dataDir,
	}
}

// uploadMeta 是断点续传的服务端状态。哪些分片已完成不写进 JSON——
// 空标记文件本身就是状态，重启后按文件名扫描重建。
type uploadMeta struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	Name      string `json:"name"`
	User      string `json:"user"`
	Size      int64  `json:"size"`
	ChunkSize int64  `json:"chunk_size"`
	MD5       string `json:"md5,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

func (h *UploadHandler) root() string {
	return filepath.Join(h.dataDir, "uploads")
}

func (h *UploadHandler) dirFor(id string) (string, error) {
	if !uploadIDPattern.MatchString(id) {
		return "", errors.New("invalid upload id")
	}
	return filepath.Join(h.root(), id), nil
}

func (h *UploadHandler) loadMeta(id string) (*uploadMeta, string, error) {
	dir, err := h.dirFor(id)
	if err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, "", errors.New("upload session not found")
	}
	var m uploadMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", errors.New("corrupt upload session")
	}
	if m.ID != id {
		return nil, "", errors.New("upload id mismatch")
	}
	return &m, dir, nil
}

func saveUploadMeta(dir string, m *uploadMeta) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0o644)
}

func newUploadID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func chunkCount(size, chunkSize int64) int64 {
	if size <= 0 || chunkSize <= 0 {
		return 0
	}
	return (size + chunkSize - 1) / chunkSize
}

func chunkLength(m *uploadMeta, index int64) int64 {
	start := index * m.ChunkSize
	if start >= m.Size {
		return 0
	}
	end := start + m.ChunkSize
	if end > m.Size {
		end = m.Size
	}
	return end - start
}

// stageFileName 是本会话在目标目录里的暂存文件名。名字里带 upload id，
// 同一目录下的多个并发上传不会互相覆盖。
func stageFileName(id string) string {
	return service.UploadStagePrefix + id + ".part"
}

// stagePath 返回暂存文件路径并按需创建目标目录。只给 Init 用——那是唯一
// 应该主动创建目录的地方。
func (h *UploadHandler) stagePath(m *uploadMeta) (string, error) {
	return h.fileSvc.UploadStagePath(vpath.Join(m.Path, m.Name), stageFileName(m.ID))
}

// existingStagePath 只做路径换算，不碰文件系统。
//
// Part / Complete / Abort / 过期清理都用它：这几条路径没有「创建目录」的
// 语义，顺手 MkdirAll 会在目标已被删掉时凭空造出一个空目录来。
func (h *UploadHandler) existingStagePath(m *uploadMeta) string {
	abs := h.fileSvc.AbsPath(vpath.Join(m.Path, m.Name))
	if abs == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(abs), stageFileName(m.ID))
}

// donePath 是「第 index 个分片已完整落盘」的标记文件。用大小为 0 的标记
// 而不是记录偏移表：并发写入下每个分片独立落一个标记，天然无锁。
func donePath(dir string, index int64) string {
	return filepath.Join(dir, fmt.Sprintf("done-%06d", index))
}

func markDone(dir string, index int64) error {
	return os.WriteFile(donePath(dir, index), nil, 0o644)
}

func clearDone(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "done-") {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func hasAnyDone(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "done-") {
			return true
		}
	}
	return false
}

// uploadedIndexes 扫描已落盘的分片标记，并顺带校验暂存文件是否还在。
//
// 标记文件存在但暂存文件被清掉（容器重建、手工清理）时，标记全部作废：
// 否则客户端会跳过这些分片，Complete 拼出来的是一份空洞文件。
func (h *UploadHandler) uploadedIndexes(m *uploadMeta, dir, stage string) []int {
	out := make([]int, 0)
	info, err := os.Stat(stage)
	if err != nil || info.Size() != m.Size {
		clearDone(dir)
		return out
	}
	for i, total := int64(0), chunkCount(m.Size, m.ChunkSize); i < total; i++ {
		if _, err := os.Stat(donePath(dir, i)); err == nil {
			out = append(out, int(i))
		}
	}
	return out
}

// sweepStale 在每次 init 时顺带清理超时会话。同步任务被取消或 App 被杀掉时
// 不会有机会调用 DELETE，靠这一步避免 uploads 目录和暂存文件无限增长。
func (h *UploadHandler) sweepStale() {
	if err := os.MkdirAll(h.root(), 0o755); err != nil {
		log.Printf("create upload root: %v", err)
		return
	}
	entries, err := os.ReadDir(h.root())
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || time.Since(info.ModTime()) <= uploadTTL {
			continue
		}
		// 先按 meta 定位暂存文件再删目录——暂存文件在挂载点里，不在
		// uploads 目录下，不主动清理会一直占着用户的空间。
		if m, _, err := h.loadMeta(entry.Name()); err == nil {
			if stage := h.existingStagePath(m); stage != "" {
				os.Remove(stage)
			}
		}
		if err := os.RemoveAll(filepath.Join(h.root(), entry.Name())); err != nil {
			log.Printf("sweep upload session %s: %v", entry.Name(), err)
		}
	}
}

// Init 创建或恢复一次上传会话。客户端重试时把上次的 upload_id 带回来，
// 服务端返回已落盘的分片序号，客户端只补传缺失部分。
func (h *UploadHandler) Init(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path      string `json:"path"`
		Name      string `json:"name"`
		UploadID  string `json:"upload_id"`
		MD5       string `json:"md5"`
		Size      int64  `json:"size"`
		ChunkSize int64  `json:"chunk_size"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "invalid request"})
		return
	}
	if req.Path == "" || req.Name == "" || strings.Contains(req.Name, "/") || strings.Contains(req.Name, "\\") {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "invalid path or name"})
		return
	}
	if req.Size < 0 {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "invalid size"})
		return
	}
	chunkSize := req.ChunkSize
	if chunkSize < minChunkSize || chunkSize > maxChunkSize {
		chunkSize = defaultChunkSize
	}
	target := vpath.Join(req.Path, req.Name)
	if h.fileSvc.AbsPath(target) == "" {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "mount not found"})
		return
	}
	user := UsernameFromContext(r.Context())

	h.sweepStale()

	var m *uploadMeta
	var dir string
	var err error
	if req.UploadID != "" {
		m, dir, err = h.loadMeta(req.UploadID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: err.Error()})
			return
		}
		if m.User != user || m.Path != req.Path || m.Name != req.Name || m.Size != req.Size {
			writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "upload id does not match file"})
			return
		}
		if req.MD5 != "" {
			m.MD5 = req.MD5
		}
		// 分片大小决定了暂存文件内的写入偏移，已有分片时绝不能改：
		// 换了大小，之前写进去的字节会全部错位。此时以服务端记录为准，
		// 并通过响应把 chunk_size 回传，由客户端按它重算分片。
		if !hasAnyDone(dir) {
			m.ChunkSize = chunkSize
		}
		if err := saveUploadMeta(dir, m); err != nil {
			writeFileError(w, err)
			return
		}
	} else {
		id, err := newUploadID()
		if err != nil {
			writeFileError(w, err)
			return
		}
		dir, err = h.dirFor(id)
		if err != nil {
			writeFileError(w, err)
			return
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			writeFileError(w, err)
			return
		}
		m = &uploadMeta{
			ID: id, Path: req.Path, Name: req.Name, User: user,
			Size: req.Size, ChunkSize: chunkSize, MD5: req.MD5,
			CreatedAt: time.Now().Unix(),
		}
		if err := saveUploadMeta(dir, m); err != nil {
			writeFileError(w, err)
			return
		}
	}

	stage, err := h.stagePath(m)
	if err != nil {
		writeFileError(w, err)
		return
	}

	// 暂存文件必须存在且长度正好等于文件大小：分片按偏移直写，长度不对
	// 说明上一轮死在预分配之前，或者暂存文件被删了。两种情况都只能作废重来。
	if info, err := os.Stat(stage); err != nil || info.Size() != m.Size {
		f, err := os.OpenFile(stage, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			writeFileError(w, err)
			return
		}
		truncErr := f.Truncate(m.Size)
		closeErr := f.Close()
		if truncErr != nil {
			writeFileError(w, truncErr)
			return
		}
		if closeErr != nil {
			writeFileError(w, closeErr)
			return
		}
		clearDone(dir)
	}

	uploaded := h.uploadedIndexes(m, dir, stage)
	writeJSON(w, http.StatusOK, model.APIResponse{OK: true, Data: map[string]interface{}{
		"upload_id":   m.ID,
		"chunk_size":  m.ChunkSize,
		"chunk_count": chunkCount(m.Size, m.ChunkSize),
		"size":        m.Size,
		"uploaded":    uploaded,
	}})
}

// offsetWriter 把顺序 Write 调用转换成带偏移的 WriteAt。
//
// 用 WriteAt（pwrite）而不是 Seek + Write：同一个会话的多个分片可能同时
// 在写同一个文件，共享文件偏移会互相踩。
type offsetWriter struct {
	f   *os.File
	off int64
}

func (w *offsetWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	return n, err
}

// Part 写入单个分片。写到一半断开时标记文件不会产生，客户端下次整片重传，
// 同偏移覆盖写本身就是幂等的。
func (h *UploadHandler) Part(w http.ResponseWriter, r *http.Request) {
	m, dir, err := h.loadMeta(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: err.Error()})
		return
	}
	if user := UsernameFromContext(r.Context()); user != m.User {
		writeJSON(w, http.StatusForbidden, model.APIResponse{OK: false, Error: "forbidden"})
		return
	}
	index, err := strconv.ParseInt(chi.URLParam(r, "index"), 10, 64)
	if err != nil || index < 0 || index >= chunkCount(m.Size, m.ChunkSize) {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "invalid chunk index"})
		return
	}
	expected := chunkLength(m, index)
	if r.ContentLength >= 0 && r.ContentLength != expected {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "chunk size mismatch"})
		return
	}

	stage := h.existingStagePath(m)
	if stage == "" {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "mount not found"})
		return
	}
	// 不用 O_CREATE：暂存文件只该由 Init 建立。这里凭空建出来会引入一个
	// 长度不确定的文件，把「按偏移写」变成往不确定的洞里写。
	f, err := os.OpenFile(stage, os.O_RDWR, 0o644)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{
			OK: false, Error: "upload session expired, please re-init",
		})
		return
	}
	dst := &offsetWriter{f: f, off: index * m.ChunkSize}
	digest := md5.New()
	written, copyErr := io.CopyN(io.MultiWriter(dst, digest), r.Body, expected)
	if copyErr != nil || written != expected {
		// 半片数据留在文件里无所谓：没有标记就不算完成，下次同偏移整片覆盖。
		f.Close()
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "incomplete chunk"})
		return
	}
	// 多了任何一个字节都说明客户端计算的分片边界与服务端不一致。
	var extra [1]byte
	if _, err := io.ReadFull(r.Body, extra[:]); err != io.EOF {
		f.Close()
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "chunk too large"})
		return
	}
	// 不在这里 fsync：8MB 一次同步写在慢盘上是纯损耗，分片标记本身也不
	// 保证持久化顺序。整份数据在 Complete 前统一同步一次即可。
	closeErr := f.Close()
	if closeErr != nil {
		writeFileError(w, closeErr)
		return
	}
	if want := r.Header.Get("X-Chunk-MD5"); want != "" && want != hex.EncodeToString(digest.Sum(nil)) {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "chunk md5 mismatch"})
		return
	}
	if err := markDone(dir, index); err != nil {
		writeFileError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{OK: true})
}

// Complete 校验分片齐备后，走与 multipart 上传完全相同的去重、落盘路径，
// 因此 Web 端看到的文件与旧接口上传的文件没有区别。
func (h *UploadHandler) Complete(w http.ResponseWriter, r *http.Request) {
	m, dir, err := h.loadMeta(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: err.Error()})
		return
	}
	if user := UsernameFromContext(r.Context()); user != m.User {
		writeJSON(w, http.StatusForbidden, model.APIResponse{OK: false, Error: "forbidden"})
		return
	}

	count := chunkCount(m.Size, m.ChunkSize)
	for i := int64(0); i < count; i++ {
		if _, err := os.Stat(donePath(dir, i)); err != nil {
			writeJSON(w, http.StatusBadRequest, model.APIResponse{
				OK: false, Error: fmt.Sprintf("missing chunk %d", i),
			})
			return
		}
	}

	stage := h.existingStagePath(m)
	if stage == "" {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "mount not found"})
		return
	}
	if info, err := os.Stat(stage); err != nil || info.Size() != m.Size {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "assembled size mismatch"})
		return
	}

	// 分片写入没有逐片 fsync，落盘前统一同步一次，避免 rename 之后崩溃
	// 留下一个长度正确但内容有空洞的文件。
	if f, err := os.OpenFile(stage, os.O_RDWR, 0o644); err == nil {
		if err := f.Sync(); err != nil {
			f.Close()
			writeFileError(w, err)
			return
		}
		f.Close()
	}

	target := vpath.Join(m.Path, m.Name)
	pending, err := h.fileSvc.StageFromExisting(target, stage)
	if err != nil {
		writeFileError(w, err)
		return
	}
	defer pending.Discard()
	if pending.Size != m.Size {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "assembled size mismatch"})
		return
	}
	if m.MD5 != "" && pending.MD5 != m.MD5 {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: "md5 mismatch"})
		return
	}

	if h.dedupCfg.Enabled && h.dedupCfg.SkipUploadDuplicate &&
		h.hashSvc != nil && !h.fileSvc.Exists(target) {
		if existing, ok := h.hashSvc.FindDuplicate(pending.MD5, pending.Size, target); ok {
			pending.Discard()
			mtime := time.Now().UnixMilli()
			if err := h.hashSvc.RecordSkip(target, pending.MD5, pending.Size, mtime, existing); err != nil {
				log.Printf("record dedup skip for %s: %v", target, err)
			}
			os.RemoveAll(dir)
			writeJSON(w, http.StatusOK, model.APIResponse{OK: true, Data: map[string]interface{}{
				"size": pending.Size, "path": target, "name": m.Name,
				"duplicate": true, "duplicate_of": existing,
			}})
			return
		}
	}

	if err := pending.Commit(); err != nil {
		writeFileError(w, err)
		return
	}
	if h.hashSvc != nil {
		_ = h.hashSvc.Record(target, pending.MD5, pending.Size, time.Now().UnixMilli())
		_ = h.hashSvc.ForgetSkip(target)
	}
	os.RemoveAll(dir)
	writeJSON(w, http.StatusOK, model.APIResponse{OK: true, Data: map[string]interface{}{
		"size": pending.Size, "path": target, "name": m.Name, "duplicate": false,
	}})
}

// Abort 由用户取消同步时调用。不调用也没关系，sweepStale 会兜底清理。
func (h *UploadHandler) Abort(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	dir, err := h.dirFor(id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{OK: false, Error: err.Error()})
		return
	}
	if m, _, err := h.loadMeta(id); err == nil {
		if user := UsernameFromContext(r.Context()); user != m.User {
			writeJSON(w, http.StatusForbidden, model.APIResponse{OK: false, Error: "forbidden"})
			return
		}
		// 暂存文件在挂载点里，删会话目录不会带走它。
		if stage := h.existingStagePath(m); stage != "" {
			os.Remove(stage)
		}
	}
	os.RemoveAll(dir)
	writeJSON(w, http.StatusOK, model.APIResponse{OK: true})
}
