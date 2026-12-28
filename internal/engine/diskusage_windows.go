//go:build windows

package engine

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32DLL          = syscall.NewLazyDLL("kernel32.dll")
	procGetDiskFreeSpace = kernel32DLL.NewProc("GetDiskFreeSpaceExW")
)

// GetDiskUsage inspects filesystem capacity for dir via GetDiskFreeSpaceExW on Windows.
func GetDiskUsage(dir string) DiskUsageInfo {
	info := DiskUsageInfo{Path: dir}
	_ = os.MkdirAll(dir, 0o755)
	ptr, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return info
	}
	var freeBytesAvail, totalBytes, totalFreeBytes uint64
	r1, _, _ := procGetDiskFreeSpace.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&freeBytesAvail)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalFreeBytes)),
	)
	if r1 == 0 {
		return info
	}
	var used uint64
	if totalBytes >= freeBytesAvail {
		used = totalBytes - freeBytesAvail
	}
	info.Total = totalBytes
	info.Free = freeBytesAvail
	info.Used = used
	if totalBytes > 0 {
		info.UsedPct = (float64(used) / float64(totalBytes)) * 100
		info.Available = true
	}
	return info
}
