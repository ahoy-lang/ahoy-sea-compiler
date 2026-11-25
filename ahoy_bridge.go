package main

// In-memory .ahoy bridge: ask ahoy-bin for one unity C translation unit and
// its build manifest, then feed that string straight into the existing sea
// pipeline. Nothing is written under the generated-C output directory.
//
// See PLAN_INMEMORY_INCREMENTAL.md.

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// manifestInput mirrors ahoy-bin's emitManifestInput JSON.
type manifestInput struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime"`
	SHA1    string `json:"sha1,omitempty"`
}

// manifestDir mirrors ahoy-bin's emitManifestDir JSON.
type manifestDir struct {
	Path    string          `json:"path"`
	Program string          `json:"program,omitempty"`
	Entries []manifestInput `json:"entries"`
}

// ahoyManifest mirrors ahoy-bin -emit-manifest.
type ahoyManifest struct {
	Version    int               `json:"version"`
	Program    string            `json:"program"`
	SourceFile string            `json:"source_file"`
	OutputDir  string            `json:"output_dir"`
	PrimaryTU  string            `json:"primary_tu"`
	UnitySHA1  string            `json:"unity_sha1"`
	Defines    []string          `json:"defines"`
	Flags      map[string]string `json:"flags"`
	Files      []manifestInput   `json:"files"`
	Dirs       []manifestDir     `json:"dirs"`
	Headers    []manifestInput   `json:"headers"`
	LinkArgs   []string          `json:"link_args"`
	LinkInputs []manifestInput   `json:"link_inputs,omitempty"`
	AhoyBin    manifestInput     `json:"ahoy_bin"`
}

type ahoyBridgeResult struct {
	Source   string // unity C
	Manifest *ahoyManifest
	AhoyBin  string
	Args     []string // args after the ahoy-bin executable
}

// isSelf reports whether path is this executable. Critical when ccompiler is
// used as AHOY_BIN by bell/run.sh: without this check findAhoyBin would return
// ccompiler itself and every invocation would recursively fork another copy.
func isSelf(path string) bool {
	self, err := os.Executable()
	if err != nil {
		return false
	}
	a, errA := os.Stat(path)
	b, errB := os.Stat(self)
	if errA != nil || errB != nil {
		return false
	}
	return os.SameFile(a, b)
}

// findAhoyBin locates the Ahoy compiler the same way ahoy-bin locates the sea
// compiler: explicit override, next to this executable, PATH, then the usual
// repo layouts (including the user's ~/Documents checkout).
func findAhoyBin() (string, error) {
	if p := os.Getenv("AHOY_REAL_BIN"); p != "" {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && !isSelf(p) {
			return p, nil
		}
		if isSelf(p) {
			return "", fmt.Errorf("AHOY_REAL_BIN=%s is ccompiler itself; point it at ahoy-bin", p)
		}
		return "", fmt.Errorf("AHOY_REAL_BIN=%s not found", p)
	}
	if p := os.Getenv("AHOY_BIN"); p != "" {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && !isSelf(p) {
			return p, nil
		}
		// AHOY_BIN=mccompiler is how bell/run.sh selects this driver; fall
		// through to the real ahoy-bin next to the repo instead of recursing.
		if isSelf(p) {
			goto search
		}
		return "", fmt.Errorf("AHOY_BIN=%s not found", p)
	}

search:
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "ahoy-bin"),
			filepath.Join(dir, "..", "ahoy", "ahoy-bin"),
			filepath.Join(dir, "..", "..", "ahoy", "ahoy-bin"),
			filepath.Join(dir, "..", "ahoy-bin"),
			filepath.Join(dir, "..", "..", "ahoy-bin"),
		)
	}
	if p, err := exec.LookPath("ahoy-bin"); err == nil {
		candidates = append(candidates, p)
	}
	candidates = append(candidates,
		"ahoy-bin",
		filepath.Join("..", "ahoy", "ahoy-bin"),
		filepath.Join("ahoy", "ahoy-bin"),
	)
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, "Documents", "ahoy-lang", "ahoy", "ahoy-bin"),
			filepath.Join(home, "Documents", "ahoy-lang", "ahoy-bin"),
		)
	}
	seen := make(map[string]bool)
	for _, c := range candidates {
		abs, err := filepath.Abs(c)
		if err != nil || seen[abs] || isSelf(abs) {
			continue
		}
		seen[abs] = true
		if fi, err := os.Stat(abs); err == nil && !fi.IsDir() && fi.Mode()&0111 != 0 {
			return abs, nil
		}
	}
	return "", fmt.Errorf("ahoy-bin not found (set AHOY_REAL_BIN=/path/to/ahoy-bin; AHOY_BIN may point at ccompiler itself)")
}

// emitAhoyUnity runs the Ahoy front-end and codegen in -emit-c mode. The
// manifest is written to manifestPath; the unity C comes back on stdout.
func emitAhoyUnity(input string, codegenArgs []string, manifestPath string) (*ahoyBridgeResult, error) {
	bin, err := findAhoyBin()
	if err != nil {
		return nil, err
	}
	if isSelf(bin) {
		return nil, fmt.Errorf("ahoy front-end resolved to ccompiler itself; set AHOY_REAL_BIN=/path/to/ahoy-bin")
	}
	args := []string{
		"-f", input,
		"-emit-c",
		"-emit-c-out", "-",
		"-emit-manifest", manifestPath,
	}
	args = append(args, codegenArgs...)

	cmd := exec.Command(bin, args...)
	cmd.Stderr = os.Stderr
	// Do not let the real ahoy-bin inherit AHOY_BIN=ccompiler: a nested
	// driver invocation would find itself again.
	env := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "AHOY_BIN=") || strings.HasPrefix(e, "AHOY_REAL_BIN=") ||
			strings.HasPrefix(e, "AHOY_SEA_BRIDGE_DEPTH=") {
			continue
		}
		env = append(env, e)
	}
	env = append(env, "AHOY_SEA_BRIDGE_DEPTH=1")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ahoy front-end failed: %w", err)
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("reading ahoy manifest: %w", err)
	}
	var m ahoyManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing ahoy manifest: %w", err)
	}
	if m.Version != 1 {
		return nil, fmt.Errorf("unsupported ahoy manifest version %d (rebuild ahoy-bin and ccompiler together)", m.Version)
	}
	if m.UnitySHA1 == "" {
		return nil, fmt.Errorf("ahoy manifest has no unity hash")
	}
	return &ahoyBridgeResult{Source: string(out), Manifest: &m, AhoyBin: bin, Args: args}, nil
}

// ahoyProgramKey identifies a cached Ahoy build before the front-end runs.
// Only inputs that can change the generated C are included, so toggling
// -incremental or -cache does not invalidate a useful cache entry.
func ahoyProgramKey(input string, codegenArgs []string) string {
	h := sha1.New()
	io.WriteString(h, input)
	for _, a := range codegenArgs {
		io.WriteString(h, "\x00")
		io.WriteString(h, a)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:])
}

// peekAhoyProgramName reads the first few KB of a .ahoy file and returns its
// `program NAME`, or "" for a standalone script. It mirrors ahoy/source's
// helper so directory-cache validation filters the same files the loader does.
func peekAhoyProgramName(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(data) > 4096 {
		data = data[:4096]
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "?") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "program" {
			return fields[1]
		}
		return ""
	}
	return ""
}
