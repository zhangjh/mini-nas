# MiniNas 部署方案文档

## 1. 部署概述

MiniNas 采用 Docker 单容器部署，提供一键部署方案，简化安装和配置流程。用户只需一条命令即可完成服务端部署，无需额外配置数据库、缓存或对象存储服务。

**部署目标：**
- 部署时间 < 5分钟
- 零配置启动（默认配置可用）
- 单容器部署，简化维护
- 跨平台兼容（Linux/Windows/macOS）
- 资源占用：内存 < 256MB，CPU < 5%（空闲状态）

---

## 2. 部署架构

### 2.1 单容器架构

```mermaid
graph LR
    subgraph Docker Host
        A[MiniNas 单容器]
    end
    
    subgraph MiniNas 单容器内部
        B[Go HTTP Server]
        C[(SQLite数据库)]
        D[本地文件系统]
        E[嵌入式静态资源]
    end
    
    F[外部访问] --> A
    A --> B
    B --> C
    B --> D
    B --> E
```

### 2.2 服务组件

| 组件 | 说明 |
|------|------|
| Go HTTP Server | 内置路由、中间件、HTTPS支持 |
| SQLite数据库 | 嵌入式数据库，零配置 |
| 本地文件系统 | 直接存储用户文件 |
| 嵌入式静态资源 | WEB管理系统前端资源 |

---

## 3. 环境要求

### 3.1 硬件要求

| 配置 | 最低要求 | 推荐配置 |
|------|----------|----------|
| CPU | 1核 | 2核+ |
| 内存 | 1GB | 2GB+ |
| 存储 | 50GB | 200GB+ |
| 网络 | 100Mbps | 1Gbps |

### 3.2 软件要求

| 软件 | 版本 |
|------|------|
| Docker | 20.10+ |
| Linux | Ubuntu 20.04+/Debian 10+/CentOS 8+ |
| Windows | Windows 10 1903+/Windows Server 2019+ |
| macOS | macOS 10.15+ |

---

## 4. 一键部署

### 4.1 快速部署命令

```bash
# 创建部署目录
mkdir -p ~/mininas && cd ~/mininas

# 创建数据目录
mkdir -p data/files

# 启动服务（单命令）
docker run -d \
  --name mininas \
  -p 80:8080 \
  -v $(pwd)/data:/data \
  -e MININAS_ADMIN_EMAIL=admin@example.com \
  -e MININAS_ADMIN_PASSWORD=your_password \
  mininas/mininas:latest
```

### 4.2 配置环境变量

创建 `.env` 文件自定义配置：

```bash
# 服务端配置
MININAS_PORT=8080
MININAS_HOST=0.0.0.0

# 管理员账户（首次部署时创建）
MININAS_ADMIN_EMAIL=admin@example.com
MININAS_ADMIN_PASSWORD=your_password

# 存储配置
MININAS_DATA_DIR=/data
MININAS_FILES_DIR=/data/files

# 安全配置
MININAS_ENABLE_HTTPS=false
MININAS_SSL_CERT_PATH=
MININAS_SSL_KEY_PATH=

# 网络配置
MININAS_ALLOWED_HOSTS=*
MININAS_MAX_UPLOAD_SIZE=1073741824

# 日志配置
MININAS_LOG_LEVEL=info
```

### 4.3 Docker 运行命令

```bash
# 使用 .env 文件启动
docker run -d \
  --name mininas \
  -p 80:8080 \
  -v $(pwd)/data:/data \
  --env-file .env \
  mininas/mininas:latest
```

### 4.4 Docker Compose 文件（可选）

```yaml
version: '3.8'

services:
  mininas:
    image: mininas/mininas:latest
    container_name: mininas
    ports:
      - "80:8080"
      - "443:8443"
    volumes:
      - ./data:/data
    environment:
      - MININAS_PORT=8080
      - MININAS_HOST=0.0.0.0
      - MININAS_ADMIN_EMAIL=admin@example.com
      - MININAS_ADMIN_PASSWORD=your_password
      - MININAS_DATA_DIR=/data
      - MININAS_FILES_DIR=/data/files
    restart: unless-stopped
```

---

## 5. 配置说明

### 5.1 端口配置

