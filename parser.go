package sea

import (
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AST Node types
type NodeType int

const (
	NodeProgram NodeType = iota
	NodeFunction
	NodeVarDecl
	NodeReturn
	NodeIf
	NodeWhile
	NodeDoWhile
	NodeFor
	NodeBlock
	NodeExprStmt
	NodeBinaryOp
	NodeUnaryOp
	NodeCall
	NodeIdentifier
	NodeNumber
	NodeString
	NodeAssignment
	NodeArrayAccess
	NodeMemberAccess
	NodeCast
	NodeTernary
	NodeBreak
	NodeContinue
	NodeSwitch
	NodeCase
	NodeAddressOf
	NodeDereference
	NodeCompoundLiteral
	NodeOffsetof
	NodeComma
	NodeGoto
	NodeLabel
	NodeSizeof
)

// Optional metadata is split out of ASTNode so expression-heavy unity files
// do not pay ~180 bytes per node for fields used only by functions, loops, or
// declarations. The anonymous embeddings preserve the existing field names at
// use sites (fn.ReturnType, n.Dims, ...) without accessor calls in hot paths.
type ASTFunctionMeta struct {
	Params     []string
	ParamTypes []string
	ReturnType string
	FnHash     uint64
	FnCached   bool
}

type ASTLoopMeta struct {
	ForInit *ASTNode
	ForCond *ASTNode
	ForIncr *ASTNode
	ForBody *ASTNode
}

type ASTVarMeta struct {
	ArraySize  int
	Dims       []int
	InitFields []string
	IsGlobal   bool
	Offset     int
}

type ASTNode struct {
	Type     NodeType
	Children []*ASTNode

	*ASTFunctionMeta
	*ASTLoopMeta
	*ASTVarMeta

	// Metadata common to expressions/statements.
	Value    string
	DataType string

	// Function and direct-call name.
	Name string

	// For operators
	Operator string

	// For variables and identifiers
	VarName string

	// For member access
	MemberName string // Name of the member being accessed
	IsPointer  bool   // true for -> operator, false for . operator (in member access context)

	// For indirect calls (e.g. cb.fn()): the function-valued expression.
	// Nil for direct calls, which use Name.
	Target *ASTNode

	// NoScope marks synthetic multi-declarator Blocks from parseVarDecl
	// (`float cs = .., sn = ..;` returns Block{cs, sn}) which are NOT a
	// C scope — their decls belong to the enclosing scope. Real `{ .. }`
	// blocks (parseBlock) scope and must save/restore localVars.
	NoScope bool

	// Set during parsing so whole-body walks can be skipped later:
	// a direct va_start/__builtin_va_start call and a block-scope
	// `static` declaration. Both fit in the struct's tail padding.
	HasVaStart      bool
	HasStaticLocals bool
}

// hashFnTokens hashes a function's signature and body token range. Only
// token types and lexemes are mixed (not line numbers), so #line-only
// changes don't invalidate cached machine code.
func hashFnTokens(name, ret string, params, ptypes []string, toks []Token, bs, be int) uint64 {
	const offset = uint64(14695981039346656037)
	const prime = uint64(1099511628211)
	h := offset
	mix := func(s string) {
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= prime
		}
		h ^= 0
		h *= prime
	}
	mix(name)
	mix(ret)
	for i := range params {
		mix(ptypes[i])
		mix(params[i])
	}
	if bs < 0 {
		bs, be = 0, -1
	}
	for i := bs; i <= be && i < len(toks); i++ {
		t := uint16(toks[i].Type)
		h ^= uint64(byte(t))
		h *= prime
		h ^= uint64(byte(t >> 8))
		h *= prime
		mix(toks[i].Lexeme)
	}
	return h
}

// StructMember represents a member of a struct
type StructMember struct {
	Name     string
	Type     string
	Offset   int
	Size     int
	ArrayLen int   // element count for array members (0 = not an array)
	Dims     []int // per-dimension sizes (multi-dim support)
	Align    int   // element alignment (arrays align like elements)
}

// StructDef represents a struct definition
type StructDef struct {
	Name    string
	Members []StructMember
	Size    int
	Align   int // natural alignment (max member alignment, capped at 8)
}

type Parser struct {
	compiler *Compiler
	tokens   []Token
	pos      int
	// curFunc is the function node whose body is being parsed (nil at file
	// scope). Used to set HasVaStart/HasStaticLocals without rescanning.
	curFunc *ASTNode
	// posBase offsets p.pos for globally-unique anonymous type names in
	// parallel workers (worker tokens start at 0, but __anon_* names must
	// match sequential global positions to avoid cross-function collisions
	// and to merge back correctly).
	posBase int
	// Shared chunked AST arena. One per worker (no locks), shared across
	// the function bodies that worker parses; a per-body arena wasted a
	// whole block per small function.
	arena    *nodeArena
	structs  map[string]*StructDef // Track struct definitions
	typedefs map[string]string     // Track typedef aliases: alias -> actual type
	enums    map[string]int        // Track enum constants: name -> value
	errors   []error               // Collect all parsing errors
	// Parallel body parsing (large TUs): when true, parseFunction records
	// a body range and returns a placeholder instead of parsing the body.
	// Parse() then parses bodies in a worker pool and fills placeholders.
	parallelBodies bool
	// skipBodies stops after the top-level pass: structs/typedefs/enums/
	// globals/signatures are collected but function bodies stay as ranges.
	// Used by the token backend, which compiles bodies itself from tokens.
	skipBodies bool
	bodyTasks  []bodyTask
	// cachedFns maps function name -> cached FnHash. Bodies whose name and
	// hash both match are not parsed at all (their AST is never consumed:
	// genTU emits cached machine code). Loaded from the compiler-keyed
	// function index immediately after the signature pass.
	cachedFns map[string]uint64
	// deferFnHash is set on a cold function-cache build. Body hashes are then
	// computed by the parallel body workers instead of the serial signature
	// pass; warm builds still hash early so cached bodies can be skipped.
	deferFnHash bool
	// Snapshot of symbol tables at the end of the signature pass, before
	// any function body is parsed. Body parsing adds function-local types
	// (e.g. __anon_union_*) to the shared maps; those must not affect the
	// TU digest used by the function cache, otherwise skipping a cached
	// body changes the digest and invalidates every cached function.
	sigStructs  map[string]*StructDef
	sigTypedefs map[string]string
	sigEnums    map[string]int
	// sigDigest hashes the signature-pass snapshot. It gates the function
	// index: if shared state changes (e.g. a struct layout), the index is
	// ignored so bodies are parsed and code regenerated rather than
	// skipped into an empty cache miss.
	sigDigest uint64
	// multiRetCompounds records only compound literals that need synthesized
	// layouts for Ahoy's generated `*_return` structs.
	multiRetCompounds []*ASTNode
}

// bodyTask is one function body to parse in parallel: placeholder is the
// NodeFunction already in program.Children (without Children); the worker
// parses tokens[bodyStart:bodyEnd+1] ({...}) into a block and sets
// placeholder.Children. Signature fields are already filled. Worker type
// tables (locals like __anon_union_*) are merged back after (they use
// globally-unique names via posBase, so no collisions).
type bodyTask struct {
	placeholder *ASTNode
	name        string
	bodyStart   int
	bodyEnd     int
	// needBody is set when the body contains a `static` local or a
	// va_start call; those need AST-level symbol collection, so such
	// bodies are never skipped even when their FnHash is cached.
	needBody bool
	err      error
	errLine  int // preprocessed-source line where parsing stopped (crash report)
	structs  map[string]*StructDef
	typedefs map[string]string
	enums    map[string]int
}

// nodeArena bump-allocates AST nodes in fixed blocks. Blocks never move and
// slots are never reused, so every new slot is already zeroed. Copying an
// entire ASTNode literal into it needlessly writes all of the nil/zero fields
// (and triggers write barriers for nil pointers). Copy only populated fields;
// this keeps allocation semantics identical while avoiding hundreds of MB of
// redundant stores on large unity files.
type nodeArena struct {
	blocks [][]ASTNode
	buf    []ASTNode
	idx    int
}

func (a *nodeArena) alloc(n ASTNode) *ASTNode {
	const block = 4096
	if a.idx >= len(a.buf) {
		a.buf = make([]ASTNode, block)
		a.blocks = append(a.blocks, a.buf)
		a.idx = 0
	}
	p := &a.buf[a.idx]
	a.idx++
	p.Type = n.Type
	// Expression-heavy nodes have a small, fixed field set. Dispatching once
	// avoids testing a dozen mostly-empty fields for every identifier, call,
	// and binary operator in a large TU. Uncommon shapes retain the generic
	// populated-field copy below.
	switch n.Type {
	case NodeIdentifier:
		p.VarName = n.VarName
	case NodeNumber:
		p.Value = n.Value
		p.DataType = n.DataType
	case NodeString:
		p.Value = n.Value
	case NodeBinaryOp, NodeUnaryOp, NodeAssignment:
		p.Children = n.Children
		p.Operator = n.Operator
	case NodeCall:
		p.Children = n.Children
		p.Name = n.Name
		p.Target = n.Target
	case NodeMemberAccess:
		p.Children = n.Children
		p.Operator = n.Operator
		p.MemberName = n.MemberName
		p.IsPointer = n.IsPointer
	case NodeArrayAccess, NodeAddressOf, NodeDereference, NodeComma, NodeExprStmt,
		NodeReturn, NodeIf, NodeWhile, NodeDoWhile, NodeSwitch:
		p.Children = n.Children
	case NodeCast, NodeSizeof:
		p.Children = n.Children
		p.DataType = n.DataType
	case NodeVarDecl:
		p.Children = n.Children
		p.DataType = n.DataType
		p.VarName = n.VarName
		p.ASTVarMeta = n.ASTVarMeta
	case NodeFunction:
		p.Children = n.Children
		p.Name = n.Name
		p.ASTFunctionMeta = n.ASTFunctionMeta
		p.ASTVarMeta = n.ASTVarMeta
	case NodeBlock, NodeProgram:
		p.Children = n.Children
		p.NoScope = n.NoScope
	case NodeFor:
		p.Children = n.Children
		p.ASTLoopMeta = n.ASTLoopMeta
	case NodeCase:
		p.Children = n.Children
		p.Value = n.Value
	case NodeGoto, NodeLabel:
		p.Value = n.Value
	case NodeOffsetof:
		p.Value = n.Value
		p.DataType = n.DataType
	case NodeCompoundLiteral:
		p.Children = n.Children
		p.DataType = n.DataType
		p.ASTVarMeta = n.ASTVarMeta
	case NodeTernary:
		p.Children = n.Children
	case NodeBreak, NodeContinue:
		// Type only.
	default:
		if n.Children != nil {
			p.Children = n.Children
		}
		if n.Value != "" {
			p.Value = n.Value
		}
		if n.DataType != "" {
			p.DataType = n.DataType
		}
		if n.ASTFunctionMeta != nil {
			p.ASTFunctionMeta = n.ASTFunctionMeta
		}
		if n.ASTLoopMeta != nil {
			p.ASTLoopMeta = n.ASTLoopMeta
		}
		if n.ASTVarMeta != nil {
			p.ASTVarMeta = n.ASTVarMeta
		}
		if n.Name != "" {
			p.Name = n.Name
		}
		if n.Operator != "" {
			p.Operator = n.Operator
		}
		if n.VarName != "" {
			p.VarName = n.VarName
		}
		if n.MemberName != "" {
			p.MemberName = n.MemberName
		}
		if n.IsPointer {
			p.IsPointer = true
		}
		if n.Target != nil {
			p.Target = n.Target
		}
		if n.NoScope {
			p.NoScope = true
		}
		if n.HasVaStart {
			p.HasVaStart = true
		}
		if n.HasStaticLocals {
			p.HasStaticLocals = true
		}
	}
	return p
}

func (p *Parser) newNode(n ASTNode) *ASTNode {
	if p.arena == nil {
		p.arena = &nodeArena{}
	}
	return p.arena.alloc(n)
}

func NewParser(source string) *Parser {
	return NewParserFromTokens(NewLexer(source).AllTokens())
}

// NewParserFromTokens builds a parser over an already-tokenized stream. The
// token backend lexes once and shares that slice: NewParser(source) used to
// re-lex the whole translation unit inside Parse(), doubling lexer work
// (and token-slice growth) on large TUs.
func NewParserFromTokens(tokens []Token) *Parser {
	// Initialize with common standard library typedefs
	typedefs := make(map[string]string)
	// stdint.h types
	typedefs["int8_t"] = "char"
	typedefs["int16_t"] = "short"
	typedefs["int32_t"] = "int"
	typedefs["int64_t"] = "long"
	typedefs["uint8_t"] = "unsigned char"
	typedefs["uint16_t"] = "unsigned short"
	typedefs["uint32_t"] = "unsigned int"
	typedefs["uint64_t"] = "unsigned long"
	typedefs["intptr_t"] = "long"
	typedefs["uintptr_t"] = "unsigned long"
	typedefs["size_t"] = "unsigned long"
	typedefs["ssize_t"] = "long"
	// <stdarg.h> (skipped; x86-64 System V va_list layout: two 32-bit
	// offsets + two pointers = 24 bytes).
	typedefs["va_list"] = "struct __va_list_tag"
	// sys/types.h scalars from skipped system headers (all LP64 glibc).
	typedefs["pid_t"] = "int"
	typedefs["off_t"] = "long"
	typedefs["time_t"] = "long"
	typedefs["clock_t"] = "long"
	typedefs["suseconds_t"] = "long"
	typedefs["useconds_t"] = "unsigned int"
	typedefs["socklen_t"] = "unsigned int"
	typedefs["dev_t"] = "unsigned long"
	typedefs["ino_t"] = "unsigned long"
	typedefs["mode_t"] = "unsigned int"
	typedefs["uid_t"] = "unsigned int"
	typedefs["gid_t"] = "unsigned int"
	typedefs["nlink_t"] = "unsigned long"
	typedefs["blksize_t"] = "long"
	typedefs["blkcnt_t"] = "long"
	// signal.h types from skipped system headers (bell's crash handler
	// takes siginfo_t* and uses struct sigaction / sigset_t).
	typedefs["sig_atomic_t"] = "int"
	typedefs["siginfo_t"] = "struct siginfo_t"
	typedefs["sigset_t"] = "struct sigset_t"
	// stdbool.h
	typedefs["bool"] = "unsigned char" // C _Bool: 1 byte (Box2D/raylib struct layouts)
	// Opaque libc types from skipped system headers (used only via
	// pointers; sizes below match glibc x86-64 for .comm allocation).
	typedefs["FILE"] = "struct FILE"
	typedefs["DIR"] = "struct DIR"
	typedefs["pthread_t"] = "unsigned long"
	typedefs["pthread_mutex_t"] = "struct __pthread_mutex"
	typedefs["pthread_cond_t"] = "struct __pthread_cond"
	typedefs["pthread_attr_t"] = "struct __pthread_attr"
	typedefs["pthread_key_t"] = "unsigned int"
	typedefs["pthread_once_t"] = "int"
	// SDL3 stdint aliases (SDL headers use angle includes the parser
	// cannot follow, so these never get declared; same widths as stdint).
	typedefs["Uint8"] = "unsigned char"
	typedefs["Uint16"] = "unsigned short"
	typedefs["Uint32"] = "unsigned int"
	typedefs["Uint64"] = "unsigned long"
	typedefs["Sint8"] = "signed char"
	typedefs["Sint16"] = "short"
	typedefs["Sint32"] = "int"
	typedefs["Sint64"] = "long"

	// Initialize with common standard library constants
	enums := make(map[string]int)
	// signal.h signals
	enums["SIGSEGV"] = 11 // Segmentation fault
	enums["SIGABRT"] = 6  // Abort signal
	enums["SIGFPE"] = 8   // Floating point exception
	enums["SIGILL"] = 4   // Illegal instruction
	enums["SIGINT"] = 2   // Interrupt
	enums["SIGTERM"] = 15 // Termination signal
	// dirent.h DT_* file types
	enums["DT_UNKNOWN"] = 0
	enums["DT_FIFO"] = 1
	enums["DT_CHR"] = 2
	enums["DT_DIR"] = 4
	enums["DT_BLK"] = 6
	enums["DT_REG"] = 8
	enums["DT_LNK"] = 10
	enums["DT_SOCK"] = 12
	enums["DT_WHT"] = 14
	// <unistd.h> access() modes as enum fallback (preprocessor normally
	// expands these; this covers -D-free / NoPreprocess paths).
	enums["F_OK"] = 0
	enums["X_OK"] = 1
	enums["W_OK"] = 2
	enums["R_OK"] = 4

	p := &Parser{
		tokens:   tokens,
		pos:      0,
		structs:  make(map[string]*StructDef),
		typedefs: typedefs,
		enums:    enums,
		errors:   []error{},
	}

	// struct timespec + struct stat from skipped <sys/stat.h> (exact
	// glibc x86-64 layout; bell uses st.st_mtime/st_size via glue.h).
	p.structs["timespec"] = &StructDef{
		Name: "timespec",
		Members: []StructMember{
			{Name: "tv_sec", Type: "long", Offset: 0, Size: 8, Align: 8},
			{Name: "tv_nsec", Type: "long", Offset: 8, Size: 8, Align: 8},
		},
		Size:  16,
		Align: 8,
	}
	p.structs["stat"] = &StructDef{
		Name: "stat",
		Members: []StructMember{
			{Name: "st_dev", Type: "unsigned long", Offset: 0, Size: 8, Align: 8},
			{Name: "st_ino", Type: "unsigned long", Offset: 8, Size: 8, Align: 8},
			{Name: "st_nlink", Type: "unsigned long", Offset: 16, Size: 8, Align: 8},
			{Name: "st_mode", Type: "unsigned int", Offset: 24, Size: 4, Align: 4},
			{Name: "st_uid", Type: "unsigned int", Offset: 28, Size: 4, Align: 4},
			{Name: "st_gid", Type: "unsigned int", Offset: 32, Size: 4, Align: 4},
			{Name: "__pad0", Type: "int", Offset: 36, Size: 4, Align: 4},
			{Name: "st_rdev", Type: "unsigned long", Offset: 40, Size: 8, Align: 8},
			{Name: "st_size", Type: "long", Offset: 48, Size: 8, Align: 8},
			{Name: "st_blksize", Type: "long", Offset: 56, Size: 8, Align: 8},
			{Name: "st_blocks", Type: "long", Offset: 64, Size: 8, Align: 8},
			{Name: "st_atim", Type: "struct timespec", Offset: 72, Size: 16, Align: 8},
			{Name: "st_mtim", Type: "struct timespec", Offset: 88, Size: 16, Align: 8},
			{Name: "st_ctim", Type: "struct timespec", Offset: 104, Size: 16, Align: 8},
		},
		Size:  144,
		Align: 8,
	}
	// struct dirent from skipped <dirent.h> (exact glibc x86-64 layout;
	// bell reads entry->d_name via glue.h).
	p.structs["dirent"] = &StructDef{
		Name: "dirent",
		Members: []StructMember{
			{Name: "d_ino", Type: "unsigned long", Offset: 0, Size: 8, Align: 8},
			{Name: "d_off", Type: "long", Offset: 8, Size: 8, Align: 8},
			{Name: "d_reclen", Type: "unsigned short", Offset: 16, Size: 2, Align: 2},
			{Name: "d_type", Type: "unsigned char", Offset: 18, Size: 1, Align: 1},
			{Name: "d_name", Type: "char", Offset: 19, Size: 256, Align: 1, ArrayLen: 256, Dims: []int{256}},
		},
		Size:  280,
		Align: 8,
	}
	// struct sigaction / siginfo_t / sigset_t from skipped <signal.h>
	// (exact glibc x86-64 layout; bell's crash handler installs handlers
	// via sigaction and reads info->si_addr / info->si_code).
	p.structs["sigaction"] = &StructDef{
		Name: "sigaction",
		Members: []StructMember{
			{Name: "sa_handler", Type: "void*", Offset: 0, Size: 8, Align: 8},
			{Name: "sa_sigaction", Type: "void*", Offset: 0, Size: 8, Align: 8},
			{Name: "sa_mask", Type: "struct sigset_t", Offset: 8, Size: 128, Align: 8},
			{Name: "sa_flags", Type: "int", Offset: 136, Size: 4, Align: 4},
			{Name: "sa_restorer", Type: "void*", Offset: 144, Size: 8, Align: 8},
		},
		Size:  152,
		Align: 8,
	}
	p.structs["siginfo_t"] = &StructDef{
		Name: "siginfo_t",
		Members: []StructMember{
			{Name: "si_signo", Type: "int", Offset: 0, Size: 4, Align: 4},
			{Name: "si_errno", Type: "int", Offset: 4, Size: 4, Align: 4},
			{Name: "si_code", Type: "int", Offset: 8, Size: 4, Align: 4},
			{Name: "__pad0", Type: "int", Offset: 12, Size: 4, Align: 4},
			{Name: "si_addr", Type: "void*", Offset: 16, Size: 8, Align: 8},
		},
		Size:  128,
		Align: 8,
	}
	p.structs["sigset_t"] = &StructDef{
		Name: "sigset_t",
		Members: []StructMember{
			{Name: "__val", Type: "unsigned long", Offset: 0, Size: 128, Align: 8, ArrayLen: 16, Dims: []int{16}},
		},
		Size:  128,
		Align: 8,
	}
	// struct __va_list_tag from skipped <stdarg.h> (exact glibc x86-64
	// layout; the varargs lowering reads/writes these members).
	p.structs["__va_list_tag"] = &StructDef{
		Name: "__va_list_tag",
		Members: []StructMember{
			{Name: "gp_offset", Type: "unsigned int", Offset: 0, Size: 4, Align: 4},
			{Name: "fp_offset", Type: "unsigned int", Offset: 4, Size: 4, Align: 4},
			{Name: "overflow_arg_area", Type: "void*", Offset: 8, Size: 8, Align: 8},
			{Name: "reg_save_area", Type: "void*", Offset: 16, Size: 8, Align: 8},
		},
		Size:  24,
		Align: 8,
	}
	// struct tm from skipped <time.h> (exact glibc x86-64 layout;
	// bell's ahoy_std_clock_string reads lt->tm_hour/min/sec).
	p.structs["tm"] = &StructDef{
		Name: "tm",
		Members: []StructMember{
			{Name: "tm_sec", Type: "int", Offset: 0, Size: 4, Align: 4},
			{Name: "tm_min", Type: "int", Offset: 4, Size: 4, Align: 4},
			{Name: "tm_hour", Type: "int", Offset: 8, Size: 4, Align: 4},
			{Name: "tm_mday", Type: "int", Offset: 12, Size: 4, Align: 4},
			{Name: "tm_mon", Type: "int", Offset: 16, Size: 4, Align: 4},
			{Name: "tm_year", Type: "int", Offset: 20, Size: 4, Align: 4},
			{Name: "tm_wday", Type: "int", Offset: 24, Size: 4, Align: 4},
			{Name: "tm_yday", Type: "int", Offset: 28, Size: 4, Align: 4},
			{Name: "tm_isdst", Type: "int", Offset: 32, Size: 4, Align: 4},
			{Name: "tm_gmtoff", Type: "long", Offset: 40, Size: 8, Align: 8},
			{Name: "tm_zone", Type: "char*", Offset: 48, Size: 8, Align: 8},
		},
		Size:  56,
		Align: 8,
	}
	return p
}

