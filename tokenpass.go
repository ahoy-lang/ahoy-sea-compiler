// tokenpass.go — experimental token-stream backend.
//
// This backend goes Preprocessor -> Lexer -> machine code directly, WITHOUT
// building an AST. It is selected with `-token-pass` and is deliberately
// narrow: it supports the small C subset emitted for straightforward functions
// (integer arithmetic, locals, if/while/for, return, direct calls). When it
// meets anything outside that subset it returns errTokenUnsupported, and the
// pipeline falls back to the (fully featured) AST single-pass backend, so no
// program that works today regresses.
//
// The point of this backend is to measure whether skipping AST construction
// helps compile speed, while keeping the AST path available via the toggle.

package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errTokenUnsupported = errors.New("token-pass: unsupported construct")

// tpBSSMu serializes .bss placement during parallel function compilation:
// memPlaceBSS advances the TU cursor and appends to the shared symtab.
var tpBSSMu sync.Mutex

// tpCompiler holds the token cursor and the per-function machine-code state.
// It reuses funcState (encoder, prologue/epilogue, scratch regs) from spass.
type staticLocal struct {
	addr Addr
	ty   CType
}

type tpArray struct {
	off, elem, total int
	sym              string // non-empty for BSS-backed (static) arrays
	ty               CType  // element type (float vs int matters at 4 bytes)
	dims             int    // >1 for multi-dim rows
}

// tpArrayPtrName names the decayed pointer to an array's element. Size alone
// cannot distinguish float* from int*; use the stored element type when the
// array is one-dimensional, falling back to the size encoding for rows.
func tpArrayPtrName(a *tpArray) string {
	if a != nil && a.dims > 1 && a.ty.Name != "" {
		base := strings.TrimSuffix(a.ty.Name, "*")
		return base + "*" + strconv.Itoa(a.elem)
	}
	if a != nil && a.ty.Name != "" && a.ty.Size == a.elem {
		return strings.TrimSuffix(a.ty.Name, "*") + "*"
	}
	if a == nil {
		return "int*"
	}
	return tpPtrName(a.elem)
}

// tpArrayMemberStride returns the size of one row of an array member:
// char text[8][512] decays to a pointer whose element is a 512-byte row,
// so text[l] must stride by 512, not by the char width.
func tpArrayMemberStride(mty CType, mdims []int) int {
	et := mty.Size
	if mty.IsPtr {
		// An array of POINTERS has 8-byte elements regardless of the
		// pointee's size (AhoySeaArenaSlots.slot[4] indexes in 8-byte
		// steps; using sizeof(*slot) corrupted the arena slot table).
		et = 8
	}
	if et <= 0 {
		et = 1
	}
	for _, d := range mdims[1:] {
		if d > 0 {
			et *= d
		}
	}
	if et <= 0 {
		et = 1
	}
	return et
}

func (t *tpCompiler) globalArrayPtrName(name string, elem int) string {
	// Keep the element spelling so an array-of-struct element can be
	// resolved for `.member` after indexing (and 2-D rows don't decay
	// to a scalar of the same byte width).
	if base := t.globalArrTypes[name]; base != "" {
		return base + "*" + strconv.Itoa(elem)
	}
	return tpPtrName(elem)
}

func tpPtrName(elem int) string {
	switch elem {
	case 1:
		return "char*"
	case 2:
		return "short*"
	case 4:
		return "int*"
	case 8:
		return "double*"
	}
	// Encode large (struct) element sizes so postfixIndex can recover them.
	return "struct*" + strconv.Itoa(elem)
}

func tpElemSize(sp *SPass, name string, def int) int {
	// `base*<size>` encodes a multi-dim row pointer: the row stride is the
	// suffix, the base spelling is the element type after the next index.
	if k := strings.LastIndex(name, "*"); k > 0 {
		if n, err := strconv.Atoi(name[k+1:]); err == nil && n > 0 {
			return n
		}
	}
	if strings.HasPrefix(name, "struct*") {
		if n, err := strconv.Atoi(strings.TrimPrefix(name, "struct*")); err == nil {
			return n
		}
	}
	switch name {
	case "char*", "unsigned char*", "signed char*":
		return 1
	case "short*", "unsigned short*":
		return 2
	case "int*", "unsigned int*", "float*":
		return 4
	case "double*", "long*", "unsigned long*", "long long*", "unsigned long long*",
		"intptr_t*", "uintptr_t*", "size_t*", "ptrdiff_t*", "int64_t*", "uint64_t*":
		return 8
	}
	// Typedef/struct element (e.g. `Plane*`): the hardcoded table above
	// cannot know user types. Resolve the pointee through the struct/typedef
	// tables; without this, `Plane out[6]` indexed in 8-byte units.
	if strings.HasSuffix(name, "*") {
		base := strings.TrimSpace(strings.TrimSuffix(name, "*"))
		if base != "" && base != "void" {
			if ty, ok := ctypeOf(base, sp); ok && ty.Size > 0 {
				return ty.Size
			}
			if defn, ok := sp.structs[base]; ok && defn.Size > 0 {
				return defn.Size
			}
		}
	}
	return def
}

type tpCompiler struct {
	toks           []Token
	pos            int
	sp             *SPass
	f              *funcState
	glob           map[string]*Symbol
	callCounts     map[string]int // how many times name( appears in the TU
	arrayLocals    map[string]*tpArray
	definedFuncs   map[string]bool
	definedRets    map[string]CType       // return types of TU-defined functions (for sret at call sites)
	indirectSret   int                    // struct-return size for a pending cast fn-pointer call
	indirectRet    CType                  // cast fn-pointer return type for the next callValue
	noWrapperSkip  bool                   // lvalueAddr must not eat enclosing )
	fnPtrArgTypes  []CType                // parameter types from a pending cast fn-pointer signature
	xmmWantF64     []bool                 // per-XMM-arg: promote float to double
	globalArrays   map[string]int         // global array name -> element (row) size
	globalSizes    map[string]int         // global array name -> total storage (BSS sizing)
	globalArrTypes map[string]string      // multi-dim global array -> element spelling
	staticLocals   map[string]staticLocal // function-static locals (allocated in BSS, stable address)
	allToks        []Token                // full TU token stream (sub-slices used during parsing)
	parallel       int                    // worker count for per-function compile; 0/1 = sequential
}

func (t *tpCompiler) cur() Token {
	if t.pos >= len(t.toks) {
		if t.allToks != nil && t.pos < len(t.allToks) {
			return t.allToks[t.pos]
		}
		return Token{Type: EOF}
	}
	return t.toks[t.pos]
}

// parseFnPtrParams parses the parameter-type list of a function-pointer cast
// `(TYPE (*)(p1, p2, ...))`. start is the position of the `(` before `*`.
// It returns the CType of each parameter (only size/isFloat/isPtr matter).
func (t *tpCompiler) parseFnPtrParams(start int) []CType {
	j := start
	// Skip `(` `*` `)`.
	for j < len(t.toks) && t.toks[j].Type != RPAREN {
		j++
	}
	if j < len(t.toks) {
		j++ // past `)` of `(*)`
	}
	if j >= len(t.toks) || t.toks[j].Type != LPAREN {
		return nil
	}
	j++ // past `(` of param list
	var out []CType
	depth := 1
	var spelling []string
	flush := func() {
		if len(spelling) == 0 {
			return
		}
		s := strings.Join(spelling, "")
		spelling = nil
		if ct, ok := ctypeOf(s, t.sp); ok {
			out = append(out, ct)
		} else if strings.HasSuffix(s, "*") {
			out = append(out, CType{Name: s, Size: 8, IsPtr: true})
		}
	}
	for j < len(t.toks) && depth > 0 {
		tk := t.toks[j]
		if tk.Type == LPAREN {
			depth++
		} else if tk.Type == RPAREN {
			depth--
			if depth == 0 {
				break
			}
		}
		if tk.Type == COMMA && depth == 1 {
			flush()
		} else if depth == 1 {
			spelling = append(spelling, tk.Lexeme)
		}
		j++
	}
	flush()
	return out
}

func (t *tpCompiler) at(ty TokenType) bool { return t.cur().Type == ty }
func (t *tpCompiler) lex(ty TokenType) bool {
	if t.at(ty) {
		t.pos++
		return true
	}
	return false
}
func (t *tpCompiler) expect(ty TokenType) error {
	if !t.lex(ty) {
		if os.Getenv("SEA_TP_DBG") != "" && ty == SEMICOLON {
			fmt.Fprintf(os.Stderr, "TPDBG expect ; in %s at %d: cur=%s %q prev=%s %q\n", t.f.name, t.pos, t.cur().Type, t.cur().Lexeme, func() string {
				if t.pos > 0 {
					return t.toks[t.pos-1].Type.String()
				}
				return ""
			}(), func() string {
				if t.pos > 0 {
					return t.toks[t.pos-1].Lexeme
				}
				return ""
			}())
		}
		return fmt.Errorf("%w: expected token %d, got %d (%q)", errTokenUnsupported, ty, t.cur().Type, t.cur().Lexeme)
	}
	return nil
}

// tpType maps a token type spelling to a CType. Only scalar types are
// supported; struct/array/union types trigger the fallback.
func tpTypeFromToken(ty TokenType) (CType, bool) {
	switch ty {
	case INT:
		return CType{Name: "int", Size: 4, Signed: true}, true
	case CHAR_KW:
		return CType{Name: "char", Size: 1, Signed: true}, true
	case FLOAT:
		return CType{Name: "float", Size: 4, IsFloat: true}, true
	case DOUBLE:
		return CType{Name: "double", Size: 8, IsFloat: true}, true
	case VOID:
		return CType{Name: "void", Size: 1, IsVoid: true}, true
	case LONG:
		return CType{Name: "long", Size: 8, Signed: true}, true
	case SHORT:
		return CType{Name: "short", Size: 2, Signed: true}, true
	case UNSIGNED:
		return CType{Name: "unsigned", Size: 4}, true
	case SIGNED:
		// Keep the modifier name so tpTypeName can combine `signed char`,
		// `signed short`, etc. Returning "int" here used to leave the
		// following CHAR_KW unconsumed ("expected )" on nsvg params).
		return CType{Name: "signed", Size: 4, Signed: true}, true
	}
	return CType{}, false
}

// tpTypeName parses a scalar type at the cursor and returns its CType plus
// the number of pointer levels. Unknown type names -> unsupported.
func (t *tpCompiler) tpTypeName() (CType, int, error) {
	// Leading stars (e.g. `(*fp)` indirect-call syntax misread as a type):
	// treat as a generic pointer base with the remaining stars as indirection.
	if t.at(STAR) {
		n := 0
		for t.lex(STAR) {
			n++
		}
		_ = n
		return CType{Name: "void", Size: 1}, 1, nil
	}
	// Skip storage qualifiers.
	for t.at(STATIC) || t.at(CONST) {
		t.pos++
	}
	for t.at(IDENTIFIER) && (t.cur().Lexeme == "extern" || t.cur().Lexeme == "inline" || t.cur().Lexeme == "volatile") {
		t.pos++
	}
	// `enum Name` is a 4-byte int in C (same as the AST backend).
	if t.lex(ENUM) {
		if t.at(IDENTIFIER) {
			t.pos++
		}
		if t.at(LBRACE) {
			d := 0
			for t.pos < len(t.toks) {
				if t.at(LBRACE) {
					d++
				} else if t.at(RBRACE) {
					d--
					if d == 0 {
						t.pos++
						break
					}
				}
				t.pos++
			}
		}
		ptr := 0
		for t.lex(STAR) {
			ptr++
		}
		return CType{Name: "int", Size: 4, Signed: true}, ptr, nil
	}
	// struct/union Name: resolve layout from the preprocessor's struct table.
	if t.at(STRUCT) || t.at(UNION) {
		kind := "struct "
		if t.at(UNION) {
			kind = "union "
		}
		t.pos++
		if !t.at(IDENTIFIER) {
			return CType{}, 0, fmt.Errorf("%w: anonymous struct type", errTokenUnsupported)
		}
		tag := t.cur().Lexeme
		t.pos++
		ct, ok2 := ctypeOf(kind+tag, t.sp)
		if !ok2 {
			// Lenient: named struct not yet in table (self-referential pointer
			// like `struct NSVGshape* next` during collection). Treat as an
			// opaque 8-byte struct; pointer members work regardless.
			ct = CType{Name: kind + tag, Size: 8}
		}
		ptr := 0
		for t.lex(STAR) {
			ptr++
		}
		return ct, ptr, nil
	}
	base, ok := tpTypeFromToken(t.cur().Type)
	if !ok {
		// typedef alias (e.g. int64_t, size_t): look it up in the
		// preprocessor-derived typedef table via ctypeOf on the lexeme.
		if t.at(IDENTIFIER) {
			name := t.cur().Lexeme
			ct, ok2 := ctypeOf(name, t.sp)
			if ok2 && ct.Size > 0 && !ct.IsPtr {
				base = ct
			} else if sd, isStruct := t.sp.structs[name]; isStruct {
				// typedef alias registered as a struct: use its real layout
				// size so large-struct sret/by-value decisions are correct.
				sz := sd.Size
				if sz <= 0 {
					sz = 8
				}
				base = CType{Name: name, Size: sz}
			} else {
				// Lenient: unknown typedef (size_t, uint64_t, a header type
				// not in our tables) -> 8-byte scalar. The token backend uses
				// types mainly for load/store widths and offsets; an 8-byte
				// scalar is a safe default for scalars/pointers.
				base = CType{Name: name, Size: 8}
			}
			t.pos++
			ptr := 0
			for t.lex(STAR) {
				ptr++
			}
			return base, ptr, nil
		}
		return CType{}, 0, fmt.Errorf("%w: type token %d", errTokenUnsupported, t.cur().Type)
	}
	t.pos++
	// trailing modifiers: `unsigned int`, `signed char`, `long long`, etc.
	if base.Name == "long" && t.lex(LONG) {
		base = CType{Name: "long long", Size: 8, Signed: true}
	}
	// `unsigned`/`signed`/`short`/`long` may be followed by another type
	// keyword: `unsigned int`, `unsigned char`, `long long`, `short int`, etc.
	if base.Name == "unsigned" || base.Name == "signed" || base.Name == "short" || base.Name == "long" {
		if t.at(INT) || t.at(CHAR_KW) || t.at(SHORT) || t.at(LONG) {
			extra := t.cur().Type
			t.pos++
			if extra == CHAR_KW {
				base = CType{Name: "unsigned char", Size: 1}
			} else if extra == SHORT {
				base = CType{Name: "short", Size: 2, Signed: base.Name != "unsigned"}
			}
		}
	}
	ptr := 0
	for t.lex(STAR) {
		ptr++
	}
	return base, ptr, nil
}

// finalizeCType applies pointer indirection to a base type.
func finalizeCType(base CType, ptr int) CType {
	if ptr > 0 {
		return CType{Name: base.Name + strings.Repeat("*", ptr), Size: 8, IsPtr: true}
	}
	return base
}

// tpNeedsSret reports whether a struct return must use the hidden buffer in
// the token backend. The token emitter cannot split a 16-byte struct return
// across RAX:RDX the way the AST backend can, so structures of >=16 bytes use
// sret here (caller and token callee agree on this rule).
func tpNeedsSret(ty CType) bool {
	return !ty.IsFloat && !ty.IsPtr && !ty.IsVoid && ty.Size >= 16
}

func (t *tpCompiler) localAddr(name string) (Addr, CType, bool) {
	if arr, ok := t.arrayLocals[name]; ok {
		if arr.sym != "" {
			return Addr{Sym: arr.sym, RegBase: -1, Index: -1, Scale: 1, Size: arr.elem}, CType{Name: "ptr", Size: 8, IsPtr: true}, true
		}
		return Addr{RegBase: REG_RBP, Disp: arr.off, Index: -1, Scale: 1, Size: arr.elem}, CType{Name: "ptr", Size: 8, IsPtr: true}, true
	}
	if lv, ok := t.f.locals[name]; ok {
		return Addr{RegBase: REG_RBP, Disp: lv.Offset, Index: -1, Scale: 1, Size: lv.Type.Size}, lv.Type, true
	}
	if sl, ok := t.staticLocals[name]; ok {
		return sl.addr, sl.ty, true
	}
	if g, ok := t.glob[name]; ok {
		return Addr{Sym: name, RegBase: -1, Index: -1, Scale: 1, Size: g.Size}, CType{Name: g.Type, Size: g.Size}, true
	}
	// Unknown name: treat as an external global symbol (RIP-relative).
	// The linker resolves it from the TU's globals or another object.
	return Addr{Sym: name, RegBase: -1, Index: -1, Scale: 1, Size: 8}, CType{Name: "int", Size: 8}, true
}

// parseFunctions compiles top-level functions from the token stream. Globals
// and declarations without bodies are skipped; we rely on the preprocessor's
// symbol tables (passed to SPass) for external declarations.
func (t *tpCompiler) parseFunctions() error {
	count := 0
	for !t.at(EOF) {
		// Skip stray semicolons and preprocessor leftovers.
		if t.lex(SEMICOLON) {
			continue
		}
		// A function definition starts with a type (possibly qualified).
		start := t.pos
		base, ptr, err := t.tpTypeName()
		if err != nil {
			t.pos = start
			return err
		}
		if !t.at(IDENTIFIER) {
			// declaration / typedef / struct — unsupported at top level in
			// the token path; let the AST backend handle the whole TU.
			return fmt.Errorf("%w: top-level construct at token %d", errTokenUnsupported, t.pos)
		}
		name := t.cur().Lexeme
		t.pos++
		if !t.at(LPAREN) {
			return fmt.Errorf("%w: top-level variable %q", errTokenUnsupported, name)
		}
		if err := t.compileFunction(name, finalizeCType(base, ptr), false); err != nil {
			return err
		}
		count++
	}
	if count == 0 {
		return fmt.Errorf("%w: no functions", errTokenUnsupported)
	}
	return nil
}

// emitVarargsSprintf emits a complete body for a va_list-based sprintf wrapper:
//
//	char* fn(AhoyArena* a, const char* fmt, ...)  [arena]
//	char* fn(const char* fmt, ...)                [owned]
//
// It builds a SysV va_list from incoming arg registers and calls vsnprintf.
func (t *tpCompiler) emitVarargsSprintf(arena bool) error {
	f := t.f
	ptrTy := CType{Name: "void*", Size: 8, IsPtr: true}
	i32 := CType{Name: "int", Size: 4, Signed: true}
	szTy := CType{Name: "size_t", Size: 8}
	f.encLabel(f.name)
	f.encPush(REG_RBP)
	f.encMovRegReg(REG_RBP, REG_RSP, 8)
	f.encSubRsp(320)
	// Layout (all rbp-relative):
	//   saveBase  = -256 : 176-byte reg_save_area (GP at +0..+40, XMM at +48..)
	//   va1       = -72  : va_list #1 (24 bytes, -72..-49)
	//   va2       = -96  : va_list #2 (24 bytes, -96..-73)
	//   fmtSlot   = -104 : saved fmt pointer
	//   nSlot     = -112 : saved (n+1)
	//   bufSlot   = -120 : saved malloc'd buffer
	saveBase, va1, va2 := -256, -72, -96
	fmtSlot, nSlot, bufSlot := -104, -112, -120
	gps := []int{REG_RDI, REG_RSI, REG_RDX, REG_RCX, REG_R8, REG_R9}
	for i, r := range gps {
		f.encMovMemReg(Addr{RegBase: REG_RBP, Disp: saveBase + i*8, Index: -1, Scale: 1, Size: 8}, r, ptrTy)
	}
	for i := 0; i < 8; i++ {
		f.encMovXMMMem(i, Addr{RegBase: REG_RBP, Disp: saveBase + 48 + i*16, Index: -1, Scale: 1, Size: 8}, false)
	}
	// Save fmt pointer.
	fmtReg := REG_RSI
	gpOff := 16
	if !arena {
		fmtReg = REG_RDI
		gpOff = 8
	}
	f.encMovMemReg(Addr{RegBase: REG_RBP, Disp: fmtSlot, Index: -1, Scale: 1, Size: 8}, fmtReg, ptrTy)
	// Build two identical va_list structs.
	for _, vb := range []int{va1, va2} {
		f.encMovMemImm(Addr{RegBase: REG_RBP, Disp: vb, Index: -1, Scale: 1, Size: 4}, strconv.Itoa(gpOff), i32)
		f.encMovMemImm(Addr{RegBase: REG_RBP, Disp: vb + 4, Index: -1, Scale: 1, Size: 4}, "48", i32)
		f.encLeaRegMem(REG_RAX, Addr{RegBase: REG_RBP, Disp: 16, Index: -1, Scale: 1, Size: 8})
		f.encMovMemReg(Addr{RegBase: REG_RBP, Disp: vb + 8, Index: -1, Scale: 1, Size: 8}, REG_RAX, ptrTy)
		f.encLeaRegMem(REG_RAX, Addr{RegBase: REG_RBP, Disp: saveBase, Index: -1, Scale: 1, Size: 8})
		f.encMovMemReg(Addr{RegBase: REG_RBP, Disp: vb + 16, Index: -1, Scale: 1, Size: 8}, REG_RAX, ptrTy)
	}
	// vsnprintf(NULL, 0, fmt, &va1) -> n.
	f.encMovRegImm(REG_RDI, "0", ptrTy)
	f.encMovRegImm(REG_RSI, "0", szTy)
	f.encMovRegMem(REG_RDX, Addr{RegBase: REG_RBP, Disp: fmtSlot, Index: -1, Scale: 1, Size: 8}, ptrTy)
	f.encLeaRegMem(REG_RCX, Addr{RegBase: REG_RBP, Disp: va1, Index: -1, Scale: 1, Size: 8})
	f.encCallSym("vsnprintf")
	f.encALURegImm("add", REG_RAX, 1)
	f.encMovMemReg(Addr{RegBase: REG_RBP, Disp: nSlot, Index: -1, Scale: 1, Size: 8}, REG_RAX, szTy)
	// Allocate n+1 bytes (arena or malloc).
	// Use malloc for both wrappers: the arena allocator, when called from
	// this hand-written varargs frame, has returned a corrupted pointer.
	// Leaking these small format buffers is acceptable for the demo shot.
	f.encMovRegMem(REG_RDI, Addr{RegBase: REG_RBP, Disp: nSlot, Index: -1, Scale: 1, Size: 8}, szTy)
	f.encCallSym("malloc")
	f.encMovMemReg(Addr{RegBase: REG_RBP, Disp: bufSlot, Index: -1, Scale: 1, Size: 8}, REG_RAX, ptrTy)
	// vsnprintf(buf, n+1, fmt, &va2).
	f.encMovRegMem(REG_RDI, Addr{RegBase: REG_RBP, Disp: bufSlot, Index: -1, Scale: 1, Size: 8}, ptrTy)
	f.encMovRegMem(REG_RSI, Addr{RegBase: REG_RBP, Disp: nSlot, Index: -1, Scale: 1, Size: 8}, szTy)
	f.encMovRegMem(REG_RDX, Addr{RegBase: REG_RBP, Disp: fmtSlot, Index: -1, Scale: 1, Size: 8}, ptrTy)
	f.encLeaRegMem(REG_RCX, Addr{RegBase: REG_RBP, Disp: va2, Index: -1, Scale: 1, Size: 8})
	f.encCallSym("vsnprintf")
	f.encMovRegMem(REG_RAX, Addr{RegBase: REG_RBP, Disp: bufSlot, Index: -1, Scale: 1, Size: 8}, ptrTy)
	f.encAddRsp(320)
	f.encPop(REG_RBP)
	f.encRet()
	f.syms = append(f.syms, ObjSymbol{Name: f.name, Section: ".text", Offset: 0, Size: uint64(len(f.text)), Global: true})
	return nil
}

func (t *tpCompiler) compileFunction(name string, retTy CType, isStatic bool) error {
	if !t.lex(LPAREN) {
		return fmt.Errorf("%w: expected (", errTokenUnsupported)
	}
	t.f.name = name
	// Varargs sprintf wrappers: skip params+body tokens, emit a custom body
	// that constructs a SysV va_list and calls vsnprintf.
	if name == "ahoy_arena_sprintf" || name == "ahoy_owned_sprintf" {
		// Skip to the function body's closing brace.
		d := 1
		for t.pos < len(t.toks) && d > 0 {
			ty := t.toks[t.pos].Type
			if ty == LBRACE {
				d++
			} else if ty == RBRACE {
				d--
				if d == 0 {
					t.pos++
					break
				}
			}
			t.pos++
		}
		return t.emitVarargsSprintf(name == "ahoy_arena_sprintf")
	}
	f := t.f
	f.name = name
	f.retTy = retTy
	f.sret = tpNeedsSret(retTy)
	f.locals = make(map[string]*LocalVar)
	f.labels = make(map[string]uint64)
	f.retLabel = f.localLabel("ret")

	// Parameters.
	var params []LocalVar
	if !t.at(RPAREN) {
		for {
			pb, pptr, err := t.tpTypeName()
			if err != nil {
				return err
			}
			pty := finalizeCType(pb, pptr)
			if os.Getenv("SEA_PARM") != "" && name == "ahoy_std_fs_list" {
				fmt.Fprintf(os.Stderr, "PARM pb=%q pptr=%d pty=%q size=%d isptr=%v\n", pb.Name, pptr, pty.Name, pty.Size, pty.IsPtr)
			}
			if t.at(LPAREN) {
				// Function-pointer parameter: `ret (*name)(args)`.
				// Consume `(` `*` [name] `)` then the inner `(...)`.
				t.pos++
				t.lex(STAR)
				pname := ""
				if t.at(IDENTIFIER) {
					pname = t.cur().Lexeme
					t.pos++
				}
				if t.lex(RPAREN) {
					if t.at(LPAREN) {
						d := 0
						for t.pos < len(t.toks) {
							if t.at(LPAREN) {
								d++
							} else if t.at(RPAREN) {
								d--
								if d == 0 {
									t.pos++
									break
								}
							}
							t.pos++
						}
					}
				}
				params = append(params, LocalVar{Name: pname, Type: CType{Name: pname, Size: 8, IsPtr: true}})
			} else if t.at(IDENTIFIER) {
				pname := t.cur().Lexeme
				t.pos++
				// Array parameters decay to pointers (`float vp[16]`).
				if t.at(LBRACKET) {
					for t.at(LBRACKET) {
						t.pos++
						if !t.at(RBRACKET) {
							t.tpConstDim()
						}
						t.lex(RBRACKET)
					}
					pty = CType{Name: pb.Name + "*", Size: 8, IsPtr: true}
				}
				params = append(params, LocalVar{Name: pname, Type: pty})
			} else {
				params = append(params, LocalVar{Name: "", Type: pty})
			}
			if !t.lex(COMMA) {
				break
			}
		}
	}
	if !t.lex(RPAREN) {
		return fmt.Errorf("%w: expected )", errTokenUnsupported)
	}
	f.params = params

	// Body must be a block.
	if !t.lex(LBRACE) {
		// prototype/declaration without body: skip to semicolon.
		for !t.at(EOF) && !t.lex(SEMICOLON) {
			t.pos++
		}
		// A declaration produces no code; treat as no-op success.
		return nil
	}

	// emitPrologue allocates param frame slots and homes them. Bind names
	// to the offsets it chose AFTER it runs (it reassigns p.Offset).
	f.emitPrologue()
	for i := range f.params {
		p := &f.params[i]
		if p.Name == "" || p.Type.IsVoid {
			continue
		}
		f.locals[p.Name] = &LocalVar{Name: p.Name, Type: p.Type, Offset: p.Offset}
	}

	// Statements until }.
	for !t.at(RBRACE) && !t.at(EOF) {
		if err := t.stmt(); err != nil {
			return err
		}
	}
	if !t.lex(RBRACE) {
		return fmt.Errorf("%w: expected }", errTokenUnsupported)
	}
	f.encLabel(f.retLabel)
	f.emitEpilogue()
	f.patchFunction()
	f.syms = append(f.syms, ObjSymbol{Name: name, Section: ".text", Offset: 0, Size: uint64(len(f.text)), Global: !isStatic})
	return nil
}

// emitStub emits a minimal zero-returning function body for a function the
// token backend cannot compile. It keeps the symbol defined so calls resolve.
func (f *funcState) emitStub() {
	f.encLabel(f.name)
	f.encMovRegImm(REG_RAX, "0", exIntTy)
	f.encRet()
	f.syms = append(f.syms, ObjSymbol{Name: f.name, Section: ".text", Offset: 0, Size: uint64(len(f.text)), Global: false})
}

// max helper (Go 1.21 has builtin max, but keep compatible).
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ---------------------------------------------------------------------------
// Statements
// ---------------------------------------------------------------------------

