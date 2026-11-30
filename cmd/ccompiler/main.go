package main

import (
	sea "ccompiler"
	"errors"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
)

// parseMemSize parses a byte count with an optional binary suffix
// (KiB/MiB/GiB/TiB, also K/M/G and KB/MB/GB). Bare numbers are bytes.
// Returns an error for anything unparseable so callers can fall back to
// the default instead of silently disabling the limit.
func parseMemSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty memory size")
	}
	// Split trailing alpha (and an optional 'i'/'B') from the number.
	i := len(s)
	for i > 0 {
		c := s[i-1]
		if (c >= '0' && c <= '9') || c == '.' {
			break
		}
		i--
	}
	numPart := strings.TrimSpace(s[:i])
	sufPart := strings.TrimSpace(s[i:])
	n, err := strconv.ParseFloat(numPart, 64)
	if err != nil {
		return 0, err
	}
	mult := float64(1)
	switch strings.ToLower(sufPart) {
	case "", "b":
		mult = 1
	case "k", "kb", "kib":
		mult = 1 << 10
	case "m", "mb", "mib":
		mult = 1 << 20
	case "g", "gb", "gib":
		mult = 1 << 30
	case "t", "tb", "tib":
		mult = 1 << 40
	default:
		return 0, errors.New("unknown size suffix " + sufPart)
	}
	return int64(n * mult), nil
}

// envMemSize returns the first of envs that parses to a positive size.
func envMemSize(envs ...string) (int64, bool) {
	for _, k := range envs {
		if v := os.Getenv(k); v != "" {
			if n, err := parseMemSize(v); err == nil && n > 0 {
				return n, true
			}
		}
	}
	return 0, false
}

func init() {
	// RAM ceiling for the compiler process, two layers:
	//
	//  1. Soft (Go runtime): GC works harder once the heap grows past it.
	//     Default 3 GiB, overridable with SEA_MEMLIMIT or GOMEMLIMIT
	//     (e.g. "2GiB", "512MiB"). The env is read explicitly because
	//     SetMemoryLimit would otherwise override GOMEMLIMIT at runtime.
	//
	//  2. Hard (RLIMIT_AS, inherited by the ld/gcc children): a runaway
	//     parse/alloc loop cannot push the machine into swap death; the
	//     next allocation fails and the Go runtime throws "out of memory"
	//     instead. Default 4 GiB, overridable with SEA_RLIMIT_AS; set it
	//     to 0 to disable the hard cap. The largest real TU observed peaks
	//     at ~2.8 GiB of address space, so 4 GiB leaves headroom while
	//     still capping the 40GB-class blowups.
	soft := int64(3 << 30)
	if n, ok := envMemSize("SEA_MEMLIMIT", "GOMEMLIMIT"); ok {
		soft = n
	}
	debug.SetMemoryLimit(soft)

	hard := int64(4 << 30)
	if v := os.Getenv("SEA_RLIMIT_AS"); v != "" {
		if n, err := parseMemSize(v); err == nil {
			hard = n
		}
	}
	if hard > 0 {
		// Best effort: on platforms without setrlimit, or when a tighter
		// limit is already in force (containers/cgroups), leave it alone.
		var cur syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_AS, &cur); err == nil {
			inf := ^uint64(0)
			target := uint64(hard)
			if cur.Max != inf && target > cur.Max {
				target = cur.Max
			}
			if cur.Cur == inf || target < cur.Cur {
				_ = syscall.Setrlimit(syscall.RLIMIT_AS, &syscall.Rlimit{Cur: target, Max: cur.Max})
			}
		}
	}
}

func main() {
	sea.RunCLI()
}
