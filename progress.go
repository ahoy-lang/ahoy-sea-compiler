package main

import (
	"os"
	"strconv"
	"sync"
	"syscall"
)

// Crash progress file, shared format with ahoy-sea-ahoy's src/sea.c.
//
// When SEA_PROGRESS_FILE is set the compiler keeps a memory-mapped file up to
// date with the C file/line it is currently working on. Updates are plain
// memory stores (no syscall per source line), and MAP_SHARED writes land in
// the page cache immediately, so a panic or SIGSEGV still leaves the last
// location behind for the wrapper to report.
//
// Layout (12 KiB):
//
//	[0    .. 8191]  phase/file/include-chain text, NUL padded
//	[8192 .. 12287] "line: N\n", NUL padded
const (
	progressHeaderLen = 8192
	progressLineLen   = 4096
	progressFileLen   = progressHeaderLen + progressLineLen
	progressDepthMax  = 24
)

type progressFrame struct {
	file  string
	phase string
	line  int
}

type progressState struct {
	mu       sync.Mutex
	data     []byte
	file     string
	phase    string
	line     int
	frames   []progressFrame
	overflow int
	lineUsed int
}

var progress progressState

// progressActive is set once at startup (before any compile goroutine starts)
// and never changes afterwards, so hot loops can skip the mutex entirely when
// SEA_PROGRESS_FILE is not in use.
var progressActive bool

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

func (p *progressState) renderHeaderLocked() {
	if p.data == nil {
		return
	}
	header := p.data[:progressHeaderLen]
	for i := range header {
		header[i] = 0
	}
	n := copy(header, "phase: ")
	n += copy(header[n:], p.phase)
	n += copy(header[n:], "\nfile: ")
	n += copy(header[n:], p.file)
	n += copy(header[n:], "\n")
	for i := len(p.frames) - 1; i >= 0; i-- {
		if n >= len(header) {
			break
		}
		n += copy(header[n:], "in: ")
		n += copy(header[n:], p.frames[i].file)
		n += copy(header[n:], ":")
		n += copy(header[n:], strconv.Itoa(p.frames[i].line))
		n += copy(header[n:], "\n")
	}
}

func (p *progressState) renderLineLocked() {
	if p.data == nil {
		return
	}
	slot := p.data[progressHeaderLen:]
	if p.lineUsed > 0 {
		for i := 0; i < p.lineUsed && i < len(slot); i++ {
			slot[i] = 0
		}
	}
	text := "line: " + strconv.Itoa(p.line) + "\n"
	if len(text) > len(slot) {
		text = text[:len(slot)]
	}
	copy(slot, text)
	p.lineUsed = len(text)
}

func progressSet(file string, line int, phase string) {
	progress.mu.Lock()
	if progress.data != nil {
		progress.file = file
		progress.phase = phase
		progress.line = line
		progress.renderHeaderLocked()
		progress.renderLineLocked()
	}
	progress.mu.Unlock()
}

func progressEnter(file string, line int, phase string) {
	progress.mu.Lock()
	if progress.data != nil {
		if len(progress.frames) >= progressDepthMax {
			// Keep the deepest tracked location rather than corrupting the
			// push/pop pairing when an include chain exceeds the limit.
			progress.overflow++
			progress.mu.Unlock()
			return
		}
		progress.frames = append(progress.frames, progressFrame{
			file: progress.file, phase: progress.phase, line: progress.line,
		})
		progress.file = file
		progress.phase = phase
		progress.line = line
		progress.renderHeaderLocked()
		progress.renderLineLocked()
	}
	progress.mu.Unlock()
}

func progressLeave() {
	progress.mu.Lock()
	if progress.data != nil {
		if progress.overflow > 0 {
			progress.overflow--
			progress.mu.Unlock()
			return
		}
		if len(progress.frames) > 0 {
			last := len(progress.frames) - 1
			frame := progress.frames[last]
			progress.frames = progress.frames[:last]
			progress.file = frame.file
			progress.phase = frame.phase
			progress.line = frame.line
			progress.renderHeaderLocked()
			progress.renderLineLocked()
		}
	}
	progress.mu.Unlock()
}

func progressPhase(phase string) {
	progress.mu.Lock()
	if progress.data != nil && progress.phase != phase {
		progress.phase = phase
		progress.renderHeaderLocked()
	}
	progress.mu.Unlock()
}

// progressHere updates the current line. It is called once per preprocessed
// line and once per top-level declaration: only the small line slot is
// rewritten, so the cost stays negligible on multi-MB TUs.
func progressHere(line int, phase string) {
	progress.mu.Lock()
	if progress.data != nil {
		if progress.phase != phase {
			progress.phase = phase
			progress.renderHeaderLocked()
		}
		if progress.line != line {
			progress.line = line
			progress.renderLineLocked()
		}
	}
	progress.mu.Unlock()
}