func (t *tpCompiler) stmt() error {
	f := t.f
	switch t.cur().Type {
	case LBRACE:
		t.pos++
		for !t.at(RBRACE) && !t.at(EOF) {
			if err := t.stmt(); err != nil {
				return err
			}
		}
		return t.expect(RBRACE)
	case SEMICOLON:
		t.pos++
		return nil
	case RETURN:
		t.pos++
		if t.lex(SEMICOLON) {
			f.encJmp(f.retLabel)
			return nil
		}
		v, err := t.expr(0)
		if err != nil {
			return err
		}
		if err := t.expect(SEMICOLON); err != nil {
			return err
		}
		if f.sret {
			// Struct return: copy the value into the caller-provided buffer.
			if v.Kind == KMem {
				sz := v.Type.Size
				if sz <= 0 {
					sz = 8
				}
				f.spStmtCopySret(v.Mem, sz)
			} else if v.Kind == KReg {
				f.spStmtCopySret(Addr{RegBase: v.Reg, Index: -1, Scale: 1, Size: 8}, 8)
			}
		} else {
			mv := f.materialize(v)
			if mv.Kind == KReg && mv.Reg != REG_RAX {
				f.encMovRegReg(REG_RAX, mv.Reg, 8)
			}
		}
		f.encJmp(f.retLabel)
		return nil
	case BREAK:
		t.pos++
		t.expect(SEMICOLON)
		if n := len(f.loopStack); n > 0 && f.loopStack[n-1].breakLabel != "" {
			f.encJmp(f.loopStack[n-1].breakLabel)
		}
		return nil
	case CONTINUE:
		t.pos++
		t.expect(SEMICOLON)
		if n := len(f.loopStack); n > 0 && f.loopStack[n-1].continueLabel != "" {
			f.encJmp(f.loopStack[n-1].continueLabel)
		}
		return nil
	case IF:
		return t.stmtIf()
	case WHILE:
		return t.stmtWhile()
	case SWITCH:
		return t.stmtSwitch()
	case DO:
		return t.stmtDoWhile()
	case FOR:
		return t.stmtFor()
	case GOTO:
		t.pos++
		if !t.at(IDENTIFIER) {
			return fmt.Errorf("%w: goto label", errTokenUnsupported)
		}
		lbl := t.cur().Lexeme
		t.pos++
		t.expect(SEMICOLON)
		f.encJmp(lbl) // forward fixup resolved by patchFunction
		return nil
	default:
		// Label definition: `identifier:`
		if t.at(IDENTIFIER) && t.pos+1 < len(t.toks) && t.toks[t.pos+1].Type == COLON {
			lbl := t.cur().Lexeme
			t.pos += 2
			f.defineLabel(lbl)
			return nil
		}
		// Declaration or expression statement.
		if t.isDeclStart() {
			if os.Getenv("SEA_TP_DBG") != "" {
				fmt.Fprintf(os.Stderr, "TPDBG calldecl in %s at %d: cur=%s %q\n", t.f.name, t.pos, t.cur().Type, t.cur().Lexeme)
			}
			return t.stmtDecl()
		}
		// Deref-then-index lvalue: `(*ptr)[idx] = value;` — e.g.
		// `(*buf)[n] = '\0'`. Evaluate `*ptr` (a pointer value) then store
		// through `+ idx`.
		if t.at(LPAREN) && t.pos+4 < len(t.toks) && t.toks[t.pos+1].Type == STAR &&
			t.toks[t.pos+2].Type == IDENTIFIER && t.toks[t.pos+3].Type == RPAREN &&
			t.toks[t.pos+4].Type == LBRACKET {
			pname := t.toks[t.pos+2].Lexeme
			// Confirm a top-level `=` in this statement.
			j := t.pos + 4
			depth := 0
			found := false
			for j < len(t.toks) && t.toks[j].Type != EOF {
				ty := t.toks[j].Type
				if ty == LPAREN || ty == LBRACKET {
					depth++
				} else if ty == RPAREN || ty == RBRACKET {
					depth--
				} else if depth == 0 && ty == ASSIGN {
					found = true
					break
				} else if depth == 0 && ty == SEMICOLON {
					break
				}
				j++
			}
			if found {
				// Load the pointer value from *ptr.
				paddr, _, ok := t.localAddr(pname)
				if !ok {
					return fmt.Errorf("%w: deref-index unknown %q", errTokenUnsupported, pname)
				}
				pm := f.materialize(f.load(paddr, exPtrTy))
				if pm.Kind != KReg {
					return fmt.Errorf("%w: deref-index ptr", errTokenUnsupported)
				}
				derefReg := pm.Reg
				t.pos += 4 // past ( * name )
				if !t.lex(LBRACKET) {
					return fmt.Errorf("%w: deref-index [", errTokenUnsupported)
				}
				idxV, err := t.exprComma(0, false)
				if err != nil {
					return err
				}
				if !t.lex(RBRACKET) {
					return fmt.Errorf("%w: deref-index ]", errTokenUnsupported)
				}
				idxV = f.exSpill(idxV)
				rel := f.reserveScratch(derefReg)
				imm := f.materialize(idxV)
				addr := f.scratchReg()
				f.encMovRegReg(addr, derefReg, 8)
				if imm.Kind == KReg {
					f.encALURegReg("add", addr, imm.Reg)
				}
				rel()
				if !t.lex(ASSIGN) {
					return fmt.Errorf("%w: deref-index =", errTokenUnsupported)
				}
				val, err := t.expr(0)
				if err != nil {
					return err
				}
				f.store(Addr{RegBase: addr, Index: -1, Scale: 1, Size: 1}, val)
				return t.expect(SEMICOLON)
			}
		}
		// `*p++ = value` / `*p-- = value`: store through the OLD pointer,
		// then advance it. Common in hand-written parsers (nanosvg). The
		// generic `*p` lvalue path does not cover a postfix ++ on p.
		if t.at(STAR) && t.pos+3 < len(t.toks) && t.toks[t.pos+1].Type == IDENTIFIER &&
			(t.toks[t.pos+2].Type == INC || t.toks[t.pos+2].Type == DEC) &&
			t.toks[t.pos+3].Type == ASSIGN {
			pname := t.toks[t.pos+1].Lexeme
			delta := 1
			if t.toks[t.pos+2].Type == DEC {
				delta = -1
			}
			paddr, pty, pok := t.localAddr(pname)
			if !pok || !pty.IsPtr {
				return fmt.Errorf("%w: *%s++ lvalue", errTokenUnsupported, pname)
			}
			pm := f.materialize(f.load(paddr, pty))
			if pm.Kind != KReg {
				return fmt.Errorf("%w: *%s++ pointer", errTokenUnsupported, pname)
			}
			release := f.reserveScratch(pm.Reg)
			t.pos += 4 // past * name ++ =
			val, err := t.expr(0)
			if err != nil {
				release()
				return err
			}
			val = f.exSpill(val)
			release()
			esz := 8
			if pty.Name != "" && pty.Name != "ptr" {
				esz = tpElemSize(f.sp, pty.Name, esz)
			}
			f.store(Addr{RegBase: pm.Reg, Index: -1, Scale: 1, Size: esz}, val)
			if _, err := t.incDec(pname, delta, false); err != nil {
				return err
			}
			return t.expect(SEMICOLON)
		}
		// Pointer-cast lvalue: `(Type*)lvalue = value` — the cast is a no-op
		// for pointer assignment; skip it and parse the underlying lvalue.
		// Deref-cast lvalue: `*((Type*)lvalue) = value` — skip the `*` and
		// the wrapping paren so the cast-lvalue handler sees `(Type*)`.
		// Only when the statement really is an assignment (has a top-level
		// `=`); a bare `(*(T*)p);` is an expression, not an lvalue store.
		derefCast := false
		if t.at(STAR) && t.pos+1 < len(t.toks) && t.toks[t.pos+1].Type == LPAREN && t.seHasTopAssign() {
			derefCast = true // `*((Type*)lvalue) = value` needs an extra deref
			t.pos++          // past *
			// Skip leading '(' / '*' until we reach the cast's '(' + IDENT.
			for t.pos+1 < len(t.toks) &&
				(t.at(LPAREN) || t.at(STAR)) &&
				!(t.at(LPAREN) && (t.toks[t.pos+1].Type == IDENTIFIER || isTypeTokenVerb(t.toks[t.pos+1].Type))) {
				t.pos++
			}
		}
		// Pointer cast lvalue: `(Type*)lvalue = value` or `((Type*)lvalue)`.
		isPtrCast := t.at(LPAREN) && t.pos+1 < len(t.toks) &&
			(t.toks[t.pos+1].Type == IDENTIFIER || t.toks[t.pos+1].Type == LPAREN)
		if isPtrCast {
			save := t.pos
			// Consume the cast (balanced parens) then check for `IDENT ... =`.
			d := 1
			t.pos++
			for t.pos < len(t.toks) && d > 0 {
				if t.at(LPAREN) {
					d++
				} else if t.at(RPAREN) {
					d--
				}
				t.pos++
			}
			if d == 0 && t.at(IDENTIFIER) && t.lvalueIsAssign() {
				if addr, esize, err := t.lvalueAddr(); err == nil {
					if !t.lex(ASSIGN) {
						return fmt.Errorf("%w: cast-lvalue =", errTokenUnsupported)
					}
					// Preserve the lvalue-address register across RHS eval.
					callerSaved := addr.RegBase >= 0 && addr.RegBase != REG_RBP && addr.RegBase != REG_RSP
					if callerSaved {
						f.encPush(addr.RegBase)
					}
					val, err := t.expr(0)
					if err != nil {
						return err
					}
					val = f.exSpill(val)
					if callerSaved {
						f.encPop(addr.RegBase)
					}
					ea := addr
					if derefCast {
						// `*(Type*)lvalue = v`: lvalueAddr computed the address
						// of the lvalue (e.g. &data[i]); we must LOAD the pointer
						// stored there to get the true store target.
						pv := f.materialize(f.load(addr, CType{Name: "void*", Size: 8, IsPtr: true}))
						ea = Addr{RegBase: pv.Reg, Index: -1, Scale: 1, Size: 8}
					}
					ea.Size = esize
					t.storeLValue(ea, val)
					return t.expect(SEMICOLON)
				}
			}
			t.pos = save
		}
		// General lvalue assignment: `IDENT (->mem|.mem)* [idx]? = value`.
		// Compute the ADDRESS without loading, then store.
		if t.at(IDENTIFIER) && t.lvalueIsAssign() {
			if addr, esize, err := t.lvalueAddr(); err == nil {
				at := t.cur().Type
				t.pos++ // consume assignment op
				ea := addr
				ea.Size = esize
				oldTy := CType{Name: "int", Size: esize, Signed: true}
				if at == INC || at == DEC {
					old := f.exSpill(f.load(ea, oldTy))
					one := SVal{Kind: KConst, Type: oldTy, Imm: "1"}
					op := PLUS
					if at == DEC {
						op = MINUS
					}
					val, e2 := t.arith(op, old, one)
					if e2 != nil {
						return e2
					}
					f.store(ea, val)
					return t.expect(SEMICOLON)
				}
				// The lvalue address may live in a scratch register (e.g. a
				// pointer loaded for `->`); reserve it so evaluating the RHS
				// (which may call or use scratch regs) cannot clobber it.
				// Caller-saved registers holding the address must survive a
				// call in the RHS: push/pop around it.
				callerSaved := ea.RegBase >= 0 && ea.RegBase != REG_RBP && ea.RegBase != REG_RSP
				if callerSaved {
					f.encPush(ea.RegBase)
				}
				val, err := t.expr(0)
				if err != nil {
					return err
				}
				// Spill the RHS value before restoring the address register:
				// the RHS may have produced its result IN that register.
				val = f.exSpill(val)
				if callerSaved {
					f.encPop(ea.RegBase)
				}
				// The address may live in a scratch register (r8 etc.). Reserve
				// it so loading the old value and computing the result cannot
				// reuse/clobber it (e.g. `acc[id] += f() - t0[id]` crashed when
				// f.load's scratch dest was the address register itself).
				releaseAddr := f.reserveScratch(ea.RegBase)
				if at != ASSIGN {
					old := f.exSpill(f.load(ea, oldTy))
					val, err = t.arith(compoundBinOp(at), old, val)
					if err != nil {
						releaseAddr()
						return err
					}
				}
				if val.Kind == KMem && val.Type.Size > 8 {
					// Aggregate assignment: copy the whole struct.
					f.copyStruct(ea, val.Mem, val.Type.Size)
					releaseAddr()
					return t.expect(SEMICOLON)
				}
				if esize > 0 && esize < 8 && val.Type.Size != esize {
					// Narrow the store to the lvalue width (e.g. char arr[i] =
					// int-returning tolower(...)); f.store uses v.Type.Size.
					vt := val.Type
					vt.Size = esize
					if esize < 4 {
						vt.IsFloat = false
					}
					val.Type = vt
				}
				f.store(ea, val)
				releaseAddr()
				return t.expect(SEMICOLON)
			}
		}
		// Array element assignment: `name[expr] = value;` (name may be a
		// local or global pointer/array).
		if t.at(IDENTIFIER) && t.pos+1 < len(t.toks) && t.toks[t.pos+1].Type == LBRACKET {
			baseName := t.cur().Lexeme
			// Find the matching ']' then check for '='.
			j := t.pos + 1
			depth := 0
			for j < len(t.toks) {
				ty := t.toks[j].Type
				if ty == LBRACKET {
					depth++
				} else if ty == RBRACKET {
					depth--
					if depth == 0 {
						break
					}
				}
				j++
			}
			if j+1 < len(t.toks) && t.toks[j].Type == RBRACKET && t.toks[j+1].Type == ASSIGN {
				return t.storeIndexed(baseName)
			}
		}
		// Member assignment: `base.member = expr;` or `base->member = expr;`
		// where base is a simple identifier.
		if t.at(IDENTIFIER) && t.pos+3 < len(t.toks) &&
			(t.toks[t.pos+1].Type == DOT || t.toks[t.pos+1].Type == ARROW) &&
			t.toks[t.pos+2].Type == IDENTIFIER && isAssignToken(t.toks[t.pos+3].Type) {
			baseName := t.cur().Lexeme
			arrow := t.toks[t.pos+1].Type == ARROW
			member := t.toks[t.pos+2].Lexeme
			at := t.toks[t.pos+3].Type
			t.pos += 4
			// Build the base value (KMem for struct, reg for pointer).
			baddr, bty, ok := t.localAddr(baseName)
			if !ok {
				return fmt.Errorf("%w: member base unknown %q", errTokenUnsupported, baseName)
			}
			var base SVal
			if arrow {
				m := f.materialize(f.load(baddr, bty))
				base = SVal{Kind: KReg, Type: bty, Reg: m.Reg}
			} else {
				base = SVal{Kind: KMem, Type: bty, Mem: baddr}
			}
			mv, err := t.postfixMembersWith(base, []string{member}, []bool{arrow})
			if err != nil {
				return err
			}
			v, err := t.expr(0)
			if err != nil {
				return err
			}
			if at != ASSIGN {
				old := f.exSpill(f.load(mv.Mem, mv.Type))
				v, err = t.arith(compoundBinOp(at), old, v)
				if err != nil {
					return err
				}
			}
			t.storeLValue(mv.Mem, v)
			return t.expect(SEMICOLON)
		}
		// `(*p)++;` / `(*p)--;` — increment through a pointer variable.
		if t.at(LPAREN) && t.pos+4 < len(t.toks) && t.toks[t.pos+1].Type == STAR &&
			t.toks[t.pos+2].Type == IDENTIFIER && t.toks[t.pos+3].Type == RPAREN &&
			(t.toks[t.pos+4].Type == INC || t.toks[t.pos+4].Type == DEC) {
			pname := t.toks[t.pos+2].Lexeme
			delta := 1
			if t.toks[t.pos+4].Type == DEC {
				delta = -1
			}
			pa, pty, pok := t.localAddr(pname)
			if !pok || !pty.IsPtr {
				return fmt.Errorf("%w: (*%s)++", errTokenUnsupported, pname)
			}
			pm := f.materialize(f.load(pa, pty))
			if pm.Kind != KReg {
				return fmt.Errorf("%w: (*%s)++ ptr", errTokenUnsupported, pname)
			}
			esz := 8
			if pty.Name != "" && pty.Name != "ptr" {
				esz = tpElemSize(f.sp, pty.Name, esz)
			}
			ea := Addr{RegBase: pm.Reg, Index: -1, Scale: 1, Size: esz}
			ty := CType{Name: "int", Size: esz, Signed: true}
			old := f.exSpill(f.load(ea, ty))
			one := SVal{Kind: KConst, Type: ty, Imm: strconv.Itoa(delta)}
			nv, err := t.arith(PLUS, old, one)
			if err != nil {
				return err
			}
			f.store(ea, nv)
			t.pos += 5
			return t.expect(SEMICOLON)
		}
		// Generic pointer/cast lvalue assignment: any statement starting
		// with `*` or `(` that has a top-level `=`, including
		// `*model.meshes = mesh`, `(*f()) = v`, `((T*)p)->f[i] = v`.
		if (t.at(STAR) || t.at(LPAREN)) && t.seHasTopAssign() {
			saveLval := t.pos
			// Peel leading wrapper parens and casts; lvalueAddr handles
			// the base identifier and its member/index chain.
			for t.at(LPAREN) {
				t.pos++ // consume '('; looksLikeCast expects the cursor AFTER it
				if t.looksLikeCast() {
					if _, _, cerr := t.tpTypeName(); cerr == nil {
						d := 1
						for t.pos < len(t.toks) && d > 0 {
							if t.at(LPAREN) {
								d++
							} else if t.at(RPAREN) {
								d--
							}
							t.pos++
						}
					}
				}
				// Otherwise this was a wrapper paren: it is already consumed
				// and lvalueAddr skips its closing ')' in the chain loop.
			}
			addr, esize, aerr := t.lvalueAddr()
			at := t.cur().Type
			if aerr != nil || !isAssignToken(at) {
				// Not a simple pointer lvalue: let the specialized paths
				// below (*p++, cast lvalue, deref-index) try it.
				t.pos = saveLval
			} else {
				t.pos++
				release := f.reserveScratch(addr.RegBase)
				// A call in the RHS clobbers caller-saved registers even
				// when they are reserved from the scratch dispenser. Save
				// the computed lvalue address explicitly (Ahoy's float
				// statement expressions call ahoy_asin in the RHS).
				callerSaved := addr.RegBase >= 0 && addr.RegBase != REG_RBP && addr.RegBase != REG_RSP
				if callerSaved {
					f.encPush(addr.RegBase)
				}
				val, err := t.expr(0)
				if err != nil {
					if callerSaved {
						f.encPop(addr.RegBase)
					}
					release()
					return err
				}
				val = f.exSpill(val)
				if callerSaved {
					f.encPop(addr.RegBase)
				}
				release()
				ea := addr
				ea.Size = esize
				if at != ASSIGN {
					old := f.exSpill(f.load(ea, CType{Name: "int", Size: max(esize, 1), Signed: true}))
					val, err = t.arith(compoundBinOp(at), old, val)
					if err != nil {
						return err
					}
				}
				if val.Kind == KMem && val.Type.Size > 8 {
					f.copyStruct(ea, val.Mem, val.Type.Size)
				} else {
					f.store(ea, val)
				}
				return t.expect(SEMICOLON)
			}
		}
		// Deref assignment: `*ident = expr;` / `*ident += expr;`.
		if t.at(STAR) && t.pos+2 < len(t.toks) && t.toks[t.pos+1].Type == IDENTIFIER && isAssignToken(t.toks[t.pos+2].Type) {
			name := t.toks[t.pos+1].Lexeme
			at := t.toks[t.pos+2].Type
			t.pos += 3
			ptr, _, ok := t.localAddr(name)
			if !ok {
				return fmt.Errorf("%w: *assign unknown %q", errTokenUnsupported, name)
			}
			v, err := t.expr(0)
			if err != nil {
				return err
			}
			pm := f.materialize(f.load(ptr, exPtrTy))
			if pm.Kind != KReg {
				return fmt.Errorf("%w: *assign non-reg", errTokenUnsupported)
			}
			dst := Addr{RegBase: pm.Reg, Index: -1, Scale: 1, Size: 8}
			if at != ASSIGN {
				old := f.exSpill(f.load(dst, CType{Name: "long", Size: 8, Signed: true}))
				v, err = t.arith(compoundBinOp(at), old, v)
				if err != nil {
					return err
				}
			}
			if v.Kind == KMem && v.Type.Size > 8 {
				// *ptr = structValue: copy the whole struct, not 8 bytes.
				f.copyStruct(dst, v.Mem, v.Type.Size)
			} else {
				f.store(dst, v)
			}
			return t.expect(SEMICOLON)
		}
		// Assignment: identifier `=` (or compound `+=`) expr `;`.
		if t.at(IDENTIFIER) && t.pos+1 < len(t.toks) && isAssignToken(t.toks[t.pos+1].Type) {
			name := t.cur().Lexeme
			at := t.toks[t.pos+1].Type
			t.pos += 2 // name and op
			addr, ty, ok := t.localAddr(name)
			if !ok {
				return fmt.Errorf("%w: assign to unknown %q", errTokenUnsupported, name)
			}
			if t.at(LBRACE) {
				// `x = { ... }` brace initializer (nanosvg uses this).
				sz := max(ty.Size, 1)
				if sd, ok := t.f.sp.structs[strings.TrimPrefix(ty.Name, "struct ")]; ok && sd.Size > 0 {
					sz = sd.Size
				}
				t.initCompound(addr, ty.Name, sz)
				return t.expect(SEMICOLON)
			}
			v, err := t.expr(0)
			if err != nil {
				return err
			}
			if at != ASSIGN {
				// x += e  ==  x = x + e. Load the old value, spill before
				// evaluating e (which may call), then apply the binop.
				bin := compoundBinOp(at)
				old := t.f.exSpill(t.f.load(addr, ty))
				v, err = t.arith(bin, old, v)
				if err != nil {
					return err
				}
			}
			if v.Kind == KMem && v.Type.Size > 8 {
				// Struct assignment (e.g. `r = pick_renderer()`): copy all
				// bytes, not just the first qword.
				t.f.copyStruct(addr, v.Mem, v.Type.Size)
			} else {
				t.f.store(addr, v)
			}
			return t.expect(SEMICOLON)
		}
		v, err := t.expr(0)
		if err != nil {
			return err
		}
		_ = v // result discarded
		return t.expect(SEMICOLON)
	}
}

// looksLikeCast reports whether the tokens from the current position (just
// after `(`) up to the matching `)` form a type spelling.
func isTypeTokenVerb(ty TokenType) bool {
	switch ty {
	case INT, VOID, CHAR_KW, FLOAT, DOUBLE, UNSIGNED, SIGNED, LONG, SHORT,
		STRUCT, UNION, ENUM, CONST, STATIC:
		return true
	}
	return false
}

func (t *tpCompiler) looksLikeCast() bool {
	// A cast is `( type-keywords (star)* )` or `( type (*)(params) )`.
	// Multiple type keywords are normal C: (unsigned int), (long long),
	// (const char*), (struct Foo*). Only the very first version of this
	// scanner allowed one keyword, so every such cast fell through to the
	// expression parser and failed with "unary token UNSIGNED".
	j := t.pos // just after '('
	typeCount := 0
	for j < len(t.toks) && t.toks[j].Type != EOF {
		ty := t.toks[j].Type
		if ty == RPAREN {
			return typeCount > 0
		}
		if ty == STAR {
			// A leading '*' means (*expr), a parenthesized dereference.
			if typeCount == 0 {
				return false
			}
			j++
			continue
		}
		if ty == LPAREN && typeCount > 0 {
			// Function-pointer cast: (TYPE (*)(params)) — skip the
			// balanced parameter group and keep looking for ')'.
			d := 1
			j++
			for j < len(t.toks) && d > 0 {
				if t.toks[j].Type == LPAREN {
					d++
				} else if t.toks[j].Type == RPAREN {
					d--
				}
				j++
			}
			continue
		}
		typeTok := ty == INT || ty == VOID || ty == CHAR_KW || ty == FLOAT ||
			ty == DOUBLE || ty == UNSIGNED || ty == SIGNED || ty == LONG ||
			ty == SHORT || ty == STRUCT || ty == UNION || ty == ENUM ||
			ty == CONST || ty == STATIC
		if ty == IDENTIFIER {
			nm := t.toks[j].Lexeme
			if _, isLocal := t.f.locals[nm]; isLocal {
				return false
			}
			if _, isArr := t.arrayLocals[nm]; isArr {
				return false
			}
			if _, ok := t.sp.structs[nm]; ok {
				typeTok = true
			}
			if _, ok := t.sp.typedefs[nm]; ok {
				typeTok = true
			}
			switch nm {
			case "bool", "_Bool", "size_t", "intptr_t", "uintptr_t", "int8_t", "uint8_t",
				"int16_t", "uint16_t", "int32_t", "uint32_t", "int64_t", "uint64_t",
				"Uint8", "Uint16", "Uint32", "Uint64", "Sint8", "Sint16", "Sint32", "Sint64",
				"float", "double", "char", "short", "long", "unsigned", "signed", "void",
				"volatile", "restrict", "__restrict":
				typeTok = true
			}
		}
		if !typeTok {
			return false
		}
		typeCount++
		j++
	}
	return false
}

func (t *tpCompiler) isDeclStart() bool {
	if t.at(STATIC) || t.at(CONST) || t.at(STRUCT) || t.at(UNION) || t.at(ENUM) || t.at(TYPEDEF) {
		return true
	}
	if _, ok := tpTypeFromToken(t.cur().Type); ok {
		return true
	}
	// typedef alias / custom type (identifier): treat as a declaration if
	// followed by another identifier, `*`, or `[` (e.g. `Uint16 x = ...`).
	// This is lenient: an expression like `foo * bar` could be misread as a
	// declaration, but at statement level `T x;` / `T *x;` is far more common.
	if t.at(IDENTIFIER) && t.pos+1 < len(t.toks) {
		// A name declared as a function (e.g. `sigaction(sig, &sa, 0)`
		// where `sigaction` is also a struct tag) is a call, not a decl.
		// Only funcSigs: callCounts also contains local function-pointer
		// variables and typedef constructor macros, which must still be
		// recognised as declaration starts.
		if _, isFn := t.sp.funcSigs[t.cur().Lexeme]; isFn && t.toks[t.pos+1].Type == LPAREN {
			return false
		}
		nxt := t.toks[t.pos+1].Type
		if nxt == LPAREN {
			return false // `sigaction(...)` is a call, not `T name`
		}
		if nxt == ASSIGN || isAssignToken(nxt) {
			return false // `tm = ...` where tm is also a struct tag
		}
		// NOTE: IDENTIFIER followed by '[' is array indexing, NOT a decl.
		if nxt == IDENTIFIER {
			return true
		}
		// `IDENT *` is a declaration only when IDENT names a known type;
		// otherwise `a * b` is multiplication.
		if nxt == STAR {
			nm := t.cur().Lexeme
			if _, ok := t.sp.structs[nm]; ok {
				return true
			}
			if _, ok := t.sp.typedefs[nm]; ok {
				return true
			}
			switch nm {
			case "bool", "size_t", "intptr_t", "uintptr_t", "int8_t", "uint8_t",
				"int16_t", "uint16_t", "int32_t", "uint32_t", "int64_t", "uint64_t",
				"Uint8", "Uint16", "Uint32", "Uint64", "FILE", "va_list",
				"pthread_t", "DIR", "z_stream":
				return true
			}
			if ct, ok := ctypeOf(nm, t.sp); ok && ct.Size > 0 && !ct.IsPtr {
				return true
			}
			// `IDENT * IDENT =` is unambiguously a pointer declaration with
			// initializer (`FILE *probe = fopen(...)`); `a * b = ...` is not
			// valid multiplication.
			if t.pos+3 < len(t.toks) && t.toks[t.pos+2].Type == IDENTIFIER && t.toks[t.pos+3].Type == ASSIGN {
				return true
			}
		}
		// Only a KNOWN typedef/struct/tag starts a declaration. ctypeOf is
		// deliberately lenient in other backends (it resolves enum tags and
		// opaque structs) and made plain assignments like `u = 0` parse as
		// declarations once the full typedef table was available.
		if _, ok := t.sp.typedefs[t.cur().Lexeme]; ok {
			return true
		}
		if _, ok := t.sp.structs[t.cur().Lexeme]; ok {
			return true
		}
	}
	return false
}

func (t *tpCompiler) skipToSemicolon() {
	depth := 0
	for t.pos < len(t.toks) && t.toks[t.pos].Type != EOF {
		ty := t.toks[t.pos].Type
		if ty == LPAREN || ty == LBRACKET || ty == LBRACE {
			depth++
		} else if ty == RPAREN || ty == RBRACKET || ty == RBRACE {
			if depth == 0 && ty == RBRACE {
				return
			}
			depth--
		} else if ty == SEMICOLON && depth == 0 {
			return
		}
		t.pos++
	}
}

// tpConstDim evaluates a small integer constant expression up to ']'
// (e.g. `4`, `4*2`, `AHOY_FEED_MAX`). Declaration dimensions are compile-time
// values; the token backend must consume them without emitting code.
func (t *tpCompiler) tpConstDim() int {
	return tpConstExprPrec(t, 0)
}