| 端口 | 用途 | 默认值 |
|------|------|--------|
| 8080 | HTTP服务 | 8080 |
| 8443 | HTTPS服务（启用时） | 8443 |

### 5.2 HTTPS配置

**方式一：使用内置证书生成**

```bash
# 启动时自动生成自签名证书
docker run -d \
  --name mininas \
  -p 8443:8443 \
  -v $(pwd)/data:/data \
  -e MININAS_ENABLE_HTTPS=true \
  mininas/mininas:latest
```

**方式二：使用自定义证书**

```bash
# 将证书文件放在 data/cert 目录
mkdir -p data/cert
cp your_cert.crt data/cert/
cp your_key.key data/cert/

# 启动服务
docker run -d \
  --name mininas \
  -p 8443:8443 \
  -v $(pwd)/data:/data \
  -e MININAS_ENABLE_HTTPS=true \
  -e MININAS_SSL_CERT_PATH=/data/cert/your_cert.crt \
  -e MININAS_SSL_KEY_PATH=/data/cert/your_key.key \
  mininas/mininas:latest
```

**方式三：使用 Let's Encrypt 证书**

```bash
# 安装 certbot
apt-get install certbot

# 获取证书
certbot certonly --standalone -d your-domain.com

# 复制证书到数据目录
mkdir -p data/cert
cp /etc/letsencrypt/live/your-domain.com/fullchain.pem data/cert/
cp /etc/letsencrypt/live/your-domain.com/privkey.pem data/cert/

# 启动服务
docker run -d \
  --name mininas \
  -p 8443:8443 \
  -v $(pwd)/data:/data \
  -e MININAS_ENABLE_HTTPS=true \
  -e MININAS_SSL_CERT_PATH=/data/cert/fullchain.pem \
  -e MININAS_SSL_KEY_PATH=/data/cert/privkey.pem \
  mininas/mininas:latest
```

---

## 6. 首次启动

### 6.1 初始化流程

1. **启动服务**：运行 `docker run` 命令
2. **等待服务就绪**：等待约10秒，服务启动完成
3. **访问 WEB 管理系统**：打开浏览器访问 `http://your-server-ip`
4. **登录系统**：使用管理员账户登录（默认 admin@example.com / your_password）
5. **配置系统参数**：设置存储路径、网络配置等
6. **完成初始化**：进入系统仪表盘

### 6.2 验证部署

```bash
# 检查容器状态
docker ps

# 查看日志
docker logs -f mininas

# 测试 API
curl http://localhost:8080/api/v1/health
```

### 6.3 语义检索（可选）

语义检索（中文文搜图、以图搜图）依赖模型与推理运行时，未就绪时其余功能不受影响，
相关接口统一返回 503。

**前置条件**

1. 模型产物放到 `./server/models/cn-clip-vit-b16/`（compose 会只读挂到 `/data/models`）。
   仓库不含 ONNX 权重，用 `scripts/setup_model.sh` 一键导出，或从已有部署复制。
2. 选择 GPU 执行后端（`.env` 里的 `COMPOSE_FILE`，也可在命令行用 `-f` 指定）：

   | 硬件 | compose 文件 | 构建的 onnxruntime | 额外要求 |
   |------|--------------|--------------------|----------|
   | Intel iGPU / CPU | `docker-compose.yml:docker-compose.openvino.yml`（默认） | `onnxruntime-openvino` | 宿主放行 `render` 组，`/dev/dri` 存在 |
   | NVIDIA GPU | `docker-compose.yml:docker-compose.cuda.yml` | `onnxruntime-gpu` | NVIDIA 驱动 + nvidia-container-toolkit |
   | 仅 CPU | `docker-compose.yml` | `onnxruntime-openvino`（不挂 GPU 设备） | 无 |

   配置文件里的 `ai.provider` 对应 `auto`（默认，自动尝试镜像支持的后端）、
   `openvino`、`cuda`、`cpu`。`auto` 时后端不匹配会打 WARN 并继续降级，
   `/api/index/health` 的 `device` 字段显示最终生效结果。

   **Intel iGPU**：宿主安装驱动并放行 `render` 组（容器内已装用户态驱动）：
   ```bash
   sudo apt-get install -y intel-opencl-icd libze-intel-gpu1
   sudo usermod -aG render $USER        # 重新登录后生效
   ls /dev/dri/                          # 应能看到 card1 与 renderD128
   ```
   **NVIDIA GPU**：宿主装好驱动与 nvidia-container-toolkit，确认 `nvidia-smi` 可用，
   然后执行 `docker compose -f docker-compose.yml -f docker-compose.cuda.yml up -d`
   （首次构建会下载 CUDA/cuDNN 运行库，镜像增大约 1GB）。

