# DaVault 产品需求文档（PRD）

## 1. 产品定位与核心目标

**DaVault** 是一款面向个人开发者、小型团队及 VPS/NAS 用户的**本地优先（Local-First）、多云容灾、透明可回源**的自建 WebDAV 文件存储与备份系统。

核心设计初衷：
- **单项目一体化交付**：摒弃繁琐割裂的 Docker Compose 多组件拼装，单二进制 / 单容器运行，内置 SQLite 与 Web 管理台，便于长期维护。
- **高速本地主存储**：所有 WebDAV 日常读写直达服务器本地磁盘，避免直连云盘延迟高、API 限流与客户端兼容性问题。
- **异构多云 3-2-1 容灾**：写入本地后后台异步按策略备份至 S3 兼容存储、外部 WebDAV、本地异盘目录，以及（M2）Telegram、OneDrive、Google Drive。
- **小文件友好 + 大文件流式**：针对“大量笔记/文档/照片/小压缩包 + 少量 GB 级大文件”的实际特征，采用 **Packfile 聚合打包 + 大文件分片** 双轨引擎。
- **冷热分层与随时回源**：支持单文件/多版本按需下载与恢复；支持安全淘汰本地冷文件释放磁盘空间，WebDAV 客户端访问冷文件时**透明回源拉取**。

---

## 2. 三种数据生命周期模式

1. **实时冗余备份（Hot Mirror / Pack Enc）**：本地始终保留完整文件，变更经防抖后异步打包/分片加密推送至一个或多个远端后端。
2. **版本快照保护（Versioned Backup）**：文件覆盖或删除时保留历史版本记录与远端副本（本地软删除），防止误删、同步冲突灾难或勒索软件。
3. **冷热分层归档（Tiering / Eviction）**：当文件满足 `已同步远端副本数 >= min_evict_replicas` 且未被固定（Pin）时，可释放本地物理实体（状态标记为 `COLD`），后续通过 WebDAV 或 Web 控制台访问时自动从最优健康备份源回源拉回并校验。

---

## 3. 功能需求清单

### 3.1 WebDAV 服务端（P0 - M1）
- 支持 RFC 4918 核心方法（`OPTIONS`, `GET`, `HEAD`, `PUT`, `DELETE`, `MKCOL`, `COPY`, `MOVE`, `PROPFIND`, `PROPPATCH`, `LOCK`, `UNLOCK`）。
- 支持 HTTP `Range` 请求与流式传输，兼容 Windows 资源管理器、macOS Finder、Obsidian、Infuse、rclone 等客户端。
- 支持多用户隔离（独立 `webdav_root`、读写权限 `can_write`、配额字段预留）与 HTTP Basic Auth（bcrypt 密码校验）。
- 忽略规则过滤（如 `.DS_Store`、`._*`、`Thumbs.db`、`*.tmp`）避免垃圾文件触发无效云端备份。
- 写入原子性：先写临时文件，完成后 `fsync`、计算 SHA-256 并原子 `rename` 落盘，随后异步投递备份事件，**不阻塞客户端响应**。

### 3.2 本地存储与 VFS 元数据引擎（P0 - M1）
- 本地主存储采用**标准目录树直存**（宿主机可直接查看、拷贝），元数据存储于纯 Go 免 CGO 的 **SQLite（WAL 模式）**。
- 追踪节点目录树、版本历史（`version_no`、SHA-256、`local_state`: `HOT` / `COLD` / `RECALLING`）、数据块坐标（`object_key`、`offset`、`cipher_size`、`compression`、`nonce`）以及各远端副本同步状态。
- 支持扫描宿主机本地目录（`ScanLocalDir`），自动纳管直接拷入本地目录的文件。

### 3.3 零知识加密与智能压缩（P0 - M1）
- 使用 `Argon2id` 从主密码派生 32 字节主密钥，通过 `system_meta` 保存加密哨兵值（Sentinel）以在启动时快速校验密码正确性。
- 每个远端对象（Pack 或 Chunk）通过 `HKDF-SHA256` 派生独立子密钥，采用 `AES-256-GCM` 认证加密并绑定 AAD（`davault:v1:<object_key>:<chunk_index>:<raw_size>`），防篡改与重排攻击。
- 智能压缩：自动跳过已压缩媒体/归档格式（`.jpg`, `.png`, `.mp4`, `.zip`, `.pdf` 等）及极小数据（`<128B`），其余使用 Zstd 压缩且仅在体积缩减时保留。
- 远端后端配置中的敏感凭证（Secret Key、Password、Token、Session）在 SQLite 中使用独立 HKDF 派生密钥加密存储。

### 3.4 可插拔多云存储驱动（M1 / M2）

