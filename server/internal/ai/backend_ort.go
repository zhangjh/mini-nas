//go:build cgo

package ai

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	ort "github.com/yalue/onnxruntime_go"
)

// gpuRenderNode 是 Intel GPU 的渲染节点。
//
// OpenVINO EP 在 GPU 不可用时会**静默回退 CPU**（不报错，只是慢 6 倍），
// 因此这里先看设备节点是否存在，避免把 CPU 执行误报成 GPU。
const gpuRenderNode = "/dev/dri/renderD128"

// nvidiaDeviceNode / nvidiaDriverVersion 用来判断容器里是否真的透传了 NVIDIA GPU。
const (
	nvidiaDeviceNode      = "/dev/nvidia0"
	nvidiaDriverVersion   = "/proc/driver/nvidia/version"
	providerAuto          = "auto"
	providerOpenVINO      = "openvino"
	providerCUDA          = "cuda"
	providerCPU           = "cpu"
)

// onnxruntime 的环境初始化是进程级的，只能做一次。
var (
	ortOnce sync.Once
	ortErr  error
)

// ortBackend 基于 onnxruntime C API（通过 yalue/onnxruntime_go 动态加载）。
//
// 选它而不是自己写 CGO 绑定的理由：
//   - OrtApi 是一张函数指针表，手写绑定要精确对齐字段顺序，跨版本极易错位；
//   - 该库用 dlopen 动态加载，构建期不需要 onnxruntime 头文件，镜像里只放 .so；
//   - 一套运行时同时覆盖 GPU（具体 EP 由镜像里编译的版本决定）与 CPU（ORT 自带 MLAS 内核）。
type ortBackend struct {
	meta   Meta
	device string
	name   string
	img    *imgRunner
	txt    *txtRunner
}

type imgRunner struct {
	sess *ort.AdvancedSession
	in   *ort.Tensor[float32]
	out  *ort.Tensor[float32]
}

type txtRunner struct {
	sess *ort.AdvancedSession
	ids  *ort.Tensor[int64]
	mask *ort.Tensor[int64]
	out  *ort.Tensor[float32]
}

func newBackend(cfg Config, meta Meta) (backend, error) {
	initORT(cfg.ORTLib)
	if ortErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, ortErr)
	}

	imgPath := filepath.Join(cfg.ModelDir, meta.ImageModel)
	txtPath := filepath.Join(cfg.ModelDir, meta.TextModel)
	for _, p := range []string{imgPath, txtPath} {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("%w: 模型文件缺失 %s（先跑 scripts/setup_model.sh）", ErrUnavailable, p)
		}
	}

	wantGPU := strings.EqualFold(cfg.Device, "GPU") || cfg.Device == ""
	precision := cfg.Precision
	if precision == "" {
		precision = "FP16"
	}

	b := &ortBackend{meta: meta, device: "CPU", name: "onnxruntime-cpu"}

	// 执行后端由镜像里编进的 onnxruntime 版本决定：OpenVINO 版只有 OpenVINO EP，
	// CUDA 版只有 CUDA EP。auto 会把候选后端都试一遍，不匹配的那个会直接报错，
	// 因此同一份配置可以同时服务 Intel / NVIDIA 用户，始终能落到可用的后端。
	providers := []string{providerCPU}
	if wantGPU {
		switch normalizeProvider(cfg.Provider) {
		case providerOpenVINO:
			providers = []string{providerOpenVINO, providerCPU}
		case providerCUDA:
			providers = []string{providerCUDA, providerCPU}
		case providerCPU:
			providers = []string{providerCPU}
		default:
			providers = []string{providerOpenVINO, providerCUDA, providerCPU}
		}
	}

	var img *imgRunner
	var txt *txtRunner
	var used string
	var err error
	for _, p := range providers {
		if p != providerCPU && !providerAvailable(p) {
			log.Printf("WARN 未检测到 %s 所需的 GPU 设备，跳过该后端", p)
			continue
		}
		img, txt, err = openSessions(imgPath, txtPath, meta, p, precision, cfg.Threads)
		if err == nil {
			used = p
			break
		}
		log.Printf("WARN %s 会话创建失败，尝试下一个后端: %v", p, err)
	}
	if img == nil {
		return nil, fmt.Errorf("%w: 创建推理会话失败: %v", ErrUnavailable, err)
	}

	b.img, b.txt = img, txt
	if used != providerCPU {
		b.device = "GPU"
		b.name = "onnxruntime-" + used
	}
	return b, nil
}

// normalizeProvider 把配置值收敛到已知后端，未知值按 auto 处理。
func normalizeProvider(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case providerOpenVINO:
		return providerOpenVINO
	case providerCUDA:
		return providerCUDA
	case providerCPU:
		return providerCPU
	default:
		return providerAuto
	}
}

