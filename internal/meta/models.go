package meta

import (
	"errors"
	"path"
	"strings"
	"time"
)

const (
	LocalStateHot       = "HOT"
	LocalStateCold      = "COLD"
	LocalStateRecalling = "RECALLING"

	StorageModePending = "PENDING"
	StorageModePack    = "PACK"
	StorageModeChunked = "CHUNKED"

	LayoutPackEnc = "PACK_ENC"
	LayoutMirror  = "MIRROR"

	SyncPending = "PENDING"
	SyncSynced  = "SYNCED"
	SyncFailed  = "FAILED"

	JobPending = "PENDING"
	JobRunning = "RUNNING"
	JobDone    = "DONE"
	JobFailed  = "FAILED"

	JobTypeUploadObject = "UPLOAD_OBJECT"
	JobTypeUploadMirror = "UPLOAD_MIRROR"

	BackendStatusUnknown = "UNKNOWN"
	BackendStatusHealthy = "HEALTHY"
	BackendStatusError   = "ERROR"

	ObjectTypePack   = "PACK"
	ObjectTypeChunk  = "CHUNK"
	ObjectTypeMirror = "MIRROR"
)

var (
	ErrNotFound = errors.New("not found")
)

// CleanPath normalizes a virtual VFS path to canonical form ("/" or "/a/b").
func CleanPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == "" {
		return "/"
	}
	if cleaned != "/" {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned
}

// RelPath converts a canonical virtual path to a relative filesystem path without leading slash.
func RelPath(p string) string {
	return strings.TrimPrefix(CleanPath(p), "/")
}

type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	Role         string    `json:"role"`
	WebDAVRoot   string    `json:"webdav_root"`
	CanWrite     bool      `json:"can_write"`
	QuotaBytes   int64     `json:"quota_bytes"`
	CreatedAt    time.Time `json:"created_at"`
}

type Node struct {
	ID               string     `json:"id"`
	ParentID         string     `json:"parent_id"`
	Name             string     `json:"name"`
	Path             string     `json:"path"`
	IsDir            bool       `json:"is_dir"`
	CurrentVersionID string     `json:"current_version_id"`
	Pinned           bool       `json:"pinned"`
	DeletedAt        *time.Time `json:"deleted_at,omitempty"`
	Mtime            time.Time  `json:"mtime"`
	Atime            time.Time  `json:"atime"`
	CreatedAt        time.Time  `json:"created_at"`
}

type ReplicaStatus struct {
	BackendID   string `json:"backend_id"`
	BackendName string `json:"backend_name"`
	DriverType  string `json:"driver_type"`
	Layout      string `json:"layout"`
	SyncState   string `json:"sync_state"`
}

type NodeEntry struct {
	Node
	Size          int64           `json:"size"`
	SHA256        string          `json:"sha256,omitempty"`
	VersionNo     int             `json:"version_no"`
	LocalState    string          `json:"local_state"`
	StorageMode   string          `json:"storage_mode,omitempty"`
	LocalRelPath  string          `json:"local_rel_path,omitempty"`
	SyncedCount   int             `json:"synced_count"`
	Replicas      []ReplicaStatus `json:"replicas,omitempty"`
}

type FileVersion struct {
	ID           string    `json:"id"`
	NodeID       string    `json:"node_id"`
	VersionNo    int       `json:"version_no"`
	Size         int64     `json:"size"`
	SHA256       string    `json:"sha256"`
	LocalState   string    `json:"local_state"`
	LocalRelPath string    `json:"local_rel_path"`
	StorageMode  string    `json:"storage_mode"`
	CreatedAt    time.Time `json:"created_at"`
	Replicas     []ReplicaStatus `json:"replicas,omitempty"`
}

type DataChunk struct {
	ID          string `json:"id"`
	VersionID   string `json:"version_id"`
	ChunkIndex  int    `json:"chunk_index"`
	ObjectKey   string `json:"object_key"`
	Offset      int64  `json:"offset"`
	RawSize     int64  `json:"raw_size"`
	CipherSize  int64  `json:"cipher_size"`
	Compression string `json:"compression"`
	Nonce       []byte `json:"nonce"`
	ChunkSHA256 string `json:"chunk_sha256"`
}

type RemoteBackend struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	DriverType      string     `json:"driver_type"`
	Layout          string     `json:"layout"`
	Priority        int        `json:"priority"`
	EncryptedConfig string     `json:"-"`
	Enabled         bool       `json:"enabled"`
	Status          string     `json:"status"`
	LastCheckAt     *time.Time `json:"last_check_at,omitempty"`
	LastError       string     `json:"last_error"`
	CreatedAt       time.Time  `json:"created_at"`
}

type RemoteObject struct {
	ID         string     `json:"id"`
	BackendID  string     `json:"backend_id"`
	ObjectKey  string     `json:"object_key"`
	ObjectType string     `json:"object_type"`
	RemoteRef  string     `json:"remote_ref"`
	Size       int64      `json:"size"`
	SHA256     string     `json:"sha256"`
	SyncState  string     `json:"sync_state"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

type SyncedCandidate struct {
	RemoteObject
	DriverType      string
	Layout          string
	Priority        int
	BackendName     string
	EncryptedConfig string
}

type Job struct {
	ID         string    `json:"id"`
	JobType    string    `json:"job_type"`
	DedupeKey  string    `json:"dedupe_key"`
	Payload    string    `json:"payload"`
	State      string    `json:"state"`
	Retries    int       `json:"retries"`
	MaxRetries int       `json:"max_retries"`
	NextRunAt  time.Time `json:"next_run_at"`
	LastError  string    `json:"last_error"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type AuditLog struct {
	ID         int64     `json:"id"`
	Actor      string    `json:"actor"`
	Action     string    `json:"action"`
	TargetPath string    `json:"target_path"`
	Detail     string    `json:"detail"`
	CreatedAt  time.Time `json:"created_at"`
}

type DashboardStats struct {
	TotalFiles     int64 `json:"total_files"`
	TotalDirs      int64 `json:"total_dirs"`
	HotFiles       int64 `json:"hot_files"`
	ColdFiles      int64 `json:"cold_files"`
	TotalBytes     int64 `json:"total_bytes"`
	LocalHotBytes  int64 `json:"local_hot_bytes"`
	BackendsTotal  int64 `json:"backends_total"`
	BackendsOnline int64 `json:"backends_online"`
	JobsPending    int64 `json:"jobs_pending"`
	JobsRunning    int64 `json:"jobs_running"`
	JobsFailed     int64 `json:"jobs_failed"`
}

type PendingVersion struct {
	VersionID    string
	NodeID       string
	NodePath     string
	NodeName     string
	Size         int64
	SHA256       string
	LocalRelPath string
	StorageMode  string
}
