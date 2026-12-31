package sea

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
)

// Cached debug-trace flags. os.Getenv takes a process-wide RWMutex on every
// call; the SEADBG/SEADEBUG checks sat in per-expression hot paths
// (memberArrayInfo runs per member access) and showed up in CPU profiles, so
// they are read once at startup. Debug tracing is process-scoped anyway.
var (
	envSeaDbg     = os.Getenv("SEADBG") != ""
	envSeaDebug   = os.Getenv("SEADEBUG") != ""
	envSeaParse   = os.Getenv("SEAPARSE") != ""
	envSeaPP      = os.Getenv("SEAPP") != ""
	envSeaPPTrace = os.Getenv("SEA_PPTRACE") != ""
)

type CompilerPipeline struct {
	source     string
	sourceFile string // main input path (for relative #include resolution)
	outputFile string // -o target (used by the single-pass path, which links inside Compile)
	ast        *ASTNode
	ir         []*IRInstruction
	assembly   string

	preprocessor *Preprocessor
	parser       *Parser
	selector     *InstructionSelector
	allocator    *RegisterAllocator
	usedRegs     []int
	emitter      *CodeEmitter

	options CompilerOptions

	// Incremental .c cache state.
	cacheHit bool
	cExeKey  string
	// headerCachePrefilled is set by the build-time PCH prefill mode, which
	// exits after writing shared header state without compiling a program.
	headerCachePrefilled bool
}

type CompilerOptions struct {
	// SourceFile is the virtual path used to resolve relative #include
	// directives. Library callers pass a path even when source is a string.
	SourceFile        string
	OptimizationLevel int
	DebugInfo         bool
	Verbose           bool
	UseLinearScan     bool
	UseNativeBackend  bool
	NoPreprocess      bool     // Skip preprocessing
	LibraryFlags      []string // Additional library flags like -lc, -lraylib
	IncludePaths      []string // Additional #include search paths (-I)
	Defines           []string // -D defines (name or name=value), applied to the preprocessor
	// UseFastAsm selects the built-in in-process assembler (fastasm.go),
	// which writes an ELF .o directly instead of shelling out to GNU as.
	// Default on (tcc-style: no external assembler dependency); falls back
	// to GNU as automatically if in-process assembly fails. Disable with
	// -fno-fast-asm. Optimization passes, when they exist, are gated behind
	// OptimizationLevel > 0; level 0 is always the lean non-optimizing path.
	UseFastAsm bool
	// NoParallelSelect disables parallel instruction selection (one worker
	// per function) and uses the sequential fallback instead. Disable with
	// -fno-parallel-select. Default off (parallel selection is on).
	NoParallelSelect bool
	// NoParallelEmit disables parallel code emission (one worker per
	// function) and uses the sequential fallback instead. Disable with
	// -fno-parallel-emit. Default off (parallel emission is on).
	NoParallelEmit bool
	// SinglePass selects the experimental single-pass backend (spass.go):
	// AST -> machine code directly, no IR, no register-allocation pass,
	// no assembly text. TCC-style spill discipline at -O0; -O1 enables
	// short jumps. Default off; enable with -single-pass.
	SinglePass bool
	// TokenPass selects the experimental token-stream backend (tokenpass.go):
	// Preprocessor -> Lexer -> machine code directly, WITHOUT building an AST.
	// Narrow subset only; unsupported constructs fall back to the single-pass
	// AST backend. Default off; enable with -token-pass.
	TokenPass bool
	// Incremental caches the linked executable of an unchanged preprocessed
	// .c TU (see c_cache.go). Opt in with -incremental. .ahoy builds use the
	// richer manifest cache in ahoy_cache.go instead.
	Incremental bool
	// NoDefaultRaylib suppresses the historical "-lraylib unless the caller
	// supplied one" default. Pure-C/native-Ahoy links set it so they do not
	// depend on raylib being installed.
	NoDefaultRaylib bool
	// AsmOnly suppresses linking inside the single-pass/token-pass backends
	// (they still write the object, which the caller dumps as assembly).
	// Without it, -S paid the full CRT discovery + ld cost and then threw
	// the linked executable away.
	AsmOnly bool
}

func NewCompilerPipeline(source string, options CompilerOptions) *CompilerPipeline {
	return &CompilerPipeline{
		source:     source,
		sourceFile: options.SourceFile,
		options:    options,
	}
}

// initPreprocessor configures the shared preprocessor state for both the
// string and token pipelines.
func (cp *CompilerPipeline) initPreprocessor() {
	// Always construct the preprocessor: even with preprocessed input it
	// seeds builtin typedefs and function signatures (e.g.
	// __errno_location) that the parser/codegen rely on.
	cp.preprocessor = NewPreprocessor()
	for _, inc := range cp.options.IncludePaths {
		cp.preprocessor.AddIncludePath(inc)
	}
	for _, def := range cp.options.Defines {
		name, value := def, "1"
		if eq := strings.IndexByte(def, '='); eq >= 0 {
			name, value = def[:eq], def[eq+1:]
		}
		cp.preprocessor.Define(name, value)
	}
	if cp.sourceFile != "" {
		cp.preprocessor.AddIncludePath(filepath.Dir(cp.sourceFile))
	}
}

// runPreprocessor runs phase 0 and returns the preprocessed source.
// Shared by the default pipeline and the single-pass backend.
func (cp *CompilerPipeline) runPreprocessor() (string, error) {
	preprocessedSource := cp.source
	cp.initPreprocessor()

	if !cp.options.NoPreprocess {
		if cp.options.Verbose {
			fmt.Println("\n[0/5] Preprocessing...")
		}
		start := time.Now()

		var err error
		ppFile := cp.sourceFile
		if ppFile == "" {
			ppFile = "main.c"
		}
		progressSet(ppFile, 1, "preprocess")
		preprocessedSource, err = cp.preprocessor.processFast(cp.source)
		if os.Getenv("SEA_PHASE_TIMING") != "" {
			fmt.Fprintf(os.Stderr, "SEA_PHASE preprocess=%v\n", time.Since(start))
		}
		if err != nil {
			return "", fmt.Errorf("preprocessing error: %w", err)
		}
		// The stdio stream globals live in the skipped <stdio.h>. Synthetic
		// AST declarations are added after parsing so we do not copy the
		// entire multi-MB preprocessed buffer just to prepend three lines.
		// Save preprocessed output for debugging (verbose only) or when the
		// caller asks for a persistent preprocessed-input cache via SEA_PP_OUT.
		if ppOut := os.Getenv("SEA_PP_OUT"); ppOut != "" {
			os.WriteFile(ppOut, []byte(preprocessedSource), 0644)
		} else if cp.options.Verbose {
			os.WriteFile("/tmp/preprocessed.c", []byte(preprocessedSource), 0644)
		}
		if os.Getenv("SEA_PPONLY") != "" {
			// Debug fast path: stop after preprocessing.
			return "", nil
		}

		if cp.options.Verbose {
			fmt.Printf("  Completed in %v\n", time.Since(start))
		}
	}
	return preprocessedSource, nil
}