**启动后自检**

```bash
# 需要先登录拿 token
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/api/index/health
```

返回里重点看三项：`device`（GPU/CPU）、`warmup_ms`（GPU 首次编译 3.7~5.2s）、
`selftest.pass`（与 PyTorch 参考输出的余弦，必须为 true）。
**`selftest` 失败说明推理结果不可信**，此时服务会自动关闭语义检索而不是带着错向量上线。

**建索引**

Web 端「智能检索」面板里点「增量索引」即可；也可以直接调接口：

```bash
curl -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"full":false}' http://localhost:8080/api/index/scan
```

- 增量：只处理新增/修改过的图片（`size:mtime` 变化或还没有向量）
- 全量：`{"full":true}`，换模型或怀疑索引损坏时使用
- GPU 下 14k 张约 29 分钟，CPU 约 3 小时；建议低峰期执行，或用 `ai.throttle_ms` 限速

**关闭**

配置 `ai.enabled=false` 后重启即可，语义索引表与向量保留，随时可再打开。

**单容器部署（不用 compose）**

`server/Dockerfile`（前端嵌入二进制）同样是 cgo 构建，运行时要补两处：

```bash
# Intel iGPU（默认构建参数）
docker run -d --name mininas -p 80:8080 \
  -v $(pwd)/data:/data \
  -v $(pwd)/server/models:/data/models:ro \
  --device /dev/dri:/dev/dri --group-add render \
  mininas/mininas:latest

# NVIDIA GPU
docker build -t mininas/mininas:latest \
  --build-arg ORT_PACKAGE=onnxruntime-gpu -f server/Dockerfile .
docker run -d --name mininas -p 80:8080 --gpus all \
  -v $(pwd)/data:/data \
  -v $(pwd)/server/models:/data/models:ro \
  mininas/mininas:latest
```

漏掉 GPU 直通不会报错，只会静默降级到 CPU（`/api/index/health` 里的 `device`
会显示 `CPU`，索引慢约 6 倍）。漏掉模型挂载则语义检索整体返回 503，其余功能正常。

---

## 7. 数据迁移

### 7.1 备份数据

```bash
# 停止服务
docker stop mininas

# 备份整个数据目录
tar -czvf mininas_backup.tar.gz ./data

# 启动服务
docker start mininas
```

### 7.2 恢复数据

```bash
# 停止服务
docker stop mininas

# 删除旧数据
rm -rf ./data

# 恢复备份
tar -xzvf mininas_backup.tar.gz

# 启动服务
docker start mininas
```

---

## 8. 升级方案

### 8.1 升级步骤

```bash
# 停止服务
docker stop mininas

# 备份数据
tar -czvf backup_before_upgrade.tar.gz ./data

# 删除旧容器
docker rm mininas

# 拉取最新镜像
docker pull mininas/mininas:latest

# 启动新容器
docker run -d \
  --name mininas \
  -p 80:8080 \
  -v $(pwd)/data:/data \
  --env-file .env \
  mininas/mininas:latest
```

### 8.2 版本兼容

| 版本 | 升级说明 |
|------|----------|
| v1.x -> v1.y | 直接升级，数据兼容 |
| v1.x -> v2.x | 需要执行数据库迁移脚本 |

---

## 9. 远程访问配置

### 9.1 端口转发配置

**路由器端口转发设置：**
1. 登录路由器管理后台
2. 找到"端口转发"或"虚拟服务器"设置
3. 添加转发规则：
   - 外部端口：80（或自定义端口）
   - 内部端口：8080
   - 内部IP：MiniNas 服务器的内网IP
4. 保存配置

