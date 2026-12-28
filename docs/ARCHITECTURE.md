# DaVault 系统架构设计文档

## 1. 整体架构图

```text
WebDAV 客户端 (Finder / Obsidian / rclone / 手机)        浏览器 Web 管理台 (go:embed)
                       │                                           │
                       ▼                                           ▼
        ┌────────────────────────────────────────────────────────────────────┐
        │          HTTP 服务层：WebDAV (/dav) + REST API (/api/v1) + UI      │
        │                    (Basic Auth / Bearer HMAC-SHA256)               │
        └──────────────────────────────┬─────────────────────────────────────┘
                                       ▼
        ┌────────────────────────────────────────────────────────────────────┐
        │                 VFS 虚拟文件系统层 (internal/vfs)                    │
        │       目录隔离 / 原子落盘 / Range 读代理 / 冷文件透明回源触发         │
        └───────────┬────────────────────────────────────────┬───────────────┘
                    ▼                                        ▼
     ┌─────────────────────────────┐         ┌───────────────────────────────┐
     │ 元数据引擎 (internal/meta)   │         │ 备份与回源引擎 (internal/engine)│
     │ SQLite WAL (单连接池防锁)    │         │ Debounce / Packer / Chunker   │
     │ nodes / versions / chunks   │         │ Job Worker / Singleflight     │
     │ backends / objects / jobs   │         │ Recall Failover / Eviction    │
     └──────────────┬──────────────┘         └───────────────┬───────────────┘
                    │                                        │
                    ▼                                        ▼
           [ 本地磁盘热数据 ]                ┌─────────────────────────────────┐
           data/files/<path>                │  存储驱动抽象层 (internal/storage) │
                                            │  Put / GetRange / Delete / Stat │
                                            └──────┬──────────┬──────────┬────┘
                                                   ▼          ▼          ▼
                                                 S3 兼容    WebDAV    LocalFS
                                             (M2: Telegram / OneDrive / Google Drive)
```

---

## 2. 核心数据流

### 2.1 写入与异步双轨备份流
1. 客户端通过 WebDAV `PUT /dav/notes/hello.md` 上传文件。
2. `VFS.OpenFile` 打开位于 `data/tmp/upload_<uuid>` 的临时文件，流式接收数据。
3. `Close()` 时执行 `fsync`，计算总大小与 `SHA-256`，原子 `rename` 到 `data/files/notes/hello.md`。
4. 在 SQLite 中创建或更新 `nodes` 与递增版本的 `file_versions`（`local_state = 'HOT'`），记录审计日志。
5. 调用 `engine.NotifyWrite(path)` 进入防抖缓冲区，**立即返回 HTTP 201/204 给客户端**。
6. 达到防抖时间、`pack_flush_interval` 或手动触发 `FlushNow` 时：
   - 扫描未分块/未打包的 `HOT` 版本：
     - **小文件通道（`< small_file_threshold`）**：打包为目标 `pack_target_size`（默认 16 MiB）的 `DVP1` Packfile，写入 `data/tmp/stage/packs/<pack_id>.dvp`。
     - **大文件通道（`>= small_file_threshold`）**：按 `chunk_size`（默认 16 MiB）切分并逐片加密为 `data/tmp/stage/chunks/<version_id>_<idx>.enc`。
   - 对每个启用的 `PACK_ENC` 后端写入 `remote_objects`（`PENDING`）并投递去重的 `UPLOAD_OBJECT` 任务。
   - 对每个启用的 `MIRROR` 后端投递 `UPLOAD_MIRROR` 任务。
7. 后台 `Worker` 领取任务，调用对应 `BackendDriver.Put` 上传。所有目标后端均置为 `SYNCED` 后自动删除暂存文件。

### 2.2 冷文件淘汰与 WebDAV 透明回源流
1. 用户（或 M3 自动水位策略）触发 `EvictLocalVersion(nodeID)`：
   - 强校验：`!node.Pinned` 且 `CountSyncedReplicas(currentVersionID) >= min_evict_replicas`。
   - 通过后删除 `data/files/...` 下实体文件，并将 `file_versions.local_state` 更新为 `'COLD'`。
2. WebDAV `PROPFIND` 仅查询 SQLite，冷热文件均返回真实体积、`mtime` 与 `ETag`。
3. WebDAV 客户端发起 `GET`（含 `Range`）请求冷文件时：
   - `VFS.OpenFile` 检测到 `COLD` 或物理文件缺失，调用 `RecallManager.RestoreVersionToLocal(ctx, versionID, "")`。
   - `singleflight.Group` 合并同一版本的并发回源请求。
   - 按 `chunk_index` 顺序查找已 `SYNCED` 且启用的远端对象，按 `backend.priority ASC` 排序依次尝试 `GetRange(offset, cipherSize)`（失败自动 Failover 到下一后端）。
   - 解密 -> 解压 -> 校验块级 `chunk_sha256` -> 写入临时文件 -> 全文件 `SHA-256` 校验通过后原子 `rename` 到本地路径并置状态为 `'HOT'`。
   - 返回本地 `*os.File` 句柄给 `http.ServeContent`，原生支持精确 HTTP `Range` 响应。

---

## 3. 加密与压缩规范

### 3.1 密钥层级
- **主密钥派生**：`Argon2id(password, salt[16], time=3, memory=64 MiB, threads=4, keyLen=32)`。
- **启动校验哨兵（Sentinel）**：使用独立 HKDF 子密钥加密固定明文 `"davault-key-check-v1"`，存入 `system_meta(key='key_check')`；重启时解密比对，密码错误立即拒绝启动。
- **对象子密钥**：`HKDF-SHA256(masterKey, info="davault-obj-v1:" + objectKey)` 生成 32 字节密钥。
- **凭证加密密钥**：`HKDF-SHA256(masterKey, info="davault-secret-v1")`，用于加密 `remote_backends.encrypted_config`。

