//go:build linux || darwin

package store

import (
	"fmt"
	"syscall"
)

func checkDiskSpace(dir string, requiredBytes int64) error {
	if requiredBytes <= 0 {
		return nil
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return nil
	}
	if stat.Bsize <= 0 || stat.Bavail <= 0 {
		return nil
	}
	avail := uint64(stat.Bavail) * uint64(stat.Bsize)
	if avail < uint64(requiredBytes) {
		return fmt.Errorf("insufficient disk space in %s: need at least %.1f MiB, have %.1f MiB available",
			dir, float64(requiredBytes)/(1024*1024), float64(avail)/(1024*1024))
	}
	return nil
}
