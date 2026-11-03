# 单容器部署：前端资源嵌入二进制，不依赖 nginx。
#
# 语义检索需要 CGO（onnxruntime + OpenVINO + libjpeg-turbo），alpine + CGO_ENABLED=0
# 无法承载，因此基底换成 Debian bookworm，构建参数与 Dockerfile.server 保持一致。
#
# 模型不进镜像（两份 ONNX 合计 718MB），运行时挂到 /data/models/<model_id>，
# 正好是默认解析路径，零配置生效：
#   docker run -v $PWD/data:/data -v $PWD/server/models:/data/models:ro \
#              --device /dev/dri:/dev/dri --group-add render ...
#
# 两处网络适配（目标机实测；换网络环境可用 --build-arg 覆盖）：
# - 容器内 apt 会先试 IPv6，无 IPv6 路由时每个请求都要等连接超时。实测 apt update
#   从 98 秒降到数秒，所以所有 apt-get 都带 -o Acquire::ForceIPv4=true。
# - deb.debian.org 在国内慢，默认换 aliyun 镜像；要走官方源传
#   --build-arg APT_MIRROR=deb.debian.org。

# GPU 执行后端（构建参数）：
# - onnxruntime-openvino：Intel iGPU（默认）
# - onnxruntime-gpu：NVIDIA GPU，需要 nvidia-container-toolkit
ARG ORT_PACKAGE=onnxruntime-openvino

# ---- 公共前置：Debian 系阶段共用的换源 ----
FROM debian:bookworm-slim AS debian-base
ARG APT_MIRROR=mirrors.aliyun.com
RUN set -eux; \
    for f in /etc/apt/sources.list /etc/apt/sources.list.d/debian.sources; do \
      if [ -f "$f" ]; then \
        sed -i "s|deb.debian.org|${APT_MIRROR}|g; s|security.debian.org|${APT_MIRROR}|g" "$f"; \
      fi; \
    done