func (p *Parser) current() Token {
	if p.pos >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1] // EOF
	}
	return p.tokens[p.pos]
}

func (p *Parser) peek(offset int) Token {
	pos := p.pos + offset
	if pos >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1]
	}
	return p.tokens[pos]
}

func (p *Parser) advance() Token {
	tok := p.current()
	if p.pos < len(p.tokens)-1 {
		p.pos++
	}
	return tok
}

func (p *Parser) expect(typ TokenType) error {
	if p.curType() != typ {
		return fmt.Errorf("expected %s, got %s at line %d", typ, p.current().Type, p.current().Line)
	}
	p.step()
	return nil
}

func (p *Parser) match(types ...TokenType) bool {
	t := p.curType()
	for _, x := range types {
		if t == x {
			return true
		}
	}
	return false
}

// match1 is the non-variadic single-type fast path (no slice literal per
// call; ~260 single-arg match sites in hot expression parsing).
func (p *Parser) match1(t TokenType) bool {
	return p.curType() == t
}

// match2/match3 are fixed-arity paths for the two shapes of multi-type
// dispatch (if p.match2(SEMICOLON, RBRACE) etc.). The variadic match
// allocates a []TokenType per call, which counted as dominant in CPU
// profiles (~33% of parse).
func (p *Parser) match2(a, b TokenType) bool {
	t := p.curType()
	return t == a || t == b
}

func (p *Parser) match3(a, b, c TokenType) bool {
	t := p.curType()
	return t == a || t == b || t == c
}

// curType reads the current token's type without copying the 32-byte
// Token struct (match/current copies showed up in profiles).
func (p *Parser) curType() TokenType {
	if p.pos >= len(p.tokens) {
		return EOF
	}
	return p.tokens[p.pos].Type
}

// step advances without returning (and copying) the token, for the many
// bare p.advance() call sites.
func (p *Parser) step() {
	if p.pos < len(p.tokens)-1 {
		p.pos++
	}
}

func (p *Parser) isAtEnd() bool {
	return p.curType() == EOF
}

// recordError adds an error to the error list
func (p *Parser) recordError(err error) {
	if err != nil {
		// RAM guard: a totally unparseable TU (wrong language, binary
		// garbage) would otherwise append one error per token until the
		// slice itself OOMs. 100 is plenty for diagnostics; Parse()
		// reports only the first 10 anyway.
		if len(p.errors) < 100 {
			p.errors = append(p.errors, err)
		}
	}
}

// synchronize attempts to recover from a parse error by advancing to the next safe point
func (p *Parser) synchronize() {
	// Advance past the error
	p.step()

	// Skip tokens until we find a statement boundary
	for !p.isAtEnd() {
		// Stop at semicolons (end of statement)
		if p.peek(-1).Type == SEMICOLON {
			return
		}

		// Stop at statement keywords
		switch p.current().Type {
		case IF, WHILE, FOR, RETURN, INT, VOID, CHAR_KW, FLOAT, DOUBLE, STRUCT, TYPEDEF:
			return
		}

		p.step()
	}
}

// resolveTypedef resolves a type through typedef aliases
func (p *Parser) resolveTypedef(typ string) string {
	if resolvedType, ok := p.typedefs[typ]; ok {
		return resolvedType
	}
	return typ
}

// isTypeName checks if the current token could be a type name (typedef)
func (p *Parser) isTypeName() bool {
	if !p.match1(IDENTIFIER) {
		return false
	}
	_, isTypedef := p.typedefs[p.current().Lexeme]
	return isTypedef
}

// pointerTypeNameAhead reports the shape `(Name*)` or `(Name**)` where Name is
// a typedef from a skipped header. It is unambiguous: an identifier followed
// by one or more stars and a closing parenthesis cannot be an expression.
func (p *Parser) pointerTypeNameAhead() bool {
	if !p.match1(IDENTIFIER) {
		return false
	}
	j := p.pos + 1
	for j < len(p.tokens) && p.tokens[j].Type == STAR {
		j++
	}
	return j > p.pos+1 && j < len(p.tokens) && p.tokens[j].Type == RPAREN
}

// getTypeSize returns the size in bytes of a type
func (p *Parser) getTypeSize(typ string) int {
	// Remove const/static modifiers
	typ = stripQualifiers(typ)

	// Pointers are 8 bytes
	if len(typ) > 0 && typ[len(typ)-1] == '*' {
		return 8
	}

	// Check for struct types
	if len(typ) > 7 && typ[:7] == "struct " {
		structName := typ[7:]
		if structDef, ok := p.structs[structName]; ok {
			return structDef.Size
		}
		// Opaque libc types from skipped system headers. These sizes must
		// match glibc x86-64 or containing structs (AhoyPool: pthread
		// mutex/cond) are under-allocated -- calloc(1, sizeof(AhoyPool))
		// then had pthread_cond_init write past the block.
		switch structName {
		case "__pthread_mutex":
			return 40
		case "__pthread_cond":
			return 48
		case "__pthread_attr":
			return 56
		}
		return 8 // Default struct size
	}

	// Check for union types
	if len(typ) > 6 && typ[:6] == "union " {
		unionName := typ[6:]
		if unionDef, ok := p.structs[unionName]; ok {
			return unionDef.Size
		}
		return 8 // Default union size
	}

	// Basic types (shared LP64 table; keeps parser and codegen in agreement)
	if s, ok := cSizeOf(typ); ok {
		return s
	}
	return 4 // Default
}

// getTypeAlign returns the natural alignment in bytes of a type. For struct
// types this is the struct's own alignment (max member alignment), NOT the
// size-based heuristic that previously over-aligned embedded structs (e.g.
// RenderTexture's Texture member was aligned to 8 instead of its true 4,
// producing a 56-byte layout instead of the real 44-byte one).
func (p *Parser) getTypeAlign(typ string) int {
	// Peel qualifiers / arrays / pointers.
	typ = stripQualifiers(typ)
	// Resolve typedef chains to the underlying type.
	for {
		resolved := p.resolveTypedef(typ)
		if resolved == typ {
			break
		}
		typ = resolved
	}
	// Pointers are 8 bytes, 8-aligned.
	if len(typ) > 0 && typ[len(typ)-1] == '*' {
		return 8
	}
	// Struct types: use the struct's stored natural alignment.
	if len(typ) > 7 && typ[:7] == "struct " {
		structName := typ[7:]
		if structDef, ok := p.structs[structName]; ok {
			a := structDef.Align
			if a <= 0 {
				a = structDef.Size
			}
			if a <= 0 {
				a = 1
			}
			if a > 8 {
				a = 8
			}
			return a
		}
		return 8 // Default struct alignment
	}
	// Union types.
	if len(typ) > 6 && typ[:6] == "union " {
		unionName := typ[6:]
		if unionDef, ok := p.structs[unionName]; ok {
			a := unionDef.Align
			if a <= 0 {
				a = unionDef.Size
			}
			if a <= 0 {
				a = 1
			}
			if a > 8 {
				a = 8
			}
			return a
		}
		return 8
	}
	// Basic types: infer alignment from size (capped at 8).
	if s, ok := cSizeOf(typ); ok {
		a := s
		if a > 8 {
			a = 8
		}
		if a <= 0 {
			a = 1
		}
		return a
	}
	return 4 // Default
}

func stripQualifiers(typ string) string {
	typ = trimPrefix(typ, "const ")
	typ = trimPrefix(typ, "static ")
	return typ
}

func trimPrefix(s, prefix string) string {
	if len(s) >= len(prefix) && s[:len(prefix)] == prefix {
		return s[len(prefix):]
	}
	return s
}

// Parse entire program
func (p *Parser) Parse() (*ASTNode, error) {
	// Large-TU fast path: signatures sequential (fast, no body ASTs),
	// bodies in parallel (90% of tokens). Threshold 50k tokens keeps tiny
	// test TUs on the proven sequential path; gridstone unity (~100k
	// tokens) and bell both go parallel. See parseFunctionSignatureRange +
	// parseBodiesParallel. Zero-copy slices + per-worker tables (not
	// per-task) keep overhead low.
	// The earlier "parallel AST differs" note was re-validated on the
	// gridstone unity TU: sequential and parallel ASTs are structurally
	// identical (40795 nodes, 0 diffs), and the parallel build renders
	// the same frame. SEA_PARSE_PARALLEL=1 forces the path for testing.
	forceParseParallel := os.Getenv("SEA_PARSE_PARALLEL")
	if forceParseParallel != "0" && (len(p.tokens) >= 50000 || forceParseParallel == "1") {
		return p.parseParallel()
	}
	program := p.newNode(ASTNode{
		Type:     NodeProgram,
		Children: []*ASTNode{},
	})

	iterCount := 0
	maxIter := 10000000 // 10 million - much higher limit
	// RAM guard: a pathological TU must fail fast instead of growing
	// Children/IR toward 40GB. Real TUs: bell ~3k top-level decls,
	// gridstone unity ~10k. 500k is 50x headroom.
	const maxTopLevel = 500000

	for p.current().Type != EOF {
		iterCount++
		if progressActive {
			progressHere(int(p.current().Line), "parse")
		}
		if iterCount > maxIter {
			err := fmt.Errorf("parser appears to be stuck in infinite loop at position %d, token: %s (line %d)", p.pos, p.current().Lexeme, p.current().Line)
			p.recordError(err)
			break
		}
		if len(program.Children) > maxTopLevel {
			return program, fmt.Errorf("too many top-level declarations (%d, limit %d): possible parser loop", len(program.Children), maxTopLevel)
		}

		// Skip preprocessor
		if p.match1(HASH) {
			p.skipPreprocessor()
			continue
		}

		node, err := p.parseTopLevel()
		if err != nil {
			if progressActive {
				progressHere(int(p.current().Line), "parse")
			}
			p.recordError(fmt.Errorf("line %d: %w", p.current().Line, err))
			// Try to recover and continue parsing
			p.synchronize()
			continue
		}

		if node != nil {
			program.Children = append(program.Children, node)
		}
	}

	// If we collected any errors, report them all
	if len(p.errors) > 0 {
		var errMsg strings.Builder
		errMsg.WriteString(fmt.Sprintf("encountered %d parsing error(s):\n", len(p.errors)))
		for i, err := range p.errors {
			errMsg.WriteString(fmt.Sprintf("  [%d] %v\n", i+1, err))
			if i >= 9 { // Limit to first 10 errors
				errMsg.WriteString(fmt.Sprintf("  ... and %d more errors\n", len(p.errors)-10))
				break
			}
		}
		return program, fmt.Errorf("%s", errMsg.String())
	}

	return program, nil
}