// runParser runs phase 1 (builds cp.ast from source text) and drops the
// token stream so parse-phase memory can be reclaimed. Shared by both
// backends.
func (cp *CompilerPipeline) runParser(preprocessedSource string) error {
	if cp.options.Verbose {
		fmt.Println("\n[1/5] Parsing...")
	}
	start := time.Now()
	parseFile := cp.sourceFile
	if parseFile == "" {
		parseFile = "main.c"
	}
	progressSet(parseFile, 1, "lex")
	cp.parser = NewParser(preprocessedSource)
	if os.Getenv("SEA_PHASE_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "SEA_PHASE parse_lex=%v\n", time.Since(start))
	}
	return cp.parsePreparedTokens(cp.parser.tokens, len(preprocessedSource))
}

func (cp *CompilerPipeline) parsePreparedTokens(tokens []Token, sourceSize int) error {
	parseFile := cp.sourceFile
	if parseFile == "" {
		parseFile = "main.c"
	}
	progressSet(parseFile, 1, "parse")
	parseStart := time.Now()
	var err error
	cp.ast, err = cp.parser.Parse()
	if os.Getenv("SEA_PHASE_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "SEA_PHASE parse_ast=%v\n", time.Since(parseStart))
	}
	if err != nil {
		return fmt.Errorf("parse error: %w", err)
	}
	// <stdio.h> is deliberately skipped; add its stream globals as extern
	// declarations without a full-source string concatenation.
	for _, name := range []string{"stderr", "stdout", "stdin"} {
		cp.ast.Children = append(cp.ast.Children, &ASTNode{
			Type: NodeVarDecl, VarName: name, DataType: "extern FILE*",
			ASTVarMeta: &ASTVarMeta{IsGlobal: true},
		})
	}
	// The token stream is dead once the AST exists; drop it (and the
	// source text) so the parse-phase memory can be reclaimed. Skip the
	// forced collection on small TUs: it only exists to cap peak RSS on
	// multi-MB inputs and costs more wall time than it saves at 300KB.
	cp.parser.tokens = nil
	cp.parser.compiler = nil
	cp.source = ""
	if sourceSize >= 1<<20 && os.Getenv("SEA_NO_FORCE_GC") == "" {
		runtime.GC()
	}
	return nil
}

// symbolTables merges parser + preprocessor tables for codegen. Shared by
// the default pipeline (fills the selector) and the single-pass backend.
func (cp *CompilerPipeline) symbolTables() (map[string]*StructDef, map[string]string, map[string]int, map[string]*FunctionSignature) {
	structs := cp.parser.structs
	typedefs := cp.parser.typedefs
	enums := cp.parser.enums
	if structs == nil {
		structs = make(map[string]*StructDef)
	}

	// Also add structs from headers (preprocessor)
	if cp.preprocessor != nil {
		for structName, structDef := range cp.preprocessor.structMap {
			// Only add if not already defined in source
			if _, exists := structs[structName]; !exists {
				// Convert from preprocessor StructDef to parser StructDef
				members := []StructMember{}
				for _, m := range structDef.Members {
					members = append(members, StructMember{
						Name:   m.Name,
						Type:   m.Type,
						Offset: m.Offset,
						Size:   m.Size,
					})
				}
				structs[structName] = &StructDef{
					Name:    structDef.Name,
					Members: members,
					Size:    structDef.Size,
				}
			}
		}
	}

	// Extract function signatures from parsed AST
	funcs := make(map[string]*FunctionSignature)
	for _, child := range cp.ast.Children {
		if child.Type == NodeFunction {
			funcs[child.Name] = &FunctionSignature{
				ReturnType: child.ReturnType,
				ParamTypes: child.ParamTypes,
			}
		}
	}

	// Also add function signatures from headers (preprocessor)
	if cp.preprocessor != nil {
		for funcName, funcSig := range cp.preprocessor.functionSigs {
			// Only add if not already defined in source
			if _, exists := funcs[funcName]; !exists {
				funcs[funcName] = funcSig
			}
		}
	}
	// Synthesize StructDefs for compound literals whose type was declared in
	// a skipped header (e.g. ahoy multi-return `{int ret0; int ret1;}` types).
	// The parser recorded only compound-literal roots, avoiding a full-AST
	// walk on every large unity build.
	for _, compound := range cp.parser.multiRetCompounds {
		synthCompoundStructs(compound, structs, typedefs, funcs)
	}
	return structs, typedefs, enums, funcs
}

// synthCompoundStructs builds a StructDef for any NodeCompoundLiteral whose
// type name is undefined, inferring each field's size from its initializer
// value (function-call return type, float/int literal, etc.).
func synthCompoundStructs(ast *ASTNode, structs map[string]*StructDef, typedefs map[string]string, funcs map[string]*FunctionSignature) {
	if ast == nil {
		return
	}
	if ast.Type == NodeCompoundLiteral && ast.ASTVarMeta != nil {
		name := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(ast.DataType, "struct "), "union "))
		// Only synthesize the ahoy-generated multi-return structs: names ending
		// in _return with designated fields all matching retN.
		isMultiRet := strings.HasSuffix(name, "_return")
		if isMultiRet {
			for _, f := range ast.InitFields {
				if !strings.HasPrefix(strings.TrimSpace(f), "ret") {
					isMultiRet = false
					break
				}
			}
		}
		if isMultiRet && name != "" && name != "struct" && name != "union" {
			if _, ok := structs[name]; !ok && len(ast.InitFields) > 0 {
				def := &StructDef{Name: name}
				off := 0
				for i, fname := range ast.InitFields {
					sz := 8
					fname = strings.TrimSpace(fname)
					if i < len(ast.Children) {
						sz = inferFieldSize(ast.Children[i], funcs)
					}
					// align to min(sz,8)
					al := sz
					if al > 8 {
						al = 8
					}
					if al < 1 {
						al = 1
					}
					off = (off + al - 1) &^ (al - 1)
					ft := "int"
					if sz == 8 {
						ft = "double"
					}
					def.Members = append(def.Members, StructMember{Name: fname, Type: ft, Offset: off, Size: sz})
					off += sz
				}
				def.Size = (off + 7) &^ 7
				structs[name] = def
				typedefs[name] = "struct " + name
			}
		}
	}
	for _, c := range ast.Children {
		synthCompoundStructs(c, structs, typedefs, funcs)
	}
}

// inferFieldSize guesses the byte size of a compound-literal field initializer.
func inferFieldSize(n *ASTNode, funcs map[string]*FunctionSignature) int {
	if n == nil {
		return 8
	}
	switch n.Type {
	case NodeCall:
		if n.Name != "" {
			if sig := funcs[n.Name]; sig != nil && sig.ReturnType != "" {
				return ctypeSizeSpelling(sig.ReturnType)
			}
		}
	case NodeNumber:
		if strings.ContainsAny(n.Value, ".eE") {
			return 8
		}
		return 4
	case NodeString:
		return 8
	}
	return 8
}

func ctypeSizeSpelling(s string) int {
	s = strings.TrimSpace(s)
	switch s {
	case "char", "unsigned char", "signed char", "_Bool", "bool":
		return 1
	case "short", "unsigned short":
		return 2
	case "float", "int", "unsigned", "unsigned int", "enum":
		return 4
	case "":
		return 8
	}
	return 8 // pointers and 64-bit types
}

// definedFuncSet returns the set of function names with bodies in the TU
// (single linear pass over top-level nodes).
func definedFuncSet(ast *ASTNode) map[string]bool {
	m := make(map[string]bool)
	for _, child := range ast.Children {
		if child.Type == NodeFunction && child.Name != "" && len(child.Children) > 0 {
			m[child.Name] = true
		}
	}
	return m
}