# ---- 推理运行库抽取 ----
# 基底用 debian 而不是 python 镜像：这里只需要 wheel 里的 .so，wheel 本质是 zip，
# 借 pip 只为省掉手写索引解析。固定 cp312 tag，与构建机解释器无关
# （onnxruntime 的 C 库不分 cp 版本）。
FROM debian-base AS ortlibs
ARG ORT_PACKAGE
ARG ORT_VERSION=1.24.1
ARG PIP_INDEX=https://pypi.tuna.tsinghua.edu.cn/simple
RUN apt-get -o Acquire::ForceIPv4=true update \
 && apt-get -o Acquire::ForceIPv4=true install -y --no-install-recommends \
      python3-pip ca-certificates \
 && rm -rf /var/lib/apt/lists/*
# 只装一个发行版：与另一个混装会把不同版本的 libonnxruntime.so 放进同一目录，
# 运行时加载哪个取决于 LD_LIBRARY_PATH 顺序。
RUN pip3 install --no-cache-dir --no-deps --only-binary=:all: \
      --python-version 312 --break-system-packages --target /ortpkg \
      -i ${PIP_INDEX} ${ORT_PACKAGE}==${ORT_VERSION} \
 && mkdir -p /opt/ort \
 && cp -a /ortpkg/onnxruntime/capi/*.so* /opt/ort/ \
 && ls -la /opt/ort

# ---- CUDA 运行库抽取（仅 onnxruntime-gpu 构建时生效） ----
FROM debian-base AS cudalibs
ARG ORT_PACKAGE
ARG PIP_INDEX=https://pypi.tuna.tsinghua.edu.cn/simple
RUN mkdir -p /cuda; \
    if [ "${ORT_PACKAGE}" = "onnxruntime-gpu" ]; then \
      apt-get -o Acquire::ForceIPv4=true update \
   && apt-get -o Acquire::ForceIPv4=true install -y --no-install-recommends \
        python3-pip ca-certificates \
   && rm -rf /var/lib/apt/lists/*; \
      pip3 install --no-cache-dir --only-binary=:all: \
        --break-system-packages --target /cuda \
        -i ${PIP_INDEX} \
        nvidia-cuda-runtime-cu12 nvidia-cuda-nvrtc-cu12 \
        nvidia-cublas-cu12 nvidia-cudnn-cu12 \
        nvidia-cufft-cu12 nvidia-curand-cu12; \
    fi

# ---- 前端 ----
FROM node:20-alpine AS web-builder
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ .
RUN npm run build

# ---- 后端 ----
FROM golang:1.22-bookworm AS go-builder
WORKDIR /build
ENV GOPROXY=https://goproxy.cn,direct
ARG APT_MIRROR=mirrors.aliyun.com
# libjpeg62-turbo-dev 提供 jpeglib.h，供 internal/imgcodec 的 DCT 降采样路径使用。
RUN set -eux; \
    for f in /etc/apt/sources.list /etc/apt/sources.list.d/debian.sources; do \
      if [ -f "$f" ]; then \
        sed -i "s|deb.debian.org|${APT_MIRROR}|g; s|security.debian.org|${APT_MIRROR}|g" "$f"; \
      fi; \
    done; \
    apt-get -o Acquire::ForceIPv4=true update; \
    apt-get -o Acquire::ForceIPv4=true install -y --no-install-recommends libjpeg62-turbo-dev; \
    rm -rf /var/lib/apt/lists/*
COPY server/go.mod server/go.sum ./
RUN go mod download
COPY server/ .
COPY --from=web-builder /web/dist ./cmd/server/web
RUN CGO_ENABLED=1 go build -tags "withweb libjpeg" -ldflags="-s -w" -o mini-nas-server ./cmd/server

# ---- 运行 ----
FROM debian-base
ARG ORT_PACKAGE
# 原镜像装的 ffmpeg 在服务端代码里没有任何调用点，已移除（省 ~200MB）。
RUN apt-get -o Acquire::ForceIPv4=true update \
 && apt-get -o Acquire::ForceIPv4=true install -y --no-install-recommends \
      ca-certificates tzdata libjpeg62-turbo \
 && rm -rf /var/lib/apt/lists/*

# iGPU 用户态驱动。OpenVINO 的 GPU 插件优先走 Level Zero，没有就走 OpenCL，
# 所以只装 OpenCL ICD 即可（Debian 12 的 intel-opencl-icd 提供
# /etc/OpenCL/vendors/intel.icd 与 intel-opencl/libigdrcl.so）。
# 不要照抄 Ubuntu 的包名：libze-intel-gpu1 / intel-level-zero-gpu 在 Debian 12
# 里不存在，apt 会一次性报「Unable to locate package」并把整条命令判失败。
#
# 只有 OpenVINO 镜像需要；装不上就退化为 CPU 推理（索引慢约 6 倍），
# 但不让镜像构建失败——/api/index/health 会暴露 device。
RUN if [ "${ORT_PACKAGE}" = "onnxruntime-openvino" ]; then \
      apt-get -o Acquire::ForceIPv4=true update \
   && ( apt-get -o Acquire::ForceIPv4=true install -y --no-install-recommends \
          intel-opencl-icd \
        || echo "WARN: iGPU 用户态驱动未安装，语义索引将使用 CPU" ) \
   && rm -rf /var/lib/apt/lists/*; \
    fi

COPY --from=ortlibs /opt/ort /opt/ort
COPY --from=cudalibs /cuda /opt/cuda
ENV LD_LIBRARY_PATH=/opt/ort:/opt/cuda/nvidia/cuda_runtime/lib:/opt/cuda/nvidia/cuda_nvrtc/lib:/opt/cuda/nvidia/cublas/lib:/opt/cuda/nvidia/cudnn/lib:/opt/cuda/nvidia/cufft/lib:/opt/cuda/nvidia/curand/lib

RUN useradd --system --create-home --home-dir /data --shell /usr/sbin/nologin mini-nas

WORKDIR /app
COPY --from=go-builder /build/mini-nas-server .
RUN mkdir -p /data && chown -R mini-nas:mini-nas /data /app
USER mini-nas
EXPOSE 8080
VOLUME ["/data"]
CMD ["./mini-nas-server", "-config", "/data/config.json", "-data", "/data"]