// parseParallel is the large-TU path: top-level signatures sequential
// (parseFunction records body ranges when parallelBodies is set), then
// bodies in a worker pool, merged in order. Falls back to sequential
// bodies on tiny task counts to avoid goroutine overhead.
func (p *Parser) parseParallel() (*ASTNode, error) {
	program := p.newNode(ASTNode{
		Type:     NodeProgram,
		Children: []*ASTNode{},
	})

	p.parallelBodies = true
	p.bodyTasks = nil
	if fnCacheEnabled() && !p.skipBodies {
		initFnCompilerHash()
		if _, err := os.Stat(fnIndexPath(fnCompilerHash)); os.IsNotExist(err) {
			p.deferFnHash = true
		}
	}

	parseStart := time.Now()
	iterCount := 0
	maxIter := 10000000
	const maxTopLevel = 500000

	for p.current().Type != EOF {
		iterCount++
		if progressActive {
			progressHere(int(p.current().Line), "parse")
		}
		if iterCount > maxIter {
			err := fmt.Errorf("parser appears to be stuck in infinite loop at position %d, token: %s (line %d)", p.pos, p.current().Lexeme, p.current().Line)
			p.recordError(err)
			break
		}
		if len(program.Children) > maxTopLevel {
			return program, fmt.Errorf("too many top-level declarations (%d, limit %d): possible parser loop", len(program.Children), maxTopLevel)
		}
		if p.match1(HASH) {
			p.skipPreprocessor()
			continue
		}
		node, err := p.parseTopLevel()
		if err != nil {
			if progressActive {
				progressHere(int(p.current().Line), "parse")
			}
			p.recordError(fmt.Errorf("line %d: %w", p.current().Line, err))
			p.synchronize()
			continue
		}
		if node != nil {
			program.Children = append(program.Children, node)
		}
	}
	p.parallelBodies = false

	// Snapshot the signature-pass symbol tables only when the function cache
	// is active. Cold/no-cache builds never consume these digests.
	if fnCacheEnabled() {
		p.sigStructs = make(map[string]*StructDef, len(p.structs))
		for k, v := range p.structs {
			p.sigStructs[k] = v
		}
		p.sigTypedefs = make(map[string]string, len(p.typedefs))
		for k, v := range p.typedefs {
			p.sigTypedefs[k] = v
		}
		p.sigEnums = make(map[string]int, len(p.enums))
		for k, v := range p.enums {
			p.sigEnums[k] = v
		}
		p.sigDigest = p.computeSigDigest()
	}

	if os.Getenv("SEA_PHASE_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "SEA_PHASE parse_signatures=%v\n", time.Since(parseStart))
	}
	// Function-level cache: load the compiler-keyed name/hash index and
	// drop body-parse tasks for functions that already have cached machine
	// code. genGlobalPass admits these via FnCached and genTU reuses the
	// cached fres, so their AST body would only be thrown away.
	if fnCacheEnabled() && !p.deferFnHash && !p.skipBodies && len(p.bodyTasks) > 0 && p.cachedFns == nil {
		initFnCompilerHash()
		p.cachedFns = loadFnIndex(fnCompilerHash, p.sigDigest)
	}
	if len(p.cachedFns) > 0 && len(p.bodyTasks) > 0 {
		kept := p.bodyTasks[:0]
		skipped := 0
		for i := range p.bodyTasks {
			t := &p.bodyTasks[i]
			if h, ok := p.cachedFns[t.name]; ok && h == t.placeholder.FnHash && !t.needBody {
				t.placeholder.FnCached = true
				skipped++
				continue
			}
			kept = append(kept, *t)
		}
		p.bodyTasks = kept
		if os.Getenv("SEA_FNCACHE_DBG") != "" {
			fmt.Fprintf(os.Stderr, "SEA_FNCACHE body-skip=%d kept=%d\n", skipped, len(kept))
		}
	}
	if len(p.bodyTasks) > 0 && !p.skipBodies {
		progressPhase("parse-bodies")
		bodyStart := time.Now()
		p.parseBodiesParallel()
		progressPhase("parse")
		if os.Getenv("SEA_PHASE_TIMING") != "" {
			fmt.Fprintf(os.Stderr, "SEA_PHASE parse_bodies=%v\n", time.Since(bodyStart))
		}
	}

	if len(p.errors) > 0 {
		var errMsg strings.Builder
		errMsg.WriteString(fmt.Sprintf("encountered %d parsing error(s):\n", len(p.errors)))
		for i, err := range p.errors {
			errMsg.WriteString(fmt.Sprintf("  [%d] %v\n", i+1, err))
			if i >= 9 {
				errMsg.WriteString(fmt.Sprintf("  ... and %d more errors\n", len(p.errors)-10))
				break
			}
		}
		return program, fmt.Errorf("%s", errMsg.String())
	}

	return program, nil
}

// parseBodiesParallel parses all recorded function bodies in a worker pool
// (runtime.NumCPU) and fills their placeholders. Zero-copy slices share
// the original token backing array (read-only, no appends, so no races);
// per-worker type tables are cloned once (not per task) and accumulate
// worker-local anon types (globally unique via posBase, no collisions).
func (p *Parser) parseBodiesParallel() {
	tasks := p.bodyTasks
	p.bodyTasks = nil
	if len(tasks) == 0 {
		return
	}
	// Tiny TUs: sequential is faster than pool overhead.
	if len(tasks) < 16 {
		for i := range tasks {
			p.parseOneBody(&tasks[i])
		}
		for i := range tasks {
			if tasks[i].err != nil {
				if progressActive && tasks[i].errLine > 0 {
					progressHere(tasks[i].errLine, "parse-body")
				}
				p.recordError(fmt.Errorf("error parsing function '%s' body: %w", tasks[i].name, tasks[i].err))
			}
		}
		// Merge tiny-path locals (same as parallel path below).
		for i := range tasks {
			for k, v := range tasks[i].structs {
				if _, ok := p.structs[k]; !ok {
					p.structs[k] = v
				}
			}
			for k, v := range tasks[i].typedefs {
				if _, ok := p.typedefs[k]; !ok {
					p.typedefs[k] = v
				}
			}
			for k, v := range tasks[i].enums {
				if _, ok := p.enums[k]; !ok {
					p.enums[k] = v
				}
			}
		}
		return
	}
	baseStructs := make(map[string]*StructDef, len(p.structs))
	for k, v := range p.structs {
		baseStructs[k] = v
	}
	baseTypedefs := make(map[string]string, len(p.typedefs))
	for k, v := range p.typedefs {
		baseTypedefs[k] = v
	}
	baseEnums := make(map[string]int, len(p.enums))
	for k, v := range p.enums {
		baseEnums[k] = v
	}
	toks := p.tokens

	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 1
	}
	if workers > len(tasks) {
		workers = len(tasks)
	}
	jobs := make(chan int, len(tasks))
	var wg sync.WaitGroup
	// Per-worker tables for merging after (workers accumulate locals).
	type workerTables struct {
		structs   map[string]*StructDef
		typedefs  map[string]string
		enums     map[string]int
		compounds []*ASTNode
	}
	wtabs := make([]workerTables, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			// Per-worker tables cloned once, reused across tasks.
			// Locals accumulate (anon names unique via posBase).
			wstructs := make(map[string]*StructDef, len(baseStructs)+64)
			for k, v := range baseStructs {
				wstructs[k] = v
			}
			wtypedefs := make(map[string]string, len(baseTypedefs)+64)
			for k, v := range baseTypedefs {
				wtypedefs[k] = v
			}
			wenums := make(map[string]int, len(baseEnums)+64)
			for k, v := range baseEnums {
				wenums[k] = v
			}
			wArena := &nodeArena{}
			wcompounds := []*ASTNode{}
			for j := range jobs {
				t := &tasks[j]
				// Zero-copy slice ({...}), no EOF terminator needed:
				// curType() synthesizes EOF past end, and all lookaheads
				// check for specific types (never RBRACE-past-end).
				btoks := toks[t.bodyStart : t.bodyEnd+1]
				wp := &Parser{
					tokens:   btoks,
					pos:      0,
					posBase:  t.bodyStart,
					structs:  wstructs,
					typedefs: wtypedefs,
					enums:    wenums,
					curFunc:  t.placeholder,
					arena:    wArena,
				}
				body, err := wp.parseBlock()
				wcompounds = append(wcompounds, wp.multiRetCompounds...)
				if err != nil {
					t.err = err
					t.errLine = int(wp.current().Line)
					continue
				}
				t.placeholder.Children = []*ASTNode{body}
				if p.deferFnHash {
					fn := t.placeholder
					t.placeholder.FnHash = hashFnTokens(t.name, fn.ReturnType, fn.Params, fn.ParamTypes, btoks, 0, len(btoks)-1)
				}
				if len(wp.errors) > 0 {
					t.err = wp.errors[0]
					t.errLine = int(wp.current().Line)
				}
			}
			wtabs[w].structs = wstructs
			wtabs[w].typedefs = wtypedefs
			wtabs[w].enums = wenums
			wtabs[w].compounds = wcompounds
		}(w)
	}
	for j := range tasks {
		jobs <- j
	}
	close(jobs)
	wg.Wait()

	// Merge worker-local types (e.g. function-local __anon_union_*)
	// back so codegen finds them (sequential leaks them to globals;
	// parallel must too for parity). Anon names are globally unique
	// via posBase, so no cross-function collisions.
	for w := range wtabs {
		for k, v := range wtabs[w].structs {
			if _, ok := p.structs[k]; !ok {
				p.structs[k] = v
			}
		}
		for k, v := range wtabs[w].typedefs {
			if _, ok := p.typedefs[k]; !ok {
				p.typedefs[k] = v
			}
		}
		for k, v := range wtabs[w].enums {
			if _, ok := p.enums[k]; !ok {
				p.enums[k] = v
			}
		}
		p.multiRetCompounds = append(p.multiRetCompounds, wtabs[w].compounds...)
	}
	for i := range tasks {
		if tasks[i].err != nil {
			if progressActive && tasks[i].errLine > 0 {
				progressHere(tasks[i].errLine, "parse-body")
			}
			p.recordError(fmt.Errorf("error parsing function '%s' body: %w", tasks[i].name, tasks[i].err))
		}
	}
}

// computeSigDigest hashes shared state visible at the end of the signature
// pass. Function bodies (and the function-local types they introduce) are
// excluded so the digest is stable whether or not bodies are parsed.
func (p *Parser) computeSigDigest() uint64 {
	h := newFastFNV64()
	snames := make([]string, 0, len(p.sigStructs))
	for n := range p.sigStructs {
		snames = append(snames, n)
	}
	sort.Strings(snames)
	for _, n := range snames {
		d := p.sigStructs[n]
		if d == nil || d.Align == 0 || strings.HasPrefix(n, "__anon_") {
			continue
		}
		h.str("S")
		h.str(n)
		h.integer(d.Size)
		h.byte(0)
		h.integer(d.Align)
		h.byte(0)
		for _, m := range d.Members {
			h.str("M")
			h.str(m.Name)
			h.str(m.Type)
			h.integer(m.Offset)
			h.byte(0)
			h.integer(m.Size)
			h.byte(0)
		}
	}
	tnames := make([]string, 0, len(p.sigTypedefs))
	for n := range p.sigTypedefs {
		tnames = append(tnames, n)
	}
	sort.Strings(tnames)
	for _, n := range tnames {
		if strings.HasPrefix(n, "__anon_") {
			continue
		}
		h.str("T")
		h.str(n)
		h.str(p.sigTypedefs[n])
	}
	en := make([]string, 0, len(p.sigEnums))
	for n := range p.sigEnums {
		en = append(en, n)
	}
	sort.Strings(en)
	for _, n := range en {
		h.str("E")
		h.str(n)
		h.integer(p.sigEnums[n])
		h.byte(0)
	}
	for _, t := range p.bodyTasks {
		fn := t.placeholder
		h.str("F")
		h.str(fn.Name)
		h.str(fn.ReturnType)
		h.list(fn.Params)
		h.list(fn.ParamTypes)
	}
	return h.sum()
}

// bodyNeedsAST reports whether a body must be parsed even when its machine
// code is cached. Block-scope `static` declarations and va_start calls need
// AST-level symbol collection (collectStaticLocals / HasVaStart), which the
// cached fres alone cannot recreate.
func bodyNeedsAST(toks []Token, bs, be int) bool {
	for i := bs; i <= be && i < len(toks); i++ {
		t := &toks[i]
		if t.Type == STATIC {
			return true
		}
		if t.Type == IDENTIFIER && (t.Lexeme == "va_start" || t.Lexeme == "__builtin_va_start") {
			return true
		}
	}
	return false
}

// parseOneBody parses a single recorded body sequentially (tiny-TU fast
// path, no goroutine overhead). Zero-copy slice, no per-task map clone
// (uses shared base maps directly since sequential — no races — plus
// in-place merge for locals).
func (p *Parser) parseOneBody(t *bodyTask) {
	btoks := p.tokens[t.bodyStart : t.bodyEnd+1]
	wp := &Parser{
		tokens:   btoks,
		pos:      0,
		posBase:  t.bodyStart,
		structs:  p.structs,
		typedefs: p.typedefs,
		enums:    p.enums,
	}
	body, err := wp.parseBlock()
	p.multiRetCompounds = append(p.multiRetCompounds, wp.multiRetCompounds...)
	if err != nil {
		t.err = err
		t.errLine = int(wp.current().Line)
		return
	}
	t.placeholder.Children = []*ASTNode{body}
	if p.deferFnHash {
		fn := t.placeholder
		t.placeholder.FnHash = hashFnTokens(t.name, fn.ReturnType, fn.Params, fn.ParamTypes, btoks, 0, len(btoks)-1)
	}
	if len(wp.errors) > 0 {
		t.err = wp.errors[0]
		t.errLine = int(wp.current().Line)
	}
	// No merge needed: worker used shared maps directly (sequential, safe).
	// Anon names unique via posBase, no collisions.
}

func (p *Parser) skipPreprocessor() {
	for p.current().Type != EOF && p.current().Line == p.peek(1).Line {
		p.step()
	}
}

// parseTypedefDecl parses a typedef declaration at any block scope and
// registers the alias/struct layout. It consumes the trailing semicolon and
// returns no statement node (typedefs emit no code).
func (p *Parser) parseTypedefDecl() error {
	p.step()

	// typedef enum { ... } Name; — enums are 4 bytes, map alias to int.
	if p.match1(ENUM) {
		alias, err := p.parseEnumDef()
		if err != nil {
			return err
		}
		if alias != "" {
			p.typedefs[alias] = "int"
		}
		return nil
	}

	// typedef struct { ... } Name; or typedef struct Name Name;
	if p.match2(STRUCT, UNION) {
		kind := p.current().Lexeme // "struct" or "union"
		p.step()

		var structName string
		var aliasName string

		// Check if struct has a name
		if p.match1(IDENTIFIER) {
			structName = p.current().Lexeme
			p.step()
		}

		// If there is a body, parse it with the shared body parser
		// (unions, anonymous struct/union members, bitfields,
		// function-pointer members).
		if p.match1(LBRACE) {
			// Create temporary struct name if none given
			if structName == "" {
				structName = "__anon_typedef_" + fmt.Sprintf("%d", p.pos+p.posBase)
			}
			if berr := p.parseStructBody(kind, structName, false); berr != nil {
				return berr
			}
		}

		// A pointer typedef to a named struct: `typedef struct Name *Alias;`.
		// Without consuming the stars, the leftover `*Alias;` is parsed as a
		// global variable declaration, emitting a bogus symbol (and breaking
		// multi-TU linking with duplicate definitions).
		ptrStars := 0
		for p.match1(STAR) || p.match1(CONST) {
			if p.current().Type == STAR {
				ptrStars++
			}
			p.step()
		}

		// Get the typedef alias name
		if p.match1(IDENTIFIER) {
			aliasName = p.current().Lexeme
			p.step()
		}

		// Register the typedef
		if aliasName != "" {
			base := kind + " " + structName
			if ptrStars > 0 {
				base += " " + strings.Repeat("*", ptrStars)
			}
			p.typedefs[aliasName] = base
		}

		if p.match1(SEMICOLON) {
			p.step()
		}
		return nil
	}

	// typedef existing_type new_name;
	existingType := p.parseType()
	if p.match1(LPAREN) {
		// Function-pointer typedef: ret [(conv)] (*name)(params).
		// A calling-convention macro (SDLCALL) may sit where the
		// star goes. Unknown shapes skip the whole declaration
		// (always terminates: consumes to ; or EOF).
		isFnPtr := false
		var aliasName string
		// Tentative scan with rewind.
		save := p.pos
		p.advance() // (
		for p.match1(IDENTIFIER) {
			p.step()
		}
		if p.match1(STAR) {
			p.step()
			if p.match1(IDENTIFIER) {
				aliasName = p.current().Lexeme
				p.step()
				if p.match1(RPAREN) {
					p.step()
					// Skip the parameter list (balanced parens).
					if p.match1(LPAREN) {
						depth := 0
						for !p.match1(EOF) {
							if p.match1(LPAREN) {
								depth++
							} else if p.match1(RPAREN) {
								depth--
								if depth == 0 {
									p.step()
									break
								}
							}
							p.step()
						}
					}
					isFnPtr = true
				}
			}
		}
		if !isFnPtr {
			// Not the shape we handle: rewind and skip to ; .
			p.pos = save
			for !p.match1(SEMICOLON) && !p.match1(EOF) {
				p.step()
			}
			if p.match1(SEMICOLON) {
				p.step()
			}
			return nil
		}
		// Keep the pointed-to return type: an indirect call must know it to
		// allocate the hidden sret buffer for a large struct result. The
		// trailing star also makes ctypeOf size the typedef as a pointer.
		p.typedefs[aliasName] = existingType + "*"
		if p.match1(SEMICOLON) {
			p.step()
		}
		return nil
	}
	if p.match1(IDENTIFIER) {
		aliasName := p.current().Lexeme
		p.step()
		if p.match1(LPAREN) {
			// Plain function typedef: `typedef RET name(params);`.
			// Skip the parameter list; functions only occur via
			// pointers, so model as void* (like fn-ptr typedefs).
			depth := 0
			for !p.match1(EOF) {
				if p.match1(LPAREN) {
					depth++
				} else if p.match1(RPAREN) {
					depth--
					if depth == 0 {
						p.step()
						break
					}
				}
				p.step()
			}
			p.typedefs[aliasName] = "void*"
		} else {
			p.typedefs[aliasName] = existingType
		}
	}

	if p.match1(SEMICOLON) {
		p.step()
	}
	return nil

}