// compilePreparedObject runs symbol synthesis and direct codegen on an
// already-preprocessed/parsed AST. Shared by the normal single-pass path and
// the in-process multi-TU driver.
func (cp *CompilerPipeline) compilePreparedObject() (*ObjectFile, *SPass, error) {
	if cp.options.Verbose {
		fmt.Println("\n[2/3] Single-pass codegen...")
	}
	progressPhase("codegen")
	start := time.Now()
	structs, typedefs, enums, funcs := cp.symbolTables()
	sp := NewSPass(structs, typedefs, enums, funcs, nil, cp.options.OptimizationLevel)
	if cp.parser != nil {
		sp.digestStructs = cp.parser.sigStructs
		sp.digestTypedefs = cp.parser.sigTypedefs
		sp.digestEnums = cp.parser.sigEnums
		sp.sigDigest = cp.parser.sigDigest
	}
	genStart := time.Now()
	if err := sp.genTU(cp.ast); err != nil {
		return nil, sp, fmt.Errorf("single-pass error: %w", err)
	}
	if os.Getenv("SEA_PHASE_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "SEA_PHASE genTU=%v\n", time.Since(genStart))
	}
	finishStart := time.Now()
	obj := sp.finish()
	if os.Getenv("SEA_PHASE_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "SEA_PHASE finish=%v\n", time.Since(finishStart))
	}
	if cp.options.Verbose {
		fmt.Printf("  Generated %d text + %d rodata bytes\n", len(obj.Text), len(obj.Rodata))
		fmt.Printf("  Completed in %v\n", time.Since(start))
	}
	return obj, sp, nil
}

// compileSinglePass runs the experimental single-pass backend: preprocess
// -> parse -> spass direct codegen -> object -> link.
func (cp *CompilerPipeline) compileSinglePass() error {
	// Header-cache builds compile program bodies anew; function-code caching
	// would need a different TU digest. Disable it before parsing either the
	// cached header or the body, then restore it for the normal path/caller.
	oldFnCache, hadFnCache := os.LookupEnv("SEA_FNCACHE")
	_ = os.Setenv("SEA_FNCACHE", "0")
	prepared, err := cp.tryPrecompiledHeader()
	if err != nil {
		if hadFnCache {
			_ = os.Setenv("SEA_FNCACHE", oldFnCache)
		} else {
			_ = os.Unsetenv("SEA_FNCACHE")
		}
		return err
	}
	if prepared {
		defer func() {
			if hadFnCache {
				_ = os.Setenv("SEA_FNCACHE", oldFnCache)
			} else {
				_ = os.Unsetenv("SEA_FNCACHE")
			}
		}()
		if cp.headerCachePrefilled {
			return nil
		}
	} else {
		if hadFnCache {
			_ = os.Setenv("SEA_FNCACHE", oldFnCache)
		} else {
			_ = os.Unsetenv("SEA_FNCACHE")
		}
		preprocessedSource, err := cp.runPreprocessor()
		if err != nil {
			return err
		}
		if os.Getenv("SEA_PPONLY") != "" {
			return nil
		}
		if cp.tryCachedCExecutable(preprocessedSource, "spass") {
			return nil
		}
		if err := cp.runParser(preprocessedSource); err != nil {
			return err
		}
	}
	start := time.Now()
	obj, sp, err := cp.compilePreparedObject()
	if err != nil {
		return err
	}
	defer sp.startFnCacheWrite()()
	if cp.options.Verbose {
		fmt.Printf("  Generated %d text + %d rodata bytes\n", len(obj.Text), len(obj.Rodata))
		fmt.Printf("  Completed in %v\n", time.Since(start))
	}
	if cp.options.Verbose {
		fmt.Println("\n[3/3] Assembly and Linking...")
	}
	start = time.Now()
	var f *os.File
	if kp := os.Getenv("SEA_KEEP_OBJ"); kp != "" {
		f, err = os.Create(kp)
	} else {
		f, err = os.CreateTemp("", "sea_spass_*.o")
	}
	if err != nil {
		return err
	}
	objFile := f.Name()
	f.Close()
	writeStart := time.Now()
	if err := obj.WriteELF(objFile); err != nil {
		os.Remove(objFile)
		return err
	}
	if os.Getenv("SEA_PHASE_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "SEA_PHASE writeELF=%v\n", time.Since(writeStart))
	}
	out := cp.singlePassOutput()
	if cp.options.AsmOnly {
		if os.Getenv("SEA_KEEP_OBJ") == "" {
			os.Remove(objFile)
		}
		return nil
	}
	linkStart := time.Now()
	err = cp.linkWithGCC([]string{"-no-pie", objFile, "-o", out}, out, start, objFile)
	if os.Getenv("SEA_PHASE_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "SEA_PHASE linkWithGCC=%v\n", time.Since(linkStart))
	}
	return err
}

// singlePassOutput resolves the -o target (mirrors runCompiler default).
func (cp *CompilerPipeline) singlePassOutput() string {
	if cp.outputFile != "" {
		return cp.outputFile
	}
	if out := os.Getenv("SEA_OUTPUT"); out != "" {
		return out
	}
	return "a.out"
}

// smallTU reports whether the TU is small enough that GC pressure and
// forced collections dominate wall time more than peak RSS does. For small
// TUs we raise the GC target and skip the forced collections that exist
// only to cap peak RSS on multi-MB inputs (they cost milliseconds on a
// 300KB TU for no benefit).
func smallTU(source string) bool { return len(source) < 1<<20 }

