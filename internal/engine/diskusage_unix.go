//go:build !windows

package engine

import (
	"os"
	"syscall"
)

// GetDiskUsage inspects filesystem capacity for dir via statfs on Unix-like systems.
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
