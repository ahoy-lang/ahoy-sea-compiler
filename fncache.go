// Function-level codegen cache for the AST single-pass backend.
//
// Codegen is the largest remaining cold-compile phase (~240ms on bell's
// 12MB unity). Most functions don't change when one Ahoy file is edited,
// so their emitted text/relocations can be reused. The key is a hash of
// the function's signature + body tokens (computed during parsing) plus
// a TU digest of everything that affects all functions (struct layouts,
// typedefs, enums, global symbols, function signatures) and a hash of the
// compiler binary itself.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const fnCacheVersion = 1

type cacheRoFix struct {
	Pos uint64
	Key string
	Add int64
}

type cacheCallFix struct {
	Pos    uint64
	Target string
}

type fnCacheEntry struct {
	Name       string
	Hash       uint64
	Text       []byte
	Rodata     []byte
	Relocs     []ObjReloc
	Syms       []ObjSymbol
	RoFixups   []cacheRoFix
	CallFixups []cacheCallFix
	Global     bool
	Size       int
	// Literals interned while emitting this function. On a cache hit they
	// are re-interned so rodata labels referenced by cached code exist.
	Strs   []string
	Floats []string
}

type fnCacheFile struct {
	Version  int
	Compiler uint64
	TU       uint64
	Entries  map[uint64]fnCacheEntry
}

func fnCacheEnabled() bool {
	return os.Getenv("SEA_FNCACHE") == "1"
}

func fnCachePath(compiler, tu uint64) string {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "ahoy", "sea")
	return filepath.Join(dir, fmt.Sprintf("fncode-v%d-%016x-%016x.gob", fnCacheVersion, compiler, tu))
}

// fnCompilerHash hashes the running compiler binary so stale machine code
// from an older build is never reused. The file is read once per process.
var fnCompilerHash uint64

func initFnCompilerHash() {
	if fnCompilerHash != 0 {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		fnCompilerHash = 1
		return
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		fnCompilerHash = 1
		return
	}
	sum := sha256.Sum256(b)
	fnCompilerHash = binaryUint64(sum[:8])
}

func binaryUint64(b []byte) uint64 {
	var v uint64
	for i := 0; i < 8 && i < len(b); i++ {
		v |= uint64(b[i]) << (8 * i)
	}
	return v
}

// fnTUDigest hashes shared state that can change how ANY function is
// emitted. Body tokens are deliberately excluded (per-function hashes
// cover those), so editing one function doesn't invalidate the rest.
func fnTUDigest(s *SPass, funcs []*ASTNode) uint64 {
	put := func(h io.Writer, parts ...string) {
		for _, p := range parts {
			io.WriteString(h, p)
			h.Write([]byte{0})
		}
	}
	h := fnv.New64a()
	names := make([]string, 0, len(s.structs))
	for n := range s.structs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		d := s.structs[n]
		put(h, "struct", n, strconv.Itoa(d.Size), strconv.Itoa(d.Align))
		for _, m := range d.Members {
			put(h, "member", m.Name, m.Type, strconv.Itoa(m.Offset), strconv.Itoa(m.Size), strings.Join(itoaSlice(m.Dims), ","))
		}
	}
	names = names[:0]
	for n := range s.typedefs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		put(h, "typedef", n, s.typedefs[n])
	}
	names = names[:0]
	for n := range s.enums {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		put(h, "enum", n, strconv.Itoa(s.enums[n]))
	}
	// Non-.text symbols (globals) affect RIP-relative references.
	for _, sy := range s.syms {
		if sy.Section != ".text" && sy.Section != ".rodata" {
			put(h, "sym", sy.Name, sy.Section, strconv.FormatUint(sy.Offset, 16), strconv.FormatUint(sy.Size, 16))
		}
	}
	names = names[:0]
	for n := range s.funcSigs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		sig := s.funcSigs[n]
		put(h, "sig", n, sig.ReturnType, strings.Join(sig.ParamTypes, ","))
	}
	for _, fn := range funcs {
		put(h, "func", fn.Name, fn.ReturnType, strings.Join(fn.Params, ","), strings.Join(fn.ParamTypes, ","))
	}
	return h.Sum64()
}

func itoaSlice(vals []int) []string {
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = strconv.Itoa(v)
	}
	return out
}

func loadFnCache(path string, compiler, tu uint64) map[uint64]fnCacheEntry {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var c fnCacheFile
	if err := gob.NewDecoder(bytes.NewReader(b)).Decode(&c); err != nil {
		return nil
	}
	if c.Version != fnCacheVersion || c.Compiler != compiler || c.TU != tu {
		return nil
	}
	return c.Entries
}

func entryFromFres(name string, hash uint64, r fres, fs *funcState) fnCacheEntry {
	e := fnCacheEntry{
		Name: name, Hash: hash, Text: r.text, Rodata: r.rodata,
		Relocs: r.relocs, Syms: r.syms, Global: r.global, Size: r.size,
	}
	for _, rf := range r.roFixups {
		e.RoFixups = append(e.RoFixups, cacheRoFix{Pos: rf.pos, Key: rf.key, Add: rf.add})
	}
	for _, cf := range r.callFixups {
		e.CallFixups = append(e.CallFixups, cacheCallFix{Pos: cf.pos, Target: cf.target})
	}
	if fs != nil {
		e.Strs = append(e.Strs, fs.internedStrs...)
		e.Floats = append(e.Floats, fs.internedFloats...)
	}
	return e
}

func fresFromEntry(e fnCacheEntry, idx int) fres {
	r := fres{idx: idx, name: e.Name, text: e.Text, rodata: e.Rodata,
		relocs: e.Relocs, syms: e.Syms, global: e.Global, size: e.Size}
	for _, rf := range e.RoFixups {
		r.roFixups = append(r.roFixups, spRoFix{pos: rf.Pos, key: rf.Key, add: rf.Add})
	}
	for _, cf := range e.CallFixups {
		r.callFixups = append(r.callFixups, spCallFix{pos: cf.Pos, target: cf.Target})
	}
	return r
}

func saveFnCache(path string, compiler, tu uint64, entries map[uint64]fnCacheEntry) {
	var buf bytes.Buffer
	c := fnCacheFile{Version: fnCacheVersion, Compiler: compiler, TU: tu, Entries: entries}
	if err := gob.NewEncoder(&buf).Encode(&c); err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// replayFnLiterals interns a cached function's literals so the labels
// referenced by its cached text/relocs are present in the TU rodata.
func replayFnLiterals(s *SPass, e fnCacheEntry) {
	for _, str := range e.Strs {
		s.strLit(str)
	}
	for _, key := range e.Floats {
		if len(key) < 2 {
			continue
		}
		var bits uint64
		if _, err := fmt.Sscanf(key[2:], "%x", &bits); err != nil {
			continue
		}
		s.floatConst(bits, strings.HasPrefix(key, "F:"))
	}
}