func (cp *CompilerPipeline) Compile() error {
	var err error

	// GC tuning: GOGC=100 collects on every 2x heap growth, which
	// saturated profiles at ~22% GC CPU (1.96M allocs for 300KB TU).
	// Higher targets defer collection; peak stays under the 3GB
	// SetMemoryLimit. Small TUs use 800 (peak ~1GB, no OOM risk);
	// large unity TUs use 400 (peak ~1.8GB; 800 pushes peak to ~2.5GB
	// and trips the limiter harder, actually slowing parse 416→769ms
	// in measurement). 400 halves GC CPU vs 100 without overshoot.
	// Large unity TUs have a very high allocation rate. GOGC=400 was the
	// old default; measured on the 15MB atoy editor unity, 800 cuts GC
	// CPU by ~5% of wall with the same peak RSS (the 3GB soft limit still
	// binds). SEA_GCPERCENT overrides for experiments.
	gcPercent := 800
	if len(cp.source) >= 1<<20 {
		// Large unity builds allocate a few hundred MB of short-lived AST
		// data. With the 3GiB soft limit still active, deferring cyclic GC
		// until the existing end-of-parse collection is consistently faster.
		gcPercent = -1
	}
	if v := os.Getenv("SEA_GCPERCENT"); v != "" {
		if strings.EqualFold(v, "off") {
			gcPercent = -1
		} else if n, err := strconv.Atoi(v); err == nil {
			gcPercent = n
		}
	}
	old := debug.SetGCPercent(gcPercent)
	defer debug.SetGCPercent(old)

	if cp.options.Verbose {
		fmt.Println("=== Compilation Pipeline ===")
	}

	if cp.options.TokenPass {
		// Try the token-stream backend. It deliberately supports a narrow
		// subset; on errTokenUnsupported we fall back to the full AST
		// single-pass backend so no working program regresses.
		terr := compileTokenPass(cp)
		if terr == nil {
			if os.Getenv("SEA_TOKENDBG") != "" {
				fmt.Fprintln(os.Stderr, "token-pass: used token backend")
			}
			return nil
		}
		if !errors.Is(terr, errTokenUnsupported) {
			return terr
		}
		if os.Getenv("SEA_TOKENDBG") != "" {
			fmt.Fprintf(os.Stderr, "token-pass: fell back to AST backend: %v\n", terr)
		}
		// Fall back to the full AST single-pass backend. runPreprocessor is
		// idempotent and the token pass never cleared cp.source, so the AST
		// path can re-run preprocessing from the original source text.
		return cp.compileSinglePass()
	}
	if cp.options.SinglePass {
		return cp.compileSinglePass()
	}

	// Phase 0: Preprocessing (if not disabled)
	preprocessedSource, err := cp.runPreprocessor()
	if err != nil {
		return err
	}
	if os.Getenv("SEA_PPONLY") != "" {
		// Debug fast path: stop after preprocessing.
		return nil
	}
	// Incremental: unchanged preprocessed TU => reuse the linked binary.
	if cp.tryCachedCExecutable(preprocessedSource, "default") {
		return nil
	}

	// Phase 1: Parsing
	if err := cp.runParser(preprocessedSource); err != nil {
		return err
	}

	// Phase 2: Instruction Selection
	if cp.options.Verbose {
		fmt.Println("\n[2/5] Instruction Selection...")
	}
	progressPhase("codegen")
	start := time.Now()

	cp.selector = NewInstructionSelector()
	structs, typedefs, enums, funcs := cp.symbolTables()
	cp.selector.structs = structs   // Pass struct definitions FROM PARSER
	cp.selector.typedefs = typedefs // Pass typedef aliases FROM PARSER
	cp.selector.enums = enums       // Pass enum constants FROM PARSER
	cp.selector.functions = funcs
	// funcDefined must be COMPLETE before any body is selected: calls
	// check it to decide extern-vs-sea ABI (isExtern/extFloatRet), so a
	// forward reference (call before the definition is visited) would
	// miscompile if the set only grew in visit order. The selector's own
	// recording covers the parallel pre-pass, but sequential selection
	// visits bodies in order — seed the full set here in one O(toplevel)
	// pass (the old O(#funcs x #toplevel) scan was correct but slow).
	cp.selector.funcDefined = definedFuncSet(cp.ast)

	if cp.options.NoParallelSelect {
		err = cp.selector.SelectInstructions(cp.ast)
	} else {
		err = cp.selector.SelectInstructionsParallel(cp.ast)
	}
	if err != nil {
		return fmt.Errorf("instruction selection error: %w", err)
	}
	cp.ir = cp.selector.instructions

	if cp.options.Verbose {
		fmt.Printf("  Generated %d IR instructions\n", len(cp.ir))
		fmt.Printf("  Completed in %v\n", time.Since(start))
	}

	// The AST is no longer needed: only the global initializer nodes
	// (referenced by sym.Init) survive, so dropping the tree lets the
	// bulk of the parse-phase memory be reclaimed before code emission.
	// Skip the collection on small IR (56k for a 300KB TU): same rationale
	// as the parse-phase gate above.
	cp.ast = nil
	if len(cp.ir) >= 150000 {
		runtime.GC()
	}
	// Phase 3: Register Allocation
	if cp.options.Verbose {
		fmt.Println("\n[3/5] Register Allocation...")
	}
	start = time.Now()

	// Linear scan register allocation (TCC-style: fast, simple, no
	// expensive graph coloring). Graph coloring was removed because
	// it caused O(V^2) hangs on large inputs and is unnecessary for
	// a non-optimizing compiler.
	lsAlloc := NewLinearScanAllocator(cp.ir)
	lsAlloc.PreSizeTemps(cp.selector.MaxTemp())
	err = lsAlloc.Allocate()
	if err != nil {
		return fmt.Errorf("register allocation error: %w", err)
	}
	cp.usedRegs = lsAlloc.GetUsedRegisters()
	if cp.options.Verbose {
		fmt.Printf("  Used %d registers\n", len(cp.usedRegs))
	}

	if cp.options.Verbose {
		fmt.Printf("  Completed in %v\n", time.Since(start))
	}

	// Phase 4: Code Emission
	if cp.options.Verbose {
		fmt.Println("\n[4/5] Code Emission...")
	}
	start = time.Now()

	cp.emitter = NewCodeEmitter(cp.ir, cp.selector.stringLits, cp.selector.globalVars, cp.selector.structs, cp.selector.funcIsLocal)
	cp.emitter.usedRegisters = cp.usedRegs
	if cp.options.NoParallelEmit {
		cp.assembly = cp.emitter.Emit()
	} else {
		cp.assembly = cp.emitter.EmitParallel()
	}

	if cp.options.Verbose {
		fmt.Printf("  Generated %d lines of assembly\n", countLines(cp.assembly))
		fmt.Printf("  Completed in %v\n", time.Since(start))
	}

	return nil
}

func (cp *CompilerPipeline) GetAssembly() string {
	return cp.assembly
}

// assembleFast assembles cp.assembly in-process (no GNU as subprocess) and
// writes an ELF relocatable object, returning its path. Any error triggers
// the caller's fallback to the GNU as path. Uses a unique temp file so
// concurrent compiler invocations never collide.
func (cp *CompilerPipeline) assembleFast() (string, error) {
	obj, err := AssembleObject(cp.assembly)
	if err != nil {
		return "", err
	}
	// The assembly text (tens of MB) is dead after this: release it before
	// the fork/exec of the linker to keep peak RSS down.
	cp.assembly = ""
	f, err := os.CreateTemp("", "sea_output_*.o")
	if err != nil {
		return "", err
	}
	objFile := f.Name()
	f.Close()
	if err := obj.WriteELF(objFile); err != nil {
		os.Remove(objFile)
		return "", err
	}
	return objFile, nil
}

func (cp *CompilerPipeline) WriteAssembly(filename string) error {
	return os.WriteFile(filename, []byte(cp.assembly), 0644)
}

func (cp *CompilerPipeline) AssembleAndLink(outputBinary string) error {
	if cp.options.Verbose {
		fmt.Println("\n[5/5] Assembly and Linking...")
	}
	start := time.Now()

	// Assemble and link with GCC
	// Fast path (default): assemble the generated text in-process and hand
	// gcc an object file, skipping the 49MB assembly round-trip through GNU
	// as. Falls back to the .s + GNU as path on any error.
	inputFile := ""
	fastObj := "" // non-empty when inputFile is our temp .o (remove after link)
	if cp.options.UseFastAsm {
		fastStart := time.Now()
		if objFile, err := cp.assembleFast(); err == nil {
			inputFile, fastObj = objFile, objFile
			if cp.options.Verbose {
				fmt.Printf("  In-process assemble: %v (%s)\n", time.Since(fastStart), objFile)
			}
		} else if cp.options.Verbose {
			fmt.Printf("  fast assembler failed (%v), falling back to GNU as\n", err)
		}
	}
	if inputFile == "" {
		// Write assembly to temp file
		asmFile := "/tmp/compiler_output.s"
		err := cp.WriteAssembly(asmFile)
		if err != nil {
			return fmt.Errorf("failed to write assembly: %w", err)
		}
		inputFile = asmFile
	}
	gccArgs := []string{"-no-pie", inputFile, "-o", outputBinary}
	return cp.linkWithGCC(gccArgs, outputBinary, start, fastObj)
}

