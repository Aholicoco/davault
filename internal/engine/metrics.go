package engine

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
)

// Metrics holds lock-free monotonic operational counters exposed via Prometheus /metrics and /api/v1/ops/status.
type Metrics struct {
	RecallsTotal          atomic.Int64
	RecallErrorsTotal     atomic.Int64
	AutoEvictionsTotal    atomic.Int64
	AutoEvictedBytesTotal atomic.Int64
	GCPurgedVersionsTotal atomic.Int64
	GCCompactedPacksTotal atomic.Int64
	GCDeletedObjectsTotal atomic.Int64
	VerifyCheckedTotal    atomic.Int64
	VerifyCorruptTotal    atomic.Int64
	VerifyHealedTotal     atomic.Int64
	JobsCompletedTotal    atomic.Int64
	JobsFailedTotal       atomic.Int64
}

type MetricsSnapshot struct {
	RecallsTotal          int64 `json:"recalls_total"`
	RecallErrorsTotal     int64 `json:"recall_errors_total"`
	AutoEvictionsTotal    int64 `json:"auto_evictions_total"`
	AutoEvictedBytesTotal int64 `json:"auto_evicted_bytes_total"`
	GCPurgedVersionsTotal int64 `json:"gc_purged_versions_total"`
	GCCompactedPacksTotal int64 `json:"gc_compacted_packs_total"`
	GCDeletedObjectsTotal int64 `json:"gc_deleted_objects_total"`
	VerifyCheckedTotal    int64 `json:"verify_checked_total"`
	VerifyCorruptTotal    int64 `json:"verify_corrupt_total"`
	VerifyHealedTotal     int64 `json:"verify_healed_total"`
	JobsCompletedTotal    int64 `json:"jobs_completed_total"`
	JobsFailedTotal       int64 `json:"jobs_failed_total"`
}

func (m *Metrics) Snapshot() MetricsSnapshot {
	return MetricsSnapshot{
		RecallsTotal:          m.RecallsTotal.Load(),
		RecallErrorsTotal:     m.RecallErrorsTotal.Load(),
		AutoEvictionsTotal:    m.AutoEvictionsTotal.Load(),
		AutoEvictedBytesTotal: m.AutoEvictedBytesTotal.Load(),
		GCPurgedVersionsTotal: m.GCPurgedVersionsTotal.Load(),
		GCCompactedPacksTotal: m.GCCompactedPacksTotal.Load(),
		GCDeletedObjectsTotal: m.GCDeletedObjectsTotal.Load(),
		VerifyCheckedTotal:    m.VerifyCheckedTotal.Load(),
		VerifyCorruptTotal:    m.VerifyCorruptTotal.Load(),
		VerifyHealedTotal:     m.VerifyHealedTotal.Load(),
		JobsCompletedTotal:    m.JobsCompletedTotal.Load(),
		JobsFailedTotal:       m.JobsFailedTotal.Load(),
	}
}

// RenderPrometheusMetrics renders Prometheus text exposition format 0.0.4 with live gauges and atomic counters.
func (e *Engine) RenderPrometheusMetrics(ctx context.Context) (string, error) {
	stats, err := e.store.GetDashboardStats(ctx)
	if err != nil {
		return "", err
	}
	disk := GetDiskUsage(e.cfg.Storage.LocalDir)
	snap := e.Metrics.Snapshot()

	var b strings.Builder
	writeMetric := func(name, mtype, help string, val any) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n%s %v\n", name, help, name, mtype, name, val)
	}

	writeMetric("davault_files_total", "gauge", "Total active managed files.", stats.TotalFiles)
	writeMetric("davault_dirs_total", "gauge", "Total active managed directories.", stats.TotalDirs)
	writeMetric("davault_files_hot", "gauge", "Active files currently present locally (HOT).", stats.HotFiles)
	writeMetric("davault_files_cold", "gauge", "Active files evicted locally and backed remotely (COLD).", stats.ColdFiles)
	writeMetric("davault_bytes_total", "gauge", "Total logical bytes across all active files.", stats.TotalBytes)
	writeMetric("davault_bytes_local_hot", "gauge", "Bytes occupied by HOT files on local storage.", stats.LocalHotBytes)
	writeMetric("davault_backends_total", "gauge", "Total configured remote storage backends.", stats.BackendsTotal)
	writeMetric("davault_backends_healthy", "gauge", "Enabled remote storage backends currently healthy.", stats.BackendsOnline)

	fmt.Fprintf(&b, "# HELP davault_jobs_queued Number of jobs in the persistent queue by state.\n# TYPE davault_jobs_queued gauge\n")
	fmt.Fprintf(&b, "davault_jobs_queued{state=\"pending\"} %d\n", stats.JobsPending)
	fmt.Fprintf(&b, "davault_jobs_queued{state=\"running\"} %d\n", stats.JobsRunning)
	fmt.Fprintf(&b, "davault_jobs_queued{state=\"failed\"} %d\n", stats.JobsFailed)

	if disk.Available {
		writeMetric("davault_disk_total_bytes", "gauge", "Total capacity of local storage filesystem in bytes.", disk.Total)
		writeMetric("davault_disk_used_bytes", "gauge", "Used bytes on local storage filesystem.", disk.Used)
		writeMetric("davault_disk_used_percent", "gauge", "Used percentage of local storage filesystem.", fmt.Sprintf("%.2f", disk.UsedPct))
	}

	writeMetric("davault_recalls_total", "counter", "Total successful remote file recalls.", snap.RecallsTotal)
	writeMetric("davault_recall_errors_total", "counter", "Total failed remote file recalls.", snap.RecallErrorsTotal)
	writeMetric("davault_auto_evictions_total", "counter", "Total files evicted automatically by LRU/watermark policy.", snap.AutoEvictionsTotal)
	writeMetric("davault_auto_evicted_bytes_total", "counter", "Total bytes freed by automatic eviction.", snap.AutoEvictedBytesTotal)
	writeMetric("davault_gc_purged_versions_total", "counter", "Total expired file versions purged by GC.", snap.GCPurgedVersionsTotal)
	writeMetric("davault_gc_compacted_packs_total", "counter", "Total fragmented packfiles compacted by GC.", snap.GCCompactedPacksTotal)
	writeMetric("davault_gc_deleted_objects_total", "counter", "Total orphan remote objects deleted by GC.", snap.GCDeletedObjectsTotal)
	writeMetric("davault_verify_checked_total", "counter", "Total remote objects scrubbed by integrity verifier.", snap.VerifyCheckedTotal)
	writeMetric("davault_verify_corrupt_total", "counter", "Total corrupted or missing remote objects detected.", snap.VerifyCorruptTotal)
	writeMetric("davault_verify_healed_total", "counter", "Total corrupted remote objects automatically healed.", snap.VerifyHealedTotal)
	writeMetric("davault_jobs_completed_total", "counter", "Total backup jobs completed since startup.", snap.JobsCompletedTotal)
	writeMetric("davault_jobs_failed_total", "counter", "Total backup job execution failures since startup.", snap.JobsFailedTotal)

	return b.String(), nil
}