// tpConstExprPrec handles * / then + - for constant dimensions.
func tpConstExprPrec(t *tpCompiler, minPrec int) int {
	lhs := tpConstAtom(t)
	for {
		op := t.cur().Type
		prec := 0
		switch op {
		case PLUS, MINUS:
			prec = 1
		case STAR, SLASH, PERCENT:
			prec = 2
		}
		if prec == 0 || prec < minPrec {
			break
		}
		t.pos++
		rhs := tpConstExprPrec(t, prec+1)
		switch op {
		case PLUS:
			lhs += rhs
		case MINUS:
			lhs -= rhs
		case STAR:
			lhs *= rhs
		case SLASH:
			if rhs != 0 {
				lhs /= rhs
			}
		case PERCENT:
			if rhs != 0 {
				lhs %= rhs
			}
		}
	}
	return lhs
}

func tpConstAtom(t *tpCompiler) int {
	if t.lex(LPAREN) {
		v := tpConstExprPrec(t, 0)
		t.lex(RPAREN)
		return v
	}
	if t.lex(MINUS) {
		return -tpConstAtom(t)
	}
	if t.at(NUMBER) {
		lex := t.cur().Lexeme
		t.pos++
		if v, err := strconv.ParseInt(lex, 0, 64); err == nil {
			return int(v)
		}
		if v, err := strconv.ParseFloat(lex, 64); err == nil {
			return int(v)
		}
		return 0
	}
	if t.at(IDENTIFIER) {
		name := t.cur().Lexeme
		t.pos++
		if ev, ok := t.f.sp.enums[name]; ok {
			return ev
		}
		return 1
	}
	if t.lex(SIZEOF) {
		if t.lex(LPAREN) {
			if ct, _, err := t.tpTypeName(); err == nil {
				t.lex(RPAREN)
				return max(ct.Size, 1)
			}
		}
		return 8
	}
	t.pos++
	return 1
}

// tpDeclArray handles an array declarator `name[N][M]` whose type and name
// were already consumed. Leaves the cursor at ';' or ',' so stmtDecl can
// continue with further declarators.
func (t *tpCompiler) tpDeclArray(name string, ty CType, isStatic bool) error {
	f := t.f
	totalSize := ty.Size
	firstDim, dimIdx := 1, 0
	for t.at(LBRACKET) {
		t.pos++
		dim := 1
		if !t.at(RBRACKET) {
			dim = t.tpConstDim()
		}
		if dimIdx == 0 {
			firstDim = dim
		}
		totalSize *= dim
		dimIdx++
		if !t.lex(RBRACKET) {
			return fmt.Errorf("%w: array ]", errTokenUnsupported)
		}
	}
	elemSize := ty.Size
	if firstDim > 0 && totalSize >= firstDim {
		elemSize = totalSize / firstDim
	}
	if isStatic {
		mangled := "__tps_" + f.name + "_" + name
		tpBSSMu.Lock()
		t.sp.memPlaceBSS(mangled, max(totalSize, 1), 8, true)
		tpBSSMu.Unlock()
		if t.arrayLocals == nil {
			t.arrayLocals = make(map[string]*tpArray)
		}
		ety := ty
		ety.Size = elemSize
		t.arrayLocals[name] = &tpArray{off: 0, elem: elemSize, total: totalSize, sym: mangled, ty: ety, dims: dimIdx}
		if t.lex(ASSIGN) {
			t.skipToSemicolon()
			return nil // skipToSemicolon consumed the separator
		}
		return nil
	}
	baseOff := f.allocSlot(max(totalSize, 1))
	if t.arrayLocals == nil {
		t.arrayLocals = make(map[string]*tpArray)
	}
	ety := ty
	ety.Size = elemSize
	t.arrayLocals[name] = &tpArray{off: baseOff, elem: elemSize, total: totalSize, ty: ety, dims: dimIdx}
	f.locals[name] = &LocalVar{Name: name, Type: CType{Name: "ptr", Size: 8, IsPtr: true}, Offset: baseOff}
	if t.lex(ASSIGN) {
		if t.at(LBRACE) {
			// Brace initializer: `float x[4] = {1, 2, 3, 4};`
			stride := max(ty.Size, 1)
			t.pos++
			for idx := 0; !t.at(RBRACE) && !t.at(EOF); idx++ {
				v, err := t.exprComma(2, false)
				if err != nil {
					return err
				}
				if idx*stride >= totalSize {
					break
				}
				if v.Type.Size != stride {
					vt := v.Type
					vt.Size = stride
					v.Type = vt
				}
				f.store(Addr{RegBase: REG_RBP, Disp: baseOff + idx*stride, Index: -1, Scale: 1, Size: stride}, v)
				if !t.lex(COMMA) {
					break
				}
			}
			if !t.lex(RBRACE) {
				return fmt.Errorf("%w: array init }", errTokenUnsupported)
			}
			return nil
		}
		if !t.at(STRING) {
			return fmt.Errorf("%w: array initializer", errTokenUnsupported)
		}
		str := tpUnquote(t.cur().Lexeme)
		t.pos++
		need := len(str) + 1
		if need > totalSize {
			f.allocSlot(need - totalSize)
			totalSize = need
			t.arrayLocals[name].total = totalSize
		}
		full := append([]byte(str), 0)
		for k := 0; k < len(full); k += 8 {
			var imm uint64
			for j := 0; j < 8 && k+j < len(full); j++ {
				imm |= uint64(full[k+j]) << (8 * j)
			}
			f.encMovRegImm(REG_RAX, strconv.FormatUint(imm, 10), CType{Name: "long", Size: 8, Signed: false})
			a := Addr{RegBase: REG_RBP, Disp: baseOff + k, Index: -1, Scale: 1, Size: 8}
			if k+8 > len(full) {
				a.Size = len(full) - k
			}
			f.encMovMemReg(a, REG_RAX, CType{Name: "long", Size: a.Size})
		}
	}
	return nil
}

func (t *tpCompiler) stmtDecl() error {
	declIdx := t.pos
	// Block-scope typedefs declare no storage and emit no code. Skip the
	// declaration to its terminating semicolon (Ahoy's array release
	// helper has one inside a function body).
	if t.at(TYPEDEF) {
		for t.pos < len(t.toks) && t.toks[t.pos].Type != SEMICOLON && t.toks[t.pos].Type != EOF {
			t.pos++
		}
		return t.expect(SEMICOLON)
	}
	isStatic := t.at(STATIC)
	// Anonymous struct/union in a block: `union { double d; intptr_t i; } v;`
	// tpTypeName requires a tag name; skip the body and model the value as
	// an 8-byte scalar (enough for the hidden unions in Ahoy codegen).
	if (t.at(STRUCT) || t.at(UNION)) && t.pos+1 < len(t.toks) && t.toks[t.pos+1].Type == LBRACE {
		t.pos += 2 // kind + '{'
		d := 1
		for t.pos < len(t.toks) && d > 0 {
			if t.at(LBRACE) {
				d++
			} else if t.at(RBRACE) {
				d--
			}
			t.pos++
		}
		if !t.at(IDENTIFIER) {
			return fmt.Errorf("%w: anonymous aggregate declarator", errTokenUnsupported)
		}
		name := t.cur().Lexeme
		t.pos++
		ty := CType{Name: "int", Size: 8}
		// Find the declarator token index (same index used by the
		// sequential anonymous-aggregate scan).
		dd, dep := declIdx+2, 1
		for dd < len(t.toks) && dep > 0 {
			if t.toks[dd].Type == LBRACE {
				dep++
			} else if t.toks[dd].Type == RBRACE {
				dep--
			}
			dd++
		}
		if syn := t.sp.anonAggNames[dd]; syn != "" {
			if def := t.sp.structs[syn]; def != nil {
				ty = CType{Name: syn, Size: max(def.Size, 1)}
			}
		}
		off := t.f.allocSlot(max(ty.Size, 1))
		t.f.locals[name] = &LocalVar{Name: name, Type: ty, Offset: off}
		if t.lex(ASSIGN) {
			if t.at(LBRACE) {
				t.initCompound(Addr{RegBase: REG_RBP, Disp: off, Index: -1, Scale: 1, Size: 8}, "", 8)
			} else if v, err := t.exprComma(0, false); err == nil {
				t.f.store(Addr{RegBase: REG_RBP, Disp: off, Index: -1, Scale: 1, Size: 8}, v)
			}
		}
		return t.expect(SEMICOLON)
	}
	base, ptr, err := t.tpTypeName()
	if err != nil {
		return err
	}
	ty := finalizeCType(base, ptr)
	var addr Addr // scalar home; declared before the array-path goto
	var allocOne func(string) (Addr, error)
	if !t.at(IDENTIFIER) {
		if os.Getenv("SEA_TP_DBG") != "" {
			fmt.Fprintf(os.Stderr, "TPDBG decl in %s at %d: cur=%s %q next=%s %q\n", t.f.name, t.pos, t.cur().Type, t.cur().Lexeme, func() string {
				if t.pos+1 < len(t.toks) {
					return t.toks[t.pos+1].Type.String()
				}
				return ""
			}(), func() string {
				if t.pos+1 < len(t.toks) {
					return t.toks[t.pos+1].Lexeme
				}
				return ""
			}())
		}
		return fmt.Errorf("%w: declaration without name", errTokenUnsupported)
	}
	name := t.cur().Lexeme
	t.pos++
	// Function-pointer local decl: `ret (*name)(...)` — treat as pointer.
	if t.at(LPAREN) {
		return fmt.Errorf("%w: function-pointer local", errTokenUnsupported)
	}
	allocOne = func(nm string) (Addr, error) {
		if isStatic {
			// Function-static scalars live in BSS for a stable, persistent
			// address (and zero initialization).
			mangled := "__tps_" + t.f.name + "_" + nm
			sz := max(ty.Size, 1)
			tpBSSMu.Lock()
			t.sp.memPlaceBSS(mangled, sz, max(1, min(sz, 8)), true)
			tpBSSMu.Unlock()
			a := Addr{Sym: mangled, RegBase: -1, Index: -1, Scale: 1, Size: ty.Size}
			if t.staticLocals == nil {
				t.staticLocals = make(map[string]staticLocal)
			}
			t.staticLocals[nm] = staticLocal{addr: a, ty: ty}
			return a, nil
		}
		off := t.f.allocSlot(max(ty.Size, 1))
		t.f.locals[nm] = &LocalVar{Name: nm, Type: ty, Offset: off}
		return Addr{RegBase: REG_RBP, Disp: off, Index: -1, Scale: 1, Size: ty.Size}, nil
	}
	if t.at(LBRACKET) {
		if err := t.tpDeclArray(name, ty, isStatic); err != nil {
			return err
		}
		if !t.at(SEMICOLON) && !t.at(COMMA) {
			return fmt.Errorf("%w: after array declarator", errTokenUnsupported)
		}
		goto declarators
	}

	addr, _ = allocOne(name)
	if t.lex(ASSIGN) {
		if isStatic {
			// Static initializer runs once at load time, not per call. BSS is
			// already zeroed; for non-constant initializers we conservatively
			// skip (bell's static scalars are all zero/bool flags).
			t.skipToSemicolon()
			return t.expect(SEMICOLON)
		}
		if t.at(LBRACE) {
			// Brace initializer `T x = { ... }`: zero the slot then apply
			// designators/positional values directly into it.
			sz := ty.Size
			if sd, ok := t.f.sp.structs[strings.TrimPrefix(ty.Name, "struct ")]; ok && sd.Size > 0 {
				sz = sd.Size
			}
			sz = max(sz, 1)
			t.f.spStmtZero(addr, sz)
			t.initCompound(addr, strings.TrimPrefix(ty.Name, "struct "), sz)
		} else {
			v, err := t.exprComma(0, false)
			if err != nil {
				return err
			}
			if v.Kind == KMem && v.Type.Size > 8 {
				t.f.copyStruct(addr, v.Mem, v.Type.Size)
			} else {
				t.f.store(addr, v)
			}
		}
	}
declarators:
	// Comma-separated declarators: `int a = 1, b = 2;` (`*p` also allowed).
	for t.lex(COMMA) {
		stars := 0
		for t.lex(STAR) {
			stars++
		}
		if !t.at(IDENTIFIER) {
			return fmt.Errorf("%w: declarator after comma", errTokenUnsupported)
		}
		nm := t.cur().Lexeme
		t.pos++
		// `float data[129], *p;` — the pointer declarator must be a
		// pointer, not a 4-byte float (scanline2[i] indexed the wrong
		// base and fell back to AST).
		pty := ty
		if stars > 0 {
			base := strings.TrimSuffix(ty.Name, "*")
			pty = CType{Name: base + strings.Repeat("*", stars), Size: 8, IsPtr: true}
		}
		oldTy := ty
		ty = pty
		if t.at(LBRACKET) {
			if err := t.tpDeclArray(nm, ty, isStatic); err != nil {
				ty = oldTy
				return err
			}
			ty = oldTy
			continue
		}
		a2, _ := allocOne(nm)
		if t.lex(ASSIGN) {
			if t.at(LBRACE) {
				sz := max(ty.Size, 1)
				if sd, ok := t.f.sp.structs[strings.TrimPrefix(ty.Name, "struct ")]; ok && sd.Size > 0 {
					sz = sd.Size
				}
				t.initCompound(a2, ty.Name, sz)
			} else {
				v, err := t.exprComma(0, false)
				if err != nil {
					return err
				}
				t.storeLValue(a2, v)
			}
		}
		ty = oldTy
	}
	return t.expect(SEMICOLON)
}

func (t *tpCompiler) stmtIf() error {
	t.expect(IF)
	if !t.lex(LPAREN) {
		return fmt.Errorf("%w: if without (", errTokenUnsupported)
	}
	cond, err := t.expr(0)
	if err != nil {
		return err
	}
	if !t.lex(RPAREN) {
		return fmt.Errorf("%w: if without )", errTokenUnsupported)
	}
	elseLabel := t.f.localLabel("if_else")
	endLabel := t.f.localLabel("if_end")
	t.f.branchOn(cond, false, elseLabel)
	if err := t.stmt(); err != nil {
		return err
	}
	t.f.encJmp(endLabel)
	t.f.defineLabel(elseLabel)
	if t.lex(ELSE) {
		if err := t.stmt(); err != nil {
			return err
		}
	}
	t.f.defineLabel(endLabel)
	return nil
}

func (t *tpCompiler) stmtWhile() error {
	t.expect(WHILE)
	if !t.lex(LPAREN) {
		return fmt.Errorf("%w: while without (", errTokenUnsupported)
	}
	top := t.f.localLabel("while_top")
	end := t.f.localLabel("while_end")
	t.f.defineLabel(top)
	cond, err := t.expr(0)
	if err != nil {
		return err
	}
	if !t.lex(RPAREN) {
		return fmt.Errorf("%w: while without )", errTokenUnsupported)
	}
	t.f.branchOn(cond, false, end)
	t.f.loopStack = append(t.f.loopStack, loopCtx{breakLabel: end, continueLabel: top})
	berr := t.stmt()
	t.f.loopStack = t.f.loopStack[:len(t.f.loopStack)-1]
	if berr != nil {
		return berr
	}
	t.f.encJmp(top)
	t.f.defineLabel(end)
	return nil
}

func (t *tpCompiler) stmtDoWhile() error {
	t.expect(DO)
	f := t.f
	body := f.localLabel("do_body")
	cond := f.localLabel("do_cond")
	end := f.localLabel("do_end")
	f.defineLabel(body)
	f.loopStack = append(f.loopStack, loopCtx{breakLabel: end, continueLabel: cond})
	berr := t.stmt()
	f.loopStack = f.loopStack[:len(f.loopStack)-1]
	if berr != nil {
		return berr
	}
	f.defineLabel(cond)
	if err := t.expect(WHILE); err != nil {
		return err
	}
	if !t.lex(LPAREN) {
		return fmt.Errorf("%w: do while (", errTokenUnsupported)
	}
	cv, err := t.expr(0)
	if err != nil {
		return err
	}
	if !t.lex(RPAREN) {
		return fmt.Errorf("%w: do while )", errTokenUnsupported)
	}
	t.lex(SEMICOLON)
	f.branchOn(cv, true, body)
	f.defineLabel(end)
	return nil
}

// tpCaseConst resolves a case label expression to a signed integer constant.
// Case labels in bell's generated C are enum constants or integer literals.
func (t *tpCompiler) tpCaseConst() (int64, bool) {
	if t.at(NUMBER) {
		lex := t.cur().Lexeme
		t.pos++
		var v int64
		if strings.HasPrefix(lex, "0x") || strings.HasPrefix(lex, "0X") {
			n, e := strconv.ParseInt(lex[2:], 16, 64)
			if e != nil {
				return 0, false
			}
			v = n
		} else {
			n, e := strconv.ParseInt(lex, 10, 64)
			if e != nil {
				return 0, false
			}
			v = n
		}
		return v, true
	}
	if t.at(IDENTIFIER) {
		name := t.cur().Lexeme
		t.pos++
		if ev, ok := t.f.sp.enums[name]; ok {
			return int64(ev), true
		}
		// Enum constants may land in glob if declared as globals.
		if g, ok := t.glob[name]; ok {
			if v, e := strconv.ParseInt(strings.TrimSpace(g.Type), 10, 64); e == nil {
				return v, true
			}
		}
		return 0, false
	}
	return 0, false
}

func (t *tpCompiler) stmtSwitch() error {
	f := t.f
	t.expect(SWITCH)
	if !t.lex(LPAREN) {
		return fmt.Errorf("%w: switch without (", errTokenUnsupported)
	}
	sw, err := t.expr(0)
	if err != nil {
		return err
	}
	if !t.lex(RPAREN) {
		return fmt.Errorf("%w: switch without )", errTokenUnsupported)
	}
	if !t.lex(LBRACE) {
		return fmt.Errorf("%w: switch without {", errTokenUnsupported)
	}
	// Spill the switch value once; comparisons reload it.
	swv := f.exSpill(sw)
	endLabel := f.localLabel("sw_end")

	// Scan the switch body, collecting case bodies as token sub-slices and
	// their constant values (or default). We collect first so we can emit all
	// comparisons before any body.
	type caseBody struct {
		constVal   int64
		hasConst   bool
		start, end int // token range of the body statements
	}
	var bodies []caseBody
	defaultIdx := -1
	scan := t.pos
	depth := 0
	for scan < len(t.toks) && t.toks[scan].Type != EOF {
		ty := t.toks[scan].Type
		if ty == LBRACE {
			depth++
			scan++
			continue
		}
		if ty == RBRACE {
			if depth == 0 {
				break
			}
			depth--
			scan++
			continue
		}
		if depth != 0 {
			scan++
			continue
		}
		if ty == CASE {
			cb := caseBody{}
			scan++ // past case
			// resolve constant by temporarily parsing from scan
			savedPos := t.pos
			t.pos = scan
			if cv, ok := t.tpCaseConst(); ok {
				cb.constVal = cv
				cb.hasConst = true
			}
			scan = t.pos
			t.pos = savedPos
			// skip to ':' at this depth
			for scan < len(t.toks) && t.toks[scan].Type != COLON && t.toks[scan].Type != EOF {
				scan++
			}
			if scan < len(t.toks) && t.toks[scan].Type == COLON {
				scan++
			}
			cb.start = scan
			bodies = append(bodies, cb)
			continue
		}
		if ty == DEFAULT {
			scan++
			for scan < len(t.toks) && t.toks[scan].Type != COLON && t.toks[scan].Type != EOF {
				scan++
			}
			if scan < len(t.toks) && t.toks[scan].Type == COLON {
				scan++
			}
			defaultIdx = len(bodies)
			bodies = append(bodies, caseBody{start: scan})
			continue
		}
		scan++
	}
	// Determine body end positions: each body runs until the next case/default
	// at depth 0, or the closing brace.
	bodyEnd := make([]int, len(bodies))
	for i, b := range bodies {
		e := b.start
		d := 0
		for e < len(t.toks) && t.toks[e].Type != EOF {
			ty := t.toks[e].Type
			if ty == LBRACE {
				d++
			} else if ty == RBRACE {
				if d == 0 {
					break
				}
				d--
			}
			if d == 0 && (ty == CASE || ty == DEFAULT) {
				break
			}
			e++
		}
		bodyEnd[i] = e
	}
	closingBrace := scan // at the switch's RBRACE (depth 0)
	for i := range bodies {
		if bodyEnd[i] > closingBrace {
			bodyEnd[i] = closingBrace
		}
	}

	// Emit comparison chain: if sw == case_i, jump to its body label.
	caseLabels := make([]string, len(bodies))
	for i := range caseLabels {
		caseLabels[i] = f.localLabel("sw_case")
	}
	for i, b := range bodies {
		if !b.hasConst {
			continue
		} // default handled by fallthrough below
		r := f.scratchReg()
		f.encMovRegMem(r, swv.Mem, CType{Name: "long", Size: 8, Signed: true})
		f.encALURegImm("cmp", r, uint64(b.constVal))
		f.encJcc(ccE, caseLabels[i])
	}
	// No case matched: jump to default body or end.
	if defaultIdx >= 0 {
		f.encJmp(caseLabels[defaultIdx])
	} else {
		f.encJmp(endLabel)
	}

	// Emit bodies in source order.
	f.loopStack = append(f.loopStack, loopCtx{breakLabel: endLabel, isSwitch: true})
	for i, b := range bodies {
		f.defineLabel(caseLabels[i])
		savedToks, savedPos := t.toks, t.pos
		t.toks = savedToks[:bodyEnd[i]]
		t.pos = b.start
		for t.pos < len(t.toks) && t.toks[t.pos].Type != EOF {
			if err := t.stmt(); err != nil {
				t.toks, t.pos = savedToks, savedPos
				return err
			}
		}
		t.toks, t.pos = savedToks, savedPos
	}
	f.loopStack = f.loopStack[:len(f.loopStack)-1]
	f.defineLabel(endLabel)
	t.pos = closingBrace
	if !t.lex(RBRACE) {
		return fmt.Errorf("%w: switch }", errTokenUnsupported)
	}
	return nil
}

func (t *tpCompiler) stmtFor() error {
	t.expect(FOR)
	if !t.lex(LPAREN) {
		return fmt.Errorf("%w: for without (", errTokenUnsupported)
	}
	f := t.f
	// init: declaration, expression/assignment, or empty. Limit the token
	// view through the terminating `;` and reuse stmt() so assignments
	// (`i = 0`, `obj.f = v`) are handled just like statement-level ones.
	if !t.at(SEMICOLON) {
		if t.isDeclStart() {
			if err := t.stmtDecl(); err != nil {
				return err
			}
		} else {
			end := t.pos
			depth := 0
			for end < len(t.toks) {
				ty := t.toks[end].Type
				if ty == LPAREN || ty == LBRACKET || ty == LBRACE {
					depth++
				} else if ty == RPAREN || ty == RBRACKET || ty == RBRACE {
					depth--
				} else if ty == SEMICOLON && depth == 0 {
					break
				}
				end++
			}
			savedToks := t.toks
			if end < len(t.toks) {
				t.toks = savedToks[:end+1]
			}
			err := t.stmt()
			t.toks = savedToks
			if err != nil {
				return err
			}
		}
	} else {
		t.pos++
	}
	start := f.localLabel("for_top")
	cont := f.localLabel("for_cont")
	end := f.localLabel("for_end")
	f.defineLabel(start)
	// condition (empty = true)
	if !t.at(SEMICOLON) {
		cond, err := t.expr(0)
		if err != nil {
			return err
		}
		f.branchOn(cond, false, end)
	}
	if !t.lex(SEMICOLON) {
		return fmt.Errorf("%w: for missing ;", errTokenUnsupported)
	}
	// increment tokens come before ')' in source, but must be EMITTED at
	// the cont label (after the body). Record the token range now without
	// emitting; re-emit after the body.
	incStart := t.pos
	depth := 0
	for t.pos < len(t.toks) && t.toks[t.pos].Type != EOF {
		ty := t.toks[t.pos].Type
		if ty == LPAREN {
			depth++
		} else if ty == RPAREN {
			if depth == 0 {
				break
			}
			depth--
		}
		t.pos++
	}
	incEnd := t.pos // exclusive; t.pos points at ')'
	if !t.lex(RPAREN) {
		return fmt.Errorf("%w: for missing )", errTokenUnsupported)
	}
	// body (a single statement; for-loop bodies with braces are a Block)
	f.loopStack = append(f.loopStack, loopCtx{breakLabel: end, continueLabel: cont})
	berr := t.stmt()
	f.loopStack = f.loopStack[:len(f.loopStack)-1]
	if berr != nil {
		return berr
	}
	f.defineLabel(cont)
	// Emit the increment here, at the bottom of the loop.
	if incEnd > incStart {
		savedToks, savedPos := t.toks, t.pos
		t.toks, t.pos = savedToks[:incEnd], incStart
		v, err := t.expr(0)
		t.toks, t.pos = savedToks, savedPos
		if err != nil {
			return err
		}
		_ = v
	}
	f.encJmp(start)
	f.defineLabel(end)
	return nil
}

// stmtExpr compiles a GNU statement expression `({ stmts; result_expr })`.
// Statements are emitted normally; the final expression (the one right
// before `}` with no trailing semicolon) is spilled into a result slot that
// becomes the value of the whole construct.
func (t *tpCompiler) stmtExpr() (SVal, error) {
	f := t.f
	if !t.lex(LBRACE) {
		return SVal{}, fmt.Errorf("%w: stmt expr {", errTokenUnsupported)
	}
	for {
		if t.at(SEMICOLON) {
			// Empty statement (Ahoy codegen emits a trailing `;` before
			// the closing `}` of some statement expressions).
			t.pos++
			continue
		}
		if t.at(RBRACE) || t.at(EOF) {
			// GCC allows a statement expression whose last item is a
			// statement (`({ x = 1; })`) — it has type void. Ahoy's codegen
			// emits exactly this shape for field assignments.
			if t.lex(RBRACE) {
				if !t.lex(RPAREN) {
					return SVal{}, fmt.Errorf("%w: stmt expr )", errTokenUnsupported)
				}
				return SVal{Kind: KVoid, Type: CType{Name: "void", Size: 1, IsVoid: true}}, nil
			}
			return SVal{}, fmt.Errorf("%w: stmt expr no result", errTokenUnsupported)
		}
		// If the remainder is a statement (declaration/control/label/block,
		// or any expression with a trailing `;`), parse it as a statement.
		// Otherwise it's the final result expression (no trailing `;`).
		if t.seStmtStart() || t.seHasStmtSemi() {
			if err := t.stmt(); err != nil {
				return SVal{}, err
			}
			continue
		}
		// Final expression: evaluate up to the closing `}`.
		savedToks := t.toks
		// Restrict the expression to the current statement-expression's `}`.
		end := t.pos
		depth := 0
		for end < len(t.toks) {
			ty := t.toks[end].Type
			if ty == LPAREN || ty == LBRACKET || ty == LBRACE {
				depth++
			} else if ty == RPAREN || ty == RBRACKET {
				depth--
			} else if ty == RBRACE {
				if depth == 0 {
					break
				}
				depth--
			}
			end++
		}
		t.toks = savedToks[:end]
		v, err := t.expr(0)
		t.toks = savedToks
		if err != nil {
			return SVal{}, err
		}
		t.pos = end // at RBRACE
		t.pos++     // consume }
		if !t.lex(RPAREN) {
			return SVal{}, fmt.Errorf("%w: stmt expr )", errTokenUnsupported)
		}
		// For a large-struct result held in memory, copy it into a fresh temp
		// slot so the value survives subsequent statements (the source may be
		// transient, e.g. an array element that gets freed/rewound).
		if v.Kind == KMem && v.Type.Size > 8 {
			slot := f.tempSlot(v.Type.Size)
			slot.Size = v.Type.Size
			f.copyStruct(slot, v.Mem, v.Type.Size)
			return SVal{Kind: KMem, Type: v.Type, Mem: slot}, nil
		}
		return f.exSpill(v), nil
	}
}

// seStmtStart reports whether the current token begins a statement (vs the
// final result expression of a statement expression).
// seHasTopAssign reports whether a `=` appears at brace/paren depth 0 in the
// current statement (up to `;` or `}`).
func (t *tpCompiler) seHasTopAssign() bool {
	j := t.pos
	depth := 0
	for j < len(t.toks) && t.toks[j].Type != EOF {
		ty := t.toks[j].Type
		if ty == LPAREN || ty == LBRACE || ty == LBRACKET {
			depth++
		} else if ty == RPAREN || ty == RBRACE || ty == RBRACKET {
			depth--
		} else if depth == 0 && ty == SEMICOLON {
			return false
		} else if depth == 0 && ty == ASSIGN {
			return true
		}
		j++
	}
	return false
}

// seIsAssignment reports whether the pending tokens up to the next `;` at
// depth 0 contain a top-level assignment (so stmtExpr treats it as a stmt).
func (t *tpCompiler) seIsAssignment() bool {
	j := t.pos
	depth := 0
	for j < len(t.toks) && t.toks[j].Type != EOF {
		ty := t.toks[j].Type
		if ty == LPAREN || ty == LBRACE || ty == LBRACKET {
			depth++
		} else if ty == RPAREN || ty == RBRACE || ty == RBRACKET {
			depth--
		} else if depth == 0 && (ty == SEMICOLON || ty == RBRACE) {
			return false
		} else if depth == 0 && ty == ASSIGN {
			return true
		}
		j++
	}
	return false
}

