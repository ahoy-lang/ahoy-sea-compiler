//go:build !windows

package sea

import (
	"os"
	"syscall"
)

// progressOpen memory-maps the crash-progress file. The plain stores survive a
// panic or SIGSEGV, which is the point of the diagnostic.
func progressOpen(path string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	if err := f.Truncate(progressFileLen); err != nil {
		return
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, progressFileLen,
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return
	}
	progress.mu.Lock()
	progress.data = data
	progress.file = ""
	progress.phase = "startup"
	progress.line = 0
	progress.frames = progress.frames[:0]
	progress.overflow = 0
	progress.lineUsed = 0
	progress.renderHeaderLocked()
	progress.renderLineLocked()
	progress.mu.Unlock()
	progressActive = true
}
