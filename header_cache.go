package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unsafe"
)

type headerCacheDep struct {
	Path    string
	Size    int64
	ModTime int64
}

type headerCacheData struct {
	CommonPP     []byte // gzip-compressed preprocessed initial header block
	CommonSize   int    // uncompressed size, for one-allocation decode
	SerialBody   bool   // nested conditionals require serial body preprocessing
	Defines      map[string]string
	FuncMacros   map[string]*FunctionMacro
	Processed    []string
	Dependencies []headerCacheDep
}

type headerCacheIndex struct {
	Boundary int
	CacheKey string
}

func headerCacheDir() string {
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Join(filepath.Dir(exe), "header-cache")
		if err := os.MkdirAll(dir, 0755); err == nil {
			return dir
		}
	}
	if base, err := os.UserCacheDir(); err == nil {
		return filepath.Join(base, "ahoy", "sea", "header-cache")
	}
	return filepath.Join(os.TempDir(), "ahoy-sea-header-cache")
}

func resolveIncludePath(filename, dir string, includePaths []string) string {
	candidates := make([]string, 0, len(includePaths)+2)
	if filepath.IsAbs(filename) {
		candidates = append(candidates, filename)
	} else {
		if dir != "" {
			candidates = append(candidates, filepath.Join(dir, filename))
		}
		for _, p := range includePaths {
			candidates = append(candidates, filepath.Join(p, filename))
		}
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	return ""
}

func writeHeaderCacheIdentity(h interface {
	Write([]byte) (int, error)
}, source, sourceDir string, cfg CompilerOptions) {
	io.WriteString(h, source)
	h.Write([]byte{0})
	h.Write([]byte(sourceDir))
	h.Write([]byte{0})
	defines := append([]string(nil), cfg.Defines...)
	sort.Strings(defines)
	for _, d := range defines {
		io.WriteString(h, d)
		h.Write([]byte{0})
	}
	for _, p := range cfg.IncludePaths {
		io.WriteString(h, p)
		h.Write([]byte{0})
	}
	initFnCompilerHash()
	fmt.Fprintf(h, "%016x", fnCompilerHash)
}

func headerCacheKey(common, _ string, cfg CompilerOptions, sourceDir string) string {
	h := sha256.New()
	writeHeaderCacheIdentity(h, common, sourceDir, cfg)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// headerCacheLookup hashes a cheap source-file identity only to locate a
// previously discovered split. The index hit is verified against the actual
// prefix-derived cache key below, so unchanged metadata cannot select a stale
// header boundary. Body edits still reuse the prefix-keyed header cache after
// an index miss.
func headerCacheLookup(identity, sourceDir string, cfg CompilerOptions) string {
	h := sha256.New()
	writeHeaderCacheIdentity(h, identity, sourceDir, cfg)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func cloneStructDefs(src map[string]*StructDef) map[string]*StructDef {
	out := make(map[string]*StructDef, len(src))
	for name, def := range src {
		if def == nil {
			out[name] = nil
			continue
		}
		cp := *def
		cp.Members = append([]StructMember(nil), def.Members...)
		out[name] = &cp
	}
	return out
}

func newConfiguredPreprocessor(cfg CompilerOptions, sourceFile string) *Preprocessor {
	p := NewPreprocessor()
	for _, inc := range cfg.IncludePaths {
		p.AddIncludePath(inc)
	}
	for _, def := range cfg.Defines {
		name, value := def, "1"
		if eq := strings.IndexByte(def, '='); eq >= 0 {
			name, value = def[:eq], def[eq+1:]
		}
		p.Define(name, value)
	}
	p.AddIncludePath(filepath.Dir(sourceFile))
	return p
}

func restoreHeaderPreprocessor(d *headerCacheData, cfg CompilerOptions) *Preprocessor {
	p := NewPreprocessor()
	for _, inc := range cfg.IncludePaths {
		p.AddIncludePath(inc)
	}
	for _, def := range cfg.Defines {
		name, value := def, "1"
		if eq := strings.IndexByte(def, '='); eq >= 0 {
			name, value = def[:eq], def[eq+1:]
		}
		p.Define(name, value)
	}
	p.defines = maps.Clone(d.Defines)
	p.funcMacros = maps.Clone(d.FuncMacros)
	p.processed = make(map[string]bool, len(d.Processed))
	for _, path := range d.Processed {
		p.processed[path] = true
	}
	p.macroSet = make(map[string]struct{}, len(p.defines)+len(p.funcMacros))
	for name := range p.defines {
		p.macroSet[name] = struct{}{}
	}
	for name := range p.funcMacros {
		p.macroSet[name] = struct{}{}
	}
	return p
}

func headerCacheValid(d *headerCacheData) bool {
	for _, dep := range d.Dependencies {
		fi, err := os.Stat(dep.Path)
		if err != nil || fi.Size() != dep.Size || fi.ModTime().UnixNano() != dep.ModTime {
			return false
		}
	}
	return true
}

func headerCacheDirHasData(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".gob") {
			return true
		}
	}
	return false
}

func loadHeaderCache(path string) (*headerCacheData, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	var d headerCacheData
	if err := gob.NewDecoder(f).Decode(&d); err != nil || len(d.CommonPP) == 0 {
		return nil, false
	}
	return &d, true
}

func saveHeaderCache(path string, d *headerCacheData) {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	if err := gob.NewEncoder(f).Encode(d); err == nil {
		_ = f.Close()
		_ = os.Rename(tmp, path)
		return
	}
	_ = f.Close()
	_ = os.Remove(tmp)
}

func loadHeaderCacheIndex(path string) (headerCacheIndex, bool) {
	f, err := os.Open(path)
	if err != nil {
		return headerCacheIndex{}, false
	}
	defer f.Close()
	var idx headerCacheIndex
	if err := gob.NewDecoder(f).Decode(&idx); err != nil || idx.Boundary <= 0 || idx.CacheKey == "" {
		return headerCacheIndex{}, false
	}
	return idx, true
}

func saveHeaderCacheIndex(path string, idx headerCacheIndex) {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	if gob.NewEncoder(f).Encode(&idx) == nil {
		_ = f.Close()
		_ = os.Rename(tmp, path)
		return
	}
	_ = f.Close()
	_ = os.Remove(tmp)
}

func buildHeaderCacheData(cfg CompilerOptions, sourceFile, commonSource string) (*headerCacheData, error) {
	pp := newConfiguredPreprocessor(cfg, sourceFile)
	commonPP, err := pp.processFast(commonSource)
	if err != nil {
		return nil, err
	}
	if os.Getenv("SEA_HEADER_CACHE_DEBUG") != "" {
		_ = os.WriteFile("/tmp/opencode/hc-common.c", []byte(commonPP), 0644)
	}
	processed := make([]string, 0, len(pp.processed))
	deps := make([]headerCacheDep, 0, len(pp.processed))
	for path := range pp.processed {
		processed = append(processed, path)
		if fi, err := os.Stat(path); err == nil {
			deps = append(deps, headerCacheDep{Path: path, Size: fi.Size(), ModTime: fi.ModTime().UnixNano()})
		}
	}
	sort.Strings(processed)
	sort.Slice(deps, func(i, j int) bool { return deps[i].Path < deps[j].Path })
	var compressed bytes.Buffer
	zw, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	_, _ = zw.Write([]byte(commonPP))
	_ = zw.Close()
	return &headerCacheData{
		CommonPP: compressed.Bytes(), CommonSize: len(commonPP), Defines: pp.defines,
		FuncMacros: pp.funcMacros, Processed: processed, Dependencies: deps,
	}, nil
}

// tryPrecompiledHeader uses an existing shared-preamble cache. Cold compiles
// do not pay to build one unless SEA_HEADER_CACHE_BUILD=1 is set; program
// bodies are always preprocessed, parsed, and compiled anew.
func (cp *CompilerPipeline) tryPrecompiledHeader() (bool, error) {
	if os.Getenv("SEA_NO_HEADER_CACHE") != "" || os.Getenv("SEA_PPONLY") != "" || len(cp.source) < 1<<20 ||
		!strings.Contains(cp.source, "__ahoy_") {
		return false, nil
	}
	t0 := time.Now()
	sourceDir := filepath.Dir(cp.sourceFile)
	cacheDir := headerCacheDir()
	lookupIdentity := fileIdentity(cp.sourceFile)
	if lookupIdentity == "missing" {
		lookupIdentity = cp.source
	}
	lookup := headerCacheLookup(lookupIdentity, sourceDir, cp.options)
	indexPath := filepath.Join(cacheDir, lookup+".idx")
	idx, indexed := loadHeaderCacheIndex(indexPath)
	useIndex := indexed && idx.Boundary > 0 && idx.Boundary < len(cp.source)
	buildMissing := os.Getenv("SEA_HEADER_CACHE_BUILD") != ""
	var common, body, key, cachePath string
	var data *headerCacheData
	var loadAt, validAt, splitAt, keyAt time.Time
	valid := false
	if useIndex {
		common, body = cp.source[:idx.Boundary], cp.source[idx.Boundary:]
		expected := headerCacheKey(common, body, cp.options, sourceDir)
		if expected != idx.CacheKey {
			useIndex = false
		} else {
			key, cachePath = expected, filepath.Join(cacheDir, expected+".gob")
			data, _ = loadHeaderCache(cachePath)
			loadAt = time.Now()
			valid = data != nil && headerCacheValid(data)
			validAt = time.Now()
			splitAt, keyAt = loadAt, loadAt
		}
	}
	if !useIndex {
		if !buildMissing && !headerCacheDirHasData(cacheDir) {
			return false, nil
		}
		var ok bool
		common, body, ok = splitHeaderCacheSource(cp.source)
		if !ok {
			return false, nil
		}
		splitAt = time.Now()
		key = headerCacheKey(common, body, cp.options, sourceDir)
		keyAt = time.Now()
		cachePath = filepath.Join(cacheDir, key+".gob")
		data, _ = loadHeaderCache(cachePath)
		loadAt = time.Now()
		valid = data != nil && headerCacheValid(data)
		validAt = time.Now()
		if os.Getenv("SEA_HEADER_CACHE_DEBUG") != "" {
			fmt.Fprintf(os.Stderr, "SEA_HEADER index miss common=%d key=%s valid=%v\n", len(common), key, valid)
		}
	}
	if !valid {
		if !buildMissing {
			return false, nil
		}
		built, buildErr := buildHeaderCacheData(cp.options, cp.sourceFile, common)
		if buildErr != nil {
			return false, buildErr
		}
		data = built
		_, _, parallelBody := largestConditionalGap(body, 0)
		data.SerialBody = !parallelBody
		saveHeaderCache(cachePath, data)
	}
	if !useIndex {
		saveHeaderCacheIndex(indexPath, headerCacheIndex{Boundary: len(common), CacheKey: key})
	}
	if os.Getenv("SEA_HEADER_CACHE_PREFILL") != "" {
		cp.headerCachePrefilled = true
		return true, nil
	}
	t1 := time.Now()
	zr, err := gzip.NewReader(bytes.NewReader(data.CommonPP))
	if err != nil {
		return true, err
	}
	var commonPP []byte
	if data.CommonSize > 0 && data.CommonSize <= 64<<20 {
		commonPP = make([]byte, data.CommonSize)
		_, err = io.ReadFull(zr, commonPP)
	} else {
		commonPP, err = io.ReadAll(zr)
	}
	_ = zr.Close()
	if err != nil {
		return true, err
	}
	commonSource := unsafe.String(unsafe.SliceData(commonPP), len(commonPP))
	commonParseStart := time.Now()
	type commonParseResult struct {
		parser *Parser
		ast    *ASTNode
		err    error
	}
	commonDone := make(chan commonParseResult, 1)
	go func() {
		parser := NewParser(commonSource)
		ast, err := parser.Parse()
		commonDone <- commonParseResult{parser: parser, ast: ast, err: err}
	}()
	pp := restoreHeaderPreprocessor(data, cp.options)
	var bodyTokens []Token
	if data.SerialBody {
		bodyPP, err := pp.Process(body)
		if err != nil {
			return true, err
		}
		bodyTokens = NewLexer(bodyPP).AllTokens()
	} else {
		bodyTokens, err = pp.processFastTokens(body)
		if err != nil {
			return true, err
		}
	}
	bodyTokensAt := time.Now()
	commonResult := <-commonDone
	commonAt := time.Now()
	if commonResult.err != nil {
		return true, commonResult.err
	}
	bp := NewParserFromTokens(bodyTokens)
	bp.posBase = 1 << 30
	bp.structs = cloneStructDefs(commonResult.parser.structs)
	bp.typedefs = maps.Clone(commonResult.parser.typedefs)
	bp.enums = maps.Clone(commonResult.parser.enums)
	bodyAST, err := bp.Parse()
	if err != nil {
		return true, err
	}
	t3 := time.Now()
	children := make([]*ASTNode, 0, len(commonResult.ast.Children)+len(bodyAST.Children)+3)
	children = append(children, commonResult.ast.Children...)
	children = append(children, bodyAST.Children...)
	for _, name := range []string{"stderr", "stdout", "stdin"} {
		children = append(children, &ASTNode{Type: NodeVarDecl, VarName: name, DataType: "extern FILE*", ASTVarMeta: &ASTVarMeta{IsGlobal: true}})
	}
	cp.ast = &ASTNode{Type: NodeProgram, Children: children}
	cp.parser, cp.preprocessor, cp.source = bp, pp, ""
	if os.Getenv("SEA_HEADER_CACHE_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "SEA_HEADER key/load=%v split=%v key=%v load=%v valid=%v headerParse=%v bodyPP=%v bodyParse=%v total=%v\n", t1.Sub(t0), splitAt.Sub(t0), keyAt.Sub(splitAt), loadAt.Sub(keyAt), validAt.Sub(loadAt), commonAt.Sub(commonParseStart), bodyTokensAt.Sub(commonParseStart), t3.Sub(commonAt), time.Since(t0))
	}
	return true, nil
}

// largestTopLevelStateGap is the conservative fallback for unity files whose
// generated body remains inside conditionals. Nested state directives stay in
// the serial body; only top-level directives may bound the cached preamble.
func largestTopLevelStateGap(source string) (start, end int, ok bool) {
	type stateBoundary struct{ before, after int }
	var states []stateBoundary
	cond := 0
	for pos := 0; pos < len(source); {
		lineEnd := strings.IndexByte(source[pos:], '\n')
		if lineEnd < 0 {
			lineEnd = len(source) - pos
		}
		lineStart := pos
		line := source[pos : pos+lineEnd]
		pos += lineEnd
		if pos < len(source) && source[pos] == '\n' {
			pos++
		}
		switch ppDirective(line) {
		case "if", "ifdef", "ifndef":
			cond++
		case "endif":
			cond--
		case "define", "undef", "include":
			if cond == 0 {
				states = append(states, stateBoundary{before: lineStart, after: pos})
			}
		}
	}
	if cond != 0 {
		return 0, 0, false
	}
	best := 1 << 20
	consider := func(a, b int) {
		if b-a > best {
			start, end, best = a, b, b-a
		}
	}
	if len(states) == 0 {
		consider(0, len(source))
	} else {
		consider(0, states[0].before)
		for i := 0; i+1 < len(states); i++ {
			consider(states[i].after, states[i+1].before)
		}
		consider(states[len(states)-1].after, len(source))
	}
	return start, end, best > 1<<20
}

// splitHeaderCacheSource caches the serial prefix through the start of the
// largest state-free region. Older unity files put all includes first; newer
// ones inline main.h and place runtime includes after the generated body. In
// both cases the remaining body is preprocessed/parsed anew.
func splitHeaderCacheSource(source string) (common, body string, ok bool) {
	if len(source) < 2<<20 {
		return "", "", false
	}
	start, _, ok := largestStateFreeGap(source)
	if ok && start >= 64<<10 && start <= 4<<20 && len(source)-start >= 1<<20 {
		return source[:start], source[start:], true
	}
	start, _, ok = largestTopLevelStateGap(source)
	if ok && start >= 64<<10 && start <= 4<<20 && len(source)-start >= 1<<20 {
		return source[:start], source[start:], true
	}
	if os.Getenv("SEA_HEADER_CACHE_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "SEA_HEADER split fallback start=%d len=%d\n", start, len(source))
	}
	return "", "", false
}