func (p *Parser) parseTopLevel() (*ASTNode, error) {
	// Skip preprocessor
	if p.match1(HASH) {
		p.skipPreprocessor()
		return nil, nil
	}

	// Static assertions at file scope.
	if p.match1(IDENTIFIER) && p.current().Lexeme == "_Static_assert" {
		return p.parseStaticAssert()
	}

	// Handle typedef
	if p.match1(TYPEDEF) {
		return nil, p.parseTypedefDecl()
	}

	// Struct/union DEFINITIONS only (`struct {` or `struct Name {`). Any
	// other `struct S ...` is a declaration using the type (variable,
	// function returning struct) and falls through to normal parsing.
	// Without this, `struct Big make_big(...)` was swallowed as a
	// definition and the whole file silently vanished.
	if p.match2(STRUCT, UNION) {
		isDef := false
		if p.peek(1).Type == LBRACE {
			isDef = true
		} else if p.peek(1).Type == IDENTIFIER && p.peek(2).Type == LBRACE {
			isDef = true
		}
		if isDef {
			err := p.parseStructDef()
			if err != nil {
				return nil, err
			}
			return nil, nil
		}
	}

	if p.match1(TYPEDEF) {
		// Handle typedef - need to parse the type and then the alias name
		p.advance() // skip 'typedef'

		// Check if it's a struct/union typedef
		if p.match1(STRUCT) {
			// Parse the struct definition
			err := p.parseStructDef()
			if err != nil {
				return nil, err
			}
			// After struct def, there should be the typedef name
			if p.match1(IDENTIFIER) {
				_ = p.current().Lexeme // aliasName
				p.step()
				// Map the alias to the struct (last struct defined)
				// For now, just skip - proper typedef tracking would go here
			}
			if p.match1(SEMICOLON) {
				p.step()
			}
			return nil, nil
		} else {
			// Other typedef - skip for now
			p.skipStructOrTypedef()
			return nil, nil
		}
	}

	if p.match1(ENUM) {
		_, err := p.parseEnumDef()
		if err != nil {
			return nil, err
		}
		return nil, nil
	}

	// Parse type
	dataType := p.parseType()

	// Global pointer-to-array declarator: `char (*names)[64] = NULL;`.
	if p.match1(LPAREN) {
		if name, suffix, ok := p.tryParsePtrToArrayDeclarator(); ok {
			return p.parseGlobalVar(name, strings.TrimRight(dataType, "*")+suffix+"*")
		}
	}
	// Global function pointer: `void (*hook)(int);` / `void (*hook)(void) = 0;`
	// parseType stops at the '(', so recognise the declarator here before
	// the ordinary identifier path (which would silently skip the decl).
	if p.match1(LPAREN) && p.fnPtrDeclaratorAhead() {
		if name, ok := p.tryParseFnPtrDeclarator(); ok {
			return p.parseGlobalVar(name, strings.TrimRight(dataType, "*")+"*")
		}
	}

	// Get identifier
	if !p.match1(IDENTIFIER) {
		p.step()
		return nil, nil
	}

	name := p.current().Lexeme
	p.step()

	// Function or variable?
	if p.match1(LPAREN) {
		return p.parseFunction(name, dataType)
	} else {
		return p.parseGlobalVar(name, dataType)
	}
}

func (p *Parser) parseType() string {
	typ := ""

	// Storage class (static/const/inline/extern — accepted, not optimized;
	// inline/extern only affect linkage, which we don't do).
	for {
		if p.match2(STATIC, CONST) {
			typ += p.current().Lexeme + " "
			p.step()
		} else if p.match1(IDENTIFIER) && (p.current().Lexeme == "inline" || p.current().Lexeme == "extern" ||
			p.current().Lexeme == "volatile" ||
			p.current().Lexeme == "_Thread_local" || p.current().Lexeme == "__thread") {
			// _Thread_local/__thread accepted but not implemented
			// (single-threaded codegen; bell/stb only use it for
			// failure strings). volatile is accepted and ignored
			// (non-optimizing compiler: no reordering happens anyway).
			typ += p.current().Lexeme + " "
			p.step()
		} else {
			break
		}
	}

	// Type modifiers (unsigned, signed, long, short)
	for p.match1(UNSIGNED) || p.match1(SIGNED) || p.match1(LONG) || p.match1(SHORT) {
		typ += p.current().Lexeme + " "
		p.step()
	}

	// Base type (optional after modifiers - defaults to int)
	if p.match1(INT) || p.match1(VOID) || p.match1(CHAR_KW) || p.match1(FLOAT) || p.match1(DOUBLE) {
		typ += p.current().Lexeme
		p.step()
	} else if p.match1(ENUM) {
		// Enums are 4-byte ints (C11 6.7.2.2). Accept `enum Name`,
		// `enum { ... }` (anonymous, parse+discard like structs for
		// layout — members go to p.enums via parseEnumDef), and bare
		// `enum` (defaults to int, like `unsigned` → `unsigned int`).
		// Fixes single-pass `nsvg__encodePaintOrder(enum NSVGpaintOrder
		// a, ...)` param/paramtype count mismatch (parseType returned
		// "int" without consuming `enum`, shifting params).
		p.step()
		if p.match1(IDENTIFIER) {
			// Named enum type: consume name, map to int (enums are ints;
			// enumerators already in p.enums via top-level parseEnumDef).
			p.step()
		}
		if p.match1(LBRACE) {
			// Anonymous enum definition in param/decl position (rare):
			// parse to register enumerators, discard type (int).
			if _, berr := p.parseEnumDef(); berr != nil {
				return typ
			}
		}
		typ += "int"
	} else if p.match2(STRUCT, UNION) {
		structOrUnion := p.current().Lexeme // "struct" or "union"
		p.step()
		if p.match1(IDENTIFIER) {
			typ = structOrUnion + " " + p.current().Lexeme
			p.step()
		} else if p.match1(LBRACE) {
			// Anonymous struct/union definition: parse with the shared
			// full body parser (correct sizes, multi-declarators, nested
			// anonymous members, unions).
			anonName := fmt.Sprintf("__anon_%s_%d", structOrUnion, p.pos+p.posBase)
			typ = structOrUnion + " " + anonName
			savePos := p.pos
			if berr := p.parseStructBody(structOrUnion, anonName, false); berr != nil {
				// Lenient fallback (old behavior skipped junk): rewind,
				// skip the balanced definition, register an empty struct.
				p.pos = savePos
				depth := 0
				for !p.match1(EOF) {
					if p.match1(LBRACE) {
						depth++
					}
					if p.match1(RBRACE) {
						depth--
						if depth == 0 {
							p.step()
							break
						}
					}
					p.step()
				}
				p.structs[anonName] = &StructDef{Name: anonName}
			}
		}
	} else if p.match1(IDENTIFIER) {
		// Check if this could be a typedef name
		typeName := p.current().Lexeme
		resolvedType := p.resolveTypedef(typeName)

		// If it resolves to something different, it's a typedef
		if resolvedType != typeName {
			p.step()
			typ += resolvedType
		} else if typ == "" {
			// No modifiers yet - treat as type name (typedef or unknown type)
			p.step()
			typ = resolvedType
		}
		// Note: If we have modifiers (typ != "") but this identifier is not a typedef,
		// don't consume it - it's likely the variable name, not a type
	}

	// Pointers, allowing interleaved qualifiers (char * const *p).
	// Qualifiers don't affect layout, so only stars are recorded.
	for {
		if p.match1(STAR) {
			typ += "*"
			p.step()
		} else if p.match1(CONST) {
			p.step()
		} else if p.match1(IDENTIFIER) && p.current().Lexeme == "volatile" {
			// Interleaved/trailing volatile (e.g. `const char* volatile p`)
			// doesn't affect layout; consume it.
			p.step()
		} else {
			break
		}
	}

	// If we have modifiers but no base type, default to int
	// (e.g., "long" means "long int", "unsigned" means "unsigned int")
	// Check if typ ends with a space (indicating modifier without base type)
	if len(typ) > 0 && typ[len(typ)-1] == ' ' {
		typ += "int"
	}

	// If typ is still empty, return int as default
	if typ == "" {
		typ = "int"
	}

	return typ
}

// parseFnPtrMember parses a function-pointer struct member after the return
// type: `(*name)(params)`. The current token must be '('. Records it as an
// 8-byte pointer member. Fast path for a very common C idiom.
func (p *Parser) parseFnPtrMember(retType string, offset *int) (StructMember, error) {
	p.advance() // skip (
	if !p.match1(STAR) {
		// Not a function pointer member; skip to ; or }
		for !p.match3(SEMICOLON, RBRACE, EOF) {
			p.step()
		}
		return StructMember{}, fmt.Errorf("skip")
	}
	p.step()
	if !p.match1(IDENTIFIER) {
		for !p.match3(SEMICOLON, RBRACE, EOF) {
			p.step()
		}
		return StructMember{}, fmt.Errorf("skip")
	}
	memberName := p.current().Lexeme
	p.step()
	if !p.match1(RPAREN) {
		return StructMember{}, fmt.Errorf("expected ) in function pointer member")
	}
	p.step()
	// Skip the parameter list (balanced parens, may contain nested parens).
	if !p.match1(LPAREN) {
		return StructMember{}, fmt.Errorf("expected (params) in function pointer member")
	}
	depth := 0
	for !p.match1(EOF) {
		if p.match1(LPAREN) {
			depth++
		} else if p.match1(RPAREN) {
			depth--
			if depth == 0 {
				p.step()
				break
			}
		}
		p.step()
	}
	memberSize := 8
	alignment := 8
	if *offset%alignment != 0 {
		*offset += alignment - (*offset % alignment)
	}
	m := StructMember{
		Name:   memberName,
		Type:   retType + "*",
		Offset: *offset,
		Size:   memberSize,
	}
	*offset += memberSize
	return m, nil
}

func (p *Parser) parseStructDef() error {
	kind := p.current().Lexeme // "struct" or "union"
	p.advance()                // skip it

	// Get struct name (optional for anonymous structs in typedefs)
	var structName string
	if p.match1(IDENTIFIER) {
		structName = p.current().Lexeme
		p.step()
	}

	// Check for just declaration (struct Foo;) or definition
	if p.match1(SEMICOLON) {
		p.step()
		return nil // Forward declaration, ignore
	}

	if !p.match1(LBRACE) {
		// It's a variable declaration using the struct, skip for now
		p.skipStructOrTypedef()
		return nil
	}

	// Anonymous struct - generate a name
	if structName == "" {
		structName = "__anon_struct_" + fmt.Sprintf("%d", p.pos+p.posBase)
	}

	return p.parseStructBody(kind, structName, true)
}

// parseStructBody parses `{ members }` (current token is `{`) and registers
// the definition. Shared by named definitions and nested anonymous ones.
// Unions get all-zero offsets; anonymous struct/union members (no declarator)
// inline their members into the parent (C11 promotion). topLevel controls
// the trailing `varname? ;` (a top-level definition owns it; a member type
// must leave the `;` for the anonymous-member check).
func (p *Parser) parseStructBody(kind string, structName string, topLevel bool) error {
	p.advance() // skip {

	members := []StructMember{}
	currentOffset := 0
	maxMemberSize := 0

	// Bitfield storage-unit tracking: sequential bitfields of the same
	// declared type pack into one storage unit (the unit's full size is
	// reserved so following members keep C layout).
	bitUnitOffset := 0
	bitUnitSize := 0
	bitUsedBits := 0

	// Parse members
	for !p.match1(RBRACE) && !p.match1(EOF) {
		// Parse member type
		memberType := p.parseType()

		// Anonymous member (no declarator): `struct {...};` — inline.
		if p.match1(SEMICOLON) {
			subName := memberType
			for _, q := range []string{"struct ", "union ", "const ", "volatile "} {
				subName = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(subName), q))
			}
			if sub, ok := p.structs[subName]; ok {
				subAlign := 1
				for _, m := range sub.Members {
					a := m.Align
					if a <= 0 {
						a = m.Size
					}
					if a > 8 {
						a = 8
					}
					if a > subAlign {
						subAlign = a
					}
				}
				if currentOffset%subAlign != 0 {
					currentOffset += subAlign - (currentOffset % subAlign)
				}
				for _, m := range sub.Members {
					if m.Name == "" {
						continue
					}
					members = append(members, StructMember{
						Name:     m.Name,
						Type:     m.Type,
						Offset:   currentOffset + m.Offset,
						Size:     m.Size,
						ArrayLen: m.ArrayLen,
						Dims:     m.Dims,
						Align:    m.Align,
					})
				}
				currentOffset += sub.Size
				if sub.Size > maxMemberSize {
					maxMemberSize = sub.Size
				}
			}
			bitUnitSize, bitUsedBits = 0, 0
			p.advance() // skip ;
			continue
		}

		// Function pointer member: ret (*name)(params);
		if p.match1(LPAREN) {
			m, ferr := p.parseFnPtrMember(memberType, &currentOffset)
			if ferr != nil {
				// Skip to ; or }
				for !p.match3(SEMICOLON, RBRACE, EOF) {
					p.step()
				}
				if p.match1(SEMICOLON) {
					p.step()
				}
				continue
			}
			members = append(members, m)
			bitUnitSize, bitUsedBits = 0, 0
			if p.match1(SEMICOLON) {
				p.step()
			} else if !p.match1(RBRACE) && !p.match1(EOF) {
				return fmt.Errorf("expected ; after struct member")
			}
			continue
		}

		// Parse member name(s) - can have multiple per line.
		// Each declarator may add its own stars: int *a, b;
		baseMemberTypeB := memberType
		for {
			memberType = baseMemberTypeB
			for p.match1(STAR) {
				memberType += "*"
				p.step()
			}
			if !p.match1(IDENTIFIER) {
				// Unparseable declarator: drop the rest of this member
				// (to ;), the enclosing body (}) or EOF, then leave the
				// declarator loop. Continuing here re-matched the same
				// stop token forever when it was } or EOF (infinite loop
				// in bell's box3d headers). The member-end check below
				// consumes a remaining ; and tolerates } / EOF.
				for !p.match3(SEMICOLON, RBRACE, EOF) {
					p.step()
				}
				break
			}

			memberName := p.current().Lexeme
			p.step()

			// Bitfield member (e.g. `uint32_t axis : 2;`): reserve the
			// declared type's storage unit so following members keep C
			// layout. Bitfield access itself is not supported; such
			// members get Size 0 and live at their unit's offset.
			if p.match1(COLON) {
				p.step()
				width := 0
				if !(p.match1(SEMICOLON) || p.match1(RBRACE) || p.match1(EOF) || p.match1(COMMA)) {
					wexpr, werr := p.parseExpression()
					if werr == nil {
						if folded, ok := p.evalConstInt(wexpr); ok {
							width = folded
						}
					}
				}
				declSize := p.getTypeSize(memberType)
				if declSize <= 0 {
					declSize = 4
				}
				mAlignBF := declSize
				if mAlignBF > 8 {
					mAlignBF = 8
				}
				if width < 0 || width > declSize*8 {
					width = declSize * 8
				}
				if bitUnitSize != declSize || bitUsedBits+width > declSize*8 {
					// Start a new storage unit at the next aligned offset.
					if currentOffset%mAlignBF != 0 {
						currentOffset += mAlignBF - (currentOffset % mAlignBF)
					}
					bitUnitOffset = currentOffset
					currentOffset += declSize
					bitUnitSize = declSize
					bitUsedBits = width
					if declSize > maxMemberSize {
						maxMemberSize = declSize
					}
				} else {
					bitUsedBits += width
				}
				members = append(members, StructMember{
					Name:   memberName,
					Type:   memberType,
					Offset: bitUnitOffset,
					Size:   0, // storage is reserved by the bitfield unit
					Align:  mAlignBF,
				})
				if p.match1(COMMA) {
					p.step()
					continue
				}
				break
			}

			// Calculate actual member size based on type
			memberSize := p.getTypeSize(memberType)
			elemAlignB := p.getTypeAlign(memberType)

			// Handle arrays (multi-dim supported): int arr[10][20];
			var memberDims []int
			for p.match1(LBRACKET) {
				p.step()
				dim := 0
				if !p.match1(RBRACKET) {
					dimExpr, derr := p.parseExpression()
					if derr != nil {
						return derr
					}
					if folded, ok := p.evalConstInt(dimExpr); ok {
						dim = folded
					}
				}
				if !p.match1(RBRACKET) {
					return fmt.Errorf("expected ]")
				}
				p.step()
				if dim < 0 {
					return fmt.Errorf("array size must be a positive constant")
				}
				// dim == 0 is a C99 flexible array member (float data[]),
				// legal as the last struct member; reserve no storage for it.
				memberDims = append(memberDims, dim)
				memberSize = dim * memberSize
			}

			arrayLen := 0
			for _, d := range memberDims {
				if arrayLen == 0 {
					arrayLen = d
				} else {
					arrayLen *= d
				}
			}
			// Align by ELEMENT size (arrays align like their elements).
			alignmentB := elemAlignB
			if alignmentB > 8 {
				alignmentB = 8 // Max alignment is 8 bytes
			}
			if alignmentB > 0 && currentOffset%alignmentB != 0 {
				currentOffset += alignmentB - (currentOffset % alignmentB)
			}
			mAlignB := elemAlignB
			if mAlignB <= 0 {
				mAlignB = 1
			}
			if mAlignB > 8 {
				mAlignB = 8
			}
			members = append(members, StructMember{
				Name:     memberName,
				Type:     memberType,
				Offset:   currentOffset,
				Size:     memberSize,
				ArrayLen: arrayLen,
				Dims:     memberDims,
				Align:    mAlignB,
			})

			currentOffset += memberSize
			bitUnitSize, bitUsedBits = 0, 0
			if memberSize > maxMemberSize {
				maxMemberSize = memberSize
			}

			if p.match1(COMMA) {
				p.step()
				continue
			}
			break
		}

		if p.match1(SEMICOLON) {
			p.step()
		} else if !p.match1(RBRACE) && !p.match1(EOF) {
			return fmt.Errorf("expected ; after struct member")
		}
	}

	if !p.match1(RBRACE) {
		return fmt.Errorf("expected } at end of struct")
	}
	p.step()

	// Optional variable name and semicolon (top-level definitions only;
	// member types must not consume the declarator or its semicolon).
	if topLevel {
		if p.match1(IDENTIFIER) {
			p.step()
		}
		if p.match1(SEMICOLON) {
			p.step()
		}
	}

	// Unions overlap: every member lives at offset 0 and the size is
	// the largest member (anonymous members contribute via maxMemberSize).
	if kind == "union" {
		for i := range members {
			members[i].Offset = 0
		}
		currentOffset = maxMemberSize
	}

	// Calculate struct's alignment (max of all member alignments, capped at 8)
	structAlignment := 1
	for _, member := range members {
		memberAlign := member.Align
		if memberAlign <= 0 {
			memberAlign = member.Size
		}
		if memberAlign > 8 {
			memberAlign = 8
		}
		if memberAlign > structAlignment {
			structAlignment = memberAlign
		}
	}

	// Add padding at end to make struct size a multiple of its alignment
	if currentOffset%structAlignment != 0 {
		currentOffset += structAlignment - (currentOffset % structAlignment)
	}

	// Store struct definition
	p.structs[structName] = &StructDef{
		Name:    structName,
		Members: members,
		Size:    currentOffset,
		Align:   structAlignment,
	}

	return nil
}