| 后端驱动 | 阶段 | 接入方式 | 关键工程特性 |
| :--- | :--- | :--- | :--- |
| **本地备份目录（LocalFS）** | M1 | 文件系统目录 | 原子写 + Range 切片读 + 路径穿越校验，适用于异盘/NFS/SMB 备份 |
| **S3 兼容存储** | M1 | AWS SDK v2 | 兼容 AWS S3 / Cloudflare R2 / Backblaze B2 / MinIO / OSS / COS；支持 Custom Endpoint、Path-Style、Range 读 |
| **外部 WebDAV** | M1 | HTTP WebDAV Client | 自动 `MKCOL` 建父目录；支持 Range 读与服务端返回 200 时的流式切片回退 |
| **Telegram** | M2 | **Multi-Bot 池直连 MTProto**（`gotd/td`）主方案 + **官方 HTTP Bot API** 零门槛降级 | 突破 20MB/50MB HTTP 限制，单包可达 2GB、原生 Offset 随机读、多 Bot 轮询分摊 `FLOOD_WAIT`、不伤个人主号、置顶加密 Manifest 解决 Bot 历史消息检索 |
| **OneDrive** | M2 | Microsoft Graph API (OAuth2) | 覆盖 Personal / Business / SharePoint；Upload Session 分片上传与 Token 自动续期 |
| **Google Drive** | M2 | Google Drive API (OAuth2 / SA) | Resumable Upload；基于 FileID 映射避免同名冲突；限流退避 |

### 3.5 双轨备份引擎与可靠调度（P0 - M1）
- **小文件通道（`< 4 MiB`）**：聚合缓冲为目标 16 MiB 的加密 Packfile（`DVP1` 格式），数百至上千个小文件合并为一次远端上传，极大降低 API 频控与消息数。
- **大文件通道（`>= 4 MiB`）**：按 16 MiB 流式分片，逐片加密上传，支持独立分片重传与按需回源。
- **持久化任务队列**：基于 SQLite `jobs` 表，支持 `dedupe_key` 去重、崩溃重启续跑、指数退避重试与手动一键重试。
- **写入防抖（Debounce）**：文件修改静默 `debounce_delay`（默认 5s）或触发定时刷盘/手动立即刷盘后入队打包，避免编辑器高频保存引发写入风暴。

### 3.6 数据取回、透明回源与灾备恢复（M1 / M2 / M3）
- **Web 控制台取回（M1）**：每个文件展示本地状态与各远端副本状态徽章；支持单文件流式解密下载、浏览历史版本、一键恢复回本地（覆盖 / 重命名 / 指定新路径）。
- **安全淘汰本地冷文件（M1）**：校验未固定（Pin）且健康远端副本数达标后删除本地实体，释放空间并保留完整元数据。
- **WebDAV 透明按需回源（M1）**：读取 `COLD` 文件时通过 `singleflight` 合并并发回源请求，按后端 `priority` 顺序拉取加密块，支持主源故障自动 **Failover** 至次源，校验 SHA-256 后原子落盘并响应 Range 请求。
- **元数据自备份与裸机重建（M2）**：加密 Manifest 快照定时推送至所有后端（Telegram 端自动置顶），新服务器导入任一后端凭证与主密码即可重建索引并取回全部数据。

---

## 4. 非功能性需求（NFR）

- **轻量单二进制**：Go 静态编译（`CGO_ENABLED=0`），前端静态资源通过 `go:embed` 内嵌，适配 `linux/amd64` 与 `linux/arm64`，容器空闲内存目标 `< 100 MB`。
- **数据完整性**：所有写入与回源流程均经过 SHA-256 全量校验 + 临时文件原子 `rename`，杜绝半截文件。
- **安全基线**：主密钥 Argon2id 派生、凭证落库加密、HMAC-SHA256 签名会话令牌、路径穿越防护、后端配置接口敏感字段脱敏。
- **可观测性**：结构化日志（`log/slog`）、`/healthz` 健康探针、操作审计日志与任务错误详情展示。

---

## 5. 里程碑规划

- **M1（核心闭环，已完成）**：VFS + WebDAV 服务端 + 本地直存 + SQLite WAL 元数据 + 零知识加密/Zstd 压缩 + Hybrid Packfile/Chunked 引擎 + LocalFS/S3/WebDAV 驱动 + 安全淘汰与透明按需回源（含 Failover） + 内嵌 Web 管理控制台。
- **M2（全后端与灾备，已完成）**：Telegram（Multi-Bot MTProto + HTTP Bot 降级）、OneDrive、Google Drive 驱动 + 路径级备份路由规则 + 加密 Manifest 自动备份（含 TG 置顶）与裸机恢复向导 + 告警通知。
- **M3（高阶运维，已完成）**：自动水位/LRU 冷文件淘汰策略 + 软删除回收站与一键恢复 + Packfile GC 垃圾回收与重打包（Compaction） + 远端副本定期一致性巡检与自动自愈 + Prometheus `/metrics` 指标。
