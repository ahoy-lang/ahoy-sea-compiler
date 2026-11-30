//go:build windows

package sea

// progressOpen is a no-op on platforms without the Unix mmap-based progress
// file. Compilation is unaffected; only crash-location reporting is disabled.
func progressOpen(path string) {}
