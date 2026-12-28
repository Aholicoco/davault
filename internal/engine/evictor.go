package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

type DiskUsageInfo struct {
	Path      string  `json:"path"`
	Total     uint64  `json:"total_bytes"`
	Free      uint64  `json:"free_bytes"`
	Used      uint64  `json:"used_bytes"`
	UsedPct   float64 `json:"used_pct"`
	Available bool    `json:"available"`
}

// GetDiskUsage inspects filesystem capacity for dir via statfs.
func GetDiskUsage(dir string) DiskUsageInfo {
	info := DiskUsageInfo{Path: dir}
	_ = os.MkdirAll(dir, 0o755)
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return info
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	free := st.Bavail * bsize
	var used uint64
	if total >= free {
		used = total - free
	}
	info.Total = total
	info.Free = free
	info.Used = used
	if total > 0 {
		info.UsedPct = (float64(used) / float64(total)) * 100
		info.Available = true
	}
	return info
}

type EvictRunResult struct {
	RanAt        time.Time `json:"ran_at"`
	Triggered    bool      `json:"triggered"`
	Reason       string    `json:"reason"`
	EvictedFiles int       `json:"evicted_files"`
	EvictedBytes int64     `json:"evicted_bytes"`
	SkippedFiles int       `json:"skipped_files"`
}

// RunAutoEvictNow evaluates disk high/low watermarks and max_local_bytes, evicting LRU unpinned HOT files
// that satisfy safety guards (min_evict_replicas & evict_min_age).
func (e *Engine) RunAutoEvictNow(ctx context.Context, manual bool) (*EvictRunResult, error) {
	pol := e.GetMaintenancePolicy(ctx)
	res := &EvictRunResult{RanAt: time.Now().UTC()}

	if !manual && !pol.AutoEvictEnabled {
		res.Reason = "auto_evict_disabled"
		return res, nil
	}

	stats, err := e.store.GetDashboardStats(ctx)
	if err != nil {
		return nil, err
	}
	disk := GetDiskUsage(e.cfg.Storage.LocalDir)

	// Calculate how many bytes we need to free.
	var bytesToFree int64
	var reasons []string

	if pol.MaxLocalBytes > 0 && stats.LocalHotBytes > pol.MaxLocalBytes {
		// Target 80% of max_local_bytes (or exact cap if very tight) to avoid thrashing.
		target := int64(float64(pol.MaxLocalBytes) * 0.8)
		if target < 0 {
			target = 0
		}
		need := stats.LocalHotBytes - target
		if need > bytesToFree {
			bytesToFree = need
		}
		reasons = append(reasons, fmt.Sprintf("local_hot=%d > max=%d", stats.LocalHotBytes, pol.MaxLocalBytes))
	}

	if disk.Available && disk.UsedPct >= pol.DiskHighWatermarkPct {
		targetUsed := uint64(float64(disk.Total) * (pol.DiskLowWatermarkPct / 100.0))
		if disk.Used > targetUsed {
			need := int64(disk.Used - targetUsed)
			if need > bytesToFree {
				bytesToFree = need
			}
		}
		reasons = append(reasons, fmt.Sprintf("disk=%.1f%% >= high=%.1f%%", disk.UsedPct, pol.DiskHighWatermarkPct))
	}

	if bytesToFree <= 0 {
		res.Reason = "within_quota_and_watermark"
		e.saveLastOpResult(ctx, metaKeyLastEvictResult, res)
		return res, nil
	}

	res.Triggered = true
	res.Reason = fmt.Sprintf("free_target=%d (%v)", bytesToFree, reasons)

	candidates, err := e.store.ListEvictableHotFiles(ctx)
	if err != nil {
		return nil, err
	}
	minAge := time.Duration(pol.EvictMinAgeSec) * time.Second
	now := time.Now().UTC()

	for _, c := range candidates {
		if res.EvictedBytes >= bytesToFree {
			break
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if minAge > 0 && now.Sub(c.Atime) < minAge {
			res.SkippedFiles++
			continue
		}
		if err := e.Recall.EvictLocalVersion(ctx, c.NodeID, "auto-evict"); err != nil {
			if errors.Is(err, ErrUnsafeToEvict) {
				res.SkippedFiles++
				continue
			}
			e.log.Warn("auto evict error", "path", c.NodePath, "err", err)
			res.SkippedFiles++
			continue
		}
		res.EvictedFiles++
		res.EvictedBytes += c.Size
		e.Metrics.AutoEvictionsTotal.Add(1)
		e.Metrics.AutoEvictedBytesTotal.Add(c.Size)
	}

	e.saveLastOpResult(ctx, metaKeyLastEvictResult, res)
	if res.EvictedFiles > 0 {
		_ = e.store.AppendAuditLog(ctx, "maintenance", "AUTO_EVICT", "", fmt.Sprintf("files=%d bytes=%d reason=%s", res.EvictedFiles, res.EvictedBytes, res.Reason))
	}
	return res, nil
}
