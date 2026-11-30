// Function-level codegen cache for the AST single-pass backend.
//
// Codegen is the largest remaining cold-compile phase (~240ms on bell's
// 12MB unity). Most functions don't change when one Ahoy file is edited,
// so their emitted text/relocations can be reused. The key is a hash of
// the function's signature + body tokens (computed during parsing) plus
// a TU digest of everything that affects all functions (struct layouts,
// typedefs, enums, global symbols, function signatures) and a hash of the
// compiler binary itself.
package sea

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"fmt"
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
	fi, err := os.Stat(exe)
	if err != nil {
		fnCompilerHash = 1
		return
	}
	// Rebuilding the compiler changes its mtime/size; hashing those avoids
	// reading and SHA-256ing the entire ~11MB binary on every invocation.
	h := newFastFNV64()
	h.integer(int(fi.Size()))
	h.integer(int(fi.ModTime().UnixNano()))
	fnCompilerHash = h.sum()
}

// fastFNV64 is the allocation-free FNV-1a writer used for cache digests.
// Cache identities are compiler-versioned, so the direct implementation can
// avoid hash.Hash interface calls and temporary []byte allocations.
type fastFNV64 struct{ h uint64 }

func newFastFNV64() fastFNV64 {
	return fastFNV64{h: 14695981039346656037}
}

func (f *fastFNV64) raw(s string) {
	for i := 0; i < len(s); i++ {
		f.h ^= uint64(s[i])
		f.h *= 1099511628211
	}
}

func (f *fastFNV64) rawBytes(b []byte) {
	for _, v := range b {
		f.h ^= uint64(v)
		f.h *= 1099511628211
	}
}

func (f *fastFNV64) str(s string) {
	f.raw(s)
	f.h ^= 0
	f.h *= 1099511628211
}

func (f *fastFNV64) byte(v byte) {
	f.h ^= uint64(v)
	f.h *= 1099511628211
}

func (f *fastFNV64) integer(v int) {
	var buf [20]byte
	f.rawBytes(strconv.AppendInt(buf[:0], int64(v), 10))
}

func (f *fastFNV64) list(values []string) {
	for i, s := range values {
		if i > 0 {
			f.byte(',')
		}
		f.raw(s)
	}
	f.byte(0)
}

func (f *fastFNV64) integerList(values []int) {
	for i, v := range values {
		if i > 0 {
			f.byte(',')
		}
		f.integer(v)
	}
	f.byte(0)
}

func (f *fastFNV64) sum() uint64 { return f.h }

// fnTUDigest hashes shared state that can change how ANY function is
// emitted. Body tokens are deliberately excluded (per-function hashes
// cover those), so editing one function doesn't invalidate the rest.
func fnTUDigest(s *SPass, funcs []*ASTNode) uint64 {
	// Use the signature-pass snapshot when available: it is unaffected by
	// whether function bodies were parsed (body-local types must not change
	// the digest of code that is cached per function).
	structs, typedefs, enums := s.structs, s.typedefs, s.enums
	if s.digestStructs != nil {
		structs = s.digestStructs
	}
	if s.digestTypedefs != nil {
		typedefs = s.digestTypedefs
	}
	if s.digestEnums != nil {
		enums = s.digestEnums
	}
	h := newFastFNV64()
	names := make([]string, 0, len(structs))
	for n := range structs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		d := structs[n]
		// Header-derived structs with unresolved layouts are built from
		// comment-polluted tokens and are not layout-stable across runs;
		// they are never emitted by the code we cache. Exclude them.
		if d == nil || d.Align == 0 || strings.HasPrefix(n, "__anon_") {
			continue
		}
		h.str("struct")
		h.str(n)
		h.integer(d.Size)
		h.byte(0)
		h.integer(d.Align)
		h.byte(0)
		for _, m := range d.Members {
			h.str("member")
			h.str(m.Name)
			h.str(m.Type)
			h.integer(m.Offset)
			h.byte(0)
			h.integer(m.Size)
			h.byte(0)
			h.integerList(m.Dims)
		}
	}
	names = names[:0]
	for n := range typedefs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.HasPrefix(n, "__anon_") {
			continue
		}
		h.str("typedef")
		h.str(n)
		h.str(typedefs[n])
	}
	names = names[:0]
	for n := range enums {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		h.str("enum")
		h.str(n)
		h.integer(enums[n])
		h.byte(0)
	}
	// Global symbols affect RIP-relative references. Use the parser's
	// global table (sorted): emitted symbol offsets are assigned by a
	// parallel pass and are not stable across runs.
	names = names[:0]
	for n := range s.globals {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		g := s.globals[n]
		if g == nil {
			continue
		}
		// Static locals are mangled into __sps_* symbols while emitting a
		// function body. They are discovered only when that body is parsed,
		// so including them changes the TU digest when the parser skips
		// cached bodies. The owning function's token hash already covers
		// those declarations.
		if strings.HasPrefix(n, "__sps_") {
			continue
		}
		h.str("global")
		h.str(n)
		h.str(g.Type)
		h.integer(g.Size)
		h.byte(0)
		h.integer(g.ArraySize)
		h.byte(0)
	}
	names = names[:0]
	for n := range s.funcSigs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		sig := s.funcSigs[n]
		h.str("sig")
		h.str(n)
		h.str(sig.ReturnType)
		h.list(sig.ParamTypes)
	}
	for _, fn := range funcs {
		h.str("func")
		h.str(fn.Name)
		h.str(fn.ReturnType)
		h.list(fn.Params)
		h.list(fn.ParamTypes)
	}
	return h.sum()
}