func providerAvailable(p string) bool {
	switch p {
	case providerOpenVINO:
		_, err := os.Stat(gpuRenderNode)
		return err == nil
	case providerCUDA:
		if _, err := os.Stat(nvidiaDeviceNode); err == nil {
			return true
		}
		// 某些驱动只暴露版本节点，兜底判断。
		_, err := os.Stat(nvidiaDriverVersion)
		return err == nil
	default:
		return true
	}
}

func initORT(libPath string) {
	ortOnce.Do(func() {
		if p := resolveORTLib(libPath); p != "" {
			ort.SetSharedLibraryPath(p)
		}
		ortErr = ort.InitializeEnvironment()
	})
}

// resolveORTLib 决定 libonnxruntime 的实际路径。
//
// 绑定库不指定路径时按 "onnxruntime.so" 找，但发行包几乎只提供版本化的
// libonnxruntime.so.1.24.1（镜像里从 wheel 抽出来的就是这种），
// 直接 dlopen 会报 "cannot open shared object file"。
//
// 优先级：显式配置 > LD_LIBRARY_PATH 下的常见文件名 > 版本化文件名。
// 返回空串表示交给绑定库用默认逻辑（系统 ldconfig 路径）。
func resolveORTLib(explicit string) string {
	if explicit != "" {
		return explicit
	}
	for _, dir := range filepath.SplitList(os.Getenv("LD_LIBRARY_PATH")) {
		if dir == "" {
			continue
		}
		for _, name := range []string{"onnxruntime.so", "libonnxruntime.so"} {
			p := filepath.Join(dir, name)
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
		// Glob 返回结果已排序；同一目录只会有一个大版本，取首个即可。
		if matches, _ := filepath.Glob(filepath.Join(dir, "libonnxruntime.so.*")); len(matches) > 0 {
			return matches[0]
		}
	}
	return ""
}

func openSessions(imgPath, txtPath string, meta Meta, provider, precision string, threads int) (*imgRunner, *txtRunner, error) {
	img, err := openImageSession(imgPath, meta, provider, precision, threads)
	if err != nil {
		return nil, nil, err
	}
	txt, err := openTextSession(txtPath, meta, provider, precision, threads)
	if err != nil {
		img.destroy()
		return nil, nil, err
	}
	return img, txt, nil
}

func newSessionOptions(provider, precision string, threads int) (*ort.SessionOptions, error) {
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	// CPU 侧实测加线程反而更慢（解码与推理抢同一颗 die 的功耗/带宽），默认 1。
	if err := opts.SetIntraOpNumThreads(threads); err != nil {
		opts.Destroy()
		return nil, err
	}

	var epErr error
	switch provider {
	case providerCPU:
		// 不 append 任何 EP：ORT 自带 MLAS 内核比 OpenVINO CPU 插件快 2.6 倍
		// （N5105 无 AVX2/FMA）。
		return opts, nil
	case providerOpenVINO:
		epErr = opts.AppendExecutionProviderOpenVINO(map[string]string{
			"device_type": "GPU",
			"precision":   precision,
		})
		if epErr != nil {
			epErr = fmt.Errorf("挂载 OpenVINO EP 失败: %w", epErr)
		}
	case providerCUDA:
		cudaOpts, err := ort.NewCUDAProviderOptions()
		if err != nil {
			opts.Destroy()
			return nil, fmt.Errorf("创建 CUDA EP 选项失败: %w", err)
		}
		defer cudaOpts.Destroy()
		epErr = opts.AppendExecutionProviderCUDA(cudaOpts)
		if epErr != nil {
			epErr = fmt.Errorf("挂载 CUDA EP 失败: %w", epErr)
		}
	default:
		opts.Destroy()
		return nil, fmt.Errorf("未知执行后端 %q", provider)
	}
	if epErr != nil {
		opts.Destroy()
		return nil, epErr
	}
	return opts, nil
}

func openImageSession(path string, meta Meta, provider, precision string, threads int) (*imgRunner, error) {
	size := int64(meta.ImageSize)
	in, err := ort.NewEmptyTensor[float32](ort.NewShape(1, 3, size, size))
	if err != nil {
		return nil, fmt.Errorf("创建视觉输入张量: %w", err)
	}
	out, err := ort.NewEmptyTensor[float32](ort.NewShape(1, int64(meta.EmbedDim)))
	if err != nil {
		in.Destroy()
		return nil, fmt.Errorf("创建视觉输出张量: %w", err)
	}

	opts, err := newSessionOptions(provider, precision, threads)
	if err != nil {
		in.Destroy()
		out.Destroy()
		return nil, err
	}
	defer opts.Destroy()

	sess, err := ort.NewAdvancedSession(path,
		[]string{meta.ImageInput}, []string{meta.ImageOutput},
		[]ort.Value{in}, []ort.Value{out}, opts)
	if err != nil {
		in.Destroy()
		out.Destroy()
		return nil, fmt.Errorf("加载视觉塔 %s: %w", path, err)
	}
	return &imgRunner{sess: sess, in: in, out: out}, nil
}

func openTextSession(path string, meta Meta, gpu bool, precision string, threads int) (*txtRunner, error) {
	seq := int64(meta.SeqLen)
	ids, err := ort.NewEmptyTensor[int64](ort.NewShape(1, seq))
	if err != nil {
		return nil, fmt.Errorf("创建文本输入张量: %w", err)
	}
	mask, err := ort.NewEmptyTensor[int64](ort.NewShape(1, seq))
	if err != nil {
		ids.Destroy()
		return nil, fmt.Errorf("创建 attention_mask 张量: %w", err)
	}
	out, err := ort.NewEmptyTensor[float32](ort.NewShape(1, int64(meta.EmbedDim)))
	if err != nil {
		ids.Destroy()
		mask.Destroy()
		return nil, fmt.Errorf("创建文本输出张量: %w", err)
	}

	opts, err := newSessionOptions(provider, precision, threads)
	if err != nil {
		ids.Destroy()
		mask.Destroy()
		out.Destroy()
		return nil, err
	}
	defer opts.Destroy()

	sess, err := ort.NewAdvancedSession(path,
		meta.TextInputs, []string{meta.TextOutput},
		[]ort.Value{ids, mask}, []ort.Value{out}, opts)
	if err != nil {
		ids.Destroy()
		mask.Destroy()
		out.Destroy()
		return nil, fmt.Errorf("加载文本塔 %s: %w", path, err)
	}
	return &txtRunner{sess: sess, ids: ids, mask: mask, out: out}, nil
}

func (b *ortBackend) Device() string { return b.device }
func (b *ortBackend) Name() string   { return b.name }

func (b *ortBackend) Image(vec []float32) ([]float32, error) {
	if b.img == nil {
		return nil, fmt.Errorf("视觉塔未加载")
	}
	return b.img.run(vec)
}

func (b *ortBackend) Text(ids, mask []int64) ([]float32, error) {
	if b.txt == nil {
		return nil, fmt.Errorf("文本塔未加载")
	}
	return b.txt.run(ids, mask)
}

func (b *ortBackend) Close() error {
	if b.img != nil {
		b.img.destroy()
		b.img = nil
	}
	if b.txt != nil {
		b.txt.destroy()
		b.txt = nil
	}
	return nil
}

func (r *imgRunner) run(vec []float32) ([]float32, error) {
	data := r.in.GetData()
	if len(vec) != len(data) {
		return nil, fmt.Errorf("输入张量尺寸不匹配：期望 %d，实际 %d", len(data), len(vec))
	}
	// GetData 返回的是张量底层内存的切片，直接 copy 即写入 ORT 的输入。
	copy(data, vec)
	if err := r.sess.Run(); err != nil {
		return nil, err
	}
	out := make([]float32, len(r.out.GetData()))
	copy(out, r.out.GetData())
	return out, nil
}

func (r *imgRunner) destroy() {
	if r.sess != nil {
		r.sess.Destroy()
		r.sess = nil
	}
	if r.in != nil {
		r.in.Destroy()
		r.in = nil
	}
	if r.out != nil {
		r.out.Destroy()
		r.out = nil
	}
}

func (r *txtRunner) run(ids, mask []int64) ([]float32, error) {
	if len(ids) != len(r.ids.GetData()) || len(mask) != len(r.mask.GetData()) {
		return nil, fmt.Errorf("文本输入长度不匹配：期望 %d", len(r.ids.GetData()))
	}
	copy(r.ids.GetData(), ids)
	copy(r.mask.GetData(), mask)
	if err := r.sess.Run(); err != nil {
		return nil, err
	}
	out := make([]float32, len(r.out.GetData()))
	copy(out, r.out.GetData())
	return out, nil
}

func (r *txtRunner) destroy() {
	if r.sess != nil {
		r.sess.Destroy()
		r.sess = nil
	}
	if r.ids != nil {
		r.ids.Destroy()
		r.ids = nil
	}
	if r.mask != nil {
		r.mask.Destroy()
		r.mask = nil
	}
	if r.out != nil {
		r.out.Destroy()
		r.out = nil
	}
}