func (p *Parser) parseEnumDef() (string, error) {
	p.advance() // skip 'enum'

	// Optional enum name
	if p.match1(IDENTIFIER) {
		_ = p.current().Lexeme // enumName not used yet
		p.step()
	}

	// Check for just declaration (enum Foo;)
	if p.match1(SEMICOLON) {
		p.step()
		return "", nil // Forward declaration, ignore
	}

	if !p.match1(LBRACE) {
		return "", fmt.Errorf("expected { or ; after enum name")
	}
	p.advance() // skip {

	// Parse enum values
	currentValue := 0
	for !p.match1(RBRACE) && !p.match1(EOF) {
		if !p.match1(IDENTIFIER) {
			p.step()
			continue
		}

		constName := p.current().Lexeme
		p.step()

		// Check for explicit value
		if p.match1(ASSIGN) {
			p.step()

			// Parse the value as a full constant expression: macro calls
			// (SDL_DEFINE_PIXELFORMAT style), hex literals, shifts/ors,
			// and references to earlier enumerators all fold through
			// evalConstInt. An unfolderable expression keeps the
			// auto-increment value (previous behavior).
			expr, err := p.parseAssignment()
			if err == nil {
				if v, ok := p.evalConstInt(expr); ok {
					currentValue = v
				}
			} else {
				// Skip a malformed expression to the next separator so
				// the rest of the enum still parses.
				for !p.match3(COMMA, RBRACE, EOF) {
					p.step()
				}
			}
		}

		// Store enum constant
		p.enums[constName] = currentValue
		currentValue++

		// Optional comma
		if p.match1(COMMA) {
			p.step()
		}
	}

	if !p.match1(RBRACE) {
		return "", fmt.Errorf("expected } at end of enum")
	}
	p.step()

	// Optional trailing name (typedef alias or variable) and semicolon.
	// Returned so typedef sites can map the alias to int (enums are 4 bytes).
	trailing := ""
	if p.match1(IDENTIFIER) {
		trailing = p.current().Lexeme
		p.step()
	}
	if p.match1(SEMICOLON) {
		p.step()
	}

	return trailing, nil
}

func (p *Parser) skipStructOrTypedef() {
	for !p.match2(SEMICOLON, EOF) {
		if p.match1(LBRACE) {
			depth := 1
			p.step()
			for depth > 0 && p.current().Type != EOF {
				if p.match1(LBRACE) {
					depth++
				} else if p.match1(RBRACE) {
					depth--
				}
				p.step()
			}
		} else {
			p.step()
		}
	}
	if p.match1(SEMICOLON) {
		p.step()
	}
}

func (p *Parser) parseFunction(name string, returnType string) (*ASTNode, error) {
	// Parallel fast path for large TUs: parse signature + skip body via
	// brace counting (no AST allocs for 90% of tokens), record task for
	// worker pool. Signatures stay identical (shared helper logic).
	if p.parallelBodies {
		node, bs, be, err := p.parseFunctionSignatureRange(name, returnType)
		if err != nil {
			return nil, err
		}
		if bs < 0 {
			return node, nil
		}
		p.bodyTasks = append(p.bodyTasks, bodyTask{placeholder: node, name: name, bodyStart: bs, bodyEnd: be,
			needBody: fnCacheEnabled() && bodyNeedsAST(p.tokens, bs, be)})
		return node, nil
	}
	if envSeaParse {
		fmt.Fprintf(os.Stderr, "FUNCDEF %q ret=%q line=%d\n", name, returnType, p.current().Line)
	}
	p.advance() // skip (

	params := []string{}
	paramTypes := []string{}

	for !p.match1(RPAREN) && !p.match1(EOF) {
		before := p.pos
		if p.match1(VOID) && p.peek(1).Type == RPAREN {
			p.step()
			break
		}

		paramType := p.parseType()
		paramTypes = append(paramTypes, paramType)

		if p.match1(IDENTIFIER) {
			params = append(params, p.current().Lexeme)
			p.step()
		}

		// Function-pointer parameter: `ret (*name)(inner...)` or
		// anonymous `ret (*)(inner...)`. parseType consumed only `ret`;
		// lower the declarator to a pointer (the pointed function's
		// inner signatures don't affect the outer signature).
		if p.match1(LPAREN) && p.peek(1).Type == STAR {
			p.step() // (
			p.step() // *
			if p.match1(IDENTIFIER) {
				params = append(params, p.current().Lexeme)
				p.step()
			}
			if p.match1(RPAREN) {
				p.step()
			}
			if p.match1(LPAREN) {
				depth := 0
				for !p.match1(EOF) {
					if p.match1(LPAREN) {
						depth++
					} else if p.match1(RPAREN) {
						depth--
						if depth == 0 {
							p.step()
							break
						}
					}
					p.step()
				}
			}
			if !strings.HasSuffix(paramType, "*") {
				paramTypes[len(paramTypes)-1] = paramType + "*"
			}
		}

		// C array parameters decay to pointers at the ABI level:
		// `float vp[16]` is exactly `float *vp`, and `AhoyPlane out[6]`
		// is `AhoyPlane *out`. Keeping the scalar element type here makes
		// the selector pass/settle them in XMM registers instead of the
		// GP registers the caller uses for the pointer (an ABI mismatch
		// that faults on the first array access, e.g. bell's
		// ahoy_frustum_from_view_proj). Decay once before skipping the
		// brackets; multi-dimensional arrays only decay the outer one,
		// which still yields an 8-byte pointer for codegen purposes.
		if p.match1(LBRACKET) && !strings.HasSuffix(paramTypes[len(paramTypes)-1], "*") {
			paramTypes[len(paramTypes)-1] += "*"
		}
		for p.match1(LBRACKET) {
			p.step()
			for !p.match1(RBRACKET) && !p.match1(EOF) {
				p.step()
			}
			if p.match1(RBRACKET) {
				p.step()
			}
		}

		if p.match1(COMMA) {
			p.step()
			// Check for variadic ...
			if p.match1(DOT) && p.peek(1).Type == DOT && p.peek(2).Type == DOT {
				p.advance() // skip first .
				p.advance() // skip second .
				p.advance() // skip third .
				// Variadic function - just continue to closing paren
			}
		}

		// Safety net: this loop must always consume at least one
		// token, or an unhandled parameter shape (e.g. a parenthesized
		// declarator) hangs the parser forever (bell/nsvg hung here).
		if p.pos == before {
			p.step()
		}
	}

	if p.match1(RPAREN) {
		p.step()
	}

	// Skip GCC attributes like __THROW, __wur, __attribute__((...)...)
	for p.match1(IDENTIFIER) {
		lexeme := p.current().Lexeme

		// Skip anything starting with __ (GCC attributes)
		if len(lexeme) >= 2 && lexeme[0] == '_' && lexeme[1] == '_' {
			p.step()

			// If followed by (, skip the whole thing
			if p.match1(LPAREN) {
				p.step()
				depth := 1
				for depth > 0 && !p.match1(EOF) {
					if p.match1(LPAREN) {
						depth++
					} else if p.match1(RPAREN) {
						depth--
					}
					p.step()
				}
			}
		} else if lexeme == "extern" || lexeme == "static" || lexeme == "inline" ||
			lexeme == "_Thread_local" || lexeme == "__thread" {
			// These might appear here too - just skip
			p.step()
		} else {
			// Not an attribute - stop
			break
		}
	}

	// Declaration only (external function)?
	if p.match1(SEMICOLON) {
		p.step()
		// Return a function node marked as external
		return p.newNode(ASTNode{
			Type:            NodeFunction,
			Name:            name,
			ASTFunctionMeta: &ASTFunctionMeta{ReturnType: returnType, Params: params, ParamTypes: paramTypes},
			ASTVarMeta:      &ASTVarMeta{IsGlobal: true},
			Children:        nil, // No body
		}), nil
	}

	// Parse body
	fnNode := p.newNode(ASTNode{
		Type:            NodeFunction,
		Name:            name,
		ASTFunctionMeta: &ASTFunctionMeta{ReturnType: returnType, Params: params, ParamTypes: paramTypes},
	})
	bodyStart := p.pos
	prevFunc := p.curFunc
	p.curFunc = fnNode
	body, err := p.parseBlock()
	p.curFunc = prevFunc
	if err != nil {
		return nil, fmt.Errorf("error parsing function '%s' body: %w (at token '%s', line %d)", name, err, p.current().Lexeme, p.current().Line)
	}
	if fnCacheEnabled() {
		fnNode.FnHash = hashFnTokens(name, returnType, params, paramTypes, p.tokens, bodyStart, p.pos-1)
	}
	fnNode.Children = []*ASTNode{body}
	return fnNode, nil
}

// parseFunctionSignatureRange parses a function signature (params +
// attributes) without parsing the body. For declarations (`;`) it returns
// the complete node with bodyStart=-1. For definitions (`{...}`) it returns
// a placeholder (no Children) plus the token range [bodyStart,bodyEnd]
// of the body including braces, and advances p.pos past `}`. The caller
// parses bodies separately (sequentially or in parallel) and merges.
// Split from parseFunction to enable parallel body parsing (bodies are
// 90% of tokens; signatures are fast). Logic mirrors parseFunction up to
// the body so signatures stay identical.
func (p *Parser) parseFunctionSignatureRange(name string, returnType string) (node *ASTNode, bodyStart, bodyEnd int, err error) {
	if envSeaParse {
		fmt.Fprintf(os.Stderr, "FUNCDEF %q ret=%q line=%d\n", name, returnType, p.current().Line)
	}
	p.advance() // skip (

	params := []string{}
	paramTypes := []string{}

	for !p.match1(RPAREN) && !p.match1(EOF) {
		before := p.pos
		if p.match1(VOID) && p.peek(1).Type == RPAREN {
			p.step()
			break
		}

		paramType := p.parseType()
		paramTypes = append(paramTypes, paramType)

		if p.match1(IDENTIFIER) {
			params = append(params, p.current().Lexeme)
			p.step()
		}

		if p.match1(LPAREN) && p.peek(1).Type == STAR {
			p.step() // (
			p.step() // *
			if p.match1(IDENTIFIER) {
				params = append(params, p.current().Lexeme)
				p.step()
			}
			if p.match1(RPAREN) {
				p.step()
			}
			if p.match1(LPAREN) {
				depth := 0
				for !p.match1(EOF) {
					if p.match1(LPAREN) {
						depth++
					} else if p.match1(RPAREN) {
						depth--
						if depth == 0 {
							p.step()
							break
						}
					}
					p.step()
				}
			}
			if !strings.HasSuffix(paramType, "*") {
				paramTypes[len(paramTypes)-1] = paramType + "*"
			}
		}

		// C array parameters decay to pointers (see parseFunction):
		// `float vp[16]` is `float *vp` at the ABI level.
		if p.match1(LBRACKET) && !strings.HasSuffix(paramTypes[len(paramTypes)-1], "*") {
			paramTypes[len(paramTypes)-1] += "*"
		}
		for p.match1(LBRACKET) {
			p.step()
			for !p.match1(RBRACKET) && !p.match1(EOF) {
				p.step()
			}
			if p.match1(RBRACKET) {
				p.step()
			}
		}

		if p.match1(COMMA) {
			p.step()
			if p.match1(DOT) && p.peek(1).Type == DOT && p.peek(2).Type == DOT {
				p.advance()
				p.advance()
				p.advance()
			}
		}

		if p.pos == before {
			p.step()
		}
	}

	if p.match1(RPAREN) {
		p.step()
	}

	for p.match1(IDENTIFIER) {
		lexeme := p.current().Lexeme
		if len(lexeme) >= 2 && lexeme[0] == '_' && lexeme[1] == '_' {
			p.step()
			if p.match1(LPAREN) {
				p.step()
				depth := 1
				for depth > 0 && !p.match1(EOF) {
					if p.match1(LPAREN) {
						depth++
					} else if p.match1(RPAREN) {
						depth--
					}
					p.step()
				}
			}
		} else if lexeme == "extern" || lexeme == "static" || lexeme == "inline" ||
			lexeme == "_Thread_local" || lexeme == "__thread" {
			p.step()
		} else {
			break
		}
	}

	if p.match1(SEMICOLON) {
		p.step()
		return p.newNode(ASTNode{
			Type:            NodeFunction,
			Name:            name,
			ASTFunctionMeta: &ASTFunctionMeta{ReturnType: returnType, Params: params, ParamTypes: paramTypes},
			ASTVarMeta:      &ASTVarMeta{IsGlobal: true},
			Children:        nil,
		}), -1, -1, nil
	}

	if !p.match1(LBRACE) {
		return nil, -1, -1, fmt.Errorf("expected { or ; after function signature")
	}
	bodyStart = p.pos
	depth := 0
	bodyEnd = -1
	for i := bodyStart; i < len(p.tokens); i++ {
		t := p.tokens[i].Type
		if t == LBRACE {
			depth++
		} else if t == RBRACE {
			depth--
			if depth == 0 {
				bodyEnd = i
				break
			}
		} else if t == EOF {
			break
		}
	}
	if bodyEnd < 0 {
		return nil, -1, -1, fmt.Errorf("unbalanced braces in function '%s' body", name)
	}
	p.pos = bodyEnd + 1
	fnNode := p.newNode(ASTNode{
		Type:            NodeFunction,
		Name:            name,
		ASTFunctionMeta: &ASTFunctionMeta{ReturnType: returnType, Params: params, ParamTypes: paramTypes},
	})
	if fnCacheEnabled() && !p.deferFnHash {
		fnNode.FnHash = hashFnTokens(name, returnType, params, paramTypes, p.tokens, bodyStart, bodyEnd)
	}
	return fnNode, bodyStart, bodyEnd, nil
}

func (p *Parser) parseGlobalVar(name string, dataType string) (*ASTNode, error) {
	var decls []*ASTNode
	declType := dataType
	declName := name
	for {
		node, err := p.parseGlobalDeclarator(declName, declType, dataType)
		if err != nil {
			return nil, err
		}
		decls = append(decls, node)
		// Additional declarators: int a = 1, b = 2; (also with
		// per-declarator pointers: int *a, *b;).
		if !p.match1(COMMA) {
			break
		}
		p.step()
		declType = strings.TrimRight(dataType, "*")
		for p.match1(STAR) {
			declType += "*"
			p.step()
		}
		if !p.match1(IDENTIFIER) {
			return nil, fmt.Errorf("expected identifier after ,")
		}
		declName = p.current().Lexeme
		p.step()
	}
	for !p.match1(SEMICOLON) && !p.match1(EOF) {
		p.step()
	}
	if p.match1(SEMICOLON) {
		p.step()
	}
	if len(decls) == 1 {
		return decls[0], nil
	}
	return p.newNode(ASTNode{
		Type:     NodeBlock,
		Children: decls,
		NoScope:  true,
	}), nil
}

func (p *Parser) parseGlobalDeclarator(name string, declType string, dataType string) (*ASTNode, error) {
	var children []*ASTNode
	var dims []int
	// Array dimensions: record constant sizes (needed for .data sizing
	// and indexed addressing of initialized globals).
	for p.match1(LBRACKET) {
		p.step()
		if p.match1(RBRACKET) {
			p.step()
			dims = append(dims, 0) // unsized: infer from init below
			continue
		}
		sizeExpr, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		if v, ok := p.evalConstInt(sizeExpr); ok && v > 0 {
			dims = append(dims, v)
		} else {
			return nil, fmt.Errorf("array size must be a constant")
		}
		if !p.match1(RBRACKET) {
			return nil, fmt.Errorf("expected ]")
		}
		p.step()
	}
	// Optional constant initializer.
	if p.match1(ASSIGN) {
		p.step()
		if p.match1(LBRACE) {
			// Struct/array brace initializer (e.g. globals with designators).
			init, err := p.parseCompoundLiteral(p.resolveTypedef(dataType))
			if err != nil {
				return nil, err
			}
			children = append(children, init)
		} else {
			init, err := p.parseAssignment()
			if err != nil {
				return nil, err
			}
			children = append(children, init)
		}
	}
	arraySize := 0
	if len(dims) > 0 {
		// Unsized single dim infers from a positional brace init.
		if len(dims) == 1 && dims[0] == 0 && len(children) > 0 &&
			children[0].Type == NodeCompoundLiteral && !p.isStructTypeName(declType) {
			allPos := true
			for _, f := range children[0].InitFields {
				if f != "" {
					allPos = false
					break
				}
			}
			if allPos {
				dims[0] = len(children[0].Children)
			}
		}
		total := 1
		for _, d := range dims {
			total *= d
		}
		arraySize = total
	}
	return p.newNode(ASTNode{
		Type:       NodeVarDecl,
		VarName:    name,
		DataType:   declType,
		ASTVarMeta: &ASTVarMeta{IsGlobal: true, Dims: dims, ArraySize: arraySize},
		Children:   children,
	}), nil
}