### 3.2 数据块 AEAD 加密
- 算法：`AES-256-GCM`，随机 12 字节 Nonce，16 字节 Auth Tag。
- 附加认证数据（AAD）：`davault:v1:<object_key>:<chunk_index>:<raw_size>`。
- 存储布局：`nonce (12B) || ciphertext (含 16B GCM Tag)`。

### 3.3 智能压缩（Zstd）
- 小于 `128` 字节或扩展名属于已知已压缩类型（`.jpg`, `.jpeg`, `.png`, `.webp`, `.heic`, `.gif`, `.mp4`, `.mkv`, `.mov`, `.mp3`, `.flac`, `.aac`, `.zip`, `.gz`, `.bz2`, `.xz`, `.7z`, `.rar`, `.zst`, `.pdf`, `.woff2`）时直接跳过压缩（`compression = "none"`）。
- 否则尝试 Zstd；若压缩后体积 `>=` 原始体积则丢弃压缩结果保留原数据（`compression = "none"`）。

---

## 4. Packfile 二进制格式（`DVP1`）

```text
+-------------------------------------------------------------------+
| Header (16 bytes)                                                 |
|   Magic:   "DVP1" (4B)                                            |
|   Version: uint16 BE = 1 (2B)                                     |
|   Flags:   uint16 BE = 0 (2B)                                     |
|   Reserve: 8 zero bytes (8B)                                      |
+-------------------------------------------------------------------+
| Entry 0: nonce (12B) || AES-256-GCM ciphertext                    |  <- offset = 16
+-------------------------------------------------------------------+
| Entry 1: nonce (12B) || AES-256-GCM ciphertext                    |  <- offset = 16 + len(Entry 0)
+-------------------------------------------------------------------+
| ...                                                               |
+-------------------------------------------------------------------+
| Footer:                                                           |
|   JSON Index Entries ([]packFooterEntry)                          |
|   FooterLen: uint32 BE (4B)                                       |
|   FooterMagic: "END1" (4B)                                        |
+-------------------------------------------------------------------+
```

每条 `data_chunks` 记录精确保存 `(object_key, offset, cipher_size, raw_size, compression, nonce, chunk_sha256)`，因此取回单个小文件只需一次精确 Range 请求拉取 `cipher_size` 字节，无需下载整个 Packfile。

---

## 5. 数据库表结构（SQLite WAL）

打开连接参数：`_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)`，并设置 `SetMaxOpenConns(1)` 消除并发写锁冲突。

核心表：
1. `system_meta`：存储 `kdf_salt`、`key_check`、`session_secret` 等系统元数据。
2. `users`：管理员与 WebDAV 用户账号（bcrypt 哈希、根目录隔离、读写权限、配额）。
3. `nodes`：虚拟目录树（逻辑路径唯一索引、`current_version_id`、`pinned`、软删除 `deleted_at`、`mtime`/`atime`）。
4. `file_versions`：不可变文件版本（`version_no`、`size`、`sha256`、`local_state`、`local_rel_path`、`storage_mode`）。
5. `data_chunks`：逻辑文件块到物理对象（Pack 或 Chunk）的精确偏移映射。
6. `remote_backends`：已配置的存储后端（加密配置、布局模式 `PACK_ENC`/`MIRROR`、回源优先级 `priority`、健康状态）。
7. `remote_objects`：物理对象在各后端的同步状态与远端定位符（`remote_ref` JSON 或 Key）。
8. `jobs`：持久化异步任务队列（`dedupe_key`、状态、重试计数、指数退避 `next_run_at`）。
9. `audit_logs`：操作审计记录。

---

## 6. 存储驱动 SPI 契约（`internal/storage`）

```go
type PutResult struct {
    RemoteRef string // 后端物理定位符（如 S3 Key、TG channel:msg_id、GDrive FileID）
    Size      int64
}

type BackendDriver interface {
    Type() string
    Put(ctx context.Context, key string, r io.Reader, size int64) (*PutResult, error)
    GetRange(ctx context.Context, key string, remoteRef string, offset int64, length int64) (io.ReadCloser, error)
    Delete(ctx context.Context, key string, remoteRef string) error
    Stat(ctx context.Context, key string, remoteRef string) (int64, error)
    TestConnection(ctx context.Context) error
    Close() error
}
```

### M2 Telegram Multi-Bot MTProto 预留设计
- 默认模式采用 `gotd/td` 内嵌多 Bot 池（1~N 个 Bot Token + `api_id/api_hash`），无需手机号登录、不伤个人主号。
- 所有 Bot 加入同一私有存储频道并授予管理员权限，上传轮询分发分摊 `FLOOD_WAIT` 限流。
- 单对象最大 2 GiB，原生调用 `upload.getFile` 传入 `offset` 实现精确 Range 随机读，零临时落盘。
- 每次上传最新加密元数据快照（Manifest）后调用 `messages.updatePinnedMessage` 置顶；裸机重建时 Bot 调用 `channels.getFullChannel` 读取 `pinned_msg_id` 并通过 `channels.getMessages` 拉回索引，规避 Bot 无法遍历频道历史消息的限制。
- 同步提供纯 HTTP Bot API 降级驱动（单块上限锁死在 18 MiB，仅需 Bot Token）。
