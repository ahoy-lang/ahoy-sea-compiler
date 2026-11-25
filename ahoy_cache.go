package main

// Content-addressed incremental cache for .ahoy builds.
//
// A cache record stores the ahoy-bin manifest from the last successful build
// plus the invocation and sea backend signature. Validation stats/hashes the
// inputs without starting ahoy-bin or the sea front-end, so an unchanged
// program is a file copy plus exec.

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const ahoyCacheVersion = 1

type ahoyCacheRecord struct {
	Version      int          `json:"version"`
	Invocation   []string     `json:"invocation"`
	SeaSignature string       `json:"sea_signature"`
	Manifest     ahoyManifest `json:"manifest"`
	Key          string       `json:"key"`
}

func seaCacheRoot() string {
	if p := os.Getenv("AHOY_SEA_CACHE_DIR"); p != "" {
		return p
	}
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "ahoy", "sea", "inc")
	}
	return filepath.Join(os.TempDir(), "ahoy-sea-cache")
}

func ahoyRecordPath(programKey string) string {
	return filepath.Join(seaCacheRoot(), "manifest-"+programKey+".json")
}

func ahoyBuildPath(key string) string {
	return filepath.Join(seaCacheRoot(), "build-"+key)
}

func cacheDisabledByEnv() bool {
	return os.Getenv("AHOY_SEA_NOCACHE") != ""
}

// manifestInputChanged reports whether a recorded input disappeared or no
// longer matches. Ahoy sources and C headers are small, so their content hash
// is always checked: mtime/size alone can miss an edit made within the same
// timestamp tick. Libraries carry no hash and use stat identity.
func manifestInputChanged(in manifestInput) bool {
	fi, err := os.Stat(in.Path)
	if err != nil || fi.IsDir() {
		return true
	}
	if fi.Size() != in.Size {
		return true
	}
	if in.SHA1 == "" {
		return fi.ModTime().UnixNano() != in.ModTime
	}
	data, err := os.ReadFile(in.Path)
	if err != nil {
		return true
	}
	sum := sha1.Sum(data)
	return hex.EncodeToString(sum[:]) != in.SHA1
}

func manifestDirChanged(d manifestDir) bool {
	des, err := os.ReadDir(d.Path)
	if err != nil {
		return true
	}
	names := make([]string, 0, len(des))
	for _, de := range des {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".ahoy") {
			continue
		}
		p := filepath.Join(d.Path, de.Name())
		if d.Program != "" && peekAhoyProgramName(p) != d.Program {
			continue
		}
		names = append(names, de.Name())
	}
	if len(names) != len(d.Entries) {
		return true
	}
	for i, e := range d.Entries {
		if filepath.Base(e.Path) != names[i] {
			return true
		}
	}
	return false
}

func cacheDebugf(format string, args ...interface{}) {
	if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "sea cache: "+format+"\n", args...)
	}
}

// validateAhoyRecord reports whether every input that produced the cached
// executable is still unchanged.
func validateAhoyRecord(rec *ahoyCacheRecord, invocation []string, seaSig, ahoyBin string) bool {
	if rec == nil || rec.Version != ahoyCacheVersion || rec.Key == "" {
		cacheDebugf("invalid record")
		return false
	}
	if !equalStrings(rec.Invocation, invocation) {
		cacheDebugf("invocation changed")
		return false
	}
	if rec.SeaSignature != seaSig {
		cacheDebugf("sea signature changed")
		return false
	}
	m := &rec.Manifest
	if ahoyBin != "" && m.AhoyBin.Path != "" {
		if filepath.Clean(m.AhoyBin.Path) != filepath.Clean(ahoyBin) {
			cacheDebugf("ahoy-bin path changed: %s -> %s", m.AhoyBin.Path, ahoyBin)
			return false
		}
	}
	if m.AhoyBin.Path != "" && manifestInputChanged(m.AhoyBin) {
		cacheDebugf("ahoy-bin changed")
		return false
	}
	for _, f := range m.Files {
		if manifestInputChanged(f) {
			cacheDebugf("source changed: %s", f.Path)
			return false
		}
	}
	for _, d := range m.Dirs {
		if manifestDirChanged(d) {
			cacheDebugf("directory changed: %s", d.Path)
			return false
		}
	}
	for _, h := range m.Headers {
		if manifestInputChanged(h) {
			cacheDebugf("header changed: %s", h.Path)
			return false
		}
	}
	for _, l := range m.LinkInputs {
		if manifestInputChanged(l) {
			cacheDebugf("link input changed: %s", l.Path)
			return false
		}
	}
	fi, err := os.Stat(ahoyBuildPath(rec.Key))
	if err != nil || fi.IsDir() || fi.Mode()&0111 == 0 {
		cacheDebugf("cached executable missing: %s", ahoyBuildPath(rec.Key))
		return false
	}
	return true
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func fileIdentity(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return "missing"
	}
	return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
}