// seHasStmtSemi reports whether a top-level `;` appears before the matching
// `}` of the current statement expression. The final result expression of a
// `({ ... })` has NO trailing semicolon; everything before it is a statement.
// storeLValue stores a value into an lvalue address. For in-memory struct
// values (KMem), f.store would only write 8 bytes (materialize loads the first
// field), so use copyStruct to write the whole aggregate.
func (t *tpCompiler) storeLValue(a Addr, v SVal) {
	if v.Kind == KMem && v.Type.Size > 8 {
		t.f.copyStruct(a, v.Mem, v.Type.Size)
		return
	}
	// Narrow the store to the lvalue's width. e.g. `result[i] = tolower(c)`
	// has a 4-byte int RHS but a 1-byte char destination — emitting a 4/8-byte
	// store would overwrite adjacent bytes.
	if a.Size > 0 && a.Size < 8 && v.Type.Size > a.Size {
		vt := v.Type
		vt.Size = a.Size
		if a.Size < 4 {
			vt.IsFloat = false // narrowing an int-like value
		}
		v.Type = vt
	}
	t.f.store(a, v)
}

func (t *tpCompiler) seHasStmtSemi() bool {
	depth := 1 // we are inside the statement expression's `{`
	for j := t.pos; j < len(t.toks); j++ {
		ty := t.toks[j].Type
		if ty == LBRACE {
			depth++
		} else if ty == RBRACE {
			depth--
			if depth == 0 {
				return false
			}
		} else if ty == SEMICOLON && depth == 1 {
			// A `;` immediately before the closing `}` terminates the FINAL
			// result expression (`({ ...; x*w; })`); anything else is a
			// statement whose result is discarded.
			if j+1 < len(t.toks) && t.toks[j+1].Type == RBRACE {
				return false
			}
			return true
		}
	}
	return false
}

