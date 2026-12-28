package engine

import (
	"context"
	"encoding/json"
	"time"
)

const (
	metaKeyMaintenancePolicy = "maintenance_policy"
	metaKeyLastEvictResult   = "last_evict_result"
	metaKeyLastGCResult      = "last_gc_result"
	metaKeyLastVerifyResult  = "last_verify_result"
)

// MaintenancePolicy is the runtime-editable policy persisted in system_meta (falls back to YAML config).
type MaintenancePolicy struct {
	AutoEvictEnabled     bool    `json:"auto_evict_enabled"`
	MaxLocalBytes        int64   `json:"max_local_bytes"`
	DiskHighWatermarkPct float64 `json:"disk_high_watermark_pct"`
	DiskLowWatermarkPct  float64 `json:"disk_low_watermark_pct"`
	EvictMinAgeSec       int64   `json:"evict_min_age_sec"`

	GCEnabled          bool    `json:"gc_enabled"`
	TrashRetentionDays int     `json:"trash_retention_days"`
	KeepLastVersions   int     `json:"keep_last_versions"`
	CompactDeadRatio   float64 `json:"compact_dead_ratio"`

	VerifyEnabled     bool `json:"verify_enabled"`
	VerifyFullDecrypt bool `json:"verify_full_decrypt"`
	VerifyAutoHeal    bool `json:"verify_auto_heal"`
}

func (e *Engine) defaultPolicy() MaintenancePolicy {
	m := e.cfg.Maintenance
	return MaintenancePolicy{
		AutoEvictEnabled:     m.AutoEvictEnabled,
		MaxLocalBytes:        m.MaxLocalBytes,
		DiskHighWatermarkPct: m.DiskHighWatermarkPct,
		DiskLowWatermarkPct:  m.DiskLowWatermarkPct,
		EvictMinAgeSec:       int64(m.EvictMinAge.Duration.Seconds()),
		GCEnabled:            m.GCEnabled,
		TrashRetentionDays:   m.TrashRetentionDays,
		KeepLastVersions:     m.KeepLastVersions,
		CompactDeadRatio:     m.CompactDeadRatio,
		VerifyEnabled:        m.VerifyEnabled,
		VerifyFullDecrypt:    m.VerifyFullDecrypt,
		VerifyAutoHeal:       m.VerifyAutoHeal,
	}
}

func normalizePolicy(p MaintenancePolicy) MaintenancePolicy {
	if p.DiskHighWatermarkPct <= 0 || p.DiskHighWatermarkPct > 99 {
		p.DiskHighWatermarkPct = 80
	}
	if p.DiskLowWatermarkPct <= 0 || p.DiskLowWatermarkPct >= p.DiskHighWatermarkPct {
		p.DiskLowWatermarkPct = p.DiskHighWatermarkPct * 0.75
	}
	if p.EvictMinAgeSec < 0 {
		p.EvictMinAgeSec = 0
	}
	if p.TrashRetentionDays < 0 {
		p.TrashRetentionDays = 0
	}
	if p.KeepLastVersions < 1 {
		p.KeepLastVersions = 1
	}
	if p.CompactDeadRatio <= 0 || p.CompactDeadRatio >= 1 {
		p.CompactDeadRatio = 0.5
	}
	return p
}

func (e *Engine) GetMaintenancePolicy(ctx context.Context) MaintenancePolicy {
	def := e.defaultPolicy()
	raw, ok, err := e.store.GetMeta(ctx, metaKeyMaintenancePolicy)
	if err != nil || !ok || raw == "" {
		return normalizePolicy(def)
	}
	var p MaintenancePolicy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return normalizePolicy(def)
	}
	return normalizePolicy(p)
}

func (e *Engine) SaveMaintenancePolicy(ctx context.Context, p MaintenancePolicy) (MaintenancePolicy, error) {
	p = normalizePolicy(p)
	raw, err := json.Marshal(p)
	if err != nil {
		return p, err
	}
	if err := e.store.SetMeta(ctx, metaKeyMaintenancePolicy, string(raw)); err != nil {
		return p, err
	}
	return p, nil
}

func (e *Engine) saveLastOpResult(ctx context.Context, key string, val any) {
	if raw, err := json.Marshal(val); err == nil {
		_ = e.store.SetMeta(ctx, key, string(raw))
	}
}

func (e *Engine) loadLastOpResult(ctx context.Context, key string, dst any) bool {
	raw, ok, err := e.store.GetMeta(ctx, key)
	if err != nil || !ok || raw == "" {
		return false
	}
	return json.Unmarshal([]byte(raw), dst) == nil
}

// OpsStatus aggregates policy, disk stats, last maintenance runs, and live counters for the Web UI.
type OpsStatus struct {
	Policy     MaintenancePolicy `json:"policy"`
	Disk       DiskUsageInfo     `json:"disk"`
	Metrics    MetricsSnapshot   `json:"metrics"`
	LastEvict  *EvictRunResult   `json:"last_evict,omitempty"`
	LastGC     *GCRunResult      `json:"last_gc,omitempty"`
	LastVerify *VerifyRunResult  `json:"last_verify,omitempty"`
	CheckedAt  time.Time         `json:"checked_at"`
}

func (e *Engine) GetOpsStatus(ctx context.Context) OpsStatus {
	st := OpsStatus{
		Policy:    e.GetMaintenancePolicy(ctx),
		Disk:      GetDiskUsage(e.cfg.Storage.LocalDir),
		Metrics:   e.Metrics.Snapshot(),
		CheckedAt: time.Now().UTC(),
	}
	var ev EvictRunResult
	if e.loadLastOpResult(ctx, metaKeyLastEvictResult, &ev) {
		st.LastEvict = &ev
	}
	var gc GCRunResult
	if e.loadLastOpResult(ctx, metaKeyLastGCResult, &gc) {
		st.LastGC = &gc
	}
	var vf VerifyRunResult
	if e.loadLastOpResult(ctx, metaKeyLastVerifyResult, &vf) {
		st.LastVerify = &vf
	}
	return st
}
