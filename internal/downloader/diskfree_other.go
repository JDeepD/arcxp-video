//go:build !linux && !darwin

package downloader

// diskFree is unsupported on this platform; the headroom guard is skipped.
func diskFree(string) (uint64, bool) { return 0, false }