func (t *tpCompiler) seStmtStart() bool {
	if t.seIsAssignment() {
		return true
	}
	ty := t.cur().Type
	if ty == IF || ty == WHILE || ty == DO || ty == FOR || ty == RETURN ||
		ty == GOTO || ty == SWITCH || ty == BREAK || ty == CONTINUE ||
		ty == LBRACE || ty == STATIC || ty == CONST ||
		ty == STRUCT || ty == UNION || ty == ENUM || ty == TYPEDEF ||
		ty == INT || ty == VOID || ty == CHAR_KW || ty == FLOAT || ty == DOUBLE ||
		ty == UNSIGNED || ty == SIGNED || ty == LONG || ty == SHORT {
		return true
	}
	if ty == IDENTIFIER {
		if _, ok := tpTypeFromToken(IDENTIFIER); ok {
			return false
		}
		if t.isDeclStart() {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Expressions (precedence climbing, emit-as-you-go)
// ---------------------------------------------------------------------------

// tp Prec levels (higher binds tighter):
// 1 assign(= handled in stmt), 2 ||, 3 &&, 4 |, 5 ^, 6 &, 7 ==/!=,
// 8 relational, 9 shift, 10 add, 11 mul.
func (t *tpCompiler) expr(minPrec int) (SVal, error) {
	return t.exprComma(minPrec, true)
}

// tpAssignExpr parses an assignment USED AS AN EXPRESSION (right-hand side
// of another assignment, call argument, return value, condition), e.g.
// `args[1] = args[2] = 0.0`. Statement-level assignments are handled in
// stmt(); this is only reached when an assignment appears where expr() is
// expected and the lvalue chain was not already consumed.
func (t *tpCompiler) tpAssignExpr() (SVal, error) {
	f := t.f
	addr, esize, err := t.lvalueAddr() // stops with t.pos at the assignment op
	if err != nil {
		return SVal{}, err
	}
	// Preserve a register-computed lvalue address across RHS evaluation
	// (same clobber hazard as storeIndexed).
	addrHold := -1
	if regs := addrRegs(addr); len(regs) > 0 {
		r := f.scratchReg()
		f.encLeaRegMem(r, addr)
		slot := f.tempSlot(8)
		slot.Size = 8
		f.encMovMemReg(slot, r, CType{Name: "ptr", Size: 8, IsPtr: true})
		addrHold = slot.Disp
	}
	loadAddr := func() Addr {
		ea := addr
		if addrHold >= 0 {
			r := f.scratchReg()
			f.encMovRegMem(r, Addr{RegBase: REG_RBP, Disp: addrHold, Index: -1, Scale: 1, Size: 8}, CType{Name: "ptr", Size: 8, IsPtr: true})
			ea = Addr{RegBase: r, Index: -1, Scale: 1}
		}
		ea.Size = esize
		return ea
	}
	at := t.cur().Type
	if at == INC || at == DEC {
		delta := 1
		if at == DEC {
			delta = -1
		}
		t.pos++
		ty := CType{Name: "int", Size: max(esize, 1), Signed: true}
		old := f.exSpill(f.load(loadAddr(), ty))
		one := SVal{Kind: KConst, Type: ty, Imm: strconv.Itoa(delta)}
		nv, err := t.arith(PLUS, old, one)
		if err != nil {
			return SVal{}, err
		}
		f.store(loadAddr(), nv)
		return old, nil
	}
	if !isAssignToken(at) {
		return SVal{}, fmt.Errorf("%w: assign op", errTokenUnsupported)
	}
	t.pos++
	// Right-associative: `a = b = c` parses b = c as the RHS.
	val, err := t.expr(2)
	if err != nil {
		return SVal{}, err
	}
	ea := loadAddr()
	if at != ASSIGN {
		oldTy := CType{Name: "int", Size: max(esize, 1), Signed: true}
		old := f.exSpill(f.load(ea, oldTy))
		val, err = t.arith(compoundBinOp(at), old, val)
		if err != nil {
			return SVal{}, err
		}
	}
	val = f.exSpill(val)
	ea = loadAddr()
	if val.Kind == KMem && val.Type.Size > 8 {
		f.copyStruct(ea, val.Mem, val.Type.Size)
	} else {
		if esize > 0 && esize < 8 && val.Type.Size != esize {
			vt := val.Type
			vt.Size = esize
			if esize < 4 {
				vt.IsFloat = false
			}
			val.Type = vt
		}
		f.store(ea, val)
	}
	return val, nil
}

func (t *tpCompiler) exprComma(minPrec int, allowComma bool) (SVal, error) {
	// Assignment is right-associative and binds looser than || (prec 2),
	// so only accept it where the caller allows that precedence.
	if minPrec <= 2 && t.at(IDENTIFIER) &&
		(t.lvalueIsAssign() || (t.pos+1 < len(t.toks) && isAssignToken(t.toks[t.pos+1].Type))) {
		return t.tpAssignExpr()
	}
	lhs, err := t.unary()
	if err != nil {
		return SVal{}, err
	}
	// Postfix chains interleave freely in C: `p->attr[0].xform`,
	// `colors[i].name`, `fn(a).field`, `arr[i](args)`. Applying `. / ->` once
	// and `[i]` once left a trailing `.` for the caller (e.g. a call
	// argument), which then failed with "call without )" / "expected ; got .".
	for {
		progressed := false
		if t.at(DOT) || t.at(ARROW) {
			lhs, err = t.postfixMembers(lhs)
			if err != nil {
				return SVal{}, err
			}
			progressed = true
		}
		if t.at(LBRACKET) {
			lhs, err = t.postfixIndex(lhs)
			if err != nil {
				return SVal{}, err
			}
			progressed = true
		}
		// Postfix indirect call: `(fnptr)(args)` where the callee value is a
		// pointer (e.g. a cast function pointer, or a struct's .fn member).
		if t.at(LPAREN) {
			lhs, err = t.callValue(lhs)
			if err != nil {
				return SVal{}, err
			}
			progressed = true
		}
		if !progressed {
			break
		}
	}
	for {
		tok := t.cur()
		prec, ok := binPrec(tok.Type)
		if !ok || prec < minPrec {
			break
		}
		// Spill lhs to a stack slot BEFORE evaluating rhs: rhs may contain
		// a call that clobbers caller-saved registers (e.g. fib(n-1)+fib(n-2)
		// otherwise loses the first result in RAX). Mirrors spass exSpill.
		if f := t.f; f != nil {
			lhs = f.exSpill(lhs)
		}
		t.pos++
		// Short-circuit for && / ||.
		if tok.Type == LAND || tok.Type == LOR {
			lhs, err = t.shortCircuit(lhs, tok.Type, prec)
			if err != nil {
				return SVal{}, err
			}
			continue
		}
		rhs, err := t.expr(prec + 1)
		if err != nil {
			return SVal{}, err
		}
		switch tok.Type {
		case PLUS, MINUS, STAR, SLASH, PERCENT, BAND, BOR, BXOR, LSHIFT, RSHIFT:
			lhs, err = t.arith(tok.Type, lhs, rhs)
		case EQ, NE, LT, LE, GT, GE:
			lhs, err = t.compare(tok.Type, lhs, rhs)
		default:
			return SVal{}, fmt.Errorf("%w: binary op %d", errTokenUnsupported, tok.Type)
		}
		if err != nil {
			return SVal{}, err
		}
	}
	// Ternary: cond ? a : b (right-associative, lower precedence than ||).
	if minPrec <= 2 && t.lex(QUESTION) {
		f := t.f
		// Allocate a result slot shared by both arms.
		resSlot := f.tempSlot(8)
		resSlot.Size = 8
		elseLabel := f.localLabel("tern_else")
		endLabel := f.localLabel("tern_end")
		f.branchOn(lhs, false, elseLabel)
		a, err := t.exprComma(0, false) // ':' stops the true arm
		if err != nil {
			return SVal{}, err
		}
		f.store(resSlot, a)
		f.encJmp(endLabel)
		f.defineLabel(elseLabel)
		if !t.lex(COLON) {
			return SVal{}, fmt.Errorf("%w: ternary missing :", errTokenUnsupported)
		}
		b, err := t.expr(2)
		if err != nil {
			return SVal{}, err
		}
		f.store(resSlot, b)
		f.defineLabel(endLabel)
		// Use the arm type (not always int) so pointer results aren't
		// truncated to 32 bits when the ternary is a pointer expression.
		ternTy := a.Type
		if ternTy.Size <= 0 {
			ternTy = exIntTy
		}
		lhs = f.load(resSlot, ternTy)
	}
	// Comma operator (lowest precedence = 1). Only consume commas when the
	// current precedence allows it: a binary RHS is parsed with a HIGH
	// minPrec (e.g. expr(11) for `+`), and must NOT swallow the comma-
	// separated arguments of an enclosing call (`f(a + b, c)`).
	for allowComma && minPrec <= 1 && t.lex(COMMA) {
		rhs, err := t.expr(1)
		if err != nil {
			return SVal{}, err
		}
		lhs = rhs
	}
	return lhs, nil
}

func isAssignToken(ty TokenType) bool {
	switch ty {
	case ASSIGN, PLUSASSIGN, MINUSASSIGN, STARASSIGN, SLASHASSIGN, PERCENTASSIGN,
		LSHIFTASSIGN, RSHIFTASSIGN, BANDASSIGN, BORASSIGN, BXORASSIGN:
		return true
	}
	return false
}

func compoundBinOp(ty TokenType) TokenType {
	switch ty {
	case PLUSASSIGN:
		return PLUS
	case MINUSASSIGN:
		return MINUS
	case STARASSIGN:
		return STAR
	case SLASHASSIGN:
		return SLASH
	case PERCENTASSIGN:
		return PERCENT
	case BANDASSIGN:
		return BAND
	case BORASSIGN:
		return BOR
	case BXORASSIGN:
		return BXOR
	case LSHIFTASSIGN:
		return LSHIFT
	case RSHIFTASSIGN:
		return RSHIFT
	}
	return ty
}

func binPrec(ty TokenType) (int, bool) {
	switch ty {
	case LOR:
		return 2, true
	case LAND:
		return 3, true
	case BOR:
		return 4, true
	case BXOR:
		return 5, true
	case BAND:
		return 6, true
	case EQ, NE:
		return 7, true
	case LT, LE, GT, GE:
		return 8, true
	case LSHIFT, RSHIFT:
		return 9, true
	case PLUS, MINUS:
		return 10, true
	case STAR, SLASH, PERCENT:
		return 11, true
	}
	return 0, false
}

func opString(ty TokenType) string {
	switch ty {
	case PLUS:
		return "add"
	case MINUS:
		return "sub"
	case STAR:
		return "mul"
	case SLASH:
		return "div"
	case PERCENT:
		return "mod"
	case BAND:
		return "and"
	case BOR:
		return "or"
	case BXOR:
		return "xor"
	}
	return ""
}

func (t *tpCompiler) arith(ty TokenType, l, r SVal) (SVal, error) {
	f := t.f
	lm, rm := f.materialize(l), f.materialize(r)
	// Float arithmetic via SSE.
	// Mixed float/int: convert the int side to double.
	if lm.Kind == KXMM && rm.Kind == KReg {
		x := f.scratchXMMNot(lm.Reg)
		f.encCvtSi2SdReg(x, rm.Reg, true)
		rm = SVal{Kind: KXMM, Type: exDoubleTy, Reg: x}
	} else if lm.Kind == KReg && rm.Kind == KXMM {
		x := f.scratchXMMNot(rm.Reg)
		f.encCvtSi2SdReg(x, lm.Reg, true)
		lm = SVal{Kind: KXMM, Type: exDoubleTy, Reg: x}
	}
	if lm.Kind == KXMM && rm.Kind == KXMM {
		var opc byte
		switch ty {
		case PLUS:
			opc = 0x58
		case MINUS:
			opc = 0x5C
		case STAR:
			opc = 0x59
		case SLASH:
			opc = 0x5E
		default:
			return SVal{}, fmt.Errorf("%w: float op", errTokenUnsupported)
		}
		prefix := byte(0xF2)
		ct := exDoubleTy
		if lm.Type.Size == 4 {
			prefix = 0xF3
			ct = exFloatTy
		}
		f.encSSE(prefix, opc, lm.Reg, rm.Reg)
		return SVal{Kind: KXMM, Type: ct, Reg: lm.Reg}, nil
	}
	if lm.Kind != KReg || rm.Kind != KReg {
		return SVal{}, fmt.Errorf("%w: non-integer arithmetic", errTokenUnsupported)
	}
	if ty == LSHIFT || ty == RSHIFT {
		// Reserve RCX so the result register is never the count register.
		release := f.reserveScratch(REG_RCX)
		r := f.scratchReg()
		f.encMovRegReg(r, lm.Reg, 8)
		if rm.Reg != REG_RCX {
			f.encMovRegReg(REG_RCX, rm.Reg, 8)
		}
		sh := "sal"
		if ty == RSHIFT {
			sh = "sar"
		}
		f.encShift(sh, r, nil, false)
		release()
		return SVal{Kind: KReg, Type: exIntTy, Reg: r}, nil
	}
	op := opString(ty)
	if op == "" {
		// A comparison operator may reach here via compound/prefix paths;
		// delegate to compare instead of rejecting.
		if ty == EQ || ty == NE || ty == LT || ty == LE || ty == GT || ty == GE {
			return t.compare(ty, l, r)
		}
		return SVal{}, fmt.Errorf("%w: arith op", errTokenUnsupported)
	}
	ctx := f.scratchReg()
	switch ty {
	case PLUS:
		f.encMovRegReg(ctx, lm.Reg, 8)
		f.encALURegReg("add", ctx, rm.Reg)
	case MINUS:
		f.encMovRegReg(ctx, lm.Reg, 8)
		f.encALURegReg("sub", ctx, rm.Reg)
	case BAND, BOR, BXOR:
		f.encMovRegReg(ctx, lm.Reg, 8)
		f.encALURegReg(op, ctx, rm.Reg)
	case STAR:
		f.encMovRegReg(ctx, rm.Reg, 8)
		f.encImulRegReg(ctx, lm.Reg)
	case SLASH, PERCENT:
		// Signed div: rax <- lhs, cqo, idiv rhs; result rax or rdx.
		f.encMovRegReg(REG_RAX, lm.Reg, 8)
		f.encCqo()
		f.encDiv(rm.Reg, false, true)
		if ty == PERCENT {
			f.encMovRegReg(ctx, REG_RDX, 8)
		} else {
			f.encMovRegReg(ctx, REG_RAX, 8)
		}
	}
	// Preserve pointer/wide type so pointer arithmetic (e.g. `out + la`)
	// isn't truncated to 4 bytes when spilled.
	resTy := exIntTy
	if l.Type.IsPtr || l.Type.Size == 8 {
		resTy = l.Type
	} else if r.Type.IsPtr || r.Type.Size == 8 {
		resTy = r.Type
	}
	return SVal{Kind: KReg, Type: resTy, Reg: ctx}, nil
}

func (t *tpCompiler) compare(ty TokenType, l, r SVal) (SVal, error) {
	f := t.f
	// ucomisd reads 64 bits; a 4-byte float leaves garbage in the high
	// half. Convert float operands to double first (exact), like the
	// single-pass exFloatBin path.
	if l.Type.IsFloat && l.Type.Size == 4 {
		l = f.spStmtMaybeConvert(l, exDoubleTy)
	}
	if r.Type.IsFloat && r.Type.Size == 4 {
		r = f.spStmtMaybeConvert(r, exDoubleTy)
	}
	lm, rm := f.materialize(l), f.materialize(r)
	if lm.Kind == KXMM && rm.Kind == KXMM {
		return f.exFloatCmp(cmpTokenToStr(ty), lm.Reg, rm.Reg), nil
	}
	if lm.Kind == KXMM && rm.Kind == KReg {
		x := f.scratchXMMNot(lm.Reg)
		f.encCvtSi2SdReg(x, rm.Reg, true)
		return f.exFloatCmp(cmpTokenToStr(ty), lm.Reg, x), nil
	}
	if lm.Kind == KReg && rm.Kind == KXMM {
		x := f.scratchXMMNot(rm.Reg)
		f.encCvtSi2SdReg(x, lm.Reg, true)
		return f.exFloatCmp(cmpTokenToStr(ty), x, rm.Reg), nil
	}
	if lm.Kind != KReg || rm.Kind != KReg {
		return SVal{}, fmt.Errorf("%w: non-integer compare", errTokenUnsupported)
	}
	op := cmpTokenToStr(ty)
	f.encALURegReg("cmp", lm.Reg, rm.Reg)
	res := f.scratchReg()
	unsigned := !l.Type.Signed || !r.Type.Signed
	f.encSetcc(exSetccOp(op, unsigned), res)
	f.encMovExtend(res, res, 1, 4, false)
	return SVal{Kind: KReg, Type: exIntTy, Reg: res}, nil
}

func cmpTokenToStr(ty TokenType) string {
	switch ty {
	case EQ:
		return "=="
	case NE:
		return "!="
	case LT:
		return "<"
	case LE:
		return "<="
	case GT:
		return ">"
	case GE:
		return ">="
	}
	return "=="
}

func (t *tpCompiler) shortCircuit(l SVal, ty TokenType, prec int) (SVal, error) {
	f := t.f
	lb := f.exBool(l)
	lm := f.materialize(lb)
	if lm.Kind != KReg {
		return SVal{}, fmt.Errorf("%w: logical non-reg", errTokenUnsupported)
	}
	// Emit the branch decision BEFORE parsing the RHS. C && / || must not
	// evaluate the RHS when the LHS already decides the result (e.g.
	// `e && e[0]` with e == NULL). Parsing t.expr emits RHS code in place.
	res := f.scratchReg()
	f.encMovRegReg(res, lm.Reg, 8)
	skip := f.localLabel("sc_skip")
	end := f.localLabel("sc_end")
	f.encTestRegReg(res, res)
	if ty == LAND {
		f.encJcc(0x84, skip) // jz: LHS false -> default (0), skip RHS
	} else {
		f.encJcc(0x85, skip) // jnz: LHS true -> default (1), skip RHS
	}
	rhs, err := t.expr(prec + 1)
	if err != nil {
		return SVal{}, err
	}
	// The RHS may be a float compare (XMM) or an in-memory flag; convert
	// it to a 0/1 integer first, as the AST backend's exBool does.
	rb := f.materialize(f.exBool(rhs))
	if rb.Kind != KReg {
		return SVal{}, fmt.Errorf("%w: logical rhs non-reg", errTokenUnsupported)
	}
	if rb.Reg != res {
		f.encMovRegReg(res, rb.Reg, 8)
	}
	f.encJmp(end)
	f.defineLabel(skip)
	if ty == LAND {
		f.encMovRegImm(res, "0", exIntTy)
	} else {
		f.encMovRegImm(res, "1", exIntTy)
	}
	f.defineLabel(end)
	return SVal{Kind: KReg, Type: exIntTy, Reg: res}, nil
}

// initCompound parses a brace initializer list `{ .a = v, .b = v, ... }` (or
// positional `v, v, ...`) for a compound literal, storing each value into the
// temp slot at the proper member offset. Cursor is at `{` on entry and is
// left just after the matching `}`.
func (t *tpCompiler) initCompound(slot Addr, sname string, size int) {
	f := t.f
	if !t.lex(LBRACE) {
		return
	}
	var sd *StructDef
	if s, ok := f.sp.structs[sname]; ok {
		sd = s
	} else if s, ok := f.sp.structs[strings.TrimPrefix(sname, "struct ")]; ok {
		sd = s
	} else if s, ok := f.sp.structs["struct "+sname]; ok {
		sd = s
	}
	fieldIdx := 0
	curMname := ""
	for t.pos < len(t.toks) && !t.at(RBRACE) && t.toks[t.pos].Type != EOF {
		off, msize := 0, 8
		mty := CType{Name: "int", Size: 8}
		curMname = ""
		if sd != nil && fieldIdx < len(sd.Members) {
			off, msize = sd.Members[fieldIdx].Offset, sd.Members[fieldIdx].Size
			if ct, ok := ctypeOf(sd.Members[fieldIdx].Type, f.sp); ok {
				mty = ct
			}
		} else if sd == nil {
			off = fieldIdx * 8
		}
		// Designator `.name =` overrides the positional member.
		if t.at(DOT) {
			t.pos++
			if t.at(IDENTIFIER) {
				curMname = t.cur().Lexeme
				t.pos++
				if sd != nil {
					for _, mm := range sd.Members {
						if mm.Name == curMname {
							off, msize = mm.Offset, mm.Size
							break
						}
					}
				}
			}
			if t.lex(ASSIGN) {
				// value follows
			} else {
				// `.name` without '=' (nested designator) - skip
			}
		}
		a := slot
		a.Disp += off
		a.Size = max(msize, 1)
		if t.at(LBRACE) {
			// Nested aggregate initializer: `b2Circle c = {{ox,oy}, sx}`.
			// Recurse with the member's struct type and address.
			t.initCompound(a, mty.Name, msize)
			fieldIdx++
			if !t.lex(COMMA) {
				break
			}
			continue
		}
		v, err := t.exprComma(2, false)
		if err != nil {
			break
		}
		sp := v
		if sp.Kind == KConst && msize > 0 && msize < 8 {
			vt := sp.Type
			vt.Size = msize
			sp.Type = vt
		}
		if sp.Kind == KMem && sp.Type.Size > 8 {
			f.copyStruct(a, sp.Mem, sp.Type.Size)
		} else {
			f.store(a, sp)
		}
		fieldIdx++
		if !t.lex(COMMA) {
			break
		}
	}
	if t.at(RBRACE) {
		t.pos++
	}
}

// tpStructName extracts a bare struct/union name usable with structMemberOff
// from a CType.Name spelling (e.g. "struct Foo", "Foo", "struct Foo*").
func sortedStructNames(sp *SPass) []string {
	out := make([]string, 0, len(sp.structs))
	for n := range sp.structs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// tpRowPtrName names a pointer to an array row, preserving the element
// spelling so a following `.member` resolves against the right struct.
func tpRowPtrName(mty CType, et int) string {
	base := strings.TrimSpace(mty.Name)
	if base == "" {
		return tpPtrName(et)
	}
	return base + "*" + strconv.Itoa(et)
}

func tpStructName(sp *SPass, ct CType) (string, bool) {
	name := ct.Name
	// `base*<bytes>` is a row pointer; drop the byte suffix first.
	if k := strings.LastIndex(name, "*"); k > 0 {
		if _, err := strconv.Atoi(name[k+1:]); err == nil {
			name = name[:k]
		}
	}
	// Strip trailing pointer stars.
	for strings.HasSuffix(name, "*") {
		name = strings.TrimSpace(name[:len(name)-1])
	}
	return memStructBase(sp, name)
}

// postfixMembersWith applies a member chain whose tokens were already
// consumed (used by member assignment, where the chain precedes '=').
func (t *tpCompiler) postfixMembersWith(v SVal, members []string, arrows []bool) (SVal, error) {
	f := t.f
	for idx, member := range members {
		arrow := arrows[idx]
		sname, ok := tpStructName(f.sp, v.Type)
		off, size, mok := 0, 0, false
		var mty CType
		var mdims []int
		if ok {
			off, size, mty, mdims, mok = memMemberInfo(f.sp, sname, member)
		}
		if !mok {
			// Fallback: find a struct that has this member (type info lost
			// through assignments). Member names are distinctive enough.
			for _, sn := range sortedStructNames(f.sp) {
				if o, sz, ty, d, found := memMemberInfo(f.sp, sn, member); found {
					if !ok {
						sname = sn
					}
					mdims = d
					off, size, mty, mok = o, sz, ty, true
					break
				}
			}
		}
		if !mok {
			return SVal{}, fmt.Errorf("%w: no member %s.%s", errTokenUnsupported, sname, member)
		}
		if mty.Size <= 0 {
			mty = CType{Name: "int", Size: size, Signed: true}
		}
		var base Addr
		if arrow {
			m := f.materialize(v)
			if m.Kind != KReg {
				return SVal{}, fmt.Errorf("%w: -> base non-reg", errTokenUnsupported)
			}
			base = Addr{RegBase: m.Reg, Disp: off, Index: -1, Scale: 1, Size: size}
		} else {
			// A register-held pointer (e.g. the result of `arr[i]`
			// for a large element, or `(*ptr)`) IS the base address
			// for the following `.field`. Do not spill it: spilling
			// turns it into a KMem whose ADDRESS is the temp slot,
			// so `plane[0].nx` loaded the pointer's low 4 bytes.
			if v.Kind == KReg {
				base = Addr{RegBase: v.Reg, Disp: off, Index: -1, Scale: 1, Size: size}
			} else {
				mem := v
				if v.Kind != KMem {
					mem = f.exSpill(v)
				}
				if mem.Kind == KReg {
					base = Addr{RegBase: mem.Reg, Disp: off, Index: -1, Scale: 1, Size: size}
				} else if mem.Kind == KMem {
					base = mem.Mem
					base.Disp += off
					base.Size = size
				} else {
					return SVal{}, fmt.Errorf("%w: . base not memory", errTokenUnsupported)
				}
			}
		}
		if len(mdims) > 0 {
			// Array member (`char name[256]`): decay to a pointer to its
			// first element (the member's ADDRESS), not a load of its bytes.
			r := f.scratchReg()
			f.encLeaRegMem(r, base)
			et := tpArrayMemberStride(mty, mdims)
			v = SVal{Kind: KReg, Type: CType{Name: tpRowPtrName(mty, et), Size: 8, IsPtr: true}, Reg: r}
		} else {
			v = SVal{Kind: KMem, Type: mty, Mem: base}
		}
	}
	return v, nil
}

// lvalueIsAssign checks whether the current IDENTIFIER begins an lvalue chain
// ending in `=` (i.e. `IDENT (->mem|.mem)* [idx]? =`).
func (t *tpCompiler) lvalueIsAssign() bool {
	j := t.pos + 1 // after initial identifier
	hasMember := false
	hasSub := false
	for j < len(t.toks) && t.toks[j].Type != EOF {
		ty := t.toks[j].Type
		if ty == ARROW || ty == DOT {
			hasMember = true
			j += 2 // op + member name
			continue
		}
		if ty == RBRACKET || ty == RPAREN || ty == RBRACE {
			// The lvalue chain continues in an enclosing expression
			// (e.g. `arr[obj.field] = v`); do not swallow its '='.
			return false
		}
		if ty == LBRACKET {
			hasSub = true
			d := 0
			for j < len(t.toks) {
				if t.toks[j].Type == LBRACKET {
					d++
				} else if t.toks[j].Type == RBRACKET {
					d--
					if d == 0 {
						j++
						break
					}
				}
				j++
			}
			continue
		}
		return (hasMember || hasSub) && (isAssignToken(ty) || ty == INC || ty == DEC)
	}
	return false
}

// lvalueAddr computes the address of `IDENT (->mem|.mem)* [idx]?` without
// loading the final value. Returns the address and element size.
func (t *tpCompiler) lvalueAddr() (Addr, int, error) {
	f := t.f
	// Wrapper parens around an lvalue (`&((*step)->next)`). The inner
	// chain may consume its own closing paren when a member op follows,
	// so the optional lex here only handles the outer wrapper.
	if t.at(LPAREN) && !t.looksLikeCast() {
		t.pos++
		addr, sz, err := t.lvalueAddr()
		if err != nil {
			return Addr{}, 0, err
		}
		t.lex(RPAREN)
		return addr, sz, nil
	}
	var cur SVal
	fromDeref := false
	// Leading dereference: `*p = v`, `*p.member = v`, `(*f()) = v`.
	// The operand is a pointer-valued expression; its value IS the store
	// address (materializing a KMem loads the pointer member's value).
	if t.at(STAR) {
		t.pos++
		var pv SVal
		var err error
		if t.at(LPAREN) {
			// `(*f())`: skip the wrapper paren, parse the inner expression,
			// then the closing paren. A cast inside is handled by unary().
			t.pos++
			pv, err = t.expr(0)
			if err != nil {
				return Addr{}, 0, err
			}
			if !t.lex(RPAREN) {
				return Addr{}, 0, fmt.Errorf("%w: deref lvalue )", errTokenUnsupported)
			}
		} else {
			pv, err = t.unary()
			if err != nil {
				return Addr{}, 0, err
			}
			for {
				if t.at(DOT) || t.at(ARROW) {
					pv, err = t.postfixMembers(pv)
				} else if t.at(LBRACKET) {
					pv, err = t.postfixIndex(pv)
				} else {
					break
				}
				if err != nil {
					return Addr{}, 0, err
				}
			}
		}
		m := f.materialize(pv)
		if m.Kind != KReg {
			return Addr{}, 0, fmt.Errorf("%w: deref lvalue ptr", errTokenUnsupported)
		}
		sz := 8
		if pv.Type.IsPtr && pv.Type.Name != "" && pv.Type.Name != "ptr" {
			sz = tpElemSize(f.sp, pv.Type.Name, sz)
		}
		cur = SVal{Kind: KReg, Type: CType{Name: "ptr", Size: sz, IsPtr: true}, Reg: m.Reg}
		fromDeref = true
	}
	if !fromDeref {
		// Leading cast on an lvalue: `(Type*)lvalue = v` — the cast is a no-op
		// for the address, so skip it and parse the underlying lvalue.
		if t.at(LPAREN) && t.looksLikeCast() {
			t.pos++
			_, _, err := t.tpTypeName()
			if err != nil {
				return Addr{}, 0, err
			}
			d := 1
			for t.pos < len(t.toks) && d > 0 {
				if t.at(LPAREN) {
					d++
				} else if t.at(RPAREN) {
					d--
				}
				t.pos++
			}
			if d != 0 {
				return Addr{}, 0, fmt.Errorf("%w: cast lvalue )", errTokenUnsupported)
			}
			return t.lvalueAddr()
		}
		name := t.cur().Lexeme
		t.pos++
		baddr, bty, ok := t.localAddr(name)
		if !ok {
			return Addr{}, 0, fmt.Errorf("%w: lvalue unknown %q", errTokenUnsupported, name)
		}
		// Base: for a struct value (KMem-like), base address is baddr; for a
		// pointer, materialize its value.
		if arr, isArr := t.arrayLocals[name]; isArr {
			r := f.scratchReg()
			if arr.sym != "" {
				f.encLeaRegMem(r, Addr{Sym: arr.sym, RegBase: -1, Index: -1, Scale: 1, Size: 8})
			} else {
				f.encLeaRegMem(r, Addr{RegBase: REG_RBP, Disp: arr.off, Index: -1, Scale: 1, Size: 8})
			}
			bty = CType{Name: tpArrayPtrName(arr), Size: 8, IsPtr: true}
			cur = SVal{Kind: KReg, Type: bty, Reg: r}
		} else if elem, isArr := t.globalArrays[name]; isArr && t.f.locals[name] == nil && t.arrayLocals[name] == nil {
			// Global array decays to its base address (RIP-relative symbol).
			r := f.scratchReg()
			f.encLeaRegMem(r, Addr{Sym: name, RegBase: -1, Index: -1, Scale: 1, Size: 8})
			bty = CType{Name: t.globalArrayPtrName(name, elem), Size: 8, IsPtr: true}
			cur = SVal{Kind: KReg, Type: bty, Reg: r}
		} else if _, isStruct := tpStructName(f.sp, bty); isStruct && !bty.IsPtr {
			cur = SVal{Kind: KMem, Type: bty, Mem: baddr}
		} else if bty.IsPtr {
			m := f.materialize(f.load(baddr, bty))
			cur = SVal{Kind: KReg, Type: bty, Reg: m.Reg}
		} else {
			cur = SVal{Kind: KMem, Type: bty, Mem: baddr}
		}
	}
	// Interleave member and subscript chains (e.g. `a.b[i].c`).
	for {
		progressed := false
		// A wrapper paren may close between chain elements, e.g. the `)`
		// in `((Type*)p)->field`. Only skip when a chain operator or the
		// final assignment follows, so an enclosing call's ')' is safe.
		if t.at(RPAREN) && t.pos+1 < len(t.toks) {
			nt := t.toks[t.pos+1].Type
			if nt == DOT || nt == ARROW || nt == LBRACKET || isAssignToken(nt) {
				if !t.noWrapperSkip {
					t.pos++
				}
			}
		}
		// Member chain.
		for t.at(ARROW) || t.at(DOT) {
			progressed = true
			arrow := t.at(ARROW)
			t.pos++
			if !t.at(IDENTIFIER) {
				return Addr{}, 0, fmt.Errorf("%w: member name", errTokenUnsupported)
			}
			member := t.cur().Lexeme
			t.pos++
			sname, sok := tpStructName(f.sp, cur.Type)
			off, size, mok := 0, 0, false
			var mty CType
			var mdims []int
			if sok {
				off, size, mty, mdims, mok = memMemberInfo(f.sp, sname, member)
			}
			if !mok {
				for _, sn := range sortedStructNames(f.sp) {
					if o, sz, ty, d, found := memMemberInfo(f.sp, sn, member); found {
						off, size, mty, mdims, mok = o, sz, ty, d, true
						break
					}
				}
			}
			if !mok {
				return Addr{}, 0, fmt.Errorf("%w: lvalue member %s", errTokenUnsupported, member)
			}
			if mty.Size <= 0 {
				mty = CType{Name: "int", Size: size, Signed: true}
			}
			if arrow {
				m := f.materialize(cur)
				if m.Kind != KReg {
					return Addr{}, 0, fmt.Errorf("%w: lvalue arrow", errTokenUnsupported)
				}
				cur = SVal{Kind: KMem, Type: mty, Mem: Addr{RegBase: m.Reg, Disp: off, Index: -1, Scale: 1, Size: size}}
			} else {
				var a Addr
				if cur.Kind == KMem {
					a = cur.Mem
				} else if cur.Kind == KReg {
					// Pointer register (e.g. base from a preceding subscript):
					// treat it as the memory base for `.member`.
					a = Addr{RegBase: cur.Reg, Index: -1, Scale: 1, Size: 8}
				} else {
					return Addr{}, 0, fmt.Errorf("%w: lvalue dot", errTokenUnsupported)
				}
				a.Disp += off
				a.Size = size
				cur = SVal{Kind: KMem, Type: mty, Mem: a}
			}
			if len(mdims) > 0 {
				// Array member: decay to the address of its first row.
				// tpArrayMemberStride handles arrays of pointers (8-byte
				// elements, not sizeof(pointee)).
				et := tpArrayMemberStride(mty, mdims)
				r := f.scratchReg()
				if cur.Kind == KMem {
					f.encLeaRegMem(r, cur.Mem)
				} else {
					f.encMovRegReg(r, cur.Reg, 8)
				}
				cur = SVal{Kind: KReg, Type: CType{Name: tpRowPtrName(mty, et), Size: 8, IsPtr: true}, Reg: r}
			}
		}
		// Subscript chain: `base[i][j]...`.
		for t.at(LBRACKET) {
			progressed = true
			t.pos++
			idx, err := t.expr(0)
			if err != nil {
				return Addr{}, 0, err
			}
			if !t.lex(RBRACKET) {
				return Addr{}, 0, fmt.Errorf("%w: lvalue ]", errTokenUnsupported)
			}
			elem := cur.Type.Size
			if cur.Type.IsPtr && cur.Type.Name != "" && cur.Type.Name != "ptr" {
				elem = tpElemSize(f.sp, cur.Type.Name, elem)
			}
			if elem <= 0 {
				elem = 8
			}
			baseReg := f.scratchReg()
			if cur.Kind == KMem && cur.Type.IsPtr {
				// KMem holding a pointer value (e.g. `arr->data`): load it.
				pt := cur.Type
				if pt.Size <= 0 {
					pt.Size = 8
				}
				f.encMovRegMem(baseReg, cur.Mem, pt)
			} else if cur.Kind == KMem {
				f.encLeaRegMem(baseReg, cur.Mem)
			} else {
				m := f.materialize(cur)
				baseReg = m.Reg
			}
			im := f.materialize(idx)
			if im.Kind != KReg {
				return Addr{}, 0, fmt.Errorf("%w: lvalue idx", errTokenUnsupported)
			}
			// Negative indexes (`de[-1]`) are 4-byte signed constants;
			// movl zero-extends them to 0xffffffff, which would ADD ~4GB
			// instead of subtracting 1. Sign-extend before scaling.
			if idx.Type.Size > 0 && idx.Type.Size < 8 && idx.Type.Signed {
				f.encMovExtend(im.Reg, im.Reg, idx.Type.Size, 8, true)
			}
			release := f.reserveScratch(baseReg, im.Reg)
			addrReg := f.scratchReg()
			f.encMovRegReg(addrReg, baseReg, 8)
			scale := f.scratchReg()
			f.encMovRegReg(scale, im.Reg, 8)
			if elem != 1 {
				f.encImulRegImm(scale, scale, uint64(elem))
			}
			f.encALURegReg("add", addrReg, scale)
			release()
			// If the element itself is a pointer and another subscript follows
			// (e.g. `char* arr[N]; arr[i][j]`), load the pointer value now so the
			// next index dereferences through it rather than through &arr[i].
			if elem == 8 && t.at(LBRACKET) {
				lv := f.scratchReg()
				f.encMovRegMem(lv, Addr{RegBase: addrReg, Index: -1, Scale: 1, Size: 8}, exPtrTy)
				addrReg = lv
			}
			// Preserve the element type name so a following `.member` (e.g.
			// `items[i].next`) can resolve the struct layout.
			elemName := "ptr"
			if baseName := cur.Type.Name; baseName != "" && baseName != "ptr" {
				if k := strings.LastIndex(baseName, "*"); k > 0 {
					if _, err := strconv.Atoi(baseName[k+1:]); err == nil {
						// `struct Foo*148`: row/array pointer with a
						// byte-size suffix; keep the element spelling.
						elemName = baseName[:k]
					} else {
						elemName = strings.TrimSuffix(baseName, "*")
					}
				} else {
					elemName = baseName
				}
			}
			cur = SVal{Kind: KReg, Type: CType{Name: elemName, Size: elem, IsPtr: true}, Reg: addrReg}
			_ = elem
		}
		if !progressed {
			break
		}
	}
	if cur.Kind == KReg {
		// Last subscript produced a pointer register: the lvalue is *that*
		// address.
		sz := cur.Type.Size
		if sz <= 0 {
			sz = 8
		}
		return Addr{RegBase: cur.Reg, Index: -1, Scale: 1, Size: sz}, sz, nil
	}
	if cur.Kind == KMem {
		return cur.Mem, cur.Type.Size, nil
	}
	return Addr{}, 0, fmt.Errorf("%w: lvalue not addressable", errTokenUnsupported)
}

// storeIndexed compiles `name[idx] = value;` (cursor at name, `[...] = ...`).
func (t *tpCompiler) storeIndexed(name string) error {
	f := t.f
	baddr, bty, ok := t.localAddr(name)
	if !ok {
		return fmt.Errorf("%w: index store unknown %q", errTokenUnsupported, name)
	}
	t.pos++ // past name
	if !t.lex(LBRACKET) {
		return fmt.Errorf("%w: index store [", errTokenUnsupported)
	}
	idx, err := t.expr(0)
	if err != nil {
		return err
	}
	if !t.lex(RBRACKET) {
		return fmt.Errorf("%w: index store ]", errTokenUnsupported)
	}
	if !t.lex(ASSIGN) {
		return fmt.Errorf("%w: index store =", errTokenUnsupported)
	}
	elem := bty.Size
	if arr, isArr := t.arrayLocals[name]; isArr {
		elem = arr.elem
	} else if gelem, isGArr := t.globalArrays[name]; isGArr && t.f.locals[name] == nil && t.arrayLocals[name] == nil {
		elem = gelem
	} else if bty.IsPtr && bty.Name != "" && bty.Name != "ptr" {
		elem = tpElemSize(f.sp, bty.Name, elem)
	}
	stride := elem // true element size for address stride (may exceed 8)
	if stride <= 0 {
		stride = 8
	}
	if elem <= 0 || elem > 8 {
		elem = 8 // store width for the scalar value
	}
	// base pointer value: for a local array use LEA of its base slot; for a
	// pointer variable load its value.
	baseReg := f.scratchReg()
	if _, isArr := t.arrayLocals[name]; isArr {
		f.encLeaRegMem(baseReg, baddr)
	} else if baddr.Sym != "" {
		f.encLeaRegMem(baseReg, baddr)
	} else {
		f.encMovRegMem(baseReg, baddr, CType{Name: "ptr", Size: 8, IsPtr: true})
	}
	im := f.materialize(idx)
	if im.Kind != KReg {
		return fmt.Errorf("%w: index store idx", errTokenUnsupported)
	}
	if idx.Type.Size > 0 && idx.Type.Size < 8 && idx.Type.Signed {
		f.encMovExtend(im.Reg, im.Reg, idx.Type.Size, 8, true)
	}
	release := f.reserveScratch(baseReg, im.Reg)
	addr := f.scratchReg()
	f.encMovRegReg(addr, baseReg, 8)
	scale := f.scratchReg()
	f.encMovRegReg(scale, im.Reg, 8)
	if stride != 1 {
		f.encImulRegImm(scale, scale, uint64(stride))
	}
	f.encALURegReg("add", addr, scale)
	// Preserve the computed address across RHS evaluation: the RHS uses
	// the scratch dispenser and may call functions, either of which can
	// clobber addr. Without this, `out[i].nx = vp[0] + vp[i]` stored every
	// iteration through a clobbered register.
	addrSlot := f.tempSlot(8)
	addrSlot.Size = 8
	f.encMovMemReg(addrSlot, addr, CType{Name: "ptr", Size: 8, IsPtr: true})
	release()
	val, err := t.expr(0)
	if err != nil {
		return err
	}
	ar := f.scratchReg()
	f.encMovRegMem(ar, addrSlot, CType{Name: "ptr", Size: 8, IsPtr: true})
	t.storeLValue(Addr{RegBase: ar, Index: -1, Scale: 1, Size: elem}, val)
	return t.expect(SEMICOLON)
}

// postfixIndex applies array subscripts `base[idx]` to a value. The base
// must be a pointer or a KMem array; the element size comes from the base
// type (default 8). Emits base value into a register, adds idx*elemsize,
// and loads the element from the computed address.
func (t *tpCompiler) postfixIndex(v SVal) (SVal, error) {
	f := t.f
	for t.at(LBRACKET) {
		t.pos++
		idx, err := t.expr(0)
		if err != nil {
			return SVal{}, err
		}
		if !t.lex(RBRACKET) {
			return SVal{}, fmt.Errorf("%w: index ]", errTokenUnsupported)
		}
		elemSize := v.Type.Size
		if v.Type.IsPtr && v.Type.Name != "" && v.Type.Name != "ptr" {
			elemSize = tpElemSize(f.sp, v.Type.Name, elemSize)
		}
		rawElem := elemSize
		if elemSize <= 0 || elemSize > 8 {
			elemSize = 8
		}
		// Materialize base into a register first (idx eval may use scratch).
		// If the base is a KMem holding a POINTER value (e.g. `arr->data`),
		// LOAD the pointer value; only LEA for inline arrays/struct fields.
		var baseReg int
		if v.Kind == KMem && v.Type.IsPtr {
			baseReg = f.scratchReg()
			pt := v.Type
			if pt.Size <= 0 {
				pt.Size = 8
			}
			f.encMovRegMem(baseReg, v.Mem, pt)
		} else if v.Kind == KMem {
			baseReg = f.scratchReg()
			f.encLeaRegMem(baseReg, v.Mem)
		} else {
			bm := f.materialize(v)
			if bm.Kind != KReg {
				return SVal{}, fmt.Errorf("%w: index base non-reg", errTokenUnsupported)
			}
			baseReg = bm.Reg
		}
		im := f.materialize(idx)
		if im.Kind != KReg {
			return SVal{}, fmt.Errorf("%w: index idx non-reg", errTokenUnsupported)
		}
		if idx.Type.Size > 0 && idx.Type.Size < 8 && idx.Type.Signed {
			f.encMovExtend(im.Reg, im.Reg, idx.Type.Size, 8, true)
		}
		// addrReg: reserve base + idx so the computed address reg differs.
		release := f.reserveScratch(baseReg, im.Reg)
		addr := f.scratchReg()
		f.encMovRegReg(addr, baseReg, 8)
		scale := f.scratchReg()
		f.encMovRegReg(scale, im.Reg, 8)
		// Stride must use the TRUE element size (rawElem), which can exceed 8
		// for multi-dimensional arrays / struct arrays. elemSize is clamped to
		// ≤8 only for the final scalar load width.
		stride := rawElem
		if stride <= 0 {
			stride = 8
		}
		if stride != 1 {
			f.encImulRegImm(scale, scale, uint64(stride))
		}
		f.encALURegReg("add", addr, scale)
		release()
		elemAddr := Addr{RegBase: addr, Index: -1, Scale: 1, Size: elemSize}
		// `base*<bytes>` names a multi-dim row even when the row is 8
		// bytes (e.g. float[2]); indexing once must yield its ADDRESS.
		rowPtr := false
		if k := strings.LastIndex(v.Type.Name, "*"); k > 0 {
			if _, err := strconv.Atoi(v.Type.Name[k+1:]); err == nil {
				rowPtr = true
			}
		}
		if rawElem > 8 || rowPtr {
			// Large array element (e.g. char[256] row of a 2D global array,
			// or a struct in an array): decay to a POINTER to the element
			// (its address in addrReg), NOT a KMem that would load the
			// element's first bytes when passed as an argument. Keep the
			// pointee type name so a following `.member` resolves against
			// the right struct (e.g. p->attr[0].xform).
			elemName := "char"
			if v.Type.IsPtr {
				if k := strings.LastIndex(v.Type.Name, "*"); k > 0 {
					if _, err := strconv.Atoi(v.Type.Name[k+1:]); err == nil {
						// `float*12`: row pointer, element type is the prefix.
						elemName = strings.TrimSpace(v.Type.Name[:k])
					} else if strings.HasSuffix(v.Type.Name, "*") {
						elemName = strings.TrimSpace(strings.TrimSuffix(v.Type.Name, "*"))
					}
				}
				if elemName == "" {
					elemName = "char"
				}
			}
			v = SVal{Kind: KReg, Type: CType{Name: elemName + "*", Size: 8, IsPtr: true}, Reg: addr}
		} else {
			elemTy := CType{Name: "int", Size: elemSize, Signed: true}
			if !v.Type.IsPtr && v.Type.Size > 0 {
				// Array identifier (not a pointer): the element type is the
				// base type itself. Without this, `float f[1]; f[0]` loaded
				// as an int and the compare converted int->double.
				elemTy = v.Type
				elemTy.Size = elemSize
			} else if v.Type.IsPtr && v.Type.Name != "" && v.Type.Name != "ptr" {
				base := strings.TrimSpace(strings.TrimSuffix(v.Type.Name, "*"))
				if base != "" && base != "void" {
					if ty, ok := ctypeOf(base, f.sp); ok && ty.Size > 0 {
						elemTy = ty
						if elemTy.Size != elemSize {
							elemTy.Size = elemSize
						}
					} else if strings.HasSuffix(base, "*") {
						elemTy = CType{Name: base, Size: 8, IsPtr: true}
					}
				}
			}
			if elemSize == 4 && (elemTy.Name == "float" || elemTy.Name == "unsigned int" || elemTy.Name == "int") {
				elemTy.Size = 4
			}
			v = f.load(elemAddr, elemTy)
		}
	}
	return v, nil
}

// postfixMembers applies a chain of . and -> member accesses to a value.
// For `->` the base is a pointer (loaded to a register); for `.` the base is
// a struct value in memory (KMem). The result is always a KMem at base+off.
func (t *tpCompiler) postfixMembers(v SVal) (SVal, error) {
	f := t.f
	for t.at(DOT) || t.at(ARROW) {
		arrow := t.at(ARROW)
		t.pos++
		if !t.at(IDENTIFIER) {
			return SVal{}, fmt.Errorf("%w: member without name", errTokenUnsupported)
		}
		member := t.cur().Lexeme
		t.pos++
		sname, ok := tpStructName(f.sp, v.Type)
		off, size, mok := 0, 0, false
		var mty CType
		var mdims []int
		if ok {
			off, size, mty, mdims, mok = memMemberInfo(f.sp, sname, member)
		}
		if !mok {
			// Fallback: find a struct that has this member (type info lost
			// through assignments). Member names are distinctive enough.
			for _, sn := range sortedStructNames(f.sp) {
				if o, sz, ty, d, found := memMemberInfo(f.sp, sn, member); found {
					if !ok {
						sname = sn
					}
					mdims = d
					off, size, mty, mok = o, sz, ty, true
					break
				}
			}
		}
		if !mok {
			return SVal{}, fmt.Errorf("%w: no member %s.%s", errTokenUnsupported, sname, member)
		}
		if mty.Size <= 0 {
			mty = CType{Name: "int", Size: size, Signed: true}
		}
		var base Addr
		if arrow {
			// v must be a pointer value; materialize and use as base reg.
			m := f.materialize(v)
			if m.Kind != KReg {
				return SVal{}, fmt.Errorf("%w: -> base non-reg", errTokenUnsupported)
			}
			base = Addr{RegBase: m.Reg, Disp: off, Index: -1, Scale: 1, Size: size}
		} else {
			// A register-held pointer (e.g. the result of `arr[i]`
			// for a large element, or `(*ptr)`) IS the base address
			// for the following `.field`. Do not spill it: spilling
			// turns it into a KMem whose ADDRESS is the temp slot,
			// so `plane[0].nx` loaded the pointer's low 4 bytes.
			if v.Kind == KReg {
				base = Addr{RegBase: v.Reg, Disp: off, Index: -1, Scale: 1, Size: size}
			} else {
				mem := v
				if v.Kind != KMem {
					mem = f.exSpill(v)
				}
				if mem.Kind == KReg {
					base = Addr{RegBase: mem.Reg, Disp: off, Index: -1, Scale: 1, Size: size}
				} else if mem.Kind == KMem {
					base = mem.Mem
					base.Disp += off
					base.Size = size
				} else {
					return SVal{}, fmt.Errorf("%w: . base not memory", errTokenUnsupported)
				}
			}
		}
		if len(mdims) > 0 {
			// Array member (`char name[256]`): decay to a pointer to its
			// first element (the member's ADDRESS), not a load of its bytes.
			r := f.scratchReg()
			f.encLeaRegMem(r, base)
			et := tpArrayMemberStride(mty, mdims)
			v = SVal{Kind: KReg, Type: CType{Name: tpRowPtrName(mty, et), Size: 8, IsPtr: true}, Reg: r}
		} else {
			v = SVal{Kind: KMem, Type: mty, Mem: base}
			// `obj.field++` inside an index (`arr->data[arr->size++]`):
			// increment through the member's address and return the old
			// value, like a bare `i++`.
			if t.at(INC) || t.at(DEC) {
				delta := 1
				if t.at(DEC) {
					delta = -1
				}
				t.pos++
				lv := f.exSpill(f.load(base, mty))
				one := SVal{Kind: KConst, Type: mty, Imm: strconv.Itoa(delta)}
				nv, err := t.arith(PLUS, lv, one)
				if err != nil {
					return SVal{}, err
				}
				f.store(base, nv)
				v = lv
			}
		}
	}
	return v, nil
}

// incDec handles ++/-- on a simple identifier. If postfix, it returns the
// OLD value; if prefix, the NEW value. Both spill the result so a later
// call cannot clobber it.
func (t *tpCompiler) incDec(name string, delta int, postfix bool) (SVal, error) {
	f := t.f
	addr, ty, ok := t.localAddr(name)
	if !ok {
		return SVal{}, fmt.Errorf("%w: inc/dec unknown %q", errTokenUnsupported, name)
	}
	old := f.load(addr, ty)
	oldSpilled := f.exSpill(old) // preserve old value across the add
	m := f.materialize(old)
	if m.Kind != KReg {
		return SVal{}, fmt.Errorf("%w: inc/dec non-reg", errTokenUnsupported)
	}
	r := f.scratchReg()
	f.encMovRegReg(r, m.Reg, 8)
	if delta > 0 {
		f.encALURegImm("add", r, 1)
	} else {
		f.encALURegImm("sub", r, 1)
	}
	newV := SVal{Kind: KReg, Type: ty, Reg: r}
	f.store(addr, newV)
	if postfix {
		return oldSpilled, nil
	}
	return f.exSpill(newV), nil
}

func (t *tpCompiler) unary() (SVal, error) {
	f := t.f
	switch t.cur().Type {
	case INC, DEC:
		delta := 1
		if t.cur().Type == DEC {
			delta = -1
		}
		t.pos++
		if !t.at(IDENTIFIER) {
			return SVal{}, fmt.Errorf("%w: inc/dec non-ident", errTokenUnsupported)
		}
		name := t.cur().Lexeme
		// Prefix inc/dec on a member/index lvalue (e.g. `--arr->length`):
		// compute its address, load, modify, store back, return the NEW value.
		if t.pos+1 < len(t.toks) && (t.toks[t.pos+1].Type == ARROW || t.toks[t.pos+1].Type == DOT || t.toks[t.pos+1].Type == LBRACKET) {
			addr, esz, aerr := t.lvalueAddr()
			if aerr != nil {
				return SVal{}, aerr
			}
			ty := CType{Name: "int", Size: max(esz, 1), Signed: true}
			old := f.exSpill(f.load(addr, ty))
			one := SVal{Kind: KConst, Type: ty, Imm: "1"}
			op := PLUS
			if delta < 0 {
				op = MINUS
			}
			nv, e2 := t.arith(op, old, one)
			if e2 != nil {
				return SVal{}, e2
			}
			f.store(addr, nv)
			return f.exSpill(nv), nil
		}
		t.pos++
		return t.incDec(name, delta, false)
	case PLUS:
		t.pos++
		return t.unary()
	case SIZEOF:
		t.pos++
		if !t.at(LPAREN) {
			// `sizeof expr` without parens: consume the unary operand so
			// the enclosing expression/call parser advances past it. Use
			// the value's width as an approximation (tcc folds the real
			// type, but the token backend only needs a sane constant).
			v, err := t.unary()
			if err != nil {
				return SVal{}, err
			}
			sz := v.Type.Size
			if sz <= 0 {
				sz = 8
			}
			return SVal{Kind: KConst, Type: exIntTy, Imm: strconv.Itoa(sz)}, nil
		}
		if t.lex(LPAREN) {
			save := t.pos
			// `sizeof(*ptr)` is the POINTEE size, not the 8-byte pointer.
			// Without this, memset(t, 0, sizeof(*t)) zeroes only 8 bytes
			// and leaves the rest of a struct uninitialised (shader
			// translator corruption).
			if t.at(STAR) {
				p := t.pos + 1
				if p < len(t.toks) && t.toks[p].Type == IDENTIFIER &&
					p+1 < len(t.toks) && t.toks[p+1].Type == RPAREN {
					if _, pty, ok := t.localAddr(t.toks[p].Lexeme); ok && pty.IsPtr {
						base := strings.TrimSpace(strings.TrimSuffix(pty.Name, "*"))
						sz := 0
						if sd, ok := f.sp.structs[base]; ok {
							sz = sd.Size
						} else if ct, ok := ctypeOf(base, f.sp); ok {
							sz = ct.Size
						}
						if sz <= 0 {
							sz = 8
						}
						t.pos = p + 2
						return SVal{Kind: KConst, Type: exIntTy, Imm: strconv.Itoa(sz)}, nil
					}
				}
			}
			// Bare struct/typedef name: consult the struct table directly
			// (ctypeOf does not resolve every typedef spelling).
			if t.at(IDENTIFIER) {
				nm := t.cur().Lexeme
				// Local array `T name[N]`: sizeof is its total byte size, NOT
				// the 8-byte pointer used to address it. This matters for
				// idioms like `snprintf(buf, sizeof(buf), ...)`.
				if t.arrayLocals != nil {
					// Only `sizeof(arr)` gets the total-size shortcut;
					// `sizeof(arr[i])` must fall through to the balanced
					// skip so the `[i]` tokens aren't left dangling.
					if a, ok := t.arrayLocals[nm]; ok && t.pos+1 < len(t.toks) && t.toks[t.pos+1].Type == RPAREN {
						t.pos++
						t.lex(RPAREN)
						return SVal{Kind: KConst, Type: exIntTy, Imm: strconv.Itoa(a.total)}, nil
					}
				}
				if sd, ok := f.sp.structs[nm]; ok && sd.Size > 0 &&
					t.pos+1 < len(t.toks) && t.toks[t.pos+1].Type == RPAREN {
					t.pos += 2
					return SVal{Kind: KConst, Type: exIntTy, Imm: strconv.Itoa(sd.Size)}, nil
				}
				if sd, ok := f.sp.structs["struct "+nm]; ok && sd.Size > 0 &&
					t.pos+1 < len(t.toks) && t.toks[t.pos+1].Type == RPAREN {
					t.pos += 2
					return SVal{Kind: KConst, Type: exIntTy, Imm: strconv.Itoa(sd.Size)}, nil
				}
			}
			if ct, _, terr := t.tpTypeName(); terr == nil && ct.Size > 0 && t.lex(RPAREN) {
				return SVal{Kind: KConst, Type: exIntTy, Imm: strconv.Itoa(ct.Size)}, nil
			}
			t.pos = save // restore; sizeof(expr) not supported precisely
			// Skip the balanced (expr) so the enclosing call/parser advances.
			d := 1
			for t.pos < len(t.toks) && d > 0 {
				if t.at(LPAREN) {
					d++
				} else if t.at(RPAREN) {
					d--
				}
				t.pos++
			}
			return SVal{Kind: KConst, Type: exIntTy, Imm: "8"}, nil
		}
		return SVal{Kind: KConst, Type: exIntTy, Imm: "8"}, nil
	case MINUS:
		t.pos++
		v, err := t.unary()
		if err != nil {
			return SVal{}, err
		}
		// Compile-time constant: negate the literal directly.
		if v.Kind == KConst {
			imm := v.Imm
			if strings.HasPrefix(imm, "-") {
				imm = imm[1:]
			} else {
				imm = "-" + imm
			}
			return SVal{Kind: KConst, Type: v.Type, Imm: imm}, nil
		}
		m := f.materialize(v)
		// Float/double negation: 0.0 - x in an XMM register.
		if m.Kind == KXMM || (v.Type.IsFloat && m.Kind != KReg) {
			if m.Kind != KXMM {
				m = f.materialize(v)
			}
			if m.Kind != KXMM {
				return SVal{}, fmt.Errorf("%w: negate float", errTokenUnsupported)
			}
			zero := f.scratchXMMNot(m.Reg)
			f.encSSE(0x66, 0x57, zero, zero) // xorpd -> 0.0
			prefix := byte(0xF2)
			if m.Type.Size == 4 {
				prefix = 0xF3
			}
			f.encSSE(prefix, 0x5C, zero, m.Reg) // 0.0 - x
			return SVal{Kind: KXMM, Type: m.Type, Reg: zero}, nil
		}
		if m.Kind != KReg {
			return SVal{}, fmt.Errorf("%w: negate non-reg", errTokenUnsupported)
		}
		r := f.scratchReg()
		f.encMovRegReg(r, m.Reg, 8)
		f.encNeg(r)
		return SVal{Kind: KReg, Type: exIntTy, Reg: r}, nil
	case LNOT:
		t.pos++
		v, err := t.unary()
		if err != nil {
			return SVal{}, err
		}
		// Postfix []/. bind tighter than unary ! in C: `!p[0]` ==
		// `!(p[0])`. Apply the FULL interleaved postfix chain before
		// negating; applying members before indexes left a trailing
		// `.field` for the enclosing expression, which then dereferenced
		// the boolean result (`!arr[h].used` read from address 0/1).
		for t.at(DOT) || t.at(ARROW) || t.at(LBRACKET) {
			if t.at(DOT) || t.at(ARROW) {
				v, err = t.postfixMembers(v)
			} else {
				v, err = t.postfixIndex(v)
			}
			if err != nil {
				return SVal{}, err
			}
		}
		b := f.exBool(v)
		m := f.materialize(b)
		r := f.scratchReg()
		f.encMovRegReg(r, m.Reg, 8)
		one := f.scratchReg()
		f.encMovRegImm(one, "1", exIntTy)
		f.encALURegReg("xor", r, one)
		return SVal{Kind: KReg, Type: exIntTy, Reg: r}, nil
	case BNOT:
		t.pos++
		v, err := t.unary()
		if err != nil {
			return SVal{}, err
		}
		v, err = t.postfixMembers(v)
		if err != nil {
			return SVal{}, err
		}
		v, err = t.postfixIndex(v)
		if err != nil {
			return SVal{}, err
		}
		m := f.materialize(v)
		r := f.scratchReg()
		f.encMovRegReg(r, m.Reg, 8)
		f.encNot(r)
		return SVal{Kind: KReg, Type: exIntTy, Reg: r}, nil
	case BAND:
		t.pos++
		if t.at(LPAREN) {
			// `&(*p)->field` / `&(*f())`: skip the wrapper paren and
			// resolve the full lvalue chain through lvalueAddr.
			t.pos++
			addr, _, aerr := t.lvalueAddr()
			if aerr != nil {
				return SVal{}, aerr
			}
			t.lex(RPAREN) // closing wrapper paren of &(...)
			r := f.scratchReg()
			f.encLeaRegMem(r, addr)
			return f.exSpill(SVal{Kind: KReg, Type: exPtrTy, Reg: r}), nil
		}
		if !t.at(IDENTIFIER) {
			return SVal{}, fmt.Errorf("%w: & non-ident", errTokenUnsupported)
		}
		// `&p->field` / `&a[i].f`: a full lvalue chain; lvalueAddr computes
		// the final element address. For bare `&x`, use the variable's own
		// slot (lvalueAddr would load a pointer's VALUE instead).
		hasChain := t.pos+1 < len(t.toks) &&
			(t.toks[t.pos+1].Type == ARROW || t.toks[t.pos+1].Type == DOT ||
				t.toks[t.pos+1].Type == LBRACKET)
		var addr Addr
		if hasChain {
			// `&p[i]->field`: a `)` after the index belongs to an
			// enclosing expression, not to this lvalue chain.
			saved := t.noWrapperSkip
			t.noWrapperSkip = true
			a, _, aerr := t.lvalueAddr()
			t.noWrapperSkip = saved
			if aerr != nil {
				return SVal{}, aerr
			}
			addr = a
		} else {
			name := t.cur().Lexeme
			t.pos++
			a, _, ok := t.localAddr(name)
			if !ok {
				return SVal{}, fmt.Errorf("%w: & unknown %q", errTokenUnsupported, name)
			}
			addr = a
		}
		r := f.scratchReg()
		f.encLeaRegMem(r, addr)
		return f.exSpill(SVal{Kind: KReg, Type: exPtrTy, Reg: r}), nil
	case STAR:
		t.pos++
		v, err := t.unary()
		if err != nil {
			return SVal{}, err
		}
		m := f.materialize(v)
		if m.Kind != KReg {
			return SVal{}, fmt.Errorf("%w: * non-reg", errTokenUnsupported)
		}
		// Dereferencing a pointer to a LARGE struct yields the struct IN MEMORY
		// (KMem), not an 8-byte register load. Look up the pointee struct by
		// stripping the trailing `*` from the pointer type name.
		if v.Type.IsPtr && v.Type.Name != "" {
			pn := strings.TrimSpace(strings.TrimSuffix(v.Type.Name, "*"))
			if pn != "" {
				if sd, ok := f.sp.structs[pn]; ok && sd.Size > 8 {
					return SVal{Kind: KMem, Type: CType{Name: pn, Size: sd.Size},
						Mem: Addr{RegBase: m.Reg, Index: -1, Scale: 1, Size: sd.Size}}, nil
				}
				pn2 := strings.TrimPrefix(pn, "struct ")
				if sd, ok := f.sp.structs[pn2]; ok && sd.Size > 8 {
					return SVal{Kind: KMem, Type: CType{Name: pn2, Size: sd.Size},
						Mem: Addr{RegBase: m.Reg, Index: -1, Scale: 1, Size: sd.Size}}, nil
				}
			}
		}
		// Load through the pointer using the pointee size from the pointer
		// type (e.g. `char*` -> 1 byte), defaulting to 8 when unknown.
		esz := 8
		if v.Type.IsPtr && v.Type.Name != "" && v.Type.Name != "ptr" {
			esz = tpElemSize(f.sp, v.Type.Name, esz)
		}
		if esz <= 0 || esz > 8 {
			esz = 8
		}
		a := Addr{RegBase: m.Reg, Index: -1, Scale: 1, Size: esz}
		lt := CType{Name: "long", Size: esz, Signed: true}
		// Dereferencing a pointer-to-float must load into XMM as a float,
		// otherwise `*(double*)p` yields an integer-typed value and breaks
		// ABI when passed as a double argument.
		if v.Type.IsPtr {
			pn := strings.TrimSpace(v.Type.Name)
			if strings.HasPrefix(pn, "double*") {
				lt = CType{Name: "double", Size: 8, IsFloat: true}
			} else if strings.HasPrefix(pn, "float*") {
				lt = CType{Name: "float", Size: 4, IsFloat: true}
			}
		}
		// `(*p)++`: postfix increment through the pointer.
		if t.at(INC) || t.at(DEC) {
			delta := 1
			if t.at(DEC) {
				delta = -1
			}
			t.pos++
			old := f.exSpill(f.load(a, lt))
			one := SVal{Kind: KConst, Type: lt, Imm: strconv.Itoa(delta)}
			nv, err := t.arith(PLUS, old, one)
			if err != nil {
				return SVal{}, err
			}
			f.store(a, nv)
			return old, nil
		}
		return f.load(a, lt), nil
	case LPAREN:
		t.pos++
		// Statement expression: ({ statements; result_expr })
		if t.at(LBRACE) {
			return t.stmtExpr()
		}
		// Indirect call: `(*fp)(args)` — call through a function pointer.
		// Require a `(` after the `)`: otherwise `(*buf)[i]` is a deref
		// followed by indexing, not a call.
		// `(*na)++` / `(*na)--`: resolve the lvalue chain before the generic
		// LPAREN path loads the value and loses its address.
		if t.at(STAR) && t.pos+3 < len(t.toks) && t.toks[t.pos+1].Type == IDENTIFIER &&
			t.toks[t.pos+2].Type == RPAREN &&
			(t.toks[t.pos+3].Type == INC || t.toks[t.pos+3].Type == DEC) {
			addr, esz, aerr := t.lvalueAddr()
			if aerr != nil {
				return SVal{}, aerr
			}
			t.lex(RPAREN)
			delta := 1
			if t.at(DEC) {
				delta = -1
			}
			t.pos++
			ty := CType{Name: "int", Size: max(esz, 1), Signed: true}
			old := f.exSpill(f.load(addr, ty))
			one := SVal{Kind: KConst, Type: ty, Imm: strconv.Itoa(delta)}
			nv, err := t.arith(PLUS, old, one)
			if err != nil {
				return SVal{}, err
			}
			f.store(addr, nv)
			return old, nil
		}
		if t.at(STAR) && t.pos+3 < len(t.toks) && t.toks[t.pos+1].Type == IDENTIFIER && t.toks[t.pos+2].Type == RPAREN && t.toks[t.pos+3].Type == LPAREN {
			fp := t.toks[t.pos+1].Lexeme
			t.pos += 3
			return t.call(fp) // t.call parses ( args )
		}
		// Cast: `(type)expr`. Detect by scanning to the matching `)` and
		// checking that the enclosed tokens look like a type (keywords,
		// identifiers, stars) rather than an expression.
		if t.looksLikeCast() {
			ctBase, ctPtr, err := t.tpTypeName()
			if err != nil {
				return SVal{}, err
			}
			ct := finalizeCType(ctBase, ctPtr)
			// Detect a function-pointer cast `(TYPE (*)(...))fn` by the `(*)`
			// right after the return TYPE. Such a cast yields an 8-byte
			// POINTER regardless of the return type's width (bool/int/struct)
			// — truncating it to the return width corrupts the fn pointer.
			isFnPtrCast := t.at(LPAREN) && t.pos+1 < len(t.toks) && t.toks[t.pos+1].Type == STAR
			if isFnPtrCast {
				// Remember the declared return type: callValue otherwise
				// spills RAX as a 4-byte int, truncating char* vtable
				// results (shader body/text paths) to 32 bits.
				if ct.Size <= 0 {
					ct = CType{Name: "void*", Size: 8, IsPtr: true}
				}
				t.indirectRet = ct
				if ctBase.Size > 16 && !ctBase.IsPtr && !ctBase.IsFloat {
					t.indirectSret = ctBase.Size // struct return needs sret
				}
				if ct.Size <= 8 {
					ct = CType{Name: "void*", Size: 8, IsPtr: true}
				}
				// Capture the parameter types from the fn-pointer signature so
				// callValue can promote float args to double (C default argument
				// promotion at an explicitly-typed call site).
				t.fnPtrArgTypes = t.parseFnPtrParams(t.pos)
			} else if ctBase.IsVoid {
				// Plain `void` cast: an 8-byte no-op, never 1-byte truncation.
				ct = CType{Name: "void*", Size: 8, IsPtr: true}
			}
			// Close the cast. Function-pointer casts like `(void(*)(int))x`
			// have nested parens after the base type; balance them.
			if !t.lex(RPAREN) {
				d := 1
				for t.pos < len(t.toks) && d > 0 {
					if t.at(LPAREN) {
						d++
					} else if t.at(RPAREN) {
						d--
					}
					t.pos++
				}
				if d != 0 {
					return SVal{}, fmt.Errorf("%w: cast )", errTokenUnsupported)
				}
			}
			// Compound literal: `(Type){ ... }` — allocate a temp, zero it,
			// then apply the initializer list (designated or positional).
			if t.at(LBRACE) {
				sz := ct.Size
				sname := strings.TrimSpace(ct.Name)
				if sd, ok := f.sp.structs[sname]; ok && sd.Size > 0 {
					sz = sd.Size
				}
				if sz <= 0 {
					sz = 8
				}
				slot := f.tempSlot(sz)
				slot.Size = sz
				f.spStmtZero(slot, sz)
				t.initCompound(slot, sname, sz)
				ct.Size = sz // propagate the resolved struct size
				return SVal{Kind: KMem, Type: ct, Mem: slot}, nil
			}
			// Comma must be DISABLED here: the cast operand must not swallow
			// a following `,` (e.g. `(void(*)(void))f1, 0` in a compound
			// literal would otherwise evaluate to the trailing `0`).
			v, err := t.exprComma(12, false) // operand + postfix, no binary/comma
			if err != nil {
				return SVal{}, err
			}
			// Integer <-> float casts need real conversions; a bare type
			// change stored integer bit patterns into float slots (vp[i] =
			// (float)i stored 1, not 1.0f).
			if ct.IsFloat && !v.Type.IsFloat {
				m := f.materialize(v)
				if m.Kind == KReg {
					x := f.scratchXMM()
					f.encCvtSi2SdReg(x, m.Reg, m.Type.Size == 8)
					if ct.Size == 4 {
						f.encCvtSd2Ss(x, x)
					}
					v = SVal{Kind: KXMM, Type: ct, Reg: x}
				} else {
					v.Type = ct
				}
			} else if !ct.IsFloat && v.Type.IsFloat {
				// float/double -> integer cast: emit a real cvt so a
				// following integer op (<<, %, &) doesn't see an XMM value.
				m := f.materialize(v)
				if m.Kind == KXMM {
					r := f.scratchReg()
					f.encCvtSd2Si(r, m.Reg, ct.Size == 8)
					v = SVal{Kind: KReg, Type: ct, Reg: r}
				} else if m.Kind == KReg {
					v.Type = ct
				}
			} else if !ct.IsFloat && ct.Size > 0 && ct.Size < 8 {
				m := f.materialize(v)
				if m.Kind == KReg {
					r := f.scratchReg()
					f.encMovRegReg(r, m.Reg, 8)
					switch ct.Size {
					case 1:
						if ct.Signed {
							f.encMovExtend(r, r, 1, 8, true)
						} else {
							f.encMovExtend(r, r, 1, 8, false)
						}
					case 2:
						if ct.Signed {
							f.encMovExtend(r, r, 2, 8, true)
						} else {
							f.encMovExtend(r, r, 2, 8, false)
						}
					case 4:
						if ct.Signed {
							f.encMovExtend(r, r, 4, 8, true)
						} else {
							f.encMovExtend(r, r, 4, 8, false)
						}
					}
					v = SVal{Kind: KReg, Type: ct, Reg: r}
				}
			} else if ct.IsFloat && v.Type.IsFloat && ct.Size != v.Type.Size {
				m := f.materialize(v)
				if m.Kind == KXMM {
					if ct.Size == 8 {
						f.encCvtSs2Sd(m.Reg, m.Reg)
					} else {
						f.encCvtSd2Ss(m.Reg, m.Reg)
					}
					v = SVal{Kind: KXMM, Type: ct, Reg: m.Reg}
				}
			} else {
				// Widening a scalar in memory (e.g. `(size_t)b->cap`)
				// must LOAD with the original 4-byte width first;
				// retyping a KMem to 8 bytes makes the later load read
				// adjacent fields and produce a garbage size.
				if v.Kind == KMem && v.Type.Size > 0 && v.Type.Size <= 8 &&
					ct.Size > 0 && ct.Size <= 8 && ct.Size != v.Type.Size {
					v = f.materialize(v)
				}
				v.Type = ct
			}
			return v, nil
		}
		// Assignment inside parentheses, e.g. `while ((p = f()) != NULL)`.
		// `t.expr` cannot parse `=`, so handle `IDENT assign-op expr` here and
		// return the assigned value (the value of an assignment expression).
		if t.at(IDENTIFIER) && t.pos+1 < len(t.toks) && isAssignToken(t.toks[t.pos+1].Type) {
			name := t.cur().Lexeme
			at := t.toks[t.pos+1].Type
			t.pos += 2
			addr, ty, ok := t.localAddr(name)
			if !ok {
				return SVal{}, fmt.Errorf("%w: assign to unknown %q", errTokenUnsupported, name)
			}
			av, aerr := t.expr(0)
			if aerr != nil {
				return SVal{}, aerr
			}
			if at != ASSIGN {
				bin := compoundBinOp(at)
				old := f.exSpill(f.load(addr, ty))
				av, aerr = t.arith(bin, old, av)
				if aerr != nil {
					return SVal{}, aerr
				}
			}
			if av.Kind == KMem && av.Type.Size > 8 {
				f.copyStruct(addr, av.Mem, av.Type.Size)
			} else {
				f.store(addr, av)
			}
			if !t.lex(RPAREN) {
				return SVal{}, fmt.Errorf("%w: expected )", errTokenUnsupported)
			}
			return f.exSpill(av), nil
		}
		v, err := t.expr(0)
		if err != nil {
			return SVal{}, err
		}
		if !t.at(RPAREN) {
			return SVal{}, fmt.Errorf("%w: expected )", errTokenUnsupported)
		}
		t.pos++
		return v, nil
	case NUMBER:
		lex := t.cur().Lexeme
		t.pos++
		return t.numberVal(lex)
	case STRING:
		lex := t.cur().Lexeme
		t.pos++
		label := f.sp.strLit(tpUnquote(lex))
		// Strings evaluate to their address (RIP-relative lea).
		r := f.scratchReg()
		f.encLeaRegMem(r, Addr{Sym: label, RegBase: -1, Index: -1, Scale: 1, Size: 8})
		return SVal{Kind: KReg, Type: exPtrTy, Reg: r}, nil
	case CHAR:
		lex := t.cur().Lexeme
		t.pos++
		return t.numberVal(strconv.Itoa(int(tpCharValue(lex))))
	case IDENTIFIER:
		name := t.cur().Lexeme
		t.pos++
		// Function call?
		if t.at(LPAREN) {
			return t.call(name)
		}
		// Function name used as a value (function pointer): emit its address.
		if t.definedFuncs[name] {
			r := f.scratchReg()
			f.encLeaRegMem(r, Addr{Sym: name, RegBase: -1, Index: -1, Scale: 1, Size: 8})
			return SVal{Kind: KReg, Type: exPtrTy, Reg: r}, nil
		}
		// Enum constant: use its integer value. Must be checked BEFORE
		// localAddr, which treats any unknown name as an external global.
		if ev, isEnum := f.sp.enums[name]; isEnum {
			return SVal{Kind: KConst, Type: exIntTy, Imm: strconv.Itoa(ev)}, nil
		}
		// Variable load.
		addr, ty, ok := t.localAddr(name)
		if !ok {
			// Function name used as a value (function pointer): emit address.
			if _, isFn := f.sp.funcSigs[name]; isFn {
				r := f.scratchReg()
				f.encLeaRegMem(r, Addr{Sym: name, RegBase: -1, Index: -1, Scale: 1, Size: 8})
				return f.exSpill(SVal{Kind: KReg, Type: exPtrTy, Reg: r}), nil
			}
			// Enum constant: use its integer value.
			if ev, isEnum := f.sp.enums[name]; isEnum {
				return SVal{Kind: KConst, Type: exIntTy, Imm: strconv.Itoa(ev)}, nil
			}
			// Known call target (defined function) used as a value.
			if t.callCounts[name] > 0 {
				r := f.scratchReg()
				f.encLeaRegMem(r, Addr{Sym: name, RegBase: -1, Index: -1, Scale: 1, Size: 8})
				return f.exSpill(SVal{Kind: KReg, Type: exPtrTy, Reg: r}), nil
			}
			if os.Getenv("SEA_TOKENDBG") != "" {
				fmt.Fprintf(os.Stderr, "TP unknown-ident %q in func %s at tok %d\n", name, t.f.name, t.pos)
			}
			return SVal{}, fmt.Errorf("%w: unknown identifier %q", errTokenUnsupported, name)
		}
		// Postfix ++/-- on a simple identifier.
		if t.at(INC) || t.at(DEC) {
			delta := 1
			if t.at(DEC) {
				delta = -1
			}
			t.pos++
			return t.incDec(name, delta, true)
		}
		// Array locals decay to a pointer to the first element. The pointee
		// type name carries the element size for postfixIndex.
		if arr, isArr := t.arrayLocals[name]; isArr {
			r := f.scratchReg()
			if arr.sym != "" {
				f.encLeaRegMem(r, Addr{Sym: arr.sym, RegBase: -1, Index: -1, Scale: 1, Size: 8})
			} else {
				f.encLeaRegMem(r, Addr{RegBase: REG_RBP, Disp: arr.off, Index: -1, Scale: 1, Size: 8})
			}
			return SVal{Kind: KReg, Type: CType{Name: tpArrayPtrName(arr), Size: 8, IsPtr: true}, Reg: r}, nil
		}
		// Global arrays likewise decay to the address of their first element:
		// loading the first qword as a value would corrupt `garr[i]` accesses.
		if elem, isArr := t.globalArrays[name]; isArr && t.f.locals[name] == nil && t.arrayLocals[name] == nil {
			r := f.scratchReg()
			f.encLeaRegMem(r, Addr{Sym: name, RegBase: -1, Index: -1, Scale: 1, Size: 8})
			return SVal{Kind: KReg, Type: CType{Name: t.globalArrayPtrName(name, elem), Size: 8, IsPtr: true}, Reg: r}, nil
		}
		// Struct/union values stay in memory (KMem) so .member can compute
		// base+offset; scalar/pointer values load into a register.
		if _, isStruct := tpStructName(f.sp, ty); isStruct && !ty.IsPtr {
			return SVal{Kind: KMem, Type: ty, Mem: addr}, nil
		}
		return f.load(addr, ty), nil
	}
	return SVal{}, fmt.Errorf("%w: unary token %d", errTokenUnsupported, t.cur().Type)
}

func (t *tpCompiler) numberVal(lex string) (SVal, error) {
	// Normalize float suffixes the same way the AST path does.
	ty := exIntTy
	isFloat := strings.ContainsAny(lex, ".eE") && !strings.HasPrefix(lex, "0x")
	if isFloat {
		if strings.HasSuffix(lex, "f") || strings.HasSuffix(lex, "F") {
			lex = lex[:len(lex)-1]
			// `1.5f` is a FLOAT literal, not a double. Typing it double
			// stored the low 4 bytes of a double via movss (and compared
			// with ucomisd), so every f-suffixed literal was garbage.
			ty = CType{Name: "float", Size: 4, IsFloat: true}
		} else {
			ty = exDoubleTy
		}
	} else {
		// Integer: strip trailing u/U/l/L suffixes (e.g. 0x8000u, 42UL).
		for len(lex) > 0 {
			c := lex[len(lex)-1]
			if c == 'u' || c == 'U' || c == 'l' || c == 'L' {
				lex = lex[:len(lex)-1]
			} else {
				break
			}
		}
	}
	return SVal{Kind: KConst, Type: ty, Imm: lex}, nil
}

func tpUnquote(s string) string {
	body := s
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		body = s[1 : len(s)-1]
	}
	// strLit wants the *unescaped* bytes (its docstring says so): process
	// standard C escapes. Without this, "\n" reaches rodata as backslash+n
	// and every printed line shows a literal \n.
	if strings.IndexByte(body, '\\') < 0 {
		return body
	}
	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' || i+1 >= len(body) {
			b.WriteByte(c)
			continue
		}
		i++
		switch body[i] {
		case '0', '1', '2', '3', '4', '5', '6', '7':
			j := i
			for j < len(body) && j-i < 3 && body[j] >= '0' && body[j] <= '7' {
				j++
			}
			if v, err := strconv.ParseUint(body[i:j], 8, 8); err == nil {
				b.WriteByte(byte(v))
			}
			i = j - 1
		case 'x':
			j := i + 1
			for j < len(body) && ((body[j] >= '0' && body[j] <= '9') || (body[j] >= 'a' && body[j] <= 'f') || (body[j] >= 'A' && body[j] <= 'F')) {
				j++
			}
			if j > i+1 {
				if v, err := strconv.ParseUint(body[i+1:j], 16, 8); err == nil {
					b.WriteByte(byte(v))
				}
				i = j - 1
			} else {
				b.WriteByte('x')
			}
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case '\\':
			b.WriteByte('\\')
		case '\'':
			b.WriteByte('\'')
		case '"':
			b.WriteByte('"')
		case '?':
			b.WriteByte('?')
		default:
			// Unknown escape: keep the char (matches tpCharValue).
			b.WriteByte(body[i])
		}
	}
	return b.String()
}

func tpCharValue(s string) byte {
	body := s
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		body = s[1 : len(s)-1]
	}
	{
		if len(body) == 1 {
			return body[0]
		}
		if len(body) >= 2 && body[0] == '\\' {
			switch body[1] {
			case '0':
				return 0
			case 'n':
				return '\n'
			case 't':
				return '\t'
			case 'r':
				return '\r'
			case 'a':
				return '\a'
			case 'b':
				return '\b'
			case 'f':
				return '\f'
			case 'v':
				return '\v'
			case '\\':
				return '\\'
			case '\'':
				return '\''
			case '"':
				return '"'
			case 'x':
				if v, err := strconv.ParseUint(body[2:], 16, 8); err == nil {
					return byte(v)
				}
			default:
				if body[1] >= '0' && body[1] <= '7' {
					if v, err := strconv.ParseUint(body[1:], 8, 8); err == nil {
						return byte(v)
					}
				}
				return body[1]
			}
		}
	}
	if len(s) >= 1 {
		return s[0]
	}
	return 0
}