func (p *Parser) parseBlock() (*ASTNode, error) {
	if !p.match1(LBRACE) {
		return nil, fmt.Errorf("expected {")
	}
	p.step()

	block := p.newNode(ASTNode{
		Type:     NodeBlock,
		Children: []*ASTNode{},
	})

	for !p.match1(RBRACE) && !p.match1(EOF) {
		stmt, err := p.parseStatement()
		if err != nil {
			return nil, err
		}
		if stmt != nil {
			block.Children = append(block.Children, stmt)
		}
	}

	if p.match1(RBRACE) {
		p.step()
	}

	return block, nil
}

// parseStaticAssert parses `_Static_assert(expr, msg);` at block or file
// scope. Foldable-false conditions are compile errors (like C); anything
// else is dropped (it carries no runtime meaning).
func (p *Parser) parseStaticAssert() (*ASTNode, error) {
	p.advance() // skip _Static_assert
	if !p.match1(LPAREN) {
		return nil, fmt.Errorf("expected ( after _Static_assert")
	}
	p.step()
	cond, err := p.parseAssignment()
	if err != nil {
		return nil, err
	}
	if p.match1(COMMA) {
		p.step()
		// message: string literal (or any expression, skipped)
		if _, err := p.parseAssignment(); err != nil {
			return nil, err
		}
	}
	if !p.match1(RPAREN) {
		return nil, fmt.Errorf("expected ) in _Static_assert")
	}
	p.step()
	if p.match1(SEMICOLON) {
		p.step()
	}
	if v, ok := p.evalConstInt(cond); ok && v == 0 {
		return nil, fmt.Errorf("_Static_assert failed")
	}
	return nil, nil
}

func (p *Parser) parseStatement() (*ASTNode, error) {
	if p.match1(IDENTIFIER) && p.current().Lexeme == "_Static_assert" {
		return p.parseStaticAssert()
	}
	// Local typedef declaration (legal C99 at block scope): register the
	// alias/layout, emit no code. Glue headers use these inside functions.
	if p.match1(TYPEDEF) {
		return nil, p.parseTypedefDecl()
	}
	// Block-scope `extern` declaration: no storage and no code; the symbol
	// is already known from the headers. Skip to the terminating semicolon.
	if p.match1(IDENTIFIER) && p.current().Lexeme == "extern" {
		for !p.match1(SEMICOLON) && !p.match1(EOF) {
			p.step()
		}
		if p.match1(SEMICOLON) {
			p.step()
		}
		return nil, nil
	}
	// `register`/`auto` are storage-class identifiers, not keywords in this
	// lexer: drop them and parse the declaration that follows.
	if p.match1(IDENTIFIER) && (p.current().Lexeme == "register" || p.current().Lexeme == "auto") {
		p.step()
		return p.parseVarDecl()
	}
	// Variable declaration (with optional storage class and type modifiers)
	if p.match1(INT) || p.match1(CHAR_KW) || p.match1(FLOAT) || p.match1(DOUBLE) || p.match1(VOID) || p.match1(STATIC) || p.match1(CONST) || p.match1(STRUCT) || p.match1(UNION) || p.match1(UNSIGNED) || p.match1(SIGNED) || p.match1(LONG) || p.match1(SHORT) {
		return p.parseVarDecl()
	}

	// `volatile` is not a keyword token (lexes as IDENTIFIER); at statement
	// start it can only be a type qualifier, so route it to parseVarDecl.
	if p.match1(IDENTIFIER) && p.current().Lexeme == "volatile" {
		return p.parseVarDecl()
	}

	// Check if this could be a typedef variable declaration
	// Look ahead: if we have IDENTIFIER IDENTIFIER, it might be a typedef
	if p.match1(IDENTIFIER) {
		// Check if this identifier is a known typedef
		if _, isTypedef := p.typedefs[p.current().Lexeme]; isTypedef {
			return p.parseVarDecl()
		}
		// Otherwise, check if next token is an identifier (typedef pattern)
		if p.peek(1).Type == IDENTIFIER {
			// Could be a typedef we don't know about yet, or a variable
			// For now, try to parse as variable declaration
			return p.parseVarDecl()
		}
	}

	// Goto statement: goto label;
	if p.match1(GOTO) {
		p.step()
		if !p.match1(IDENTIFIER) {
			return nil, fmt.Errorf("expected label name after goto")
		}
		name := p.current().Lexeme
		p.step()
		if p.match1(SEMICOLON) {
			p.step()
		}
		return p.newNode(ASTNode{
			Type:  NodeGoto,
			Value: name,
		}), nil
	}

	// Label definition: name: (function-scoped, resolved per function)
	if p.match1(IDENTIFIER) && p.peek(1).Type == COLON {
		name := p.current().Lexeme
		p.step()
		p.advance() // skip :
		return p.newNode(ASTNode{
			Type:  NodeLabel,
			Value: name,
		}), nil
	}

	// Return
	if p.match1(RETURN) {
		return p.parseReturn()
	}

	// If
	if p.match1(IF) {
		return p.parseIf()
	}

	// While
	if p.match1(WHILE) {
		return p.parseWhile()
	}

	// Do-while
	if p.match1(DO) {
		return p.parseDoWhile()
	}

	// For
	if p.match1(FOR) {
		return p.parseFor()
	}

	// Switch
	if p.match1(SWITCH) {
		return p.parseSwitch()
	}

	// Break
	if p.match1(BREAK) {
		p.step()
		if p.match1(SEMICOLON) {
			p.step()
		}
		return p.newNode(ASTNode{Type: NodeBreak}), nil
	}

	// Continue
	if p.match1(CONTINUE) {
		p.step()
		if p.match1(SEMICOLON) {
			p.step()
		}
		return p.newNode(ASTNode{Type: NodeContinue}), nil
	}

	// Block
	if p.match1(LBRACE) {
		return p.parseBlock()
	}

	// Expression statement
	if !p.match1(SEMICOLON) {
		expr, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		if p.match1(SEMICOLON) {
			p.step()
		}
		return p.newNode(ASTNode{Type: NodeExprStmt, Children: []*ASTNode{expr}}), nil
	}

	if p.match1(SEMICOLON) {
		p.step()
	}

	return nil, nil
}

// evalConstInt folds a constant integer expression (for array sizes and
// other compile-time contexts): literals, enum names, unary -/+, and
// +,-,*,/,% over constants. sizeof() already folds to a number upstream.
func (p *Parser) evalConstInt(node *ASTNode) (int, bool) {
	if node == nil {
		return 0, false
	}
	switch node.Type {
	case NodeNumber:
		if v, err := strconv.ParseInt(node.Value, 0, 64); err == nil {
			return int(v), true
		}
		return 0, false
	case NodeIdentifier:
		if v, ok := p.enums[node.VarName]; ok {
			return v, true
		}
		return 0, false
	case NodeUnaryOp:
		if len(node.Children) != 1 {
			return 0, false
		}
		v, ok := p.evalConstInt(node.Children[0])
		if !ok {
			return 0, false
		}
		if node.Operator == "-" {
			return -v, true
		}
		if node.Operator == "+" {
			return v, true
		}
		if node.Operator == "~" {
			return ^v, true
		}
		return 0, false
	case NodeBinaryOp:
		if len(node.Children) != 2 {
			return 0, false
		}
		a, ok1 := p.evalConstInt(node.Children[0])
		b, ok2 := p.evalConstInt(node.Children[1])
		if !ok1 || !ok2 {
			return 0, false
		}
		switch node.Operator {
		case "+":
			return a + b, true
		case "-":
			return a - b, true
		case "*":
			return a * b, true
		case "/":
			if b == 0 {
				return 0, false
			}
			return a / b, true
		case "%":
			if b == 0 {
				return 0, false
			}
			return a % b, true
		case "<<":
			return a << uint(b), true
		case ">>":
			return a >> uint(b), true
		case "|":
			return a | b, true
		case "&":
			return a & b, true
		case "^":
			return a ^ b, true
		}
		return 0, false
	}
	return 0, false
}

// fnPtrDeclaratorAhead is a non-destructive lookahead for the '(' '*' shape of
// a function-pointer declarator. Top-level code uses it to distinguish
// `R (*hook)(params);` from an ordinary function definition `R name(params)`
// (whose parameter list also starts with '('), so a failed match never
// disturbs the token position.
func (p *Parser) fnPtrDeclaratorAhead() bool {
	if !p.match1(LPAREN) {
		return false
	}
	i := p.pos + 1
	for i < len(p.tokens) && p.tokens[i].Type == IDENTIFIER {
		i++
	}
	return i < len(p.tokens) && p.tokens[i].Type == STAR
}

// tryParseFnPtrDeclarator recognises a C function-pointer declarator after a
// return type: `R (*name)(params)` (optionally with a calling-convention macro
// where the star sits, e.g. `R (SDLCALL *name)(params)`). It consumes the
// whole `(*name)(...)` including the balanced parameter list, and returns the
// declared name. When the tokens don't match it rewinds and reports ok=false,
// so callers can fall back to the ordinary identifier/pointer declarator path.
// Function pointers are modelled as plain `R*` pointers in the AST (the same
// spelling the fn-pointer cast path uses), which is all spass needs: the
// pointed-to signature is reconstructed from the type when the pointer is
// called indirectly.
func (p *Parser) tryParseFnPtrDeclarator() (name string, ok bool) {
	if !p.match1(LPAREN) {
		return "", false
	}
	save := p.pos
	p.step() // (
	// Optional calling-convention identifiers before the star.
	for p.match1(IDENTIFIER) {
		p.step()
	}
	if !p.match1(STAR) {
		p.pos = save
		return "", false
	}
	p.step()
	// The identifier after '*' is the declarator name. An optional
	// calling-convention macro between '*' and the name is recognised
	// only when a second identifier follows before ')'.
	if !p.match1(IDENTIFIER) {
		p.pos = save
		return "", false
	}
	name = p.current().Lexeme
	p.step()
	if p.match1(IDENTIFIER) {
		name = p.current().Lexeme
		p.step()
	}
	if !p.match1(RPAREN) {
		p.pos = save
		return "", false
	}
	p.step()
	// The parameter list: a balanced parenthesised group.
	if !p.match1(LPAREN) {
		p.pos = save
		return "", false
	}
	depth := 0
	for !p.match1(EOF) {
		if p.match1(LPAREN) {
			depth++
		} else if p.match1(RPAREN) {
			depth--
			if depth == 0 {
				p.step()
				break
			}
		}
		p.step()
	}
	return name, true
}

// parseBracketDims consumes one or more constant array bounds and returns
// their canonical suffix, e.g. "[64]" or "[3][4]". Used by the
// pointer-to-array declarator and cast parsers.
func (p *Parser) parseBracketDims() (string, error) {
	var b strings.Builder
	for p.match1(LBRACKET) {
		p.step()
		if p.match1(RBRACKET) {
			b.WriteString("[]")
			p.step()
			continue
		}
		expr, err := p.parseExpression()
		if err != nil {
			return "", err
		}
		v, ok := p.evalConstInt(expr)
		if !ok || v <= 0 {
			return "", fmt.Errorf("array size must be a constant")
		}
		b.WriteString("[")
		b.WriteString(fmt.Sprintf("%d", v))
		b.WriteString("]")
		if !p.match1(RBRACKET) {
			return "", fmt.Errorf("expected ]")
		}
		p.step()
	}
	return b.String(), nil
}

// tryParsePtrToArrayDeclarator recognises `(*name)[N]...` (a pointer to an
// array) after a base type. It consumes the parenthesised declarator and its
// bounds, returning the name and canonical bounds suffix. The whole
// declarator is rewound when the shape does not match, so callers can fall
// back to the ordinary pointer/function-pointer paths.
func (p *Parser) tryParsePtrToArrayDeclarator() (name, suffix string, ok bool) {
	if !p.match1(LPAREN) {
		return "", "", false
	}
	save := p.pos
	p.step() // (
	// Optional calling-convention identifiers before the star.
	for p.match1(IDENTIFIER) {
		p.step()
	}
	if !p.match1(STAR) {
		p.pos = save
		return "", "", false
	}
	p.step()
	if !p.match1(IDENTIFIER) {
		p.pos = save
		return "", "", false
	}
	name = p.current().Lexeme
	p.step()
	// Optional calling-convention identifier after the name.
	if p.match1(IDENTIFIER) {
		name = p.current().Lexeme
		p.step()
	}
	if !p.match1(RPAREN) {
		p.pos = save
		return "", "", false
	}
	p.step()
	if !p.match1(LBRACKET) {
		p.pos = save
		return "", "", false
	}
	suffix, err := p.parseBracketDims()
	if err != nil || suffix == "" {
		p.pos = save
		return "", "", false
	}
	return name, suffix, true
}

func (p *Parser) parseVarDecl() (*ASTNode, error) {
	dataType := p.parseType()
	if p.curFunc != nil && strings.HasPrefix(strings.TrimSpace(dataType), "static ") {
		p.curFunc.HasStaticLocals = true
	}

	decls := []*ASTNode{}
	// parseType folds the first declarator's stars into dataType
	// ("float *v" -> "float*"). Later declarators must restart from the
	// star-free base, or `float *v, *n;` would build "float**" for n.
	baseType := strings.TrimRight(dataType, "*")
	for {
		// Pointer declarators: float *v, *n;  T *a = 0, *b = 0
		declType := dataType
		if len(decls) > 0 {
			declType = baseType
		}
		// Pointer-to-array declarator: `char (*names)[64];`. The object is
		// an 8-byte pointer; the bounds are kept in the spelling so indexed
		// access and pointer arithmetic use the correct element stride.
		ptrArrayName, ptrArraySuffix, isPtrArray := p.tryParsePtrToArrayDeclarator()
		// Function-pointer declarator: `void (*finish)(void);`. spass
		// models all function pointers as 8-byte pointers (`void*`),
		// so discard any stars folded into the return type here.
		fnPtrName, isFnPtr := "", false
		if isPtrArray {
			declType = baseType + ptrArraySuffix + "*"
		} else {
			fnPtrName, isFnPtr = p.tryParseFnPtrDeclarator()
			if isFnPtr {
				declType = baseType + "*"
			}
			if !isFnPtr {
				for p.match1(STAR) {
					declType += "*"
					p.step()
				}
			}
		}

		var varName string
		switch {
		case isPtrArray:
			varName = ptrArrayName
		case isFnPtr:
			varName = fnPtrName
		default:
			if !p.match1(IDENTIFIER) {
				return nil, fmt.Errorf("expected identifier")
			}
			varName = p.current().Lexeme
			p.step()
		}

		node := p.newNode(ASTNode{
			Type:       NodeVarDecl,
			VarName:    varName,
			DataType:   declType,
			ASTVarMeta: &ASTVarMeta{},
		})

		// Handle array declaration (multi-dim): int arr[10][20]
		isArrayDecl := false
		for p.match1(LBRACKET) {
			isArrayDecl = true
			p.step()

			if !p.match1(RBRACKET) {
				// Array size: any constant expression (8+1, 14*3, N).
				sizeExpr, err := p.parseExpression()
				if err != nil {
					return nil, err
				}

				if v, ok := p.evalConstInt(sizeExpr); ok && v > 0 {
					node.Dims = append(node.Dims, v)
				} else {
					return nil, fmt.Errorf("array size must be a constant")
				}
			}

			if !p.match1(RBRACKET) {
				return nil, fmt.Errorf("expected ']'")
			}
			p.step()
		}
		if len(node.Dims) > 0 {
			total := 1
			for _, d := range node.Dims {
				total *= d
			}
			node.ArraySize = total
		}

		// Handle initialization
		if p.match1(ASSIGN) {
			p.step()

			// Check if this is a struct/typedef initialization with brace initializer
			if p.match1(LBRACE) {
				// Struct-array initializer: `E a[3] = {{...},{...}}`. Each
				// nested brace is one ELEMENT, not a member of the struct
				// (a separate parse path is required; see
				// parseArrayInitializer).
				resolvedType := p.resolveTypedef(dataType)
				var initExpr *ASTNode
				var err error
				if isArrayDecl && len(node.Dims) <= 1 && p.isStructTypeName(resolvedType) {
					initExpr, err = p.parseArrayInitializer(resolvedType)
				} else {
					// This is a compound literal initialization
					initExpr, err = p.parseCompoundLiteral(resolvedType)
				}
				if err != nil {
					return nil, err
				}
				node.Children = []*ASTNode{initExpr}
			} else {
				// Assignment level only: a top-level comma separates
				// declarators (int a = 1, b = 2), it isn't an operator.
				initExpr, err := p.parseAssignment()
				if err != nil {
					return nil, err
				}
				node.Children = []*ASTNode{initExpr}
			}
		}

		// Unsize arrays infer from brace init: `int a[] = {1,2,3}`.
		// (Structs excluded: `struct P p = {1,2}` is not an array.)
		if isArrayDecl && len(node.Dims) == 0 && len(node.Children) > 0 &&
			node.Children[0].Type == NodeCompoundLiteral && !p.isStructTypeName(declType) {
			allPos := true
			for _, f := range node.Children[0].InitFields {
				if f != "" {
					allPos = false
					break
				}
			}
			if allPos {
				if n := len(node.Children[0].Children); n > 0 {
					node.Dims = []int{n}
					node.ArraySize = n
				}
			}
		}

		decls = append(decls, node)

		// Additional declarators with the same type: int a = 1, b = 2;
		if !p.match1(COMMA) {
			break
		}
		p.step()
	}

	if p.match1(SEMICOLON) {
		p.step()
	}

	if len(decls) == 1 {
		return decls[0], nil
	}
	return p.newNode(ASTNode{
		Type:     NodeBlock,
		Children: decls,
		NoScope:  true,
	}), nil
}

// isStructTypeName reports whether a declared type is a struct/union
// (directly or via typedef), for array-size inference.
func (p *Parser) isStructTypeName(t string) bool {
	t = strings.TrimSpace(t)
	for _, q := range []string{"const ", "volatile ", "static ", "extern "} {
		t = strings.TrimSpace(strings.TrimPrefix(t, q))
	}
	// Strip pointers: `struct S *` is not a struct value.
	t = strings.TrimSpace(strings.TrimRight(t, "*"))
	if strings.HasPrefix(t, "struct ") || strings.HasPrefix(t, "union ") {
		return true
	}
	if r := p.resolveTypedef(t); r != t {
		return p.isStructTypeName(r)
	}
	return false
}

