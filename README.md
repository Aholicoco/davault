# DaVault

**本地优先（Local-First）、多云零知识加密容灾、冷文件透明回源**的自建 WebDAV 私有文件库。

Go 单二进制交付，内嵌 SQLite（免 CGO）与 Web 管理台，告别割裂的多容器拼装；日常 WebDAV 读写直达本机磁盘，后台自动加密同步至多云，磁盘空间紧张时安全释放本地冷文件，再次读取时无缝取回。

![DaVault 文件库（暖白瑞士档案室）](docs/screenshots/console-light.png)

![DaVault 云端备份与分流策略（曜石深色）](docs/screenshots/console-dark.png)

---

## 核心特性

- **高速本地主存储 + RFC 4918 WebDAV**：文件以标准目录树直存本机，兼容 Finder、Windows 资源管理器、Obsidian、Infuse、rclone，支持 `Range` 续传与原子写落盘。
- **双轨零知识加密存储**：`Argon2id` + `HKDF-SHA256` + `AES-256-GCM` + 智能 `Zstd` 压缩。小文件（`< 4 MiB`）自动聚合为 `DVP1` 加密包降低云端限流；大文件流式分片加密。
- **异构多云备份与智能分流**：支持按路径通配符（如 `/notes/**`、`*.jpg`）与文件大小区间指定不同云端组合，独立加密打包，自动多源优先级 Failover。
- **冷热分层与透明回源**：支持手动或按磁盘水位 / LRU 自动释放本地冷文件（保护「始终保留本地」文件与最低云端副本数）；访问冷文件时 `singleflight` 合并请求、自动从最优健康云端拉取并校验 SHA-256。
- **裸机灾备与自动自愈**：加密索引快照（`DVM1`）自动备份至全部云端（Telegram 频道自动置顶），换新服务器仅凭任一云端凭证与主密码即可重建索引；内置定时 GC/包压缩重打包、远端完整性巡检自愈与 Prometheus `/metrics`。
- **开箱即用双主题控制台**：单二进制 `go:embed` 内嵌，支持暖白档案室 / 曜石深色一键切换、浏览器拖拽上传、多选批量操作、历史版本恢复与回收站一键还原。

---

## 支持的云端后端

| 后端 | 接入方式 | 关键特性 |
| :--- | :--- | :--- |
| **Telegram** | Multi-Bot 池直连 MTProto（推荐） / HTTP Bot API | 单包支持 1.5~2 GiB、4KB 对齐 Range 随机读、多 Bot 轮询防限流、自动置顶 `DVM1` 快照；HTTP 模式自动 18 MiB 分片 |
| **OneDrive** | Microsoft Graph v1.0（OAuth2） | 内置 OAuth2 授权助手、Refresh Token 自动轮换、Upload Session 分片上传 |
| **Google Drive** | Drive v3（OAuth2 / Service Account） | 支持 OAuth2 助手或 Service Account JSON 免交互鉴权、Resumable Upload |
| **S3 兼容存储** | AWS SDK v2 | 兼容 Cloudflare R2、Backblaze B2、AWS S3、MinIO、阿里云 OSS、腾讯云 COS |
| **外部 WebDAV** | 标准 WebDAV Client | 自动 `MKCOL` 建目录、Range 读及 200 流式切片回退 |
| **本地异盘** | LocalFS | 异盘 / NFS / SMB 目录备份，原子写与路径穿越防护 |

---

## 快速开始

### 方式一：Docker Compose（推荐）

```bash
git clone https://github.com/Aholicoco/davault.git
cd davault
docker compose up -d --build
```

### 方式二：源码编译单二进制

```bash
git clone https://github.com/Aholicoco/davault.git
cd davault
go build -o bin/davault ./cmd/davault

DAVAULT_MASTER_KEY="your-strong-master-password" \
DAVAULT_ADMIN_PASS="your-admin-password" \
./bin/davault
```

或通过配置文件启动：

```bash
cp config.example.yaml config.yaml
./bin/davault -config config.yaml
```

### 默认入口

| 服务 | 路径 | 说明 |
| :--- | :--- | :--- |
| Web 控制台 | `http://<host>:8080/` | 默认账号 `admin`，密码由 `DAVAULT_ADMIN_PASS` 指定（未设置时默认 `admin123`） |
| WebDAV 挂载 | `http://<host>:8080/dav/` | 使用控制台账号密码（HTTP Basic Auth） |
| 健康检查 | `http://<host>:8080/healthz` | 返回 `{"status":"ok"}` |
| Prometheus 指标 | `http://<host>:8080/metrics` | 暴露磁盘水位、冷热分布、回源、GC 与巡检自愈指标 |

---

## 配置与灾备要点

- **Telegram 接入**：在 `@BotFather` 创建 1~N 个 Bot 并设为私有存储频道管理员；MTProto 模式填写 `my.telegram.org` 申请的 `api_id` / `api_hash`，零门槛模式可直接切至 `http_bot`。
- **OneDrive / Google Drive**：在控制台「云端备份 → + 添加云端」内可直接使用内置 OAuth2 助手换取 Refresh Token，Google Drive 亦支持直接粘贴 Service Account JSON。
- **裸机恢复**：在全新实例打开「空间与守护 → 裸机灾备恢复向导」，填入任一云端凭证与旧实例 `DAVAULT_MASTER_KEY`，预览通过后即可一键重建全部目录索引（文件标为仅存云端，访问时自动取回）。

---

## 本地开发（Windows / macOS / Linux）

全程**纯 Go 免 CGO**（不依赖 GCC / MinGW，也不需要 Node.js / npm），安装 **Git** 与 **Go 1.24+** 即可直接开发。

### Windows（PowerShell）

```powershell
# 可选：配置国内代理加快依赖拉取
go env -w GOPROXY=https://goproxy.cn,direct

git clone https://github.com/Aholicoco/davault.git
cd davault

$env:DAVAULT_MASTER_KEY="dev-master-key"
$env:DAVAULT_ADMIN_PASS="admin123"
go run ./cmd/davault
```

- **修改前端**：直接编辑 `web/static/` 下的 `index.html`、`styles.css`、`app.js`；由于前端通过 `go:embed` 内嵌，修改后重启 `go run`（或使用 `air` 热重载）生效。
- **运行测试**：Windows 直接执行 `go test ./...`；Linux/macOS 可执行 `go test -race ./...`。
- **Windows 交叉编译 Linux 部署包**：
  ```powershell
  $env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="amd64"
  go build -o bin/davault-linux-amd64 ./cmd/davault
  ```
- **Windows 调试 WebDAV 提示**：Windows 自带资源管理器默认限制对非 HTTPS 地址使用 Basic Auth，本地开发调试 `http://localhost:8080/dav/` 建议使用 **RaiDrive / rclone / Cyberduck / Obsidian**。

---

## 更多文档

- [产品需求文档（PRD）](docs/PRD.md)
- [系统架构设计（Architecture）](docs/ARCHITECTURE.md)
- [配置模板（config.example.yaml）](config.example.yaml)