// The cache uses a flat binary format instead of gob: decoding a 25MB gob
// file of ~4800 function entries took ~70ms, a large fraction of genTU on a
// warm compile. The flat format is read with direct slice copies.
const fnCacheMagic = "FNC2"

func boolByte(v bool) byte {
	if v {
		return 1
	}
	return 0
}

type fnBinReader struct {
	b  []byte
	p  int
	ok bool
}

func (r *fnBinReader) take(n int) []byte {
	if !r.ok || n < 0 || n > len(r.b)-r.p {
		r.ok = false
		return nil
	}
	v := r.b[r.p : r.p+n]
	r.p += n
	return v
}
func (r *fnBinReader) u8() byte {
	v := r.take(1)
	if len(v) != 1 {
		return 0
	}
	return v[0]
}
func (r *fnBinReader) u32() uint32 {
	v := r.take(4)
	if len(v) != 4 {
		return 0
	}
	return binary.LittleEndian.Uint32(v)
}
func (r *fnBinReader) u64() uint64 {
	v := r.take(8)
	if len(v) != 8 {
		return 0
	}
	return binary.LittleEndian.Uint64(v)
}
func (r *fnBinReader) i64() int64    { return int64(r.u64()) }
func (r *fnBinReader) str() string   { return string(r.take(int(r.u32()))) }
func (r *fnBinReader) bytes() []byte { return r.take(int(r.u32())) }

// count reads a collection length and rejects impossible counts before the
// caller allocates. minEntry is the smallest possible encoded element size.
func (r *fnBinReader) count(minEntry int) int {
	n := int(r.u32())
	if !r.ok || n < 0 || (minEntry > 0 && n > (len(r.b)-r.p)/minEntry) {
		r.ok = false
		return 0
	}
	return n
}

// fnBinWriter streams the flat cache format through a bufio.Writer. The old
// implementation first built the entire ~25MB cache in memory and then copied
// it again in os.WriteFile; on a cold compile that was pure latency.
type fnBinWriter struct {
	w   io.Writer
	b   [8]byte
	err error
}

func (w *fnBinWriter) write(p []byte) {
	if w.err != nil {
		return
	}
	_, w.err = w.w.Write(p)
}

func (w *fnBinWriter) u8(v byte) { w.b[0] = v; w.write(w.b[:1]) }
func (w *fnBinWriter) u32(v uint32) {
	binary.LittleEndian.PutUint32(w.b[:4], v)
	w.write(w.b[:4])
}
func (w *fnBinWriter) u64(v uint64) {
	binary.LittleEndian.PutUint64(w.b[:], v)
	w.write(w.b[:])
}
func (w *fnBinWriter) i64(v int64)    { w.u64(uint64(v)) }
func (w *fnBinWriter) str(v string)   { w.u32(uint32(len(v))); w.write([]byte(v)) }
func (w *fnBinWriter) bytes(v []byte) { w.u32(uint32(len(v))); w.write(v) }