func (p *Parser) parseReturn() (*ASTNode, error) {
	p.advance() // skip return

	node := p.newNode(ASTNode{Type: NodeReturn})

	if !p.match1(SEMICOLON) {
		expr, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		node.Children = []*ASTNode{expr}
	}

	if p.match1(SEMICOLON) {
		p.step()
	}

	return node, nil
}

func (p *Parser) parseIf() (*ASTNode, error) {
	p.advance() // skip if

	if p.match1(LPAREN) {
		p.step()
	}

	cond, err := p.parseExpression()
	if err != nil {
		return nil, err
	}

	if p.match1(RPAREN) {
		p.step()
	}

	thenStmt, err := p.parseStatement()
	if err != nil {
		return nil, err
	}

	node := p.newNode(ASTNode{
		Type:     NodeIf,
		Children: []*ASTNode{cond, thenStmt},
	})

	if p.match1(ELSE) {
		p.step()
		elseStmt, err := p.parseStatement()
		if err != nil {
			return nil, err
		}
		node.Children = append(node.Children, elseStmt)
	}

	return node, nil
}

func (p *Parser) parseWhile() (*ASTNode, error) {
	p.advance() // skip while

	if p.match1(LPAREN) {
		p.step()
	}

	cond, err := p.parseExpression()
	if err != nil {
		return nil, err
	}

	if p.match1(RPAREN) {
		p.step()
	}

	body, err := p.parseStatement()
	if err != nil {
		return nil, err
	}

	return p.newNode(ASTNode{
		Type:     NodeWhile,
		Children: []*ASTNode{cond, body},
	}), nil
}

func (p *Parser) parseDoWhile() (*ASTNode, error) {
	p.advance() // skip do

	body, err := p.parseStatement()
	if err != nil {
		return nil, err
	}

	if !p.match1(WHILE) {
		return nil, fmt.Errorf("expected while after do body")
	}
	p.step()

	if p.match1(LPAREN) {
		p.step()
	}

	cond, err := p.parseExpression()
	if err != nil {
		return nil, err
	}

	if p.match1(RPAREN) {
		p.step()
	}
	if p.match1(SEMICOLON) {
		p.step()
	}

	return p.newNode(ASTNode{
		Type:     NodeDoWhile,
		Children: []*ASTNode{body, cond},
	}), nil
}

func (p *Parser) parseFor() (*ASTNode, error) {
	p.advance() // skip for

	if p.match1(LPAREN) {
		p.step()
	}

	var init *ASTNode
	if !p.match1(SEMICOLON) {
		var err error
		if (p.match1(INT) || p.match1(CHAR_KW) || p.match1(FLOAT) || p.match1(DOUBLE) || p.match1(VOID) || p.match1(STATIC) || p.match1(CONST) || p.match1(STRUCT) || p.match1(UNION) || p.match1(UNSIGNED) || p.match1(SIGNED) || p.match1(LONG) || p.match1(SHORT)) || p.isTypeName() {
			init, err = p.parseVarDecl()
		} else {
			init, err = p.parseExpression()
			if p.match1(SEMICOLON) {
				p.step()
			}
		}
		if err != nil {
			return nil, err
		}
	} else {
		p.step()
	}

	var cond *ASTNode
	if !p.match1(SEMICOLON) {
		var err error
		cond, err = p.parseExpression()
		if err != nil {
			return nil, err
		}
	}

	if p.match1(SEMICOLON) {
		p.step()
	}

	var incr *ASTNode
	if !p.match1(RPAREN) {
		var err error
		incr, err = p.parseExpression()
		if err != nil {
			return nil, err
		}
	}

	if p.match1(RPAREN) {
		p.step()
	}

	body, err := p.parseStatement()
	if err != nil {
		return nil, err
	}

	children := []*ASTNode{}
	if init != nil {
		children = append(children, init)
	}
	if cond != nil {
		children = append(children, cond)
	}
	if incr != nil {
		children = append(children, incr)
	}
	children = append(children, body)

	return p.newNode(ASTNode{
		Type:        NodeFor,
		Children:    children,
		ASTLoopMeta: &ASTLoopMeta{ForInit: init, ForCond: cond, ForIncr: incr, ForBody: body},
	}), nil
}

func (p *Parser) parseSwitch() (*ASTNode, error) {
	p.advance() // skip 'switch'

	if !p.match1(LPAREN) {
		return nil, fmt.Errorf("expected '(' after switch")
	}
	p.step()

	expr, err := p.parseExpression()
	if err != nil {
		return nil, err
	}

	if !p.match1(RPAREN) {
		return nil, fmt.Errorf("expected ')' after switch expression")
	}
	p.step()

	if !p.match1(LBRACE) {
		return nil, fmt.Errorf("expected '{' for switch body")
	}
	p.step()

	cases := []*ASTNode{}
	var defaultCase *ASTNode

	for !p.match1(RBRACE) && !p.isAtEnd() {
		if p.match1(CASE) {
			caseNode, err := p.parseCase()
			if err != nil {
				return nil, err
			}
			cases = append(cases, caseNode)
		} else if p.match1(DEFAULT) {
			p.step()
			if !p.match1(COLON) {
				return nil, fmt.Errorf("expected ':' after default")
			}
			p.step()

			// Parse statements until next case/default/}
			stmts := []*ASTNode{}
			for !p.match3(CASE, DEFAULT, RBRACE) && !p.isAtEnd() {
				stmt, err := p.parseStatement()
				if err != nil {
					return nil, err
				}
				stmts = append(stmts, stmt)
			}

			defaultCase = p.newNode(ASTNode{
				Type:     NodeCase,
				Value:    "default",
				Children: stmts,
			})
		} else {
			return nil, fmt.Errorf("expected 'case' or 'default' in switch")
		}
	}

	if !p.match1(RBRACE) {
		return nil, fmt.Errorf("expected '}' at end of switch")
	}
	p.step()

	children := []*ASTNode{expr}
	children = append(children, cases...)
	if defaultCase != nil {
		children = append(children, defaultCase)
	}

	return p.newNode(ASTNode{
		Type:     NodeSwitch,
		Children: children,
	}), nil
}

func (p *Parser) parseCase() (*ASTNode, error) {
	p.advance() // skip 'case'

	value, err := p.parseExpression()
	if err != nil {
		return nil, err
	}

	if !p.match1(COLON) {
		return nil, fmt.Errorf("expected ':' after case value")
	}
	p.step()

	// Parse statements until next case/default/}
	stmts := []*ASTNode{}
	for !p.match3(CASE, DEFAULT, RBRACE) && !p.isAtEnd() {
		stmt, err := p.parseStatement()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, stmt)
	}

	// First child is the case value, rest are statements
	children := []*ASTNode{value}
	children = append(children, stmts...)

	return p.newNode(ASTNode{
		Type:     NodeCase,
		Children: children,
	}), nil
}

func (p *Parser) parseExpression() (*ASTNode, error) {
	// Comma operator (lowest precedence): a, b evaluates both, yields b.
	// Separators (call args, init lists, declarators) use parseAssignment
	// directly and are unaffected.
	first, err := p.parseAssignment()
	if err != nil {
		return nil, err
	}
	if !p.match1(COMMA) {
		return first, nil
	}
	children := []*ASTNode{first}
	for p.match1(COMMA) {
		p.step()
		next, err := p.parseAssignment()
		if err != nil {
			return nil, err
		}
		children = append(children, next)
	}
	return p.newNode(ASTNode{
		Type:     NodeComma,
		Children: children,
	}), nil
}

func (p *Parser) parseAssignment() (*ASTNode, error) {
	left, err := p.parseTernary()
	if err != nil {
		return nil, err
	}

	if p.match1(ASSIGN) || p.match1(PLUSASSIGN) || p.match1(MINUSASSIGN) || p.match1(STARASSIGN) || p.match1(SLASHASSIGN) || p.match1(PERCENTASSIGN) || p.match1(LSHIFTASSIGN) || p.match1(RSHIFTASSIGN) || p.match1(BANDASSIGN) || p.match1(BORASSIGN) || p.match1(BXORASSIGN) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseAssignment()
		if err != nil {
			return nil, err
		}

		return p.newNode(ASTNode{Type: NodeAssignment, Operator: op, Children: []*ASTNode{left, right}}), nil
	}

	return left, nil
}

func (p *Parser) parseTernary() (*ASTNode, error) {
	cond, err := p.parseLogicalOr()
	if err != nil {
		return nil, err
	}

	if p.match1(QUESTION) {
		p.step()

		thenExpr, err := p.parseExpression()
		if err != nil {
			return nil, err
		}

		if !p.match1(COLON) {
			return nil, fmt.Errorf("expected :")
		}
		p.step()

		elseExpr, err := p.parseTernary()
		if err != nil {
			return nil, err
		}

		return p.newNode(ASTNode{Type: NodeTernary, Children: []*ASTNode{cond, thenExpr, elseExpr}}), nil
	}

	return cond, nil
}

