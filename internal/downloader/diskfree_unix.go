//go:build linux || darwin

package downloader

import "syscall"

// diskFree returns the bytes available to unprivileged users on the filesystem
// holding path. ok is false if the filesystem could not be inspected.
func diskFree(path string) (free uint64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, false
	}
	return uint64(st.Bavail) * uint64(st.Bsize), true //nolint:unconvert // field widths differ by OS
}