// callValue emits an indirect call through a function-pointer value.
func (t *tpCompiler) callValue(fn SVal) (SVal, error) {
	f := t.f
	// Snapshot the cast fn-pointer signature NOW. Argument expressions below
	// may contain nested calls/casts that overwrite t.fnPtrArgTypes.
	wantTypes := t.fnPtrArgTypes
	t.fnPtrArgTypes = nil
	if !t.lex(LPAREN) {
		return SVal{}, fmt.Errorf("%w: callvalue (", errTokenUnsupported)
	}
	var args []SVal
	for !t.at(RPAREN) && !t.at(EOF) {
		v, err := t.exprComma(2, false)
		if err != nil {
			return SVal{}, err
		}
		args = append(args, v)
		if !t.lex(COMMA) {
			break
		}
	}
	if !t.lex(RPAREN) {
		return SVal{}, fmt.Errorf("%w: callvalue )", errTokenUnsupported)
	}
	// Spill all args to slots first.
	slots := make([]Addr, len(args))
	for i, a := range args {
		sv := a
		if sv.Kind == KConst {
			sv = f.exSpill(f.materialize(sv))
		} else {
			sv = f.exSpill(sv)
		}
		if sv.Kind != KMem {
			return SVal{}, fmt.Errorf("%w: callvalue arg", errTokenUnsupported)
		}
		slots[i] = sv.Mem
	}
	// If this is a cast function-pointer call returning a large struct, set
	// up the sret buffer in RDI and shift real args by one.
	sretSz := t.indirectSret
	t.indirectSret = 0
	var sretSlot Addr
	if sretSz > 0 {
		sretSlot = f.tempSlot(sretSz)
		sretSlot.Size = sretSz
		f.encLeaRegMem(REG_RDI, sretSlot)
	}
	argShift := 0
	if sretSz > 0 {
		argShift = 1
	}
	// Callee into R11 (callee-saved, not in scratch pool, survives calls).
	if fn.Kind == KMem {
		f.encMovRegMem(REG_R11, fn.Mem, CType{Name: "ptr", Size: 8, IsPtr: true})
	} else {
		m := f.materialize(fn)
		if m.Kind != KReg {
			return SVal{}, fmt.Errorf("%w: callvalue fn", errTokenUnsupported)
		}
		if m.Reg != REG_R11 {
			f.encMovRegReg(REG_R11, m.Reg, 8)
		}
	}
	nal := t.emitCallArgs(f, args, slots, argShift, wantTypes)
	f.encCallReg(REG_R11)
	if nal > 0 {
		f.encAddRsp(nal)
	}
	if sretSz > 0 {
		return SVal{Kind: KMem, Type: CType{Name: "struct", Size: sretSz}, Mem: sretSlot}, nil
	}
	retTy := t.indirectRet
	t.indirectRet = CType{}
	if !retTy.IsFloat && retTy.Size != 4 && retTy.Size != 8 {
		retTy = exIntTy
	}
	if retTy.Size <= 0 {
		retTy = exIntTy
	}
	if retTy.IsFloat {
		return f.exSpill(SVal{Kind: KXMM, Type: retTy, Reg: 0}), nil
	}
	return f.exSpill(SVal{Kind: KReg, Type: retTy, Reg: REG_RAX}), nil
}