// findCRTFile locates a C runtime object (crt1.o, crti.o, crtn.o,
// libgcc.a) in the usual distro paths, or "" if not found.
func findCRTFile(name string) string {
	candidates := []string{
		filepath.Join("/usr/lib/x86_64-linux-gnu", name),
		filepath.Join("/usr/lib", name),
		filepath.Join("/lib/x86_64-linux-gnu", name),
		filepath.Join("/usr/lib64", name),
		filepath.Join("/usr/lib/x86_64-linux-gnu", name),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	if name == "libgcc.a" {
		// Prefer the native toolchain's libgcc. The old code globbed
		// /usr/lib/gcc/*/*/libgcc.a here, which walks every cross-compiler
		// triple on every link (48 getdents on this machine, ~7ms).
		if p := findGCCRTFile("libgcc.a"); p != "" {
			return p
		}
		// Cross-only fallback: keep the old behaviour, but only when the
		// native triple has no libgcc.a.
		matches, _ := filepath.Glob("/usr/lib/gcc/*/*/libgcc.a")
		if len(matches) > 0 {
			return matches[0]
		}
	}
	return ""
}

// gccRuntimeDirs lists /usr/lib/gcc/<native-triple>/<version> directories,
// highest version first. Resolved once per process: findGCCRTFile used to
// run a fresh filepath.Glob for every crtbegin/crtend/libgcc lookup.
var (
	gccRTOnce sync.Once
	gccRTDirs []string
)

func nativeTriple() string {
	switch runtime.GOARCH {
	case "arm64":
		return "aarch64-linux-gnu"
	case "arm":
		return "arm-linux-gnueabihf"
	case "386":
		return "i686-linux-gnu"
	}
	return "x86_64-linux-gnu"
}

func gccRuntimeDirs() []string {
	gccRTOnce.Do(func() {
		base := filepath.Join("/usr/lib/gcc", nativeTriple())
		entries, err := os.ReadDir(base)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				gccRTDirs = append(gccRTDirs, filepath.Join(base, e.Name()))
			}
		}
		sort.Sort(sort.Reverse(sort.StringSlice(gccRTDirs)))
	})
	return gccRTDirs
}