func (p *Parser) parseLogicalOr() (*ASTNode, error) {
	left, err := p.parseLogicalAnd()
	if err != nil {
		return nil, err
	}

	for p.match1(LOR) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseLogicalAnd()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseLogicalAnd() (*ASTNode, error) {
	left, err := p.parseBitwiseOr()
	if err != nil {
		return nil, err
	}

	for p.match1(LAND) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseBitwiseOr()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseBitwiseOr() (*ASTNode, error) {
	left, err := p.parseBitwiseXor()
	if err != nil {
		return nil, err
	}

	for p.match1(BOR) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseBitwiseXor()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseBitwiseXor() (*ASTNode, error) {
	left, err := p.parseBitwiseAnd()
	if err != nil {
		return nil, err
	}

	for p.match1(BXOR) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseBitwiseAnd()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseBitwiseAnd() (*ASTNode, error) {
	left, err := p.parseEquality()
	if err != nil {
		return nil, err
	}

	for p.match1(BAND) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseEquality()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseEquality() (*ASTNode, error) {
	left, err := p.parseComparison()
	if err != nil {
		return nil, err
	}

	for p.match2(EQ, NE) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseComparison()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseComparison() (*ASTNode, error) {
	left, err := p.parseShift()
	if err != nil {
		return nil, err
	}

	for p.match1(LT) || p.match1(LE) || p.match1(GT) || p.match1(GE) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseShift()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseShift() (*ASTNode, error) {
	left, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}

	for p.match2(LSHIFT, RSHIFT) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseAdditive()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseAdditive() (*ASTNode, error) {
	left, err := p.parseMultiplicative()
	if err != nil {
		return nil, err
	}

	for p.match2(PLUS, MINUS) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseMultiplicative()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseMultiplicative() (*ASTNode, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}

	for p.match3(STAR, SLASH, PERCENT) {
		op := p.current().Lexeme
		p.step()

		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}

		left = p.newNode(ASTNode{Type: NodeBinaryOp, Operator: op, Children: []*ASTNode{left, right}})
	}

	return left, nil
}

func (p *Parser) parseUnary() (*ASTNode, error) {
	if p.match1(MINUS) || p.match1(LNOT) || p.match1(BNOT) || p.match1(BAND) || p.match1(STAR) || p.match1(INC) || p.match1(DEC) {
		op := p.current().Lexeme
		p.step()

		operand, err := p.parseUnary()
		if err != nil {
			return nil, err
		}

		return p.newNode(ASTNode{Type: NodeUnaryOp, Operator: op, Children: []*ASTNode{operand}}), nil
	}

	return p.parsePostfix()
}

func (p *Parser) parsePostfix() (*ASTNode, error) {
	left, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}

	for {
		if p.match2(INC, DEC) {
			op := p.current().Lexeme
			p.step()
			left = p.newNode(ASTNode{Type: NodeUnaryOp, Operator: op + "_post", Children: []*ASTNode{left}})
		} else if p.match1(LBRACKET) {
			p.step()
			index, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			if !p.match1(RBRACKET) {
				return nil, fmt.Errorf("expected ]")
			}
			p.step()
			left = p.newNode(ASTNode{Type: NodeArrayAccess, Children: []*ASTNode{left, index}})
		} else if p.match2(DOT, ARROW) {
			op := p.current().Lexeme
			p.step()
			if !p.match1(IDENTIFIER) {
				return nil, fmt.Errorf("expected identifier")
			}
			member := p.current().Lexeme
			p.step()
			left = p.newNode(ASTNode{Type: NodeMemberAccess, Operator: op, MemberName: member, IsPointer: op == "->", Children: []*ASTNode{left}})
		} else if p.match1(LPAREN) {
			// Call through any postfix expression: fn(), cb.fn(), (*fp)().
			p.step()
			args := make([]*ASTNode, 0, 4)
			for !p.match1(RPAREN) && !p.match1(EOF) {
				arg, err := p.parseAssignment()
				if err != nil {
					return nil, err
				}
				args = append(args, arg)
				if p.match1(COMMA) {
					p.step()
				}
			}
			if p.match1(RPAREN) {
				p.step()
			}
			left = p.newNode(ASTNode{
				Type:     NodeCall,
				Target:   left,
				Children: args,
			})
		} else {
			break
		}
	}

	return left, nil
}

func (p *Parser) parsePrimary() (*ASTNode, error) {
	// Number
	if p.match1(NUMBER) {
		value := p.current().Lexeme
		p.step()
		value, dataType := typeNumberLiteral(value)
		// Number literals keep their original spelling; constant folding
		// parses it only when a compile-time integer is required.
		return p.newNode(ASTNode{
			Type:     NodeNumber,
			Value:    value,
			DataType: dataType,
		}), nil
	}

	// sizeof operator
	if p.match1(SIZEOF) {
		p.step()

		// sizeof unary-expression: `sizeof p->id`, `sizeof *p`. The
		// unparenthesized form takes a unary-expression operand
		// (so `sizeof a + b` stays (sizeof a) + b, not sizeof(a+b)).
		if !p.match1(LPAREN) {
			expr, err := p.parseUnary()
			if err != nil {
				return nil, err
			}
			return p.newNode(ASTNode{
				Type:     NodeSizeof,
				Children: []*ASTNode{expr},
			}), nil
		}

		// sizeof(type) or sizeof(expr)
		p.step()

		// Try to parse as a type
		var sizeVal int
		if (p.match1(INT) || p.match1(CHAR_KW) || p.match1(VOID) || p.match1(FLOAT) || p.match1(DOUBLE) || p.match1(STRUCT) || p.match1(UNION) || p.match1(UNSIGNED) || p.match1(SIGNED) || p.match1(LONG) || p.match1(SHORT)) || p.isTypeName() || p.pointerTypeNameAhead() {
			// Type
			typeName := p.parseType()
			sizeVal = p.getTypeSize(typeName)
		} else {
			// Expression form: defer to selection (needs scope info for
			// array totals; the parser has no symbol table).
			expr, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			if !p.match1(RPAREN) {
				return nil, fmt.Errorf("expected ')' after sizeof")
			}
			p.step()

			return p.newNode(ASTNode{
				Type:     NodeSizeof,
				Children: []*ASTNode{expr},
			}), nil
		}

		if !p.match1(RPAREN) {
			return nil, fmt.Errorf("expected ')' after sizeof")
		}
		p.step()

		return p.newNode(ASTNode{
			Type:  NodeNumber,
			Value: strconv.Itoa(sizeVal),
		}), nil
	}

	// String (with adjacent-string-literal concatenation, as in C:
	// "a" "b" -> "ab"). Sea used to take only the first literal, which
	// truncated global char* initializers like ahoy_lit_vs to "#version 330\\n"
	// and left the shader unusable.
	if p.match1(STRING) {
		value := p.current().Lexeme
		p.step()
		for p.match1(STRING) {
			value += p.current().Lexeme
			p.step()
		}
		return p.newNode(ASTNode{
			Type:  NodeString,
			Value: value,
		}), nil
	}

	// Character
	if p.match1(CHAR) {
		lexeme := p.current().Lexeme
		p.step()

		// Convert character literal to numeric value
		var charValue int
		if len(lexeme) == 0 {
			return nil, fmt.Errorf("empty character literal")
		} else if lexeme[0] == '\\' && len(lexeme) > 1 {
			// Escape sequence
			switch lexeme[1] {
			case '0':
				charValue = 0
			case 'n':
				charValue = 10
			case 't':
				charValue = 9
			case 'r':
				charValue = 13
			case '\\':
				charValue = 92
			case '\'':
				charValue = 39
			case '"':
				charValue = 34
			default:
				charValue = int(lexeme[1])
			}
		} else {
			// Regular character
			charValue = int(lexeme[0])
		}

		return p.newNode(ASTNode{
			Type:  NodeNumber,
			Value: strconv.Itoa(charValue),
		}), nil
	}

	// Identifier or function call
	if p.match1(IDENTIFIER) {
		name := p.current().Lexeme
		p.step()

		// __builtin_offsetof(Type, member[.sub...]) — compile-time constant.
		if name == "__builtin_offsetof" && p.match1(LPAREN) {
			p.step()
			typeName := p.parseType()
			if !p.match1(COMMA) {
				return nil, fmt.Errorf("expected ',' in __builtin_offsetof")
			}
			p.step()
			memberPath := ""
			for {
				if !p.match1(IDENTIFIER) {
					return nil, fmt.Errorf("expected member name in __builtin_offsetof")
				}
				memberPath += p.current().Lexeme
				p.step()
				if p.match1(DOT) {
					memberPath += "."
					p.step()
					continue
				}
				break
			}
			if !p.match1(RPAREN) {
				return nil, fmt.Errorf("expected ')' in __builtin_offsetof")
			}
			p.step()
			return p.newNode(ASTNode{
				Type:     NodeOffsetof,
				DataType: typeName,
				Value:    memberPath,
			}), nil
		}

		// Function call
		if p.match1(LPAREN) {
			p.step()

			args := []*ASTNode{}
			for !p.match1(RPAREN) && !p.match1(EOF) {
				arg, err := p.parseAssignment()
				if err != nil {
					return nil, err
				}
				args = append(args, arg)

				if p.match1(COMMA) {
					p.step()
				}
			}

			if p.match1(RPAREN) {
				p.step()
			}

			if p.curFunc != nil && (name == "va_start" || name == "__builtin_va_start") {
				p.curFunc.HasVaStart = true
			}
			return p.newNode(ASTNode{
				Type:     NodeCall,
				Name:     name,
				Children: args,
			}), nil
		}

		// Variable
		return p.newNode(ASTNode{
			Type:    NodeIdentifier,
			VarName: name,
		}), nil
	}

	// Parenthesized expression or statement expression
	if p.match1(LPAREN) {
		p.step()

		// Check for statement expression: ({ statements; expr; })
		if p.match1(LBRACE) {
			return p.parseStatementExpression()
		}

		// Compound literal with a type declared in a skipped header:
		// `(Some_return){.a = ..., .b = ...}`. The type name is unknown to the
		// parser (its header was skipped), but the `IDENT ) { .field =` shape
		// is unambiguous. Handle it before the cast heuristic.
		if p.match1(IDENTIFIER) && p.pos+2 < len(p.tokens) &&
			p.tokens[p.pos+1].Type == RPAREN && p.tokens[p.pos+2].Type == LBRACE {
			typeName := p.current().Lexeme
			p.step() // identifier
			p.step() // )
			return p.parseCompoundLiteral(typeName)
		}

		// Check for cast: (typename)
		// We need to distinguish (Type)expr from (expr)
		// Strategy: A cast has the pattern: ( type-specifiers * ) where there's a ) after the type
		// Use lookahead to check if this looks like a cast before committing

		isCast := false

		// Definite type keywords indicate a cast
		if p.match1(INT) || p.match1(CHAR_KW) || p.match1(FLOAT) || p.match1(DOUBLE) || p.match1(VOID) || p.match1(UNSIGNED) || p.match1(SIGNED) || p.match1(LONG) || p.match1(SHORT) || p.match1(CONST) {
			isCast = true
		} else if p.match2(STRUCT, UNION) {
			// struct/union is definitely a type
			isCast = true
		} else if p.match1(IDENTIFIER) {
			// A pointer cast to a typedef from a skipped header, e.g.
			// `(SDL_GPUTexture**)calloc(...)`, is unambiguous.
			if p.pointerTypeNameAhead() {
				isCast = true
			}
			if p.isTypeName() && p.pos+1 < len(p.tokens) {
				nextToken := p.tokens[p.pos+1]
				if nextToken.Type == STAR || nextToken.Type == RPAREN || nextToken.Type == LBRACKET {
					isCast = true
				} else if nextToken.Type == LPAREN && p.pos+2 < len(p.tokens) && p.tokens[p.pos+2].Type == STAR {
					isCast = true
				}
			}
		}

		if isCast {
			// Parse as cast
			castType := p.parseType()
			// Array compound literals carry their declarator suffix inside
			// the parentheses: (T[]){...}, (T[4]){...}. parseType handles
			// the element type; preserve the brackets for exCompound.
			for p.match1(LBRACKET) {
				castType += "["
				p.step()
				if !p.match1(RBRACKET) {
					dim, derr := p.parseExpression()
					if derr != nil {
						return nil, derr
					}
					castType += dim.Value
				}
				if !p.match1(RBRACKET) {
					return nil, fmt.Errorf("expected ] in array compound literal type")
				}
				castType += "]"
				p.step()
			}
			if p.match1(LPAREN) {
				// Function-pointer cast: (ret (*)(params)). The value
				// passes through (all pointers are addresses); the type
				// marks it callable through for indirect calls.
				p.advance() // (
				if !p.match1(STAR) {
					return nil, fmt.Errorf("expected * in function pointer cast")
				}
				p.step()
				if !p.match1(RPAREN) {
					return nil, fmt.Errorf("expected ) in function pointer cast")
				}
				p.step()
				// Pointer-to-array cast: (char (*)[64])expr. The value is
				// an address; keep the bounds in the spelling so indexing
				// the result uses the element stride.
				if p.match1(LBRACKET) {
					suffix, derr := p.parseBracketDims()
					if derr != nil {
						return nil, derr
					}
					if !p.match1(RPAREN) {
						return nil, fmt.Errorf("expected ) after pointer-to-array cast")
					}
					p.step()
					expr, xerr := p.parseUnary()
					if xerr != nil {
						return nil, xerr
					}
					return p.newNode(ASTNode{
						Type:     NodeCast,
						DataType: castType + suffix + "*",
						Children: []*ASTNode{expr},
					}), nil
				}
				if !p.match1(LPAREN) {
					return nil, fmt.Errorf("expected (params) in function pointer cast")
				}
				depth := 0
				for !p.match1(EOF) {
					if p.match1(LPAREN) {
						depth++
					} else if p.match1(RPAREN) {
						depth--
						if depth == 0 {
							p.step()
							break
						}
					}
					p.step()
				}
				if !p.match1(RPAREN) {
					return nil, fmt.Errorf("expected ) after function pointer cast")
				}
				p.step()
				expr, err := p.parseUnary()
				if err != nil {
					return nil, err
				}
				return p.newNode(ASTNode{
					Type:     NodeCast,
					DataType: castType + "*",
					Children: []*ASTNode{expr},
				}), nil
			}
			if p.match1(RPAREN) {
				p.step()

				// Check for compound literal: (Type){...}
				if p.match1(LBRACE) {
					return p.parseCompoundLiteral(castType)
				}

				// Regular cast: (Type)expr
				expr, err := p.parseUnary()
				if err != nil {
					return nil, err
				}
				return p.newNode(ASTNode{
					Type:     NodeCast,
					DataType: castType,
					Children: []*ASTNode{expr},
				}), nil
			}
			// If no RPAREN, this is a parse error
			return nil, fmt.Errorf("expected ) after type in cast at line %d", p.current().Line)
		}

		// Not a cast, parse as regular parenthesized expression
		expr, err := p.parseExpression()
		if err != nil {
			return nil, fmt.Errorf("error in parenthesized expression: %w", err)
		}

		if !p.match1(RPAREN) {
			return nil, fmt.Errorf("expected ) at line %d, got %s (after parsing expression starting at line %d)", p.current().Line, p.current().Lexeme, p.tokens[p.pos-10].Line)
		}
		p.step()

		return expr, nil
	}

	if os.Getenv("SEA_DBG_PRI") != "" {
		lo := p.pos - 24
		if lo < 0 {
			lo = 0
		}
		for i := lo; i <= p.pos && i < len(p.tokens); i++ {
			fmt.Fprintf(os.Stderr, "  DBG[%d] line=%d type=%s lex=%q\n", i, p.tokens[i].Line, p.tokens[i].Type, p.tokens[i].Lexeme)
		}
	}
	return nil, fmt.Errorf("unexpected token: %s at line %d", p.current().Lexeme, p.current().Line)
}

// typeNumberLiteral splits a numeric lexeme (which may carry U/L suffixes)
// into clean digits and its C type. Unsuffixed decimals get their type by
// magnitude (int -> long -> unsigned long); suffixes force the type.
// Clean digits matter: suffixes in immediates don't assemble, and huge
// values are silently truncated to 32 bits without a 64-bit type.
func typeNumberLiteral(lexeme string) (digits string, dataType string) {
	// Floats (but not hex integers, whose E is a digit).
	isHex := len(lexeme) >= 2 && lexeme[0] == '0' && (lexeme[1] == 'x' || lexeme[1] == 'X')
	if !isHex {
		// Fast path: short decimal integers are always "int" (no suffix,
		// no dot/exponent). 9 digits always fit in int32; longer strings
		// fall through to the precise path below.
		if len(lexeme) <= 9 {
			simple := true
			for i := 0; i < len(lexeme); i++ {
				c := lexeme[i]
				if c < '0' || c > '9' {
					simple = false
					break
				}
			}
			if simple {
				return lexeme, "int"
			}
		}
	}
	if strings.Contains(lexeme, ".") || (!isHex && (strings.Contains(lexeme, "e") || strings.Contains(lexeme, "E"))) {
		// Strip a float suffix (1.0f); single precision is its own type —
		// without this, float slots got truncated double bits (zeros).
		if strings.HasSuffix(lexeme, "f") || strings.HasSuffix(lexeme, "F") {
			return lexeme[:len(lexeme)-1], "float"
		}
		return lexeme, "double"
	}
	// Split trailing integer suffix [uUlL]+.
	i := len(lexeme)
	for i > 0 && strings.ContainsRune("uUlL", rune(lexeme[i-1])) {
		i--
	}
	suffix := lexeme[i:]
	digits = lexeme[:i]
	hasU := strings.ContainsAny(suffix, "uU")
	longs := strings.Count(strings.ToLower(suffix), "l")
	switch {
	case longs >= 2 && hasU:
		return digits, "unsigned long long"
	case longs >= 2:
		return digits, "long long"
	case longs == 1 && hasU:
		return digits, "unsigned long"
	case longs == 1:
		return digits, "long"
	case hasU:
		return digits, "unsigned int"
	}
	// No suffix: type by magnitude (decimal rules; hex also fits below).
	if v, err := strconv.ParseUint(digits, 0, 64); err == nil {
		if v <= 2147483647 {
			return digits, "int"
		}
		if v <= 9223372036854775807 {
			return digits, "long"
		}
		return digits, "unsigned long"
	}
	return digits, "int"
}

// parseArrayInitializer parses `{...}` for an array declaration whose
// element type is elemType. A nested brace is one ELEMENT, parsed as a
// compound literal of elemType — not a member index of a struct literal.
// parseCompoundLiteral's member lookup sent `stbtt__edge a[6] = {{...}}`
// element 0 through member 0 (a float), found no nested struct for the
// brace, and silently skipped every brace, leaving the array zeroed.
// Only struct/union element types and single dimensions use this path;
// scalar and multi-dimensional arrays keep the old behavior.
func (p *Parser) parseArrayInitializer(elemType string) (*ASTNode, error) {
	if !p.match1(LBRACE) {
		return nil, fmt.Errorf("expected { for array initializer")
	}
	p.step()

	initValues := []*ASTNode{}
	for !p.match1(RBRACE) && !p.match1(EOF) {
		if p.match1(LBRACE) {
			// One struct/union element.
			elem, err := p.parseCompoundLiteral(elemType)
			if err != nil {
				return nil, err
			}
			initValues = append(initValues, elem)
		} else {
			value, err := p.parseAssignment()
			if err != nil {
				return nil, err
			}
			initValues = append(initValues, value)
		}
		if p.match1(COMMA) {
			p.step()
		} else {
			break
		}
	}
	if !p.match1(RBRACE) {
		return nil, fmt.Errorf("expected } at end of array initializer")
	}
	p.step()

	node := p.newNode(ASTNode{
		Type:       NodeCompoundLiteral,
		DataType:   elemType,
		ASTVarMeta: &ASTVarMeta{InitFields: make([]string, len(initValues))}, // all positional
		Children:   initValues,
	})
	p.multiRetCompounds = append(p.multiRetCompounds, node)
	return node, nil
}

func (p *Parser) parseCompoundLiteral(typeName string) (*ASTNode, error) {
	// Parse compound literal: {.field1=val1, .field2=val2, ...}
	// or positional: {val1, val2, ...}

	// Resolve typedef. Storage classes belong to the declared object, not
	// the compound literal's type (e.g. `static Texture2D t = {0}`).
	resolvedType := p.resolveTypedef(strings.TrimSpace(typeName))
	for {
		trimmed := false
		for _, q := range []string{"static ", "const ", "volatile ", "extern ", "register ", "inline "} {
			if strings.HasPrefix(resolvedType, q) {
				resolvedType = strings.TrimSpace(strings.TrimPrefix(resolvedType, q))
				trimmed = true
				break
			}
		}
		if !trimmed {
			break
		}
	}

	if !p.match1(LBRACE) {
		return nil, fmt.Errorf("expected { for compound literal")
	}
	p.step()

	initFields := []string{}
	initValues := []*ASTNode{}
	idx := 0

	for !p.match1(RBRACE) && !p.match1(EOF) {
		// Check for designated initializer: .fieldname = value
		if p.match1(DOT) {
			p.step()

			if !p.match1(IDENTIFIER) {
				return nil, fmt.Errorf("expected field name after .")
			}
			fieldName := p.current().Lexeme
			p.step()

			if !p.match1(ASSIGN) {
				return nil, fmt.Errorf("expected = after field name")
			}
			p.step()

			value, err := p.parseAssignment()
			if err != nil {
				return nil, err
			}

			initFields = append(initFields, fieldName)
			initValues = append(initValues, value)
		} else {
			// Positional initializer. A nested brace is a struct/union
			// literal for the corresponding member.
			if p.match1(LBRACE) {
				nestedType := typeName
				sdName := strings.TrimSpace(typeName)
				for _, q := range []string{"struct ", "union "} {
					sdName = strings.TrimSpace(strings.TrimPrefix(sdName, q))
				}
				if sd, ok := p.structs[sdName]; ok && idx < len(sd.Members) {
					nt := sd.Members[idx].Type
					if bracketIdx := strings.Index(nt, "["); bracketIdx >= 0 {
						nt = strings.TrimSpace(nt[:bracketIdx])
					}
					nestedType = nt
				}
				nestedSDName := strings.TrimSpace(nestedType)
				for _, q := range []string{"struct ", "union "} {
					nestedSDName = strings.TrimSpace(strings.TrimPrefix(nestedSDName, q))
				}
				if _, ok := p.structs[nestedSDName]; ok {
					nested, err := p.parseCompoundLiteral(nestedType)
					if err != nil {
						return nil, err
					}
					initFields = append(initFields, "")
					initValues = append(initValues, nested)
				} else {
					// Skip the brace (scalar/array initializer)
					depth := 0
					for !p.match1(EOF) {
						if p.match1(LBRACE) {
							depth++
						}
						if p.match1(RBRACE) {
							depth--
							if depth == 0 {
								p.step()
								break
							}
						}
						p.step()
					}
					initFields = append(initFields, "")
					initValues = append(initValues, p.newNode(ASTNode{Type: NodeNumber, Value: "0"}))
				}
			} else {
				value, err := p.parseAssignment()
				if err != nil {
					return nil, err
				}

				initFields = append(initFields, "") // Empty string means positional
				initValues = append(initValues, value)
			}
		}

		if p.match1(COMMA) {
			p.step()
			idx++
		} else {
			break
		}
	}

	if !p.match1(RBRACE) {
		return nil, fmt.Errorf("expected } at end of compound literal")
	}
	p.step()

	// `(struct Name*){ 0 }` is a scalar compound literal (pointer), not an
	// aggregate. Represent it as a cast of its single initializer so the
	// backend does not look up a struct literally named "Name*".
	if strings.HasSuffix(strings.TrimSpace(resolvedType), "*") && len(initValues) == 1 {
		return p.newNode(ASTNode{
			Type:     NodeCast,
			DataType: resolvedType,
			Children: initValues,
		}), nil
	}
	node := p.newNode(ASTNode{
		Type:       NodeCompoundLiteral,
		DataType:   resolvedType,
		ASTVarMeta: &ASTVarMeta{InitFields: initFields},
		Children:   initValues,
	})
	p.multiRetCompounds = append(p.multiRetCompounds, node)
	return node, nil
}

func (p *Parser) parseStatementExpression() (*ASTNode, error) {
	// Parse statement expression: ({ statements; result_expr; })
	// This is a GCC extension used heavily in macros

	if !p.match1(LBRACE) {
		return nil, fmt.Errorf("expected { for statement expression")
	}
	p.step()

	statements := []*ASTNode{}
	var resultExpr *ASTNode

	// Parse statements until we hit the last expression
	for !p.match1(RBRACE) && !p.match1(EOF) {
		stmt, err := p.parseStatement()
		if err != nil {
			return nil, err
		}
		if stmt == nil {
			// Empty statement (`;`) or a skipped _Static_assert. Keep
			// parsing, but never append nil: a trailing `;` before `}`
			// used to make lastStmt nil and panic below.
			continue
		}
		statements = append(statements, stmt)
	}

	if !p.match1(RBRACE) {
		return nil, fmt.Errorf("expected } at end of statement expression")
	}
	p.step()

	if !p.match1(RPAREN) {
		return nil, fmt.Errorf("expected ) after statement expression")
	}
	p.step()

	// The last statement should be an expression that yields the result
	// For now, we'll wrap all statements in a block and return the last one
	if len(statements) > 0 {
		lastStmt := statements[len(statements)-1]

		// If last statement is an expression statement, use its value
		if lastStmt.Type == NodeExprStmt && len(lastStmt.Children) > 0 {
			resultExpr = lastStmt.Children[0]
			statements = statements[:len(statements)-1]
		} else {
			resultExpr = lastStmt
			statements = statements[:len(statements)-1]
		}
	}

	// Create a block with all statements except the last
	// and return the result expression wrapped in the block context
	if len(statements) > 0 {
		block := p.newNode(ASTNode{
			Type:     NodeBlock,
			Children: statements,
		})

		// Wrap in a temporary assignment pattern
		// This makes the IR generator handle it like: { stmts; tmp = expr; } return tmp;
		if resultExpr != nil {
			block.Children = append(block.Children, p.newNode(ASTNode{
				Type:     NodeExprStmt,
				Children: []*ASTNode{resultExpr},
			}))
		}

		return block, nil
	}

	return resultExpr, nil
}