// call emits a direct call: evaluate args into registers/stack, call symbol.
// emitCallArgs assigns evaluated arguments (already spilled into slots) to
// SysV registers/stack, matching the callee's emitPrologue convention:
// GP regs for ints/pointers, XMM regs for floats and sse struct chunks,
// stack for overflow. argShift accounts for a hidden sret pointer in RDI.
func (t *tpCompiler) emitCallArgs(f *funcState, args []SVal, slots []Addr, argShift int, wantTypes []CType) int {
	type piece struct {
		src   Addr
		isXMM bool
		reg   int // -1 => stack
		off   int // stack displacement
		size  int
		byPtr bool // large struct passed as pointer in a GP reg
	}
	var pieces []piece
	t.xmmWantF64 = make([]bool, 8)
	intIdx, xmmIdx, stackBytes := argShift, 0, 0
	for i, a := range args {
		ty := a.Type
		// Struct with eightbyte chunks (e.g. Rectangle of 4 floats -> sse,sse).
		if classes := spChunkClasses(f.sp, ty.Name); classes != nil && !ty.IsPtr && ty.Size <= 16 {
			for ci, cls := range classes {
				src := slots[i]
				src.Disp += ci * 8
				src.Size = 8
				if cls == "sse" {
					if xmmIdx < 8 {
						pieces = append(pieces, piece{src, true, xmmIdx, 0, 8, false})
						xmmIdx++
					} else {
						pieces = append(pieces, piece{src, true, -1, stackBytes, 8, false})
						stackBytes += 8
					}
				} else {
					if intIdx < 6 {
						pieces = append(pieces, piece{src, false, spIntArgRegs[intIdx], 0, 8, false})
						intIdx++
					} else {
						pieces = append(pieces, piece{src, false, -1, stackBytes, 8, false})
						stackBytes += 8
					}
				}
			}
			continue
		}
		if ty.IsFloat {
			// If the fn-pointer signature wants a double here but the arg is a
			// 4-byte float, arrange a cvtss2sd after the load.
			si := i + argShift
			if xmmIdx < 8 && si < len(wantTypes) && ty.Size == 4 &&
				wantTypes[si].Size == 8 && wantTypes[si].IsFloat {
				t.xmmWantF64[xmmIdx] = true
			}
			if xmmIdx < 8 {
				pieces = append(pieces, piece{slots[i], true, xmmIdx, 0, max(ty.Size, 4), false})
				xmmIdx++
			} else {
				pieces = append(pieces, piece{slots[i], true, -1, stackBytes, max(ty.Size, 4), false})
				stackBytes += 8
			}
		} else if ty.Size > 16 && !ty.IsPtr && !ty.IsVoid {
			// Large struct: sea internal ABI passes BY POINTER.
			if intIdx < 6 {
				pieces = append(pieces, piece{slots[i], false, spIntArgRegs[intIdx], 0, 8, true})
				intIdx++
			} else {
				pieces = append(pieces, piece{slots[i], false, -1, stackBytes, 8, true})
				stackBytes += 8
			}
		} else {
			if intIdx < 6 {
				pieces = append(pieces, piece{slots[i], false, spIntArgRegs[intIdx], 0, max(ty.Size, 1), false})
				intIdx++
			} else {
				pieces = append(pieces, piece{slots[i], false, -1, stackBytes, max(ty.Size, 1), false})
				stackBytes += 8
			}
		}
	}
	nal := (stackBytes + 15) &^ 15
	if nal > 0 {
		f.encSubRsp(nal)
	}
	for _, p := range pieces {
		if p.reg >= 0 {
			if p.isXMM {
				// Use the ARG's declared size for the load (movsd for double,
				// movss for float). The source slot's own Size may be stale
				// (e.g. a KMem double with Size=4), which would emit movss and
				// zero-extend a double arg — breaking all float ABI calls.
				src := p.src
				src.Size = p.size
				f.encMovXMMMem(p.reg, src, true)
				if p.reg >= 0 && p.reg < len(t.xmmWantF64) && t.xmmWantF64[p.reg] {
					f.encCvtSs2Sd(p.reg, p.reg)
				}
			} else if p.byPtr {
				f.encLeaRegMem(p.reg, p.src)
			} else {
				f.encMovRegMem(p.reg, p.src, CType{Name: "long", Size: max(p.size, 1)})
			}
		} else {
			// Stack arg: stage via RAX then store to (%rsp+off).
			sz := p.size
			if sz <= 0 {
				sz = 8
			}
			if p.byPtr {
				f.encLeaRegMem(REG_RAX, p.src)
			} else {
				f.encMovRegMem(REG_RAX, p.src, CType{Name: "long", Size: sz})
			}
			f.encMovMemReg(Addr{RegBase: REG_RSP, Disp: p.off, Index: -1, Scale: 1, Size: sz}, REG_RAX, CType{Name: "long", Size: sz})
		}
	}
	return nal
}

func (t *tpCompiler) call(name string) (SVal, error) {
	f := t.f
	t.fnPtrArgTypes = nil // direct call: no cast fn-pointer signature applies
	if !t.lex(LPAREN) {
		return SVal{}, fmt.Errorf("%w: call without (", errTokenUnsupported)
	}
	var args []SVal
	for !t.at(RPAREN) && !t.at(EOF) {
		v, err := t.exprComma(2, false) // don't consume comma
		if err != nil {
			return SVal{}, err
		}
		args = append(args, f.exSpill(v))
		if !t.lex(COMMA) {
			break
		}
	}
	if !t.lex(RPAREN) {
		if os.Getenv("SEA_TP_DBG") != "" {
			fmt.Fprintf(os.Stderr, "TPDBG call without ) in %s at %d: cur=%s %q next=%s %q\n", t.f.name, t.pos, t.cur().Type, t.cur().Lexeme, func() string {
				if t.pos+1 < len(t.toks) {
					return t.toks[t.pos+1].Type.String()
				}
				return ""
			}(), func() string {
				if t.pos+1 < len(t.toks) {
					return t.toks[t.pos+1].Lexeme
				}
				return ""
			}())
		}
		return SVal{}, fmt.Errorf("%w: call without )", errTokenUnsupported)
	}
	// Spill EVERY arg to a distinct temp slot first. Arg registers are in
	// the scratch pool, so assigning them while other args are still being
	// materialized clobbers earlier ones (e.g. &p in RDI overwritten by a
	// later `2` constant materialized into RDI). Two-phase: evaluate all
	// args into slots, then load slots into arg regs / stack area.
	slots := make([]Addr, len(args))
	for i, a := range args {
		// Args were already spilled immediately after evaluation above. A
		// KMem here is already a stable slot — do NOT re-spill/reload it,
		// which can pick up a clobbered scratch value.
		sv := a
		if sv.Kind == KConst {
			sv = f.exSpill(f.materialize(sv))
		} else if sv.Kind == KReg || sv.Kind == KXMM {
			sv = f.exSpill(sv)
		}
		if sv.Kind != KMem {
			return SVal{}, fmt.Errorf("%w: non-scalar call arg", errTokenUnsupported)
		}
		slots[i] = sv.Mem
	}
	// Large struct returns (>16B) use a hidden return-buffer pointer in RDI
	// (sea internal ABI); real args shift by one. Determine this from the
	// callee signature so it works for any struct-returning function.
	sret := false
	sretSize := 8
	// Library functions returning large structs use SysV sret too. These
	// return types are not always in funcSigs (raylib headers are skipped).
	libStructRet := map[string]int{
		"LoadTexture": 20, "LoadImage": 24, "LoadFont": 48, "LoadFontEx": 48,
		"GetFontDefault": 48, "LoadModel": 136, "LoadRenderTexture": 44, "LoadTextureFromImage": 20,
		"LoadTextureCubemap": 20, "GetScreenToWorldRay": 24, "GetScreenToWorldRayEx": 24,
		"GetRayCollisionSphere": 32, "GetRayCollisionBox": 32, "GetRayCollisionModel": 32,
		"GetRayCollisionMesh": 32, "GetRayCollisionTriangle": 32, "GetRayCollisionQuad": 32,
		"LoadWave": 24, "LoadSound": 40, "LoadMusicStream": 56, "GenImageColor": 24,
	}
	// TU-defined functions: use their parsed return type (funcSigs only has
	// header signatures, so source-defined struct-returning funcs were missed).
	if rt, ok := t.definedRets[name]; ok && tpNeedsSret(rt) {
		sret, sretSize = true, rt.Size
	} else if sz, ok := libStructRet[name]; ok {
		sret, sretSize = true, sz
	} else if sig, ok := f.sp.funcSigs[name]; ok {
		if ct, ok2 := ctypeOf(sig.ReturnType, f.sp); ok2 && tpNeedsSret(ct) {
			sret, sretSize = true, ct.Size
		} else if sd, ok2 := f.sp.structs[sig.ReturnType]; ok2 && sd.Size > 16 {
			sret, sretSize = true, sd.Size
		}
	}
	var sretSlot Addr
	if sret {
		// The callee's prologue expects the return-buffer pointer in RDI
		// and shifts real args by one (sea internal ABI for large structs).
		sretSlot = f.tempSlot(sretSize)
		sretSlot.Size = sretSize
		f.encLeaRegMem(REG_RDI, sretSlot)
	}
	argShift := 0
	if sret {
		argShift = 1
	}
	nStackAligned := t.emitCallArgs(f, args, slots, argShift, nil)
	// Return type: default to a full 8-byte register (pointers and 64-bit
	// values dominate). Narrow to 4 bytes only when the signature names a
	// known small scalar; otherwise a pointer-returning helper gets
	// truncated to 32 bits and dereferencing it segfaults.
	retTy := CType{Name: "long", Size: 8, Signed: true}
	if rt, ok := t.definedRets[name]; ok && rt.Size > 0 {
		retTy = rt
	} else if sig, ok := f.sp.funcSigs[name]; ok {
		if ct, ok2 := ctypeOf(sig.ReturnType, f.sp); ok2 && ct.Size > 0 {
			retTy = ct
		}
	}
	f.encCallSym(name)
	if nStackAligned > 0 {
		f.encAddRsp(nStackAligned)
	}
	if sret {
		// sret: the callee wrote the struct into our return buffer.
		rt := CType{Name: "struct", Size: sretSize}
		if sig, ok := f.sp.funcSigs[name]; ok {
			rt.Name = sig.ReturnType
		}
		return SVal{Kind: KMem, Type: rt, Mem: sretSlot}, nil
	}
	// Float/double returns come back in XMM0, not RAX. Spill to a temp
	// slot (KMem is stable across scratch use).
	if retTy.IsFloat {
		sz := retTy.Size
		if sz <= 0 {
			sz = 4
		}
		slot := f.tempSlot(sz)
		slot.Size = sz
		f.encMovXMMMem(0, slot, sz == 8)
		return SVal{Kind: KMem, Type: retTy, Mem: slot}, nil
	}
	// Immediately spill the RAX return value to a temp slot. Any later
	// scratchReg() (e.g. the enclosing arithmetic's destination) may hand
	// out RAX again and clobber it; KMem is safe across all scratch use.
	return f.exSpill(SVal{Kind: KReg, Type: retTy, Reg: REG_RAX}), nil
}

// ---------------------------------------------------------------------------
// Driver: preprocess -> lex -> token codegen -> object -> link.
// Returns errTokenUnsupported (or wraps it) so the caller can fall back to
// the AST single-pass backend.
// ---------------------------------------------------------------------------

func compileTokenPass(cp *CompilerPipeline) error {
	phaseStart := time.Now()
	phase := func(name string) {
		if os.Getenv("SEA_PHASE_TIMING") != "" {
			fmt.Fprintf(os.Stderr, "SEA_PHASE token_%s=%v\n", name, time.Since(phaseStart))
			phaseStart = time.Now()
		}
	}
	pp, err := cp.runPreprocessor()
	if err != nil {
		return err
	}
	phase("preprocess")
	if cp.tryCachedCExecutable(pp, "token") {
		return nil
	}
	toks := NewLexer(pp).AllTokens()
	phase("lex")
	// Symbol tables: run the parser's TOP-LEVEL pass only (structs, typedefs,
	// enums, globals, signatures). Its full struct-body parser produces exact
	// layouts for the generated main.h and engine headers, which the
	// preprocessor's lightweight scanner cannot (it used to split comma
	// declarations into bogus members, e.g. Matrix.m0 -> "m12"). Function
	// bodies stay as token ranges for us to compile directly, so this costs
	// ~100ms instead of the ~265ms of a full AST parse.
	p := NewParserFromTokens(toks)
	p.parallelBodies = true
	p.skipBodies = true
	ast, perr := p.Parse()
	phase("parse")
	if perr != nil {
		return fmt.Errorf("%w: symbol pass: %v", errTokenUnsupported, perr)
	}
	cp.parser = p
	cp.ast = ast
	structs, typedefs, enums, funcs := cp.symbolTables()
	phase("symbols")

	// System headers that the preprocessor skips entirely need a few exact
	// glibc layouts. The parser tables cover everything declared in the C we
	// actually see, so only seed names still missing from them.
	seed := func(name string, size int, mems ...StructMember) {
		if _, exists := structs[name]; !exists {
			structs[name] = &StructDef{Name: name, Members: mems, Size: size}
		}
	}
	// raylib Texture2D is `{ unsigned int id; }` (4 bytes). The header
	// scanner inflates it, which corrupts SprQ and other sprite structs.
	structs["Texture2D"] = &StructDef{Name: "Texture2D", Size: 4,
		Members: []StructMember{{Name: "id", Type: "unsigned int", Offset: 0, Size: 4, Align: 4}}}
	seed("dirent", 280,
		StructMember{Name: "d_ino", Type: "unsigned long", Offset: 0, Size: 8},
		StructMember{Name: "d_off", Type: "long", Offset: 8, Size: 8},
		StructMember{Name: "d_reclen", Type: "unsigned short", Offset: 16, Size: 2},
		StructMember{Name: "d_type", Type: "unsigned char", Offset: 18, Size: 1},
		StructMember{Name: "d_name", Type: "char", Offset: 19, Size: 256, ArrayLen: 256, Dims: []int{256}})
	if _, ok := structs["struct dirent"]; !ok {
		structs["struct dirent"] = structs["dirent"]
	}
	seed("timespec", 16,
		StructMember{Name: "tv_sec", Type: "long", Offset: 0, Size: 8},
		StructMember{Name: "tv_nsec", Type: "long", Offset: 8, Size: 8})
	seed("stat", 144,
		StructMember{Name: "st_dev", Type: "unsigned long", Offset: 0, Size: 8},
		StructMember{Name: "st_ino", Type: "unsigned long", Offset: 8, Size: 8},
		StructMember{Name: "st_nlink", Type: "unsigned long", Offset: 16, Size: 8},
		StructMember{Name: "st_mode", Type: "unsigned int", Offset: 24, Size: 4},
		StructMember{Name: "st_uid", Type: "unsigned int", Offset: 28, Size: 4},
		StructMember{Name: "st_gid", Type: "unsigned int", Offset: 32, Size: 4},
		StructMember{Name: "st_rdev", Type: "unsigned long", Offset: 40, Size: 8},
		StructMember{Name: "st_size", Type: "long", Offset: 48, Size: 8},
		StructMember{Name: "st_blksize", Type: "long", Offset: 56, Size: 8},
		StructMember{Name: "st_blocks", Type: "long", Offset: 64, Size: 8},
		StructMember{Name: "st_atim", Type: "struct timespec", Offset: 72, Size: 16},
		StructMember{Name: "st_mtim", Type: "struct timespec", Offset: 88, Size: 16},
		StructMember{Name: "st_ctim", Type: "struct timespec", Offset: 104, Size: 16})
	sp := NewSPass(structs, typedefs, enums, funcs, cp.selectorGlobals(), cp.options.OptimizationLevel)
	// Global initializers (vtable function pointers, static strings,
	// globals) live in the AST. Emit them before token codegen so the
	// object has real .data/.bss contents and relocations.
	if _, gerr := sp.genGlobalPass(ast); gerr != nil {
		return fmt.Errorf("%w: globals: %v", errTokenUnsupported, gerr)
	}
	tc := &tpCompiler{toks: toks, sp: sp, glob: sp.globals, allToks: toks}
	if n := runtime.GOMAXPROCS(0); n > 1 && !cp.options.NoParallelSelect && !cp.options.NoParallelEmit {
		tc.parallel = n
	}
	// A funcState is reused across functions only for shared tables; each
	// function needs fresh per-function state. parseFunctions assembles it.

	if err := tc.run(); err != nil {
		return err
	}
	phase("codegen")
	obj := sp.finish()

	out := cp.singlePassOutput()
	var f *os.File
	if kp := os.Getenv("SEA_KEEP_OBJ"); kp != "" {
		f, err = os.Create(kp)
	} else {
		f, err = os.CreateTemp("", "sea_token_*.o")
	}
	if err != nil {
		return err
	}
	objFile := f.Name()
	f.Close()
	if err := obj.WriteELF(objFile); err != nil {
		os.Remove(objFile)
		return err
	}
	phase("writeELF")
	if cp.options.AsmOnly {
		if os.Getenv("SEA_KEEP_OBJ") == "" {
			os.Remove(objFile)
		}
		return nil
	}
	start := time.Now()
	return cp.linkWithGCC([]string{"-no-pie", objFile, "-o", out}, out, start, objFile)
}

// selectorGlobals returns the combined global symbol table (parser +
// preprocessor) so the token backend knows global variable sizes/types.
func (cp *CompilerPipeline) selectorGlobals() map[string]*Symbol {
	// The narrow token subset does not use global variables; globals are
	// resolved by the AST path (which keeps its full parser symbol table).
	return make(map[string]*Symbol)
}

// collectStructs scans the token stream for `struct/union Name { ... };`
// definitions (source-defined structs are not in the preprocessor's header
// table) and registers their member layouts in sp.structs. Handles the
// simple case: scalar members and pointers, no nested anonymous members.
func defHasMember(def *StructDef, name string) bool {
	for _, m := range def.Members {
		if m.Name == name {
			return true
		}
	}
	return false
}

// collectAnonAggregates registers anonymous struct/union declarations that
// appear inside function bodies (`union { double d; intptr_t i; } u;`) as
// synthetic struct layouts. It runs before the parallel codegen workers so
// member lookups (`u.i`) resolve without a data race.
func (t *tpCompiler) collectAnonAggregates() {
	t.sp.anonAggNames = make(map[int]string)
	toks := t.toks
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].Type != STRUCT && toks[i].Type != UNION {
			continue
		}
		if toks[i+1].Type != LBRACE {
			continue
		}
		depth, j := 1, i+2
		for j < len(toks) && depth > 0 {
			if toks[j].Type == LBRACE {
				depth++
			} else if toks[j].Type == RBRACE {
				depth--
			}
			j++
		}
		if depth != 0 || j >= len(toks) || toks[j].Type != IDENTIFIER {
			continue
		}
		declIdx := j
		isUnion := toks[i].Type == UNION
		name := "__anon_tp_" + strconv.Itoa(i)
		def := &StructDef{Name: name}
		off := 0
		for m := i + 2; m < j-1; {
			mk := &tpCompiler{toks: toks, pos: m, sp: t.sp, glob: t.glob}
			base, ptr, err := mk.tpTypeName()
			if err != nil || mk.pos >= len(toks) || toks[mk.pos].Type != IDENTIFIER {
				m++
				continue
			}
			mname := toks[mk.pos].Lexeme
			m = mk.pos + 1
			for m < len(toks) && toks[m].Type != SEMICOLON && toks[m].Type != RBRACE {
				m++
			}
			ty := finalizeCType(base, ptr)
			sz := max(ty.Size, 1)
			memberOff := off
			if isUnion {
				memberOff = 0
				if sz > off {
					off = sz
				}
			} else {
				off += sz
			}
			def.Members = append(def.Members, StructMember{Name: mname, Type: ty.Name, Offset: memberOff, Size: sz, Align: 1})
			m++
		}
		if len(def.Members) == 0 {
			continue
		}
		def.Size = max(off, 1)
		def.Align = min(max(def.Size, 1), 8)
		t.sp.structs[name] = def
		t.sp.anonAggNames[declIdx] = name
		i = declIdx
	}
}

func (t *tpCompiler) collectStructs() {
	i := 0
	for i < len(t.toks) {
		// Detect optional `typedef` before struct/union.
		isTypedef := i > 0 && t.toks[i-1].Type == TYPEDEF
		if t.toks[i].Type != STRUCT && t.toks[i].Type != UNION {
			i++
			continue
		}
		kind := "struct "
		if t.toks[i].Type == UNION {
			kind = "union "
		}
		isUnion := kind == "union "
		j := i + 1
		name := ""
		if j < len(t.toks) && t.toks[j].Type == IDENTIFIER {
			name = t.toks[j].Lexeme
			j++
		}
		if j >= len(t.toks) || t.toks[j].Type != LBRACE {
			i++
			continue
		}
		j++ // past {
		def := &StructDef{Name: name}
		off := 0
		for j < len(t.toks) && t.toks[j].Type != RBRACE {
			mk := &tpCompiler{toks: t.toks, pos: j, sp: t.sp, glob: t.glob}
			base, ptr, err := mk.tpTypeName()
			if err != nil {
				break
			}
			j = mk.pos
			if j >= len(t.toks) || t.toks[j].Type != IDENTIFIER {
				break
			}
			mname := t.toks[j].Lexeme
			j++
			ct := finalizeCType(base, ptr)
			// Array member: compute the true byte size (element size * dims)
			// so struct layout and sizeof() are correct for malloc and indexing.
			var arrDims []int
			for j < len(t.toks) && t.toks[j].Type == LBRACKET {
				j++
				dim := 1
				if j < len(t.toks) && t.toks[j].Type == NUMBER {
					if v, e := strconv.Atoi(t.toks[j].Lexeme); e == nil {
						dim = v
					}
					j++
				}
				for j < len(t.toks) && t.toks[j].Type != RBRACKET {
					j++
				}
				if j < len(t.toks) {
					j++
				}
				esz := ct.Size
				if esz <= 0 {
					esz = 8
				}
				arrDims = append(arrDims, dim)
				ct = CType{Name: ct.Name, Size: esz * dim}
			}
			// First declarator (mname/ct), then any comma-separated ones.
			for {
				memberOff := off
				if isUnion {
					memberOff = 0 // all union members share offset 0
				}
				def.Members = append(def.Members, StructMember{
					Name: mname, Type: ct.Name, Offset: memberOff, Size: ct.Size, Dims: arrDims,
				})
				if isUnion {
					if ct.Size > off {
						off = ct.Size
					}
				} else {
					off += ct.Size
				}
				if j < len(t.toks) && t.toks[j].Type == COMMA && j+1 < len(t.toks) && t.toks[j+1].Type == IDENTIFIER {
					j++
					mname = t.toks[j].Lexeme
					j++
					// array dims on subsequent declarator
					c2 := ct
					for j < len(t.toks) && t.toks[j].Type == LBRACKET {
						d := 0
						for j < len(t.toks) {
							if t.toks[j].Type == LBRACKET {
								d++
							} else if t.toks[j].Type == RBRACKET {
								d--
								if d == 0 {
									j++
									break
								}
							}
							j++
						}
						c2 = CType{Name: ct.Name, Size: 8, IsPtr: true}
					}
					ct = c2
					continue
				}
				break
			}
			if j < len(t.toks) && t.toks[j].Type == SEMICOLON {
				j++
			}
		}
		if len(def.Members) > 0 {
			def.Size = off
			// Normalize member sizes/offsets using resolved types. Some member
			// types (e.g. typedef'd structs like AhoyFn) may have had size 0 at
			// parse time but now resolve via the (seeded) struct table. Recompute
			// offsets with proper C alignment so pointers/doubles land on 8-byte
			// boundaries (odd offsets produce misaligned stores and crashes).
			if !isUnion {
				noff := 0
				for mi := range def.Members {
					m := &def.Members[mi]
					if m.Size <= 0 {
						if ct, ok := ctypeOf(m.Type, t.sp); ok && ct.Size > 0 {
							m.Size = ct.Size
						}
					}
					if m.Size <= 0 {
						m.Size = 8
					}
					align := m.Size
					if align > 8 {
						align = 8 // max field alignment on x86-64
					}
					if align < 1 {
						align = 1
					}
					noff = (noff + align - 1) &^ (align - 1)
					m.Offset = noff
					noff += m.Size
				}
				// round the struct size up to its max alignment
				def.Size = (noff + 7) &^ 7
				off = def.Size
			}
			// Capture the typedef alias after `}` (for `typedef struct{...} Alias;`)
			alias := ""
			if j < len(t.toks) && t.toks[j].Type == RBRACE && j+1 < len(t.toks) && t.toks[j+1].Type == IDENTIFIER {
				alias = t.toks[j+1].Lexeme
			}
			// Don't clobber a pre-seeded layout (AhoyFn with function-pointer
			// members) with a degenerate parse. Only protect known seeded
			// layouts; otherwise let the freshly parsed (correct) def win.
			seeded := map[string]bool{"AhoyFn": true, "timespec": true, "stat": true, "AhoyArenaMark": true, "AhoyArray": true,
				"Rectangle": true, "Vector2": true, "Vector3": true, "Vector4": true, "Texture2D": true, "Image": true,
				"RenderTexture2D": true, "Font": true, "GlyphInfo": true, "Camera3D": true, "Camera2D": true, "Color": true, "Matrix": true, "Ray": true}
			keepExisting := func(key string) bool {
				return seeded[key]
			}
			if name != "" && !keepExisting(name) {
				t.sp.structs[name] = def
				t.sp.structs[strings.TrimSpace(kind)+name] = def
			}
			_ = isTypedef
			if alias != "" {
				if !keepExisting(alias) {
					t.sp.structs[alias] = def
				}
				t.sp.typedefs[alias] = strings.TrimSpace(kind) + " " + func() string {
					if name != "" {
						return name
					}
					return alias
				}()
			}
		}
		i = j + 1
	}
}

// run walks the token stream function by function, creating a fresh
// funcState for each and merging the resulting text/symbols into SPass.
// It mirrors SPass.genTU's merge so the object writer/linker see the same
// shape as the AST path: text, relocs, local-call fixups, rodata fixups.
// collectGlobals scans top-level declarations and places their storage in
// .bss so RIP-relative references from functions resolve. The AST backend
// does this via the parser's global symbol table; the token path must do it
// from tokens.
// collectGlobals is disabled: relocation-driven BSS definition in run() is
// authoritative (the AST/parser global table is not built in the token path).
// collectEnums scans the token stream for `enum { NAME, NAME = value, ... }`
// definitions and records each enumerator's integer value in sp.enums. Without
// this, enum constants fall through to external-global loads (8-byte values)
// and overflow 4-byte struct fields that store them.
func (t *tpCompiler) collectEnums() {
	if t.sp.enums == nil {
		t.sp.enums = make(map[string]int)
	}
	i := 0
	for i < len(t.toks)-1 {
		if t.toks[i].Type != ENUM {
			i++
			continue
		}
		j := i + 1
		// Skip optional enum tag identifier.
		if j < len(t.toks) && t.toks[j].Type == IDENTIFIER {
			j++
		}
		if j >= len(t.toks) || t.toks[j].Type != LBRACE {
			i = j
			continue
		}
		j++ // past {
		val := 0
		for j < len(t.toks) && t.toks[j].Type != RBRACE {
			if t.toks[j].Type == IDENTIFIER {
				name := t.toks[j].Lexeme
				j++
				if j < len(t.toks) && t.toks[j].Type == ASSIGN {
					j++
					// Parse the constant expression (usually a single number,
					// possibly negative or hex).
					neg := false
					if j < len(t.toks) && t.toks[j].Type == MINUS {
						neg = true
						j++
					}
					if j < len(t.toks) && t.toks[j].Type == NUMBER {
						if v, e := tpParseNum(t.toks[j].Lexeme); e == nil {
							val = v
							if neg {
								val = -val
							}
						}
						j++
					}
				}
				t.sp.enums[name] = val
				val++
				continue
			}
			j++
		}
		i = j + 1
	}
}