func loadFnCache(path string, compiler, tu uint64) map[uint64]fnCacheEntry {
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 28 || string(b[:4]) != fnCacheMagic {
		return nil
	}
	r := &fnBinReader{b: b, p: 4, ok: true}
	if v := r.u32(); int(v) != fnCacheVersion {
		return nil
	}
	if r.u64() != compiler || r.u64() != tu {
		return nil
	}
	n := r.count(53) // name/hash/flags/size + eight collection lengths
	if !r.ok {
		return nil
	}
	out := make(map[uint64]fnCacheEntry, n)
	for i := 0; i < n; i++ {
		var e fnCacheEntry
		e.Name = r.str()
		e.Hash = r.u64()
		e.Global = r.u8() != 0
		e.Size = int(r.u64())
		e.Text = r.bytes()
		e.Rodata = r.bytes()
		nr := r.count(28) // section string, offset, symbol string, type, addend
		if !r.ok {
			return nil
		}
		e.Relocs = make([]ObjReloc, nr)
		for j := 0; j < nr; j++ {
			e.Relocs[j] = ObjReloc{Section: r.str(), Offset: r.u64(), Symbol: r.str(),
				Type: RelocationType(r.u32()), Addend: r.i64()}
		}
		ns := r.count(26) // two strings, offset, two flags, size
		if !r.ok {
			return nil
		}
		e.Syms = make([]ObjSymbol, ns)
		for j := 0; j < ns; j++ {
			e.Syms[j] = ObjSymbol{Name: r.str(), Section: r.str(), Offset: r.u64(),
				Global: r.u8() != 0, Local: r.u8() != 0, Size: r.u64()}
		}
		nf := r.count(20) // position, key string, addend
		if !r.ok {
			return nil
		}
		e.RoFixups = make([]cacheRoFix, nf)
		for j := 0; j < nf; j++ {
			e.RoFixups[j] = cacheRoFix{Pos: r.u64(), Key: r.str(), Add: r.i64()}
		}
		nc := r.count(12) // position, target string
		if !r.ok {
			return nil
		}
		e.CallFixups = make([]cacheCallFix, nc)
		for j := 0; j < nc; j++ {
			e.CallFixups[j] = cacheCallFix{Pos: r.u64(), Target: r.str()}
		}
		nl := r.count(4) // length-prefixed string
		if !r.ok {
			return nil
		}
		e.Strs = make([]string, nl)
		for j := 0; j < nl; j++ {
			e.Strs[j] = r.str()
		}
		nd := r.count(4)
		if !r.ok {
			return nil
		}
		e.Floats = make([]string, nd)
		for j := 0; j < nd; j++ {
			e.Floats[j] = r.str()
		}
		if !r.ok {
			return nil
		}
		out[e.Hash] = e
	}
	if !r.ok || r.p != len(b) {
		return nil
	}
	return out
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

// fnIndexPath is a compiler-keyed index of every function name/hash pair
// that currently has cached machine code. It is read right after the
// parser's signature pass so unchanged function bodies can be skipped
// entirely (their AST is never used: genTU reuses the cached fres).
func fnIndexPath(compiler uint64) string {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "ahoy", "sea", fmt.Sprintf("fnindex-v%d-%016x.gob", fnCacheVersion, compiler))
}

type fnIndexFile struct {
	Compiler  uint64
	SigDigest uint64            // digest of signature-pass shared state; guards body skipping
	Fns       map[string]uint64 // name -> FnHash
}

func loadFnIndex(compiler, sigDigest uint64) map[string]uint64 {
	b, err := os.ReadFile(fnIndexPath(compiler))
	if err != nil {
		return nil
	}
	var idx fnIndexFile
	if err := gob.NewDecoder(bytes.NewReader(b)).Decode(&idx); err != nil ||
		idx.Compiler != compiler || idx.SigDigest != sigDigest {
		return nil
	}
	return idx.Fns
}

func saveFnIndex(compiler, sigDigest uint64, fns map[string]uint64) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(fnIndexFile{Compiler: compiler, SigDigest: sigDigest, Fns: fns}); err != nil {
		return
	}
	base := filepath.Dir(fnIndexPath(compiler))
	if err := os.MkdirAll(base, 0755); err != nil {
		return
	}
	path := fnIndexPath(compiler)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func saveFnCache(path string, compiler, tu, sigDigest uint64, entries map[uint64]fnCacheEntry) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	w := &fnBinWriter{w: bw}
	w.write([]byte(fnCacheMagic))
	w.u32(fnCacheVersion)
	w.u64(compiler)
	w.u64(tu)
	w.u32(uint32(len(entries)))
	for _, e := range entries {
		w.str(e.Name)
		w.u64(e.Hash)
		w.u8(boolByte(e.Global))
		w.u64(uint64(e.Size))
		w.bytes(e.Text)
		w.bytes(e.Rodata)
		w.u32(uint32(len(e.Relocs)))
		for _, v := range e.Relocs {
			w.str(v.Section)
			w.u64(v.Offset)
			w.str(v.Symbol)
			w.u32(uint32(v.Type))
			w.i64(v.Addend)
		}
		w.u32(uint32(len(e.Syms)))
		for _, v := range e.Syms {
			w.str(v.Name)
			w.str(v.Section)
			w.u64(v.Offset)
			w.u8(boolByte(v.Global))
			w.u8(boolByte(v.Local))
			w.u64(v.Size)
		}
		w.u32(uint32(len(e.RoFixups)))
		for _, v := range e.RoFixups {
			w.u64(v.Pos)
			w.str(v.Key)
			w.i64(v.Add)
		}
		w.u32(uint32(len(e.CallFixups)))
		for _, v := range e.CallFixups {
			w.u64(v.Pos)
			w.str(v.Target)
		}
		w.u32(uint32(len(e.Strs)))
		for _, v := range e.Strs {
			w.str(v)
		}
		w.u32(uint32(len(e.Floats)))
		for _, v := range e.Floats {
			w.str(v)
		}
	}
	if w.err == nil {
		w.err = bw.Flush()
	}
	if closeErr := f.Close(); w.err == nil {
		w.err = closeErr
	}
	if w.err != nil {
		os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return
	}
	// Refresh the compiler-keyed name/hash index. Loading it before body
	// parsing lets the parser skip AST construction for cached functions.
	if fnCacheEnabled() {
		fns := make(map[string]uint64, len(entries))
		for _, e := range entries {
			fns[e.Name] = e.Hash
		}
		saveFnIndex(compiler, sigDigest, fns)
	}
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