// findGCCRTFile locates a GCC runtime object (crtbegin.o / crtend.o) from
// the native x86-64 toolchain. Unlike findCRTFile, these live only under
// /usr/lib/gcc/<triple>/<version>/ (glibc's crt1/crti/crtn live in the
// multiarch dir). Returns "" when not found, in which case ldDirect
// simply omits them (crt1-only linking still works for most TUs).
func findGCCRTFile(name string) string {
	// Prefer the highest version directory that has the file (matches
	// gcc's own selection closely enough; crtbegin/crtend are identical
	// across the versions we ship).
	for _, dir := range gccRuntimeDirs() {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// ldDirect links objFile to outputBinary via ld(1) directly (skipping the
// gcc driver + collect2). It reports handled=false when conditions don't
// allow it (non-Linux, -Wl passthroughs, missing CRT/ld), in which case
// the caller falls back to gcc linking. Any ld failure also falls back.
func (cp *CompilerPipeline) ldDirect(objFile, outputBinary string) bool {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return false
	}
	for _, f := range cp.options.LibraryFlags {
		if strings.HasPrefix(f, "-Wl,") {
			return false // passthrough translation is risky
		}
	}
	// Prefer ld.gold: ~12ms faster than GNU ld on the raylib link
	// (16ms vs 28ms measured), which is the whole link step.
	// Exception: gold materializes a common stdout/stdin/stderr symbol
	// as a defined NULL slot (GNU ld leaves it UND so libc's definition
	// wins), silently breaking printf. Our objects declare the streams
	// extern (UND), but guard anyway so a hand-written TU that defines
	// them still links correctly.
	ldBin := ""
	commonStdio := false
	// The common-stdio guard protects the separate fastasm path. Single-pass
	// emits its own ELF object and does not produce SHN_COMMON stream symbols;
	// re-reading/parsing the ~17MB object here only delays lld.
	if !cp.options.SinglePass {
		commonStdio = ObjHasCommonStdio(objFile)
	}
	// SEA_LD overrides for experiments; lld is ~20ms faster than gold on
	// the atoy editor link. lld's default library search omits the distro
	// multiarch dirs, so the generic -L flags below are added for it.
	if want := os.Getenv("SEA_LD"); want != "" {
		if p, err := exec.LookPath(want); err == nil {
			ldBin = p
		}
	}
	useLLD := strings.Contains(filepath.Base(ldBin), "lld")
	if ldBin == "" && !commonStdio {
		for _, name := range []string{"ld.lld", "ld.lld-18"} {
			if p, err := exec.LookPath(name); err == nil {
				ldBin = p
				useLLD = true
				break
			}
		}
	}
	if ldBin == "" {
		if gold, gerr := exec.LookPath("ld.gold"); gerr == nil {
			ldBin = gold
			if commonStdio {
				if ldPath, lerr := exec.LookPath("ld"); lerr == nil {
					ldBin = ldPath
				}
			}
		}
	}
	if ldBin == "" {
		if ldPath, lerr := exec.LookPath("ld"); lerr == nil {
			ldBin = ldPath
		} else {
			return false
		}
	}
	crt1 := findCRTFile("crt1.o")
	crti := findCRTFile("crti.o")
	crtn := findCRTFile("crtn.o")
	crtbegin := findGCCRTFile("crtbegin.o")
	crtend := findGCCRTFile("crtend.o")
	dynlinker := "/lib64/ld-linux-x86-64.so.2"
	if _, err := os.Stat(dynlinker); err != nil {
		return false
	}
	if crt1 == "" || crti == "" || crtn == "" {
		return false
	}
	// gcc's collect2 link order is: crt1 crti crtbegin <objs> <libs>
	// crtend crtn. crtbegin.o defines the hidden `__dso_handle` that
	// libstdc++/box2d/box3d objects reference; without it ld.gold fails
	// with "hidden symbol `__dso_handle' is not defined locally" and we
	// fall back to the much slower gcc driver (~200ms extra on atoy).
	args := []string{
		"-m", "elf_x86_64", "--hash-style=gnu", "--as-needed",
		"-dynamic-linker", dynlinker, "-no-pie", "-z", "relro",
	}
	if useLLD {
		// Four linker threads measured fastest for Atoy's archive set on
		// the 12-core host; lld's higher defaults add scheduling overhead.
		threads := runtime.GOMAXPROCS(0)
		if threads > 4 {
			threads = 4
		}
		if threads > 0 {
			args = append(args, "--threads="+strconv.Itoa(threads))
		}
		// lld doesn't inherit gcc's built-in -L paths; libc/m/libgcc
		// would otherwise be "library not found".
		seen := map[string]bool{}
		for _, p := range []string{filepath.Dir(crt1), filepath.Dir(crtbegin), "/usr/lib/x86_64-linux-gnu", "/lib/x86_64-linux-gnu"} {
			if p != "" && p != "." && !seen[p] {
				seen[p] = true
				args = append(args, "-L"+p)
			}
		}
	}
	args = append(args, "-o", outputBinary, crt1, crti)
	if crtbegin != "" {
		args = append(args, crtbegin)
	}
	args = append(args, objFile)
	args = append(args, "--unresolved-symbols=ignore-all")
	hasRaylibLib := false
	for _, f := range cp.options.LibraryFlags {
		if strings.Contains(f, "raylib") {
			hasRaylibLib = true
			break
		}
	}
	if !hasRaylibLib && !cp.options.NoDefaultRaylib {
		args = append(args, "-L/home/lee/Documents/clibs/raylib/src", "-lraylib")
	}
	args = append(args, "-lm", "-lpthread", "-ldl", "-lrt")
	args = append(args, cp.options.LibraryFlags...)
	if crtend != "" {
		args = append(args, crtend)
	}
	args = append(args, crtn)
	// gcc's collect2 appends these after our libs (link order matters
	// for archives). -lc provides __libc_start_main/malloc/... (crt1
	// needs it: without it all dynamic refs resolve to 0). libgcc
	// needs its explicit path (ld's default search omits the gcc dirs).
	libgcc := findCRTFile("libgcc.a")
	if libgcc == "" {
		return false
	}
	args = append(args, "-lgcc", "-lc")
	// Replace -lgcc with the archive path when found (ld's search
	// rarely includes the gcc lib dir).
	for i, a := range args {
		if a == "-lgcc" {
			args[i] = libgcc
		}
	}
	linkStart := time.Now()
	cmd := exec.Command(ldBin, args...)
	var linkOutBuf strings.Builder
	cmd.Stdout = &linkOutBuf
	cmd.Stderr = &linkOutBuf
	err := cmd.Start()
	if err == nil {
		err = cmd.Wait()
	}
	out := []byte(linkOutBuf.String())
	if cp.options.Verbose {
		fmt.Printf("  ld-direct %s took %v\n", filepath.Base(ldBin), time.Since(linkStart))
	}
	if err != nil {
		if cp.options.Verbose {
			fmt.Printf("  ld-direct failed (%s), falling back to gcc\n", strings.TrimSpace(string(out)))
		}
		os.Remove(outputBinary)
		return false
	}
	if fi, err := os.Stat(outputBinary); err != nil || fi.Mode()&0111 == 0 {
		os.Remove(outputBinary)
		return false
	}
	if cp.options.Verbose {
		fmt.Printf("  ld-direct link: %s\n", outputBinary)
	}
	return true
}

// linkWithGCC runs the gcc link step shared by AssembleAndLink and the
// single-pass backend. fastObj names a temp .o to remove on success (or ""
// to keep everything). The ld-direct fast path (no gcc driver) handles
// the common case; everything else falls back to gcc.
func (cp *CompilerPipeline) linkWithGCC(gccArgs []string, outputBinary string, start time.Time, fastObj string) error {
	// Fast path: ld(1) directly (saves the gcc driver + collect2).
	// Falls back to gcc on any problem.
	if fastObj != "" && cp.ldDirect(fastObj, outputBinary) {
		if os.Getenv("SEA_KEEP_OBJ") == "" {
			os.Remove(fastObj)
		}
		if cp.options.Verbose {
			fmt.Printf("  Output: %s\n", outputBinary)
			fmt.Printf("  Completed in %v\n", time.Since(start))
		}
		return nil
	}
	// tcc philosophy: undefined symbols are a link-time non-event (they
	// only matter if actually called at runtime; tcc binaries resolve
	// lazily too). Atoy's box2d/box3d archives reference assert hooks
	// the app never defines, and tcc links them fine.
	gccArgs = append(gccArgs, "-Wl,--unresolved-symbols=ignore-all")

	// Add Raylib library flags. The default clibs/raylib is only used
	// when the caller did not supply their own raylib archive (e.g. atoy
	// passes ../ahoy/repos/raylib/src/libraylib.a, whose rmodels.o differs
	// from the stale clibs one and avoids its strict face-count assert).
	hasRaylibLib := false
	for _, f := range cp.options.LibraryFlags {
		if strings.Contains(f, "raylib") {
			hasRaylibLib = true
			break
		}
	}
	if !hasRaylibLib && !cp.options.NoDefaultRaylib {
		gccArgs = append(gccArgs,
			"-L/home/lee/Documents/clibs/raylib/src",
			"-lraylib",
		)
	}
	gccArgs = append(gccArgs, "-lm", "-lpthread", "-ldl", "-lrt")

	// Add any additional library flags from options
	if len(cp.options.LibraryFlags) > 0 {
		gccArgs = append(gccArgs, cp.options.LibraryFlags...)
	}

	cmd := exec.Command("gcc", gccArgs...)
	output, err := cmd.CombinedOutput()
	// The temp .o did its job: drop it on success (keep it next to the
	// failed-output .s dump when linking fails, for debugging).
	if fastObj != "" && err == nil {
		os.Remove(fastObj)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "GCC output: %s\n", output)
		return fmt.Errorf("assembly/linking failed: %w", err)
	}

	if cp.options.Verbose {
		fmt.Printf("  Output: %s\n", outputBinary)
		fmt.Printf("  Completed in %v\n", time.Since(start))
	}

	return nil
}

func (cp *CompilerPipeline) AssembleAndLinkNative(outputBinary string) error {
	if cp.options.Verbose {
		fmt.Println("\n[5/5] Native Assembly and Linking...")
	}
	start := time.Now()

	// Use already-generated assembly text
	asmText := cp.assembly

	if cp.options.Verbose {
		fmt.Printf("  Assembling %d bytes of code\n", len(asmText))
	}

	// Write assembly to temp file
	asmFile := "/tmp/native_output.s"
	err := os.WriteFile(asmFile, []byte(asmText), 0644)
	if err != nil {
		// Fall back to old method if file write fails
		return fmt.Errorf("failed to write assembly: %w", err)
	}

	// Use GCC to assemble and link with Raylib
	gccArgs := []string{
		"-no-pie",
		asmFile,
		"-o", outputBinary,
		"-L/home/lee/Documents/clibs/raylib/src",
		"-lraylib",
		"-lm",
		"-lpthread",
		"-ldl",
		"-lrt",
	}

	cmd := exec.Command("gcc", gccArgs...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "GCC output: %s\n", output)
		// Save assembly for debugging
		os.WriteFile("/tmp/failed_native.s", []byte(asmText), 0644)
		fmt.Fprintf(os.Stderr, "Assembly saved to: /tmp/failed_native.s\n")
		return fmt.Errorf("native assembly/linking failed: %w", err)
	}

	if cp.options.Verbose {
		fmt.Printf("  Output: %s\n", outputBinary)
		fi, _ := os.Stat(outputBinary)
		if fi != nil {
			fmt.Printf("  Size: %d bytes\n", fi.Size())
		}
		fmt.Printf("  Completed in %v\n", time.Since(start))
	}

	return nil
}

func countLines(s string) int {
	count := 0
	for _, c := range s {
		if c == '\n' {
			count++
		}
	}
	return count
}

