# DaVault

**本地优先（Local-First）、多云零知识加密容灾、冷文件透明回源**的轻量级自建 WebDAV 文件存储与备份系统。

## 当前进度

- **M1（已完成核心闭环）**
  - RFC 4918 WebDAV 服务端（`/dav/`，HTTP Basic Auth，支持 `Range` 续传与原子写落盘）
  - SQLite WAL 元数据 VFS（纯 Go 免 CGO `modernc.org/sqlite`）
  - 零知识加密与智能压缩（Argon2id + HKDF-SHA256 + AES-256-GCM + Zstd）
  - 双轨存储引擎：小文件（`< 4 MiB`）自动聚合为 `DVP1` 加密 Packfile；大文件流式分片加密
  - 存储驱动：S3 兼容（AWS/R2/B2/MinIO/OSS/COS）、外部 WebDAV、本地异盘目录（LocalFS）
  - 安全冷淘汰与 WebDAV 透明按需回源（`singleflight` 防抖合并 + 多源优先级 Failover + SHA-256 校验）
  - 内嵌中文 Web 管理控制台（`go:embed` 单二进制交付）
- **M2（已完成全后端与灾备）**
  - **Telegram 驱动**：默认 **Multi-Bot 池直连 MTProto**（`gotd/td`，单包可达 1.5~2 GiB、4KB 对齐 `upload.getFile` 随机读、`FLOOD_WAIT` 自动退避、`FILE_REFERENCE_EXPIRED` 自动刷新）+ 零门槛 **HTTP Bot API 降级模式**（18 MiB 自动分片与跨片 Range 读）
  - **OneDrive 驱动**：Microsoft Graph v1.0、OAuth2 自动续期与 Refresh Token 轮换持久化、分片上传会话（Upload Session）、重定向剥离 Authorization 保护
  - **Google Drive 驱动**：Drive v3、OAuth2 或 RS256 Service Account JWT 免交互鉴权、目录层级缓存、Resumable Upload 创建与覆盖
  - **路径级路由规则**：支持 `/**`、`*.ext`、大小区间、`stop_on_match`，按目标后端集合物理隔离打包 `DVP1` Packfile
  - **加密元数据快照（`DVM1`）与裸机重建**：自动/手动备份元数据快照至全部后端（Telegram 自动置顶消息），全新服务器仅凭任一后端凭证 + 主密码即可预览并重建索引、`Cipher.Adopt` 无缝接管密钥并按需回源
  - **告警通知**：Webhook + Telegram Bot 告警（任务最终失败自动推送，支持测试发送）
- **M3（已完成高阶运维）**
  - **自动水位与 LRU 冷淘汰**：按磁盘水位（高/低水位线）、最大本地缓存容量与最小驻留年龄自动淘汰 `HOT` 冷文件，严格保护 `pinned` 文件与最低远端副本数
  - **垃圾回收与 `DVP1` Packfile 压缩重打包**：按保留天数清理软删除回收站与历史版本，清理孤儿远端对象；当旧 Packfile 死亡字节占比达到阈值时，在线将存活 chunk 重打包为新 `DVP1`、上传至所有持有后端、原子重映射 `data_chunks` 后安全删除旧包
  - **定时一致性巡检与自动自愈（Scrub & Self-Heal）**：周期性核验远端对象尺寸，并支持深度抽检 AEAD 解密与 SHA-256 校验；检测到损坏/丢失时自动从健康副本或本地热文件重建修复，无法修复时推送告警
  - **回收站恢复**：控制台支持查看软删除文件并一键恢复（路径冲突自动重命名），保留全部版本与远端备份引用
  - **可观测性（Prometheus `/metrics`）**：零外部依赖标准 Prometheus 0.0.4 文本指标接口，暴露本地磁盘水位、文件状态分布、回源/备份/淘汰/GC/巡检/自愈计数与队列状态
  - **运维与巡检控制台**：新增「运维与巡检」标签页，集中展示磁盘水位进度条、手动触发淘汰/GC/巡检、运行时策略在线修改与回收站管理

## 快速启动

### 方式一：源码构建

```bash
GOTOOLCHAIN=local go build -o bin/davault ./cmd/davault
DAVAULT_MASTER_KEY="your-strong-master-password" \
DAVAULT_ADMIN_PASS="your-admin-password" \
./bin/davault
```

或使用配置文件：

```bash
cp config.example.yaml config.yaml
./bin/davault -config config.yaml
```

### 方式二：Docker Compose

```bash
docker compose up -d --build
```

启动后访问：
- Web 控制台：`http://localhost:8080/`（默认用户名 `admin`，密码由 `DAVAULT_ADMIN_PASS` 设置，默认 `admin123`）
- WebDAV 地址：`http://localhost:8080/dav/`
- 健康检查：`http://localhost:8080/healthz`
- Prometheus 指标：`http://localhost:8080/metrics`

## 后端与运维配置指南

### 1. Telegram
- 在 `@BotFather` 创建 1~N 个 Bot 获取 Token，将所有 Bot 加入私有存储频道并设为**管理员**。
- 获取频道 ID（例如 `-1001234567890`）。
- **Multi-Bot MTProto（推荐）**：额外填写 `my.telegram.org` 申请的 `api_id` 与 `api_hash`；若服务端需要显式访问哈希，可选填 `channel_access_hash`。
- **HTTP Bot API（降级免申请 api_id）**：将模式切至 `http_bot`，系统会自动按 18 MiB 分片绕过官方下载 20 MiB 限制。

### 2. OneDrive / Google Drive
- 在控制台「存储后端 -> 新增后端」中可直接填写 OAuth2 `client_id`、`client_secret`、`refresh_token`（或使用内置 OAuth2 授权链接生成与 Code 换取 Token 助手）。
- Google Drive 亦支持直接粘贴 `service_account_json` 实现服务器免交互认证。

### 3. 裸机灾备恢复
1. 部署全新 DaVault 实例（无需与旧实例相同本地数据或数据库）。
2. 打开「灾备与告警」→「裸机恢复向导」，选择任一存有 `DVM1` 快照的后端（Telegram 自动读取频道置顶快照），填入凭证与**旧实例主密码**。
3. 点击「预览快照」确认文件与后端清单后，点击「确认重建索引」。系统会自动采用旧快照的加密盐与主密钥，恢复全部目录树（状态标为 `COLD`），随后通过 WebDAV 或控制台即可按需回源取回。

### 4. 自动运维与 Prometheus 监控
- 配置文件 `maintenance` 段或控制台「运维与巡检」页面可随时调整：自动冷淘汰开关/磁盘高低水位/最大本地缓存容量、回收站与历史版本保留天数、Packfile 压缩死块比例阈值、定时巡检间隔与全量解密校验开关。
- 在 Prometheus 中直接抓取 `GET /metrics` 即可采集 `davault_disk_used_percent`、`davault_files_total`、`davault_recall_total`、`davault_gc_packs_compacted_total`、`davault_verify_healed_total` 等核心指标。

## 常用文档

- [产品需求文档 (docs/PRD.md)](docs/PRD.md)
- [系统架构设计 (docs/ARCHITECTURE.md)](docs/ARCHITECTURE.md)
