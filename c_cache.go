package main

// Incremental cache for plain .c inputs.
//
// The preprocessor still runs (its symbol tables feed the parser), but an
// unchanged preprocessed TU reuses the linked executable: parse, instruction
// selection/register allocation or spass, object writing and link are all
// skipped. Opt in with -incremental; off with AHOY_SEA_NOCACHE=1.

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func cCacheKey(pp, backend string, options CompilerOptions, compilerPath string) string {
	h := sha1.New()
	h.Write([]byte("c-incr-v1\x00"))
	h.Write([]byte(pp))
	h.Write([]byte("\x00backend="))
	h.Write([]byte(backend))
	h.Write([]byte(fmt.Sprintf("\x00opt=%d", options.OptimizationLevel)))
	h.Write([]byte("\x00cc="))
	h.Write([]byte(fileIdentity(compilerPath)))
	for _, d := range options.Defines {
		h.Write([]byte("\x00D"))
		h.Write([]byte(d))
	}
	for _, i := range options.IncludePaths {
		h.Write([]byte("\x00I"))
		h.Write([]byte(i))
	}
	for _, l := range options.LibraryFlags {
		h.Write([]byte("\x00L"))
		h.Write([]byte(l))
		if strings.HasSuffix(l, ".a") || strings.HasSuffix(l, ".so") || strings.HasSuffix(l, ".o") {
			h.Write([]byte("\x00"))
			h.Write([]byte(fileIdentity(l)))
		}
	}
	// The link step adds the default raylib archive when the caller did not
	// supply one. Its mtime/size is part of the result.
	hasRaylib := false
	for _, l := range options.LibraryFlags {
		if strings.Contains(l, "raylib") {
			hasRaylib = true
			break
		}
	}
	if !hasRaylib {
		h.Write([]byte("\x00raylib="))
		h.Write([]byte(fileIdentity("/home/lee/Documents/clibs/raylib/src/libraylib.a")))
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:20])
}

func cCachePath(key string) string {
	return filepath.Join(seaCacheRoot(), "build-c-"+key)
}

func (cp *CompilerPipeline) cOutputPath() string {
	if cp.outputFile != "" {
		return cp.outputFile
	}
	if cp.options.SinglePass || cp.options.TokenPass {
		return cp.singlePassOutput()
	}
	return "a.out"
}

// tryCachedCExecutable installs a previously linked binary when the
// preprocessed source and every option that affects codegen are unchanged.
// It must be called after preprocessing and before parse/codegen.
func (cp *CompilerPipeline) tryCachedCExecutable(pp, backend string) bool {
	if !cp.options.Incremental || cacheDisabledByEnv() {
		return false
	}
	compilerPath, _ := os.Executable()
	key := cCacheKey(pp, backend, cp.options, compilerPath)
	cached := cCachePath(key)
	fi, err := os.Stat(cached)
	if err != nil || fi.IsDir() || fi.Mode()&0111 == 0 {
		cp.cExeKey = key
		return false
	}
	out := cp.cOutputPath()
	if err := copyExecutable(cached, out); err != nil {
		cp.cExeKey = key
		return false
	}
	cp.cacheHit = true
	if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "sea cache: c hit %s\n", key)
	}
	return true
}

// storeCachedCExecutable saves the linked binary after a successful build.
func (cp *CompilerPipeline) storeCachedCExecutable() {
	if !cp.options.Incremental || cacheDisabledByEnv() || cp.cExeKey == "" {
		return
	}
	out := cp.cOutputPath()
	if fi, err := os.Stat(out); err != nil || fi.IsDir() {
		return
	}
	if err := copyExecutable(out, cCachePath(cp.cExeKey)); err != nil {
		if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
			fmt.Fprintf(os.Stderr, "sea cache: c store failed: %v\n", err)
		}
		return
	}
	pruneSeaCache()
	if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "sea cache: c stored %s\n", cp.cExeKey)
	}
}