// CLI entry point
func runCompiler() {
	// Optional CPU profile for speed work: SEA_CPUPROFILE=/tmp/sea.prof.
	if profilePath := os.Getenv("SEA_CPUPROFILE"); profilePath != "" {
		f, err := os.Create(profilePath)
		if err == nil {
			if perr := pprof.StartCPUProfile(f); perr == nil {
				defer func() {
					pprof.StopCPUProfile()
					f.Close()
				}()
			} else {
				f.Close()
			}
		}
	}
	if len(os.Args) < 2 {
		fmt.Println("Usage: ccompiler <source.c|source.ahoy> [options]")
		fmt.Println("\nOptions:")
		fmt.Println("  -run          Compile and run immediately")
		fmt.Println("  -v            Verbose output")
		fmt.Println("  -O<level>     Optimization level (0-3, default 0 = no optimizing passes)")
		fmt.Println("  -fno-fast-asm Disable the built-in assembler (fall back to GNU as)")
		fmt.Println("  -fno-parallel-select Disable parallel instruction selection (sequential fallback)")
		fmt.Println("  -fno-parallel-emit Disable parallel code emission (sequential fallback)")
		fmt.Println("  -single-pass      Experimental single-pass backend (AST straight to machine code)")
		fmt.Println("  -token-pass       Experimental token-stream backend (no AST; falls back to AST)")
		fmt.Println("  -incremental      Reuse unchanged .ahoy/.c builds (alias: -cache)")
		fmt.Println("  -no-incremental   Disable the incremental cache")
		fmt.Println("  -in-memory        Keep generated .ahoy C in memory (default for .ahoy)")
		fmt.Println("  -ahoy-legacy      Write the unity C to disk before compiling it")
		fmt.Println("  -native-ahoy      Experimental native subset (falls back to the C bridge)")
		fmt.Println("  -emit-ahoy-c <f>  Write the generated unity C to <f> and exit")
		fmt.Println("  -ahoy-arg <arg>   Forward <arg> to ahoy-bin (repeatable)")
		fmt.Println("  -single-tu        Force Ahoy single-translation-unit codegen")
		fmt.Println("  -fast             Disable Ahoy bounds checks (same as ahoy-bin -fast)")
		fmt.Println("  -no-ahoy-lint     Skip Ahoy semantic validation in this build")
		fmt.Println("  -o <file>     Output file (default: a.out)")
		fmt.Println("  -S            Output assembly only")
		fmt.Println("  -l<lib>       Link with library (e.g., -lc, -lraylib)")
		fmt.Println("  -linear-scan  Use linear scan register allocation")
		fmt.Println("  -native       Use built-in assembler/linker (faster!)")
		fmt.Println("\n.ahoy environment:")
		fmt.Println("  AHOY_BIN / AHOY_REAL_BIN   driver / real ahoy-bin (needed when AHOY_BIN=ccompiler)")
		fmt.Println("  AHOY_SEA_BACKEND           auto|spass|token|default")
		fmt.Println("  AHOY_SEA_NATIVE=1          enable the optional native Ahoy subset")
		fmt.Println("  AHOY_SEA_NOCACHE=1         disable the incremental cache")
		fmt.Println("  AHOY_SEA_CACHE_DIR=<dir>   relocate the cache")
		os.Exit(1)
	}

	// Accept both `ccompiler game.ahoy ...` and ahoy-bin's `-f game.ahoy`
	// spelling, so this binary can be used as AHOY_BIN for debug builds.
	sourceFile := os.Args[1]
	argStart := 2
	switch {
	case sourceFile == "-f":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "ccompiler: -f requires a source file")
			os.Exit(1)
		}
		sourceFile = os.Args[2]
		argStart = 3
	case strings.HasPrefix(sourceFile, "-f="):
		sourceFile = strings.TrimPrefix(sourceFile, "-f=")
	}
	isAhoyInput := strings.HasSuffix(strings.ToLower(sourceFile), ".ahoy")

	// Crash diagnostics: keep SEA_PROGRESS_FILE up to date with the C
	// header/line being processed so the wrapper can report it after a panic
	// or SIGSEGV. No-ops when the env var is unset.
	progressOpen(os.Getenv("SEA_PROGRESS_FILE"))
	progressSet(sourceFile, 0, "read-input")

	// Parse options
	options := CompilerOptions{
		OptimizationLevel: 0,
		DebugInfo:         false,
		Verbose:           false,
		UseLinearScan:     false,
		UseNativeBackend:  false,
		LibraryFlags:      []string{},
		UseFastAsm:        true,
	}

	runMode := false
	asmOnly := false
	noPreprocess := false
	outputFile := "a.out"

	// .ahoy bridge state (all ignored for .c inputs).
	incremental := false
	noAhoyCache := false
	ahoyLegacy := false
	nativeAhoy := os.Getenv("AHOY_SEA_NATIVE") != ""
	emitAhoyC := ""
	quietAhoy := false
	ahoyForward := []string{}

	for i := argStart; i < len(os.Args); i++ {
		arg := os.Args[i]
		switch {
		case arg == "-run" || arg == "-r":
			runMode = true
		case arg == "-v":
			options.Verbose = true
		case arg == "-quiet":
			quietAhoy = true
		case arg == "-release":
			if isAhoyInput {
				fmt.Fprintln(os.Stderr, "ccompiler: -release is not supported for .ahoy; use ahoy-bin -release (gcc -O3)")
				os.Exit(1)
			}
		case arg == "-show_leaks":
			if isAhoyInput {
				fmt.Fprintln(os.Stderr, "ccompiler: -show_leaks is not supported for .ahoy; use ahoy-bin -release -show_leaks (ASan)")
				os.Exit(1)
			}
		case arg == "-target":
			if isAhoyInput {
				fmt.Fprintln(os.Stderr, "ccompiler: -target is not supported for .ahoy; use ahoy-bin -target")
				os.Exit(1)
			}
			if i+1 < len(os.Args) {
				i++
			}
		case arg == "-hotreload" || arg == "-coldreload" || arg == "-format" || arg == "-lint":
			if isAhoyInput {
				fmt.Fprintf(os.Stderr, "ccompiler: %s is not supported for .ahoy; use ahoy-bin\n", arg)
				os.Exit(1)
			}
		case arg == "-S":
			asmOnly = true
		case arg == "-no-preprocess":
			// Input C is already preprocessed; skip phase 0 entirely.
			noPreprocess = true
		case arg == "-incremental" || arg == "-cache":
			incremental = true
		case arg == "-no-incremental":
			incremental = false
		case arg == "-in-memory":
			// Default for .ahoy; kept as an explicit spelling.
		case arg == "-ahoy-legacy":
			ahoyLegacy = true
		case arg == "-native-ahoy":
			nativeAhoy = true
		case arg == "-no-ahoy-cache":
			noAhoyCache = true
		case arg == "-ahoy-arg":
			if i+1 < len(os.Args) {
				ahoyForward = append(ahoyForward, os.Args[i+1])
				i++
			}
		case arg == "-single-tu":
			ahoyForward = append(ahoyForward, "-single-tu")
		case arg == "-fast":
			ahoyForward = append(ahoyForward, "-fast")
		case arg == "-no-ahoy-lint" || arg == "-no-semantics":
			ahoyForward = append(ahoyForward, "-no_semantics")
		case arg == "-fstring-legacy":
			ahoyForward = append(ahoyForward, "-fstring-legacy")
		case arg == "-no-arena-marks":
			ahoyForward = append(ahoyForward, "-arena-marks=false")
		case arg == "-arena-routing":
			if i+1 < len(os.Args) {
				ahoyForward = append(ahoyForward, "-arena-routing", os.Args[i+1])
				i++
			}
		case arg == "-emit-ahoy-c":
			if i+1 < len(os.Args) {
				emitAhoyC = os.Args[i+1]
				i++
			}
		case arg == "-linear-scan":
			options.UseLinearScan = true
		case arg == "-native":
			options.UseNativeBackend = true
		case arg == "-fno-fast-asm":
			// Opt out of the in-process assembler; use GNU as.
			options.UseFastAsm = false
		case arg == "-fno-parallel-select":
			// Opt out of parallel instruction selection; use the
			// sequential fallback.
			options.NoParallelSelect = true
		case arg == "-fno-parallel-emit":
			// Opt out of parallel code emission; use the sequential
			// fallback.
			options.NoParallelEmit = true
		case arg == "-no-default-raylib" || arg == "-no-raylib":
			options.NoDefaultRaylib = true
		case arg == "-single-pass":
			// Experimental TCC-style backend: AST straight to machine
			// code, no IR / regalloc / assembly text. -O0 spills at
			// every statement; -O1 enables short jumps.
			options.SinglePass = true
		case arg == "-token-pass":
			// Experimental token-stream backend: no AST. Falls back to
			// the AST single-pass backend on unsupported constructs.
			options.TokenPass = true
		case arg == "-o":
			if i+1 < len(os.Args) {
				outputFile = os.Args[i+1]
				i++
			}
		case strings.HasPrefix(arg, "-l"):
			// Library flag: -lc, -lraylib, etc.
			options.LibraryFlags = append(options.LibraryFlags, arg)
		case strings.HasPrefix(arg, "-L"):
			// Library search path: forward to the link.
			options.LibraryFlags = append(options.LibraryFlags, arg)
		case strings.HasSuffix(arg, ".a") || strings.HasSuffix(arg, ".o") || strings.HasSuffix(arg, ".so"):
			// Bare library/object paths: forward to the link (link
			// order puts them after our object, like gcc).
			options.LibraryFlags = append(options.LibraryFlags, arg)
		case strings.HasPrefix(arg, "-Wl,"):
			// Linker passthrough: forward verbatim (e.g.
			// -Wl,--unresolved-symbols=ignore-all).
			options.LibraryFlags = append(options.LibraryFlags, arg)
		case arg == "-I":
			if i+1 < len(os.Args) {
				options.IncludePaths = append(options.IncludePaths, os.Args[i+1])
				i++
			}
		case strings.HasPrefix(arg, "-I"):
			options.IncludePaths = append(options.IncludePaths, arg[2:])
		case arg == "-D":
			if i+1 < len(os.Args) {
				options.Defines = append(options.Defines, os.Args[i+1])
				i++
			}
		case strings.HasPrefix(arg, "-D"):
			// -DNAME or -DNAME=value (preprocessor define).
			options.Defines = append(options.Defines, arg[2:])
		case arg == "-O0":
			options.OptimizationLevel = 0
		case arg == "-O1":
			options.OptimizationLevel = 1
		case arg == "-O2":
			options.OptimizationLevel = 2
		case arg == "-O3":
			options.OptimizationLevel = 3
		}
	}

	startTime := time.Now()

	// .ahoy: run the Ahoy front-end, keep its C in memory, and feed it to
	// the normal sea pipeline. The old on-disk flow remains available with
	// -ahoy-legacy, and ahoy-bin -sea is untouched.
	if strings.EqualFold(filepath.Ext(sourceFile), ".ahoy") {
		err := runAhoyCompiler(ahoyRunConfig{
			Input:       sourceFile,
			Output:      outputFile,
			Run:         runMode,
			AsmOnly:     asmOnly,
			Verbose:     options.Verbose,
			LegacyDisk:  ahoyLegacy,
			NativeAhoy:  nativeAhoy,
			Quiet:       quietAhoy,
			Incremental: incremental,
			NoAhoyCache: noAhoyCache,
			EmitC:       emitAhoyC,
			ForwardArgs: ahoyForward,
			Options:     options,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// .c incremental cache is opt-in and pointless for assembly-only output.
	options.Incremental = incremental && !asmOnly
	options.AsmOnly = asmOnly
	options.NoPreprocess = noPreprocess

	// Read source file
	sourceBytes, err := os.ReadFile(sourceFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading file: %v\n", err)
		os.Exit(1)
	}
	// os.ReadFile's buffer is never mutated; keep it alive through the
	// compiler's source string instead of copying the whole unity file.
	source := unsafe.String(unsafe.SliceData(sourceBytes), len(sourceBytes))

	// Create compiler
	compiler := NewCompilerPipeline(source, options)
	compiler.sourceFile = sourceFile
	compiler.outputFile = outputFile

	// Compile
	err = compiler.Compile()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Compilation error: %v\n", err)
		os.Exit(1)
	}
	if compiler.headerCachePrefilled {
		fmt.Println("Sea precompiled header cache prefilled")
		return
	}
	if compiler.cacheHit {
		fmt.Printf("\n✓ Cached build reused: %s\n", outputFile)
	}

	compileTime := time.Since(startTime)

	if asmOnly {
		// Output assembly only
		asmFile := outputFile
		if asmFile == "a.out" {
			asmFile = "output.s"
		}

		err = compiler.WriteAssembly(asmFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error writing assembly: %v\n", err)
			os.Exit(1)
		}

		if !runMode {
			fmt.Printf("✓ Assembly generated: %s\n", asmFile)
			fmt.Printf("  Time: %v\n", compileTime)
		}
		return
	}

	// Assemble and link (the single-pass and token-pass backends already
	// link inside Compile; -S dumps nothing for them yet).
	if !compiler.cacheHit && !options.SinglePass && !options.TokenPass {
		if options.UseNativeBackend {
			err = compiler.AssembleAndLinkNative(outputFile)
		} else {
			err = compiler.AssembleAndLink(outputFile)
		}
	}
	if err == nil && !compiler.cacheHit {
		compiler.storeCachedCExecutable()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)

		// Save assembly for debugging
		asmFile := "/tmp/failed_output.s"
		compiler.WriteAssembly(asmFile)
		fmt.Fprintf(os.Stderr, "Assembly saved to: %s\n", asmFile)
		os.Exit(1)
	}

	totalTime := time.Since(startTime)

	if !runMode && !options.Verbose {
		fmt.Printf("\n✓ Compilation successful!\n")
		fmt.Printf("  Time: %v\n", totalTime)
		fmt.Printf("  Output: %s\n", outputFile)
	}

	// Run if requested
	if runMode {
		if options.Verbose {
			fmt.Println("\n=== Running Program ===")
		}

		cmd := exec.Command("./" + outputFile)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Stdin = os.Stdin

		err := cmd.Run()

		if err != nil {
			if options.Verbose {
				fmt.Printf("\n=== Program Crashed ===\n")
			}
			if exitErr, ok := err.(*exec.ExitError); ok {
				if options.Verbose {
					fmt.Fprintf(os.Stderr, "Exit code: %d\n", exitErr.ExitCode())
				}
				os.Exit(exitErr.ExitCode())
			}
			fmt.Fprintf(os.Stderr, "\nProgram error: %v\n", err)
			os.Exit(1)
		}

		if options.Verbose {
			fmt.Printf("\n=== Program Finished Successfully ===\n")
		}

		if options.Verbose {
			fmt.Printf("Total time: %v\n", totalTime)
		} else {
			fmt.Printf("\n[Compiled and ran in %v]\n", totalTime)
		}
	}
}