// seaBuildSignature captures every option that can change machine code but
// is not already represented by the generated C text or its link inputs.
func seaBuildSignature(backend string, options CompilerOptions, compilerPath string, userLibs []string) string {
	var sb strings.Builder
	sb.WriteString("v1|backend=")
	sb.WriteString(backend)
	sb.WriteString("|opt=")
	sb.WriteString(fmt.Sprint(options.OptimizationLevel))
	sb.WriteString("|cc=")
	sb.WriteString(fileIdentity(compilerPath))
	sb.WriteString("|defs=")
	for _, d := range options.Defines {
		sb.WriteString(d)
		sb.WriteString("\x00")
	}
	sb.WriteString("|incs=")
	for _, i := range options.IncludePaths {
		sb.WriteString(i)
		sb.WriteString("\x00")
	}
	sb.WriteString("|libs=")
	for _, l := range userLibs {
		sb.WriteString(l)
		sb.WriteString("\x00")
	}
	return sb.String()
}

// ahoyExeKey hashes the generated C plus everything else that can affect the
// linked binary. Header hashes are included because a header can change
// struct layouts without changing the generated C text.
func ahoyExeKey(rec *ahoyCacheRecord, seaSig string) string {
	h := sha1.New()
	io.WriteString(h, rec.Manifest.UnitySHA1)
	io.WriteString(h, "\x00")
	io.WriteString(h, seaSig)
	for _, f := range rec.Manifest.Files {
		io.WriteString(h, "\x00F")
		io.WriteString(h, f.Path)
		io.WriteString(h, f.SHA1)
	}
	for _, hd := range rec.Manifest.Headers {
		io.WriteString(h, "\x00H")
		io.WriteString(h, hd.Path)
		io.WriteString(h, hd.SHA1)
	}
	for _, l := range rec.Manifest.LinkArgs {
		io.WriteString(h, "\x00A")
		io.WriteString(h, l)
	}
	for _, li := range rec.Manifest.LinkInputs {
		io.WriteString(h, "\x00L")
		io.WriteString(h, li.Path)
		io.WriteString(h, fmt.Sprintf(":%d:%d", li.Size, li.ModTime))
	}
	for _, d := range rec.Invocation {
		io.WriteString(h, "\x00I")
		io.WriteString(h, d)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:20])
}

func loadAhoyCacheRecord(programKey string) *ahoyCacheRecord {
	data, err := os.ReadFile(ahoyRecordPath(programKey))
	if err != nil {
		return nil
	}
	var rec ahoyCacheRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil
	}
	return &rec
}

func storeAhoyCacheRecord(programKey string, rec *ahoyCacheRecord) error {
	root := seaCacheRoot()
	if err := os.MkdirAll(root, 0755); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return atomicWriteFile(ahoyRecordPath(programKey), data, 0644)
}

func storeAhoyExecutable(src, key string) error {
	if key == "" {
		return fmt.Errorf("empty cache key")
	}
	dst := ahoyBuildPath(key)
	if err := copyExecutable(src, dst); err != nil {
		return err
	}
	if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "sea cache: stored %s\n", dst)
	}
	pruneSeaCache()
	return nil
}

// pruneSeaCache bounds the executable cache. Manifest files are tiny and are
// left alone (a record whose binary was pruned simply misses and rebuilds).
// Defaults: keep the 64 newest binaries and at most 4 GiB. Override with
// AHOY_SEA_CACHE_MAX_FILES / AHOY_SEA_CACHE_MAX_MB.
func pruneSeaCache() {
	maxFiles := 64
	if v := os.Getenv("AHOY_SEA_CACHE_MAX_FILES"); v != "" {
		if n := atoiSafe(v); n > 0 {
			maxFiles = n
		}
	}
	maxMB := 4096
	if v := os.Getenv("AHOY_SEA_CACHE_MAX_MB"); v != "" {
		if n := atoiSafe(v); n > 0 {
			maxMB = n
		}
	}
	type entry struct {
		path    string
		size    int64
		modTime int64
	}
	root := seaCacheRoot()
	des, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var builds []entry
	for _, de := range des {
		if de.IsDir() || !strings.HasPrefix(de.Name(), "build-") || strings.Contains(de.Name(), ".tmp-") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		builds = append(builds, entry{path: filepath.Join(root, de.Name()), size: info.Size(), modTime: info.ModTime().UnixNano()})
	}
	if len(builds) <= maxFiles {
		var total int64
		for _, b := range builds {
			total += b.size
		}
		if total <= int64(maxMB)<<20 {
			return
		}
	}
	sort.Slice(builds, func(i, j int) bool { return builds[i].modTime > builds[j].modTime })
	var total int64
	for i, b := range builds {
		total += b.size
		if i < maxFiles && total <= int64(maxMB)<<20 {
			continue
		}
		os.Remove(b.path)
	}
}

func atoiSafe(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return -1
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func copyExecutable(src, dst string) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(dir, filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0755); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// cachedAhoyExecutable returns the path of a valid cached executable for this
// invocation, or "".
func cachedAhoyExecutable(input string, codegenArgs, invocation []string, seaSig, ahoyBin string) (string, *ahoyCacheRecord) {
	if cacheDisabledByEnv() {
		return "", nil
	}
	key := ahoyProgramKey(input, codegenArgs)
	rec := loadAhoyCacheRecord(key)
	if rec == nil || !validateAhoyRecord(rec, invocation, seaSig, ahoyBin) {
		if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
			fmt.Fprintf(os.Stderr, "sea cache: miss for %s\n", input)
		}
		return "", nil
	}
	if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "sea cache: hit %s\n", rec.Key)
	}
	return ahoyBuildPath(rec.Key), rec
}