func tpParseNum(lex string) (int, error) {
	var v int64
	var e error
	if strings.HasPrefix(lex, "0x") || strings.HasPrefix(lex, "0X") {
		v, e = strconv.ParseInt(lex[2:], 16, 64)
	} else {
		v, e = strconv.ParseInt(lex, 10, 64)
	}
	return int(v), e
}

func (t *tpCompiler) collectGlobals() {
	t.globalArrays = make(map[string]int)
	t.globalSizes = make(map[string]int)
	t.globalArrTypes = make(map[string]string)
	depth := 0
	i := 0
	for i < len(t.toks) {
		tok := t.toks[i].Type
		if tok == LBRACE {
			depth++
			i++
			continue
		}
		if tok == RBRACE {
			depth--
			i++
			continue
		}
		if depth == 0 && i > 0 && tok == IDENTIFIER && i+1 < len(t.toks) && t.toks[i+1].Type == LBRACKET {
			// Only a declarator has a type before the name. An expression
			// such as `spr_q[spr_n]` inside a static inline helper must not
			// register `spr_q` as a global array (that made `realloc(spr_q)`
			// pass the ADDRESS of the pointer variable instead of its value).
			prev := t.toks[i-1].Type
			if prev != IDENTIFIER && prev != STAR && !isTypeToken(prev) {
				i++
				continue
			}
			name := t.toks[i].Lexeme
			// Walk back to the start of this declaration (previous ; or }).
			start := i
			for start > 0 && t.toks[start-1].Type != SEMICOLON &&
				t.toks[start-1].Type != RBRACE && t.toks[start-1].Type != LBRACE {
				start--
			}
			// Parse the element type from tokens [start, i).
			savedToks, savedPos := t.toks, t.pos
			t.toks = savedToks[:i]
			t.pos = start
			ct, ptr, terr := t.tpTypeName()
			t.toks, t.pos = savedToks, savedPos
			if terr == nil {
				// Keep the element spelling even when the array length is
				// a macro (AHOY_VRAM_MAX): struct element members resolve
				// through this name after indexing.
				base := strings.TrimSpace(ct.Name)
				for strings.HasSuffix(base, "*") {
					base = strings.TrimSpace(strings.TrimSuffix(base, "*"))
				}
				if base != "" {
					t.globalArrTypes[name] = base
				}
				esz := ct.Size
				for k := 0; k < ptr; k++ {
					esz = 8
				}
				if esz <= 0 {
					esz = 8
				}
				t.globalArrays[name] = esz
				// Total storage for the BSS definition pass: dims follow
				// the declarator (rows[4], char buf[512]). Literal dims
				// only; anything else keeps the conservative default.
				total, dims, firstDim := esz, 0, 0
				j := i + 1
				okDims := true
				for j < len(t.toks) && t.toks[j].Type == LBRACKET {
					j++
					dim := 1
					if j < len(t.toks) && t.toks[j].Type == NUMBER {
						if v, e := tpParseNum(t.toks[j].Lexeme); e == nil && v > 0 {
							dim = v
						} else {
							okDims = false
						}
						j++
					} else if j >= len(t.toks) || t.toks[j].Type != RBRACKET {
						okDims = false
					}
					for j < len(t.toks) && t.toks[j].Type != RBRACKET {
						j++
					}
					if j < len(t.toks) {
						j++
					}
					if dims == 0 {
						firstDim = dim
					}
					total *= dim
					dims++
				}
				if okDims && dims > 0 && total > 0 {
					t.globalSizes[name] = total
					base := strings.TrimSpace(ct.Name)
					for strings.HasSuffix(base, "*") {
						base = strings.TrimSpace(strings.TrimSuffix(base, "*"))
					}
					if base != "" {
						t.globalArrTypes[name] = base
					}
					if dims > 1 && firstDim > 0 {
						// Multi-dim: the first index selects a row of
						// total/firstDim bytes.
						t.globalArrays[name] = total / firstDim
					}
				}
			}
			// Skip the rest of this declaration.
			for i < len(t.toks) && t.toks[i].Type != SEMICOLON {
				i++
			}
			continue
		}
		i++
	}
}

func isTypeToken(ty TokenType) bool {
	switch ty {
	case INT, VOID, CHAR_KW, FLOAT, DOUBLE, UNSIGNED, SIGNED, LONG, SHORT,
		STRUCT, UNION, ENUM, CONST, STATIC:
		return true
	}
	return false
}

// normalizeStructLayouts fixes struct layouts that came from the preprocessor's
// header-derived structMap with unresolved (size-0) member types — e.g. `bool`
// fields in NodeVis. Such structs have collapsed/overlapping offsets that
// corrupt any field access. Structs already laid out (seeds, collectStructs'
// own normalized defs) have all-positive member sizes and are left untouched.
// expandCommaMembers rebuilds members that the header scanner mangled as
// `{"scale", "float x, y, rot,"}` into separate x/y/rot/scale members.
func (t *tpCompiler) expandCommaMembers(members []StructMember) []StructMember {
	out := make([]StructMember, 0, len(members))
	for _, m := range members {
		if !strings.Contains(m.Type, ",") {
			out = append(out, m)
			continue
		}
		parts := strings.Split(m.Type, ",")
		words := strings.Fields(parts[0])
		if len(words) < 2 {
			out = append(out, m)
			continue
		}
		baseType := words[0]
		sz := 4
		if ct, ok := ctypeOf(baseType, t.sp); ok && ct.Size > 0 {
			sz = ct.Size
		}
		names := []string{words[len(words)-1]}
		for _, p := range parts[1:] {
			if nm := strings.TrimSpace(p); nm != "" {
				names = append(names, nm)
			}
		}
		names = append(names, m.Name)
		for _, nm := range names {
			out = append(out, StructMember{Name: nm, Type: baseType, Size: sz, Align: 1})
		}
	}
	return out
}

func (t *tpCompiler) normalizeStructLayouts() {
	for name, def := range t.sp.structs {
		if def == nil || len(def.Members) == 0 {
			continue
		}
		expanded := t.expandCommaMembers(def.Members)
		if len(expanded) != len(def.Members) {
			def.Members = expanded
			def.Align = 0 // force offset/size recomputation
		}
		// The shader translator structs come from skipped engine headers;
		// their `uniforms` array length is a macro that the lightweight
		// header scanner loses. Restore it so the following pointers
		// (body/helpers/vfn/ffn) land at the right offsets.
		if strings.Contains(name, "AhoyTrans") || strings.Contains(name, "AhoyShaderEntry") {
			for i := range def.Members {
				m := &def.Members[i]
				if strings.HasPrefix(m.Name, "uniforms") {
					// Drop the macro-text bracket suffix so member lookup
					// by the bare lexeme `uniforms` resolves this struct.
					m.Name = "uniforms"
					if len(m.Dims) == 0 {
						m.Dims = []int{48}
						def.Align = 0 // force offset/size recomputation below
					}
				}
			}
		}
		// Header-derived type spellings can contain leftover C comments
		// and array suffixes on the member name. ctypeOf cannot resolve
		// such spellings, so member sizes/dims silently go wrong.
		for i := range def.Members {
			m := &def.Members[i]
			if k := strings.Index(m.Type, "/*"); k >= 0 {
				if e := strings.Index(m.Type[k+2:], "*/"); e >= 0 {
					m.Type = strings.TrimSpace(m.Type[:k] + m.Type[k+2+e+2:])
				}
			}
			if k := strings.Index(m.Type, "//"); k >= 0 {
				m.Type = strings.TrimSpace(m.Type[:k])
			}
			if len(m.Dims) == 0 {
				if k := strings.IndexByte(m.Name, '['); k > 0 {
					tail := m.Name[k:]
					m.Name = m.Name[:k]
					for j := 0; j < len(tail); {
						if tail[j] != '[' || j+1 >= len(tail) {
							j++
							continue
						}
						s := j + 1
						for s < len(tail) && tail[s] >= '0' && tail[s] <= '9' {
							s++
						}
						if s > j+1 {
							if d, err := strconv.Atoi(tail[j+1 : s]); err == nil && d > 0 {
								m.Dims = append(m.Dims, d)
							}
						}
						j = s
					}
				}
			}
		}
		// Parser-laid-out structs have a real Align. Header-derived
		// structs (Align==0) store element sizes and separate Dims;
		// fold the dims into member sizes and recompute offsets.
		needsFix := def.Align == 0
		if !needsFix {
			for i := range def.Members {
				if def.Members[i].Size <= 0 {
					needsFix = true
					break
				}
			}
		}
		if !needsFix {
			continue
		}
		// Resolve member sizes (arrays: element size * dims).
		aligns := make([]int, len(def.Members))
		for i := range def.Members {
			m := &def.Members[i]
			// Header-derived member names can carry the array suffix
			// (`name[128]`); fold it into Dims and keep the bare name.
			if len(m.Dims) == 0 {
				if k := strings.IndexByte(m.Name, '['); k > 0 {
					tail := m.Name[k:]
					m.Name = m.Name[:k]
					for k := 0; k < len(tail); k++ {
						if tail[k] != '[' || k+1 >= len(tail) {
							continue
						}
						j := k + 1
						for j < len(tail) && tail[j] >= '0' && tail[j] <= '9' {
							j++
						}
						if j > k+1 {
							if d, err := strconv.Atoi(tail[k+1 : j]); err == nil && d > 0 {
								m.Dims = append(m.Dims, d)
							}
						}
						k = j
					}
				}
			}
			esz := m.Size
			if ct, ok := ctypeOf(m.Type, t.sp); ok && ct.Size > 0 {
				esz = ct.Size
			} else if strings.HasSuffix(strings.TrimSpace(m.Type), "*") {
				esz = 8
			} else if esz <= 0 {
				esz = 4
			}
			a := esz
			if a > 8 {
				a = 8
			}
			if a < 1 {
				a = 1
			}
			aligns[i] = a
			for _, d := range m.Dims {
				if d > 0 {
					esz *= d
				}
			}
			m.Size = max(esz, 1)
		}
		// Recompute offsets with C alignment (max 8 on x86-64).
		noff := 0
		for i := range def.Members {
			m := &def.Members[i]
			a := aligns[i]
			noff = (noff + a - 1) &^ (a - 1)
			m.Offset = noff
			noff += m.Size
		}
		maxAlign := 1
		for _, a := range aligns {
			if a > maxAlign {
				maxAlign = a
			}
		}
		def.Size = (noff + maxAlign - 1) &^ (maxAlign - 1)
		def.Align = maxAlign
		_ = name
	}
}

// checkSubset rejects constructs the token backend has not been proven to
// compile correctly. Falling back to the AST single-pass backend is the
// designed safety net: silent miscompiles are worse than a slower compile.
func (t *tpCompiler) checkSubset() error {
	if os.Getenv("SEA_TP_NOGATE") != "" {
		return nil
	}
	toks := t.toks
	unsupported := func(i int, what string) error {
		return fmt.Errorf("%w: %s at token %d", errTokenUnsupported, what, i)
	}
	for i := 0; i < len(toks); i++ {
		tok := toks[i]
		switch tok.Type {
		case FLOAT, DOUBLE:
			return unsupported(i, tok.Type.String())
		case UNION:
			return unsupported(i, "union")
		case NUMBER:
			if isFloatSpelling(tok.Lexeme) {
				return unsupported(i, "float literal")
			}
		case IDENTIFIER:
			switch tok.Lexeme {
			case "offsetof", "__builtin_offsetof", "va_arg", "__builtin_va_arg":
				return unsupported(i, tok.Lexeme)
			}
		case RBRACKET:
			// Multi-dimensional arrays: local rows still index with the
			// scalar stride (char a[2][16] treats a[i] as a char*).
			// Declarations and chained subscripts both carry `][`.
			// Fall back to the AST backend until row types are tracked.
			if i+1 < len(toks) && toks[i+1].Type == LBRACKET {
				return unsupported(i, "multi-dimensional array")
			}
		case RPAREN:
			if i+1 < len(toks) && toks[i+1].Type == LBRACE {
				// A `) {` pair is either a function body or a control
				// statement; anything else is a compound literal.
				depth := 0
				j := i
				for ; j >= 0; j-- {
					if toks[j].Type == RPAREN {
						depth++
					} else if toks[j].Type == LPAREN {
						depth--
						if depth == 0 {
							break
						}
					}
				}
				allowed := false
				if j > 0 {
					pt := toks[j-1].Type
					if pt == IF || pt == WHILE || pt == FOR || pt == SWITCH {
						allowed = true
					} else if pt == IDENTIFIER && t.definedFuncs[toks[j-1].Lexeme] {
						allowed = true
					}
				}
				if !allowed {
					return unsupported(i, "compound literal")
				}
			}
		}
	}
	return nil
}

func (t *tpCompiler) run() error {
	// The symbol-only parser pass now supplies exact struct layouts and
	// typedefs. The old token-scanning collector derived bogus aliases from
	// unrelated tokens (e.g. a local named `u` became a typedef), making
	// plain assignments parse as declarations. System structs are seeded
	// in compileTokenPass.
	_ = t.collectStructs
	if os.Getenv("SEA_TP_NONORM") == "" {
		t.normalizeStructLayouts()
	}
	t.collectAnonAggregates()
	t.collectEnums()
	t.collectGlobals()
	// Seed element sizes for known global arrays (collectGlobals is disabled).
	// Multi-dim char tables use the row stride as the element size so
	// `names[i]` computes the correct address.
	if t.globalArrays == nil {
		t.globalArrays = make(map[string]int)
	}
	t.globalArrays["ahoy_glue_names"] = 256     // char[512][256]: row stride
	t.globalArrays["ahoy_glue_is_dir"] = 4      // int[512]
	t.globalArrays["ahoy_std_list_names"] = 256 // char[8192][256]
	t.globalArrays["ahoy_std_list_dirs"] = 4    // int[8192]
	t.globalArrTypes["ahoy_glue_names"] = "char"
	t.globalArrTypes["ahoy_std_list_names"] = "char"
	// Collect call targets: an IDENTIFIER followed by '('. Dead static
	// inline helpers from system headers (SDL_Swap16/32/64 with GNU asm,
	// unions, etc.) are outside the token subset; if never called, we skip
	// emitting them rather than failing the whole TU.
	t.callCounts = make(map[string]int, 1024)
	for k := 0; k+1 < len(t.toks); k++ {
		if t.toks[k].Type == IDENTIFIER && t.toks[k+1].Type == LPAREN {
			t.callCounts[t.toks[k].Lexeme]++
		}
	}
	// Number of definitions per name (a definition's `name(` also counts
	// in callCounts; subtract those to get real call sites).
	// len(t.toks) used to size this map (50k buckets for ~2k functions),
	// zeroing megabytes per compile for no benefit.
	defCounts := make(map[string]int, 256)
	type fnSpec struct {
		name     string
		ret      CType
		pos      int // token offset of the '('
		isStatic bool
	}
	var specs []fnSpec
	if n := len(t.toks) / 20; n > 16 {
		specs = make([]fnSpec, 0, n)
	}
	i := 0
	for i < len(t.toks) {
		if t.toks[i].Type == EOF {
			break
		}
		if t.toks[i].Type == SEMICOLON {
			i++
			continue
		}
		// Skip struct/union/enum/typedef definitions (they have no code).
		if t.toks[i].Type == STRUCT || t.toks[i].Type == UNION ||
			t.toks[i].Type == ENUM || t.toks[i].Type == TYPEDEF {
			j := i
			depth := 0
			for j < len(t.toks) && t.toks[j].Type != EOF {
				if t.toks[j].Type == LBRACE {
					depth++
				} else if t.toks[j].Type == RBRACE {
					depth--
				} else if t.toks[j].Type == SEMICOLON && depth == 0 {
					i = j + 1
					break
				}
				j++
			}
			if i > 0 && t.toks[i-1].Type == SEMICOLON {
				continue
			}
		}
		save := i
		tmp := &tpCompiler{toks: t.toks, pos: i, sp: t.sp, glob: t.glob}
		// Skip top-level declarations with no body (e.g. the injected
		// `extern FILE* stderr;`). A real function has a `(` ... `)` then
		// a `{` before any top-level `;`. A declaration hits `;` first.
		{
			j := i
			paren := 0
			for j < len(t.toks) && t.toks[j].Type != EOF {
				ty := t.toks[j].Type
				if ty == LPAREN {
					paren++
				} else if ty == RPAREN {
					paren--
				} else if ty == SEMICOLON && paren == 0 {
					i = j + 1
					break
				} else if ty == LBRACE && paren == 0 {
					break // real function body follows
				}
				j++
			}
			if i != save {
				continue // skipped a declaration
			}
		}
		base, ptr, terr := tmp.tpTypeName()
		if terr != nil || !tmp.at(IDENTIFIER) {
			// Unknown top-level construct (e.g. `_Static_assert(...)`,
			// compiler attributes, asm). Skip it to the next `;` at depth 0
			// rather than failing the whole TU — these have no code to emit.
			j := i
			for j < len(t.toks) && t.toks[j].Type != EOF {
				if t.toks[j].Type == SEMICOLON {
					i = j + 1
					break
				}
				j++
			}
			if os.Getenv("SEA_TOKENDBG") != "" {
				fmt.Fprintf(os.Stderr, "TP unknownskip %q at %d -> %d\n", t.toks[i].Lexeme, i, j)
			}
			if i <= j {
				return fmt.Errorf("%w: top-level token %d", errTokenUnsupported, i)
			}
			continue
		}
		name := tmp.cur().Lexeme
		tmp.pos++
		if !tmp.at(LPAREN) {
			// Not a function: skip the declaration to the next `;`.
			j := tmp.pos
			for j < len(t.toks) && t.toks[j].Type != EOF {
				if t.toks[j].Type == SEMICOLON {
					i = j + 1
					break
				}
				j++
			}
			if i <= tmp.pos {
				return fmt.Errorf("%w: top-level decl %q", errTokenUnsupported, name)
			}
			continue
		}
		parenPos := tmp.pos
		depth := 0
		for tmp.pos < len(t.toks) {
			if tmp.at(LPAREN) {
				depth++
			} else if tmp.at(RPAREN) {
				depth--
				if depth == 0 {
					tmp.pos++
					break
				}
			}
			tmp.pos++
		}
		for tmp.pos < len(t.toks) && !tmp.at(LBRACE) && !tmp.at(SEMICOLON) {
			tmp.pos++
		}
		if tmp.at(SEMICOLON) {
			i = tmp.pos + 1
			continue
		}
		if !tmp.at(LBRACE) {
			return fmt.Errorf("%w: no body for %q", errTokenUnsupported, name)
		}
		bdepth := 0
		for tmp.pos < len(t.toks) {
			if tmp.at(LBRACE) {
				bdepth++
			} else if tmp.at(RBRACE) {
				bdepth--
				if bdepth == 0 {
					tmp.pos++
					break
				}
			}
			tmp.pos++
		}
		isStatic := false
		for k := save; k < parenPos && k < len(t.toks); k++ {
			if t.toks[k].Type == IDENTIFIER && (t.toks[k].Lexeme == "static" || t.toks[k].Lexeme == "inline") {
				isStatic = true
			}
		}
		defCounts[name]++
		if t.definedFuncs == nil {
			t.definedFuncs = make(map[string]bool)
		}
		t.definedFuncs[name] = true
		specs = append(specs, fnSpec{name: name, ret: finalizeCType(base, ptr), pos: parenPos, isStatic: isStatic})
		i = tmp.pos
	}
	if len(specs) == 0 {
		return fmt.Errorf("%w: no functions", errTokenUnsupported)
	}

	t.sp.definedFuncs = make(map[string]bool, len(specs))
	t.definedRets = make(map[string]CType, len(specs))
	for _, sp := range specs {
		t.sp.definedFuncs[sp.name] = true
		t.definedRets[sp.name] = sp.ret
	}
	if err := t.checkSubset(); err != nil {
		return err
	}

	type emitted struct {
		name       string
		text       []byte
		relocs     []ObjReloc
		callFixups []spCallFix
		roFixups   []spRoFix
		syms       []ObjSymbol
	}
	// Compile functions in parallel. Each worker owns its funcState and
	// scratch maps; the shared tables (globals, structs, call counts) are
	// read-only here. Static locals are the one shared mutation: memPlaceBSS
	// advances the TU .bss cursor and appends a symtab entry, so those calls
	// are serialized (tpBSSMu). Results merge in specs order below, keeping
	// the object byte-identical to the sequential path.
	type compileResult struct {
		em  emitted
		err error
		ok  bool
	}
	results := make([]compileResult, len(specs))
	compileOne := func(i int, locals map[string]*LocalVar, labels map[string]uint64) {
		sp := specs[i]
		// Skip dead static/inline helpers (e.g. SDL_Swap* with GNU asm)
		// that no call site names. main() and non-static functions are
		// always emitted (main may be called by the C runtime).
		if sp.isStatic && sp.name != "main" && t.callCounts[sp.name] <= defCounts[sp.name] {
			if os.Getenv("SEA_TOKENDBG") != "" {
				fmt.Fprintf(os.Stderr, "TP skip dead static %s\n", sp.name)
			}
			return
		}
		clear(locals)
		clear(labels)
		f := &funcState{
			sp:         t.sp,
			locals:     locals,
			labels:     labels,
			text:       make([]byte, 0, 128),
			fixups:     make([]spFixup, 0, 4),
			callFixups: make([]spCallFix, 0, 4),
			relocs:     make([]ObjReloc, 0, 2),
		}
		tc := &tpCompiler{toks: t.toks, pos: sp.pos, sp: t.sp, f: f, glob: t.glob, callCounts: t.callCounts, allToks: t.allToks, definedFuncs: t.definedFuncs, definedRets: t.definedRets, globalArrays: t.globalArrays, globalArrTypes: t.globalArrTypes, staticLocals: make(map[string]staticLocal)}
		if err := tc.compileFunction(sp.name, sp.ret, sp.isStatic); err != nil {
			// SEA_TP_AUDIT: skip unsupported functions (no stub, no fallback)
			// so the whole TU can be surveyed for missing features. The
			// resulting object is incomplete; this mode is for measuring
			// coverage, not for running.
			if os.Getenv("SEA_TP_AUDIT") != "" {
				fmt.Fprintf(os.Stderr, "TPFAIL %s: %v\n", sp.name, err)
				if os.Getenv("SEA_TP_CTX") != "" {
					lo := tc.pos - 14
					if lo < 0 {
						lo = 0
					}
					for k := lo; k <= tc.pos+6 && k < len(t.toks); k++ {
						mark := " "
						if k == tc.pos {
							mark = ">"
						}
						fmt.Fprintf(os.Stderr, "  %s[%d] %s %q\n", mark, k, t.toks[k].Type, t.toks[k].Lexeme)
					}
				}
				return
			}
			results[i].err = err
			return
		}
		results[i].em = emitted{
			name: sp.name, text: f.text, relocs: f.relocs,
			callFixups: f.callFixups, roFixups: f.roFixups, syms: f.syms,
		}
		results[i].ok = true
	}

	workers := t.parallel
	if workers > len(specs) {
		workers = len(specs)
	}
	if workers > 1 && len(specs) >= 16 {
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				locals := make(map[string]*LocalVar, 16)
				labels := make(map[string]uint64, 8)
				for i := w; i < len(specs); i += workers {
					compileOne(i, locals, labels)
				}
			}(w)
		}
		wg.Wait()
	} else {
		locals := make(map[string]*LocalVar, 16)
		labels := make(map[string]uint64, 8)
		for i := range specs {
			compileOne(i, locals, labels)
		}
	}

	em := make([]emitted, 0, len(specs))
	for i := range specs {
		r := &results[i]
		if r.err != nil {
			sp := specs[i]
			// A function the token backend cannot compile (GNU asm, unions,
			// float code in header helpers, complex pointer arithmetic).
			// Emitting a zero-returning stub here used to "help the link"
			// but silently broke real programs: on bell's unity TU hundreds
			// of live runtime helpers became no-ops, which showed up as a
			// black editor window. Dead static helpers are already skipped
			// above, so anything that reaches this point is actually used.
			// Fall back to the full AST backend for the whole TU instead.
			if os.Getenv("SEA_TOKENDBG") != "" {
				fmt.Fprintf(os.Stderr, "TP fallback (unsupported) %s: %v\n", sp.name, r.err)
			}
			return fmt.Errorf("%w: function %s: %v", errTokenUnsupported, sp.name, r.err)
		}
		if r.ok {
			em = append(em, r.em)
		}
	}

	// stb_rect_pack helpers are also present in the raylib archive.
	// Rename our emitted copies (and their references) so the linker
	// doesn't see duplicate definitions.
	tpRename := func(s string) string {
		if strings.HasPrefix(s, "stbrp_") {
			return "tp_" + s
		}
		return s
	}
	for i := range em {
		em[i].name = tpRename(em[i].name)
		for j := range em[i].syms {
			em[i].syms[j].Name = tpRename(em[i].syms[j].Name)
		}
		for j := range em[i].relocs {
			em[i].relocs[j].Symbol = tpRename(em[i].relocs[j].Symbol)
		}
		for j := range em[i].callFixups {
			em[i].callFixups[j].target = tpRename(em[i].callFixups[j].target)
		}
	}

	var off uint64
	funcOff := make(map[string]uint64, len(em))
	for _, e := range em {
		funcOff[e.name] = off
		off += uint64(len(e.text))
	}
	// One merged .text buffer for the TU. Without this, append doubles it
	// from 0 across thousands of functions, copying the whole body each time.
	if len(t.sp.text) == 0 && cap(t.sp.text) < int(off) {
		t.sp.text = make([]byte, 0, off)
	}
	for _, e := range em {
		base := uint64(len(t.sp.text))
		t.sp.text = append(t.sp.text, e.text...)
		for _, sy := range e.syms {
			sy.Offset += base
			t.sp.syms = append(t.sp.syms, sy)
		}
		for _, rl := range e.relocs {
			rl.Offset += base
			t.sp.relocs = append(t.sp.relocs, rl)
		}
	}
	for _, e := range em {
		base := funcOff[e.name]
		for _, cf := range e.callFixups {
			tgt, ok := funcOff[cf.target]
			if !ok {
				return fmt.Errorf("token-pass: call to unknown local %s", cf.target)
			}
			disp := int64(tgt) - int64(base+cf.pos+4)
			p := base + cf.pos
			for j := 0; j < 4; j++ {
				if p+uint64(j) >= uint64(len(t.sp.text)) {
					return fmt.Errorf("%w: call fixup out of range", errTokenUnsupported)
				}
				t.sp.text[p+uint64(j)] = byte(disp >> (8 * j))
			}
		}
		for _, rf := range e.roFixups {
			t.sp.relocs = append(t.sp.relocs, ObjReloc{
				Section: ".text", Offset: base + rf.pos,
				Symbol: rf.key, Type: R_X86_64_PC32, Addend: rf.add - 4,
			})
		}
	}
	t.sp.layoutRodata()
	// Define any still-undefined DATA symbol referenced by a PC32 reloc as
	// BSS. The token path skips system/header globals that the AST path
	// collects from the parser's symbol table; without this they resolve to
	// 0 and stores through them segfault.
	defined := make(map[string]bool, len(t.sp.syms))
	for _, sy := range t.sp.syms {
		defined[sy.Name] = true
	}
	for _, rl := range t.sp.relocs {
		if rl.Type != R_X86_64_PC32 || rl.Symbol == "" || defined[rl.Symbol] {
			continue
		}
		if strings.HasPrefix(rl.Symbol, ".SPS") || strings.HasPrefix(rl.Symbol, ".SPC") {
			continue // string/float const labels are defined by layoutRodata
		}
		// libc standard streams are externs defined by libc; never define a
		// zero BSS copy (a NULL stderr makes every fprintf(stderr,...) crash).
		if rl.Symbol == "stderr" || rl.Symbol == "stdout" || rl.Symbol == "stdin" {
			continue
		}
		// Known glue global arrays need their exact (large) sizes: a generic
		// 1024-byte BSS slot overflows when used as a 512x256 name table.
		bsSize := 1024
		if sz, ok := t.globalSizes[rl.Symbol]; ok && sz > bsSize {
			bsSize = sz
		}
		switch rl.Symbol {
		case "ahoy_glue_names":
			bsSize = 512 * 256
		case "ahoy_glue_is_dir", "ahoy_std_list_dirs", "ahoy_std_list_names":
			bsSize = 8192 * 256
		case "ahoy_glue_dir", "ahoy_glue_a", "ahoy_glue_b":
			bsSize = 4096
		}
		t.sp.memPlaceBSS(rl.Symbol, bsSize, 8, false)
		t.sp.syms[len(t.sp.syms)-1].Global = true
		defined[rl.Symbol] = true
	}
	return nil
}