**测试远程访问：**
```bash
# 使用公网IP测试
curl http://your-public-ip:port/api/v1/health
```

### 9.2 DDNS配置（动态公网IP）

**使用 Cloudflare DDNS：**
1. 在 Cloudflare 注册账户并添加域名
2. 获取 API Token
3. 使用 DDNS 脚本更新 IP

```bash
# 安装 ddns 脚本
curl -sSL https://raw.githubusercontent.com/timothymiller/cloudflare-dns/master/cloudflare.sh | bash -s -- \
  --api-token YOUR_API_TOKEN \
  --zone example.com \
  --record mininas.example.com \
  --type A
```

### 9.3 WireGuard VPN配置（推荐）

**服务端配置：**

```bash
# 创建 WireGuard 配置目录
mkdir -p data/wireguard

# 启动 WireGuard 容器
docker run -d \
  --name wireguard \
  --cap-add=NET_ADMIN \
  --cap-add=SYS_MODULE \
  -e PUID=1000 \
  -e PGID=1000 \
  -e TZ=Asia/Shanghai \
  -e SERVERURL=your-domain.com \
  -e SERVERPORT=51820 \
  -e PEERS=phone,laptop \
  -e PEERDNS=1.1.1.1 \
  -v $(pwd)/data/wireguard:/config \
  -v /lib/modules:/lib/modules \
  -p 51820:51820/udp \
  --sysctl="net.ipv4.conf.all.src_valid_mark=1" \
  linuxserver/wireguard
```

**客户端配置：**
1. 在 WireGuard APP 中导入配置文件
2. 连接 VPN
3. 使用内网IP访问 MiniNas

---

## 10. 常见问题

### 10.1 端口冲突

```bash
# 检查端口占用
netstat -tlnp | grep 8080

# 修改端口映射
docker run -d \
  --name mininas \
  -p 8081:8080 \
  -v $(pwd)/data:/data \
  mininas/mininas:latest
```

### 10.2 存储不足

```bash
# 查看存储使用
df -h

# 扩展存储
# 将数据目录挂载到更大的磁盘
mount /dev/sdb1 ~/mininas/data
```

### 10.3 服务启动失败

```bash
# 查看日志
docker logs mininas

# 检查配置
docker exec mininas cat /etc/mininas/config.yaml

# 检查数据目录权限
ls -la ./data
```

### 10.4 远程访问失败

```bash
# 检查端口转发是否生效
curl http://localhost:8080/api/v1/health

# 检查防火墙设置
ufw status

# 检查路由器配置
# 确保端口转发规则正确
```

### 10.5 语义检索部署踩坑记录

以下五条都是真机部署时实际撞上的，按出现概率排序。

**① 容器起不来：`Unable to find group render`**

```
docker: Error response from daemon: Unable to find group render:
no matching entries in group file
```

`/dev/dri/renderD128` 属主是 `root:render(660)`，容器进程必须带上对应 GID。
但 Debian 镜像默认**不建** `render` 组，`group_add: render` 会被 docker 直接拒绝。
只能用数字：

```yaml
group_add:
  - "${RENDER_GID:-110}"
```

取值用 `stat -c %g /dev/dri/renderD128` 查。**GID 写错不会报错**，只会静默降级到 CPU。

**② 语义检索整体 503：`cannot open shared object file: onnxruntime.so`**

```
Error loading ONNX shared library "onnxruntime.so": cannot open shared object file
```

从 wheel 抽出来的库名是 `libonnxruntime.so.1.24.1`，而绑定库默认按 `onnxruntime.so` 找。
代码里已做逐级回退（显式配置 → 常见名 → 版本化名），若仍失败可显式指定：

```json
{ "ai": { "ort_lib": "/opt/ort/libonnxruntime.so.1.24.1" } }
```

**③ `apt-get update` 卡住不动**

容器内 apt 会先试 IPv6，无 IPv6 路由时每个请求都要等连接超时，日志里表现为反复
`Ign:` 重试。实测 apt update 从 98 秒降到数秒。Dockerfile 里所有 `apt-get` 都带了
`-o Acquire::ForceIPv4=true`，自建镜像时别忘了。

**④ `docker-compose up` 抛 `KeyError: 'ContainerConfig'`**

compose v1（1.29.x）与 Docker Engine 25+ 不兼容，本项目镜像要求 Docker 24 以上。
装 compose v2：

```bash
sudo apt-get install -y docker-compose-v2   # 之后用 docker compose（无连字符）
```

**⑤ 改了代码里的默认值，线上不生效**

历史版本每次启动都把完整配置写回 `/data/config.json`，把当时的默认值固化成了文件值。
现已改为只在文件不存在时生成。**存量实例需要手动处理**：

```bash
# 查看被固化的值
python3 -c "import json;print(json.load(open('data/config.json'))['ai'])"
# 删掉整个 ai 段，回落到代码默认值（前提是没有自定义项）
python3 -c "
import json; p='data/config.json'; c=json.load(open(p))
c.pop('ai', None); json.dump(c, open(p,'w'), indent=2, ensure_ascii=False)"
```

改完重启容器。同理，`dedup`、`thumbnail` 段也可能是旧默认值的快照。

### 10.6 上传吞吐：`upload.fsync_batch_ms` 与客户端并发

手机端同步一批原图时，服务端的写入路径是「边读边算 MD5 → 写临时文件 → 原子改名」。
早期实现每个文件改名后立刻 `fsync`，机械盘或 ntfs-3g 上单次刷盘十几毫秒，几百张图
累计就是肉眼可见的等待。现在改成提交后只登记目标目录，由后台 worker 在静默窗口
（默认 2 秒）结束后按目录批量 `syncfs`，返回 200 不再阻塞等刷盘。

窗口可用 `upload.fsync_batch_ms` 调整（单位毫秒）：

```json
{ "upload": { "fsync_batch_ms": 5000 } }
```

- 省略或填 `0`：用默认 2000ms；
- 填正数：静默窗口变长/变短，窗口结束后才批量刷盘；
- 填负数（如 `-1`）：关闭批量刷盘，写入只停在 page cache（改名依然原子）。

关闭刷盘的代价是进程或断电崩溃时，最近若干个「已返回成功」的文件可能内容未刷盘。
照片在手机端仍有原件、可重新同步，换吞吐通常划算；若是重要文档归档，建议保留默认值。

客户端侧（本次改动起，需重新安装 APK）：

- 上传走独立的 OkHttp，读/写超时 10 分钟，单文件硬超时按体积换算（3–20 分钟），
  不再用固定 60 秒读超时——那是 7–10MB 原图必然超时的根因；
- 3 路并发上传，摊薄每个请求的往返开销；
- 连续 3 个文件超时且无一成功时中止本轮，不再空跑完整批；
- 设置里新增「仅在局域网同步」：只在内网地址可达时上传，离开 NAS 所在网络自动
  暂停，绝不悄悄退回公网隧道（实测公网隧道约 0.1–0.25MB/s，局域网快两个数量级）。

---

## 11. 安全加固

### 11.1 基础安全

- **修改默认密码**：首次登录后立即修改管理员密码
- **关闭不必要端口**：只开放必要端口（80/443）
- **启用防火墙**：配置防火墙规则

### 11.2 进阶安全

- **启用 HTTPS**：配置 SSL 证书
- **配置域名**：使用域名访问，避免 IP 直接暴露
- **限制访问IP**：在 WEB 管理系统中配置 IP 白名单
- **定期更新**：定期更新 Docker 镜像和系统

---

## 12. 监控与维护

### 12.1 监控命令

```bash
# 查看容器状态
docker ps

# 查看资源使用
docker stats

# 查看日志
docker logs -f mininas

# 检查服务健康
curl http://localhost:8080/api/v1/health

# 查看存储使用
du -sh ./data
```

### 12.2 定期维护

- **每日**：检查服务状态和日志
- **每周**：备份数据
- **每月**：更新 Docker 镜像
- **每季度**：清理日志和临时文件

---

## 13. 卸载方案

### 13.1 停止并移除容器

```bash
# 停止服务
docker stop mininas

# 移除容器
docker rm mininas

# 移除镜像
docker rmi mininas/mininas:latest
```

### 13.2 删除数据

```bash
# 删除数据目录（谨慎操作）
rm -rf ~/mininas
```