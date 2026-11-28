// spass_stmt.go: statement codegen for the single-pass backend (STMT agent).
//
// Walks parser AST statement nodes and emits machine code directly via the
// structured encoder (spass_encode.go). Expression evaluation is delegated
// to EXPR (genRVal), conversions to MEM (convert); this file owns control
// flow, declarations, returns, and switch dispatch.
//
// O0 spill discipline: every statement boundary calls spillAll() (currently
// a no-op hook; the calls mark the choke points for a future -O1).
package main

import (
	"fmt"
	"strings"
)

// ---------------------------------------------------------------------------
// Entry point (replaces the stub in spass.go; signature is frozen)
// ---------------------------------------------------------------------------

// genStmt compiles one statement.
func (f *funcState) genStmt(n *ASTNode) error {
	if n == nil {
		return nil
	}
	switch n.Type {
	case NodeBlock:
		// Block-scoped shadowing: a nested `int r` must not permanently
		// replace an outer `Renderer r` in f.locals. Save the immediate
		// declarations' previous bindings and restore them on exit.
		// NoScope marks synthetic multi-declarator groups (`float a, b;`):
		// those are not C scopes, so their names must stay visible after it.
		if !n.NoScope {
			restore := f.pushBlockLocals(n)
			defer restore()
		}
		for _, st := range n.Children {
			if err := f.genStmt(st); err != nil {
				return err
			}
		}
		return nil
	case NodeVarDecl:
		return f.spStmtVarDecl(n)
	case NodeExprStmt:
		if len(n.Children) > 0 {
			if n.Children[0].Type == NodeAssignment {
				f.exAssignDiscard(n.Children[0])
			} else {
				f.genRVal(n.Children[0])
			}
		}
		f.spillAll()
		return nil
	case NodeCompoundLiteral:
		// Expression statement consisting of a bare compound literal,
		// e.g. `(struct P){1, 2};` — evaluate and discard.
		f.genRVal(n)
		f.spillAll()
		return nil
	case NodeIf:
		return f.spStmtIf(n)
	case NodeWhile:
		return f.spStmtWhile(n)
	case NodeDoWhile:
		return f.spStmtDoWhile(n)
	case NodeFor:
		return f.spStmtFor(n)
	case NodeReturn:
		return f.spStmtReturn(n)
	case NodeBreak:
		if len(f.loopStack) == 0 {
			return unsupported("break outside loop or switch", n)
		}
		f.encJmp(f.loopStack[len(f.loopStack)-1].breakLabel)
		return nil
	case NodeContinue:
		for i := len(f.loopStack) - 1; i >= 0; i-- {
			if !f.loopStack[i].isSwitch {
				f.encJmp(f.loopStack[i].continueLabel)
				return nil
			}
		}
		return unsupported("continue outside loop", n)
	case NodeSwitch:
		return f.spStmtSwitch(n)
	case NodeCase:
		// Case nodes are consumed by the switch driver; reaching one
		// here means it is misplaced. (The parser represents `default:`
		// as a NodeCase with Value "default", so there is no NodeDefault.)
		return unsupported("case outside switch", n)
	case NodeGoto:
		f.encJmp(n.Value)
		return nil
	case NodeLabel:
		f.defineLabel(n.Value)
		return nil
	default:
		return unsupported(fmt.Sprintf("statement type %d", n.Type), n)
	}
}

// ---------------------------------------------------------------------------
// Declarations
// ---------------------------------------------------------------------------

// savedLocal is one block-scoped binding snapshot.
type savedLocal struct {
	name   string
	lv     *LocalVar
	had    bool
	arr    memArrDecl
	hadArr bool
}

// pushForInitLocals scopes a for-loop initializer's declarations.
func (f *funcState) pushForInitLocals(init *ASTNode) func() {
	if init == nil {
		return func() {}
	}
	switch init.Type {
	case NodeVarDecl:
		return f.pushBlockLocals(&ASTNode{Children: []*ASTNode{init}})
	case NodeBlock:
		return f.pushBlockLocals(init)
	}
	return func() {}
}

// pushBlockLocals saves the bindings of a block's immediate declarations so
// they can be restored on exit. Without this, `{ int r; ... }` inside a
// function that already has `Renderer r` leaves f.locals["r"] pointing at
// the inner int; a later r.close() then calls through a garbage function
// pointer (Bell 2D shutdown crash).
func (f *funcState) pushBlockLocals(n *ASTNode) func() {
	var saved []savedLocal
	var collect func(st *ASTNode)
	collect = func(st *ASTNode) {
		if st == nil {
			return
		}
		if st.Type == NodeVarDecl {
			if st.VarName == "" {
				return
			}
			lv, had := f.locals[st.VarName]
			arr, hadArr := memLookupArray(f, st.VarName)
			saved = append(saved, savedLocal{name: st.VarName, lv: lv, had: had, arr: arr, hadArr: hadArr})
			return
		}
		// Multi-declarator groups (`float r = .., s = ..;`) are NoScope
		// Blocks whose names belong to the enclosing scope, but they still
		// may shadow an outer binding that must be restored here.
		if st.Type == NodeBlock && st.NoScope {
			for _, c := range st.Children {
				collect(c)
			}
		}
	}
	for _, st := range n.Children {
		collect(st)
	}
	return func() {
		for _, s := range saved {
			if s.had {
				f.locals[s.name] = s.lv
			} else {
				delete(f.locals, s.name)
			}
			if s.hadArr {
				if f.arrays == nil {
					f.arrays = make(map[string]memArrDecl)
				}
				f.arrays[s.name] = s.arr
			} else {
				memForgetArray(f, s.name)
			}
		}
	}
}

// spStmtVarDecl handles a function-scope variable declaration. Frame slots
// are unique per declare() call (no slot reuse). Shadowing is restored by
// the enclosing block's pushBlockLocals snapshot.
func (f *funcState) spStmtVarDecl(n *ASTNode) error {
	if n.IsGlobal {
		return unsupported("global declaration inside function", n)
	}
	ty, ok := ctypeOf(n.DataType, f.sp)
	if !ok {
		return unsupported("unknown type "+n.DataType, n)
	}
	// C function-static locals live in .bss/.data, not on the frame, so
	// their address and value survive the call. Ahoy's generated getter
	// getters rely on this: `static AhoyArray* a;` plus a one-shot guard,
	// where a frame slot silently recreates an empty array on every call.
	// Place the declaration through the normal global-initializer path
	// under a per-function mangled name and register it as a symbol-based
	// LocalVar (the same representation file-scope statics use).
	isStatic := strings.HasPrefix(strings.TrimSpace(n.DataType), "static ")
	if isStatic {
		mangled, ok := f.sp.staticLocalSyms[f.name+"\x00"+n.VarName]
		if !ok {
			return unsupported("unregistered static local "+n.VarName, n)
		}
		f.locals[n.VarName] = &LocalVar{
			Name: n.VarName, Type: ty, Global: true, Sym: mangled,
		}
		// Arrays need their dims recorded for indexed addressing even
		// though the storage is symbol-based. The global entry was built
		// in genTU's sequential pass (read-only here).
		if g := f.sp.globals[mangled]; g != nil &&
			(g.ArraySize > 0 || len(g.Dims) > 0 || g.Size > max(ty.Size, 1)) {
			dims := g.Dims
			if len(dims) == 0 || (len(dims) == 1 && dims[0] == 0) {
				dims = []int{g.Size / max(ty.Size, 1)}
			}
			MemNoteArray(f, n.VarName, ty, dims)
		}
		f.spillAll()
		return nil
	}
	// Array declarator: element type in DataType, total element count in
	// ArraySize. Slot = count * element size; the LocalVar keeps the
	// element type (matches the default backend's Symbol.Type).
	total := 0
	if n.ArraySize > 0 {
		total = n.ArraySize * ty.Size
	} else if len(n.Dims) == 0 && len(n.Children) > 0 &&
		n.Children[0].Type == NodeString && ty.Size == 1 {
		// `char s[] = "..."`: the parser only infers array sizes for
		// brace initializers, so infer from the string (bytes + NUL).
		// (The default backend treats this as a scalar and miscompiles
		// it; doing the C-correct thing here.)
		total = len(spassUnescape(spStmtStripQuotes(n.Children[0].Value))) + 1
	}
	if total > 0 {
		off := f.allocSlot(total)
		lv := &LocalVar{Name: n.VarName, Type: ty, Offset: off}
		f.locals[n.VarName] = lv
		// MEM's dims side table (multi-dim index lowering): record the
		// declared dimensions right after allocating the slot.
		dims := n.Dims
		if len(dims) == 0 {
			dims = []int{total / ty.Size}
		}
		MemNoteArray(f, n.VarName, ty, dims)
		if len(n.Children) > 0 {
			if err := f.spStmtInitArray(lv, n.Children[0], ty, total); err != nil {
				return err
			}
		}
		f.spillAll()
		return nil
	}
	f.declare(n.VarName, ty)
	if len(n.Children) > 0 {
		init := n.Children[0]
		dst := f.memAddrOfIdent(n.VarName, n)
		if ty.Size > 8 && spZeroAggregateInit(f.sp, init) {
			// An all-zero aggregate literal needs no temporary: zero the
			// declared slot directly. Otherwise genRVal builds a temp
			// literal and copies it here (zeroing the temp, then 4-8
			// load/store pairs for e.g. a 32-byte AhoyArenaMark).
			f.spStmtZero(dst, ty.Size)
		} else {
			v := f.genRVal(init)
			v = f.spStmtMaybeConvert(v, ty)
			f.spStmtStore(dst, v, ty)
		}
	}
	f.spillAll()
	return nil
}

// spStmtInitArray initializes a local array slot. C semantics: missing
// elements are zero (hence the whole slot is zeroed first, then the given
// elements are stored). String literals initialize char arrays (with NUL,
// truncated/padded to the slot size).
func (f *funcState) spStmtInitArray(lv *LocalVar, init *ASTNode, elemTy CType, total int) error {
	dst := Addr{RegBase: REG_RBP, Disp: lv.Offset, Index: -1, Scale: 1, Size: 8}
	// String literal into a byte-element array: copy bytes + NUL.
	if init.Type == NodeString && elemTy.Size == 1 {
		cooked := spassUnescape(spStmtStripQuotes(init.Value))
		lab := f.strLit(cooked)
		n := len(cooked) + 1 // include NUL
		if n > total {
			n = total
		}
		f.spStmtCopy(dst, Addr{Sym: lab, RegBase: -1, Disp: 0, Index: -1, Scale: 1, Size: 8}, n)
		if n < total {
			f.spStmtZero(Addr{RegBase: REG_RBP, Disp: lv.Offset + n, Index: -1, Scale: 1, Size: 8}, total-n)
		}
		return nil
	}
	if init.Type != NodeCompoundLiteral {
		// Not valid C (e.g. `int a[3] = 5;`); evaluate for side effects.
		f.genRVal(init)
		return nil
	}
	for _, fld := range init.InitFields {
		if fld != "" {
			return unsupported("designated array initializer", init)
		}
	}
	f.spStmtZero(dst, total)
	elemSize := elemTy.Size
	for i, e := range init.Children {
		if i*elemSize >= total {
			break
		}
		v := f.genRVal(e)
		v = f.spStmtMaybeConvert(v, elemTy)
		f.spStmtStore(Addr{RegBase: REG_RBP, Disp: lv.Offset + i*elemSize, Index: -1, Scale: 1, Size: elemTy.Size}, v, elemTy)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Selection and iteration
// ---------------------------------------------------------------------------

// spSamePureLValue compares the side-effect-free lvalue shapes used by the
// float min/max idiom. Calls, assignments, and increments are rejected so the
// optimization cannot change how often an expression is evaluated.
func spSamePureLValue(a, b *ASTNode) bool {
	if a == nil || b == nil || a.Type != b.Type {
		return false
	}
	switch a.Type {
	case NodeIdentifier:
		return a.VarName == b.VarName
	case NodeMemberAccess:
		return len(a.Children) == 1 && len(b.Children) == 1 && a.IsPointer == b.IsPointer && a.MemberName == b.MemberName &&
			spSamePureLValue(a.Children[0], b.Children[0])
	case NodeArrayAccess:
		return len(a.Children) == 2 && len(b.Children) == 2 &&
			spSamePureExpr(a.Children[0], b.Children[0]) &&
			spSamePureExpr(a.Children[1], b.Children[1])
	case NodeDereference:
		return len(a.Children) == 1 && len(b.Children) == 1 &&
			spSamePureExpr(a.Children[0], b.Children[0])
	case NodeUnaryOp:
		return a.Operator == "*" && b.Operator == "*" && len(a.Children) == 1 && len(b.Children) == 1 &&
			spSamePureExpr(a.Children[0], b.Children[0])
	}
	return false
}

func spSamePureExpr(a, b *ASTNode) bool {
	if a == nil || b == nil || a.Type != b.Type {
		return false
	}
	switch a.Type {
	case NodeNumber:
		return a.Value == b.Value && a.DataType == b.DataType
	case NodeIdentifier, NodeMemberAccess, NodeArrayAccess, NodeDereference:
		return spSamePureLValue(a, b)
	case NodeUnaryOp:
		if a.Operator != b.Operator || len(a.Children) != 1 || len(b.Children) != 1 {
			return false
		}
		switch a.Operator {
		case "+", "-", "*", "&", "!", "~":
			return spSamePureExpr(a.Children[0], b.Children[0])
		}
		return false
	}
	return false
}

// spStmtFloatMinMax lowers `if (v < dst) dst = v;` and the corresponding
// greater-than form to MINSS/MAXSS. Loading v as the destination operand makes
// SSE's NaN rule match the C conditional: a NaN comparison leaves dst unchanged.
func (f *funcState) spStmtFloatMinMax(n *ASTNode) (bool, error) {
	if len(n.Children) != 2 || n.Children[1].Type != NodeExprStmt || len(n.Children[1].Children) != 1 {
		return false, nil
	}
	cond := n.Children[0]
	asgn := n.Children[1].Children[0]
	if cond.Type != NodeBinaryOp || (cond.Operator != "<" && cond.Operator != ">") || len(cond.Children) != 2 ||
		asgn.Type != NodeAssignment || asgn.Operator != "=" || len(asgn.Children) != 2 {
		return false, nil
	}
	src, dst := cond.Children[0], cond.Children[1]
	if !spSamePureLValue(src, asgn.Children[1]) || !spSamePureLValue(dst, asgn.Children[0]) {
		return false, nil
	}
	st, ok := f.exRValType(src)
	if !ok || !st.IsFloat {
		return false, nil
	}
	dt, ok := f.exLValType(dst)
	if !ok || !dt.IsFloat || dt.Size != st.Size {
		return false, nil
	}
	v := f.exSpill(f.genRVal(src))
	if v.Kind != KMem && v.Kind != KXMM {
		return false, unsupported("float min/max source", src)
	}
	a := f.exNormAddr(f.addrOf(dst))
	a.Size = st.Size
	x := f.scratchXMM()
	if v.Kind == KXMM {
		if v.Reg != x {
			f.encMovXMMReg(x, v.Reg)
		}
	} else {
		f.encMovXMMMem(x, v.Mem, true)
	}
	cur := f.scratchXMMNot(x)
	f.encMovXMMMem(cur, a, true)
	opcode := byte(0x5D) // minss/minsd
	if cond.Operator == ">" {
		opcode = 0x5F // maxss/maxsd
	}
	prefix := byte(0xF3)
	if st.Size == 8 {
		prefix = 0xF2
	}
	f.encSSE(prefix, opcode, x, cur)
	f.encMovXMMMem(x, a, false)
	return true, nil
}

func (f *funcState) spStmtIf(n *ASTNode) error {
	if len(n.Children) < 2 {
		return unsupported("malformed if", n)
	}
	if handled, err := f.spStmtFloatMinMax(n); handled || err != nil {
		return err
	}
	if len(n.Children) > 2 {
		elseLabel := f.localLabel("if_else")
		endLabel := f.localLabel("if_end")
		f.branchOnExpr(n.Children[0], false, elseLabel)
		if err := f.genStmt(n.Children[1]); err != nil {
			return err
		}
		f.encJmp(endLabel)
		f.defineLabel(elseLabel)
		if err := f.genStmt(n.Children[2]); err != nil {
			return err
		}
		f.defineLabel(endLabel)
	} else {
		endLabel := f.localLabel("if_end")
		f.branchOnExpr(n.Children[0], false, endLabel)
		if err := f.genStmt(n.Children[1]); err != nil {
			return err
		}
		f.defineLabel(endLabel)
	}
	f.spillAll()
	return nil
}

func (f *funcState) spStmtWhile(n *ASTNode) error {
	if len(n.Children) < 2 {
		return unsupported("malformed while", n)
	}
	topLabel := f.localLabel("while_top")
	endLabel := f.localLabel("while_end")
	f.defineLabel(topLabel)
	f.branchOnExpr(n.Children[0], false, endLabel)
	f.loopStack = append(f.loopStack, loopCtx{breakLabel: endLabel, continueLabel: topLabel})
	berr := f.genStmt(n.Children[1])
	f.loopStack = f.loopStack[:len(f.loopStack)-1]
	if berr != nil {
		return berr
	}
	f.encJmp(topLabel)
	f.defineLabel(endLabel)
	f.spillAll()
	return nil
}

func (f *funcState) spStmtDoWhile(n *ASTNode) error {
	if len(n.Children) < 2 {
		return unsupported("malformed do-while", n)
	}
	bodyLabel := f.localLabel("do_body")
	condLabel := f.localLabel("do_cond")
	endLabel := f.localLabel("do_end")
	f.defineLabel(bodyLabel)
	f.loopStack = append(f.loopStack, loopCtx{breakLabel: endLabel, continueLabel: condLabel})
	berr := f.genStmt(n.Children[0])
	f.loopStack = f.loopStack[:len(f.loopStack)-1]
	if berr != nil {
		return berr
	}
	f.defineLabel(condLabel)
	f.branchOnExpr(n.Children[1], true, bodyLabel)
	f.defineLabel(endLabel)
	f.spillAll()
	return nil
}

func (f *funcState) spStmtFor(n *ASTNode) error {
	init, cond, incr, body := n.ForInit, n.ForCond, n.ForIncr, n.ForBody
	restore := f.pushForInitLocals(init)
	defer restore()
	if body == nil && len(n.Children) > 0 {
		body = n.Children[len(n.Children)-1]
	}
	// Initializer: declaration(s) via genStmt, bare expression via
	// genRVal + discard.
	if init != nil {
		switch init.Type {
		case NodeVarDecl, NodeBlock, NodeExprStmt:
			if err := f.genStmt(init); err != nil {
				return err
			}
		default:
			f.genRVal(init)
			f.spillAll()
		}
	}
	startLabel := f.localLabel("for_start")
	contLabel := f.localLabel("for_cont")
	endLabel := f.localLabel("for_end")
	f.defineLabel(startLabel)
	if cond != nil {
		f.branchOnExpr(cond, false, endLabel)
	}
	f.loopStack = append(f.loopStack, loopCtx{breakLabel: endLabel, continueLabel: contLabel})
	var berr error
	if body != nil {
		berr = f.genStmt(body)
	}
	f.loopStack = f.loopStack[:len(f.loopStack)-1]
	if berr != nil {
		return berr
	}
	f.defineLabel(contLabel)
	if incr != nil {
		f.genRVal(incr)
		f.spillAll()
	}
	f.encJmp(startLabel)
	f.defineLabel(endLabel)
	f.spillAll()
	return nil
}

// ---------------------------------------------------------------------------
// Switch (compare-chain dispatch, natural fallthrough)
// ---------------------------------------------------------------------------

// spStmtSwitch evaluates the condition once into a frame slot, emits a
// compare-and-jump-to-case-label chain (plus a jump to default/end), then
// emits the case bodies in order so control falls through naturally.
// `break` exits via the pushed loopCtx (isSwitch, so an enclosing loop's
// `continue` still finds its own target).
func (f *funcState) spStmtSwitch(n *ASTNode) error {
	if len(n.Children) < 1 {
		return unsupported("switch without expression", n)
	}
	cv := f.genRVal(n.Children[0])
	m := f.materialize(cv)
	if m.Kind != KReg && m.Kind != KXMM {
		return unsupported("switch on non-scalar", n)
	}
	condTy := m.Type
	condSlot := f.tempSlot(condTy.Size)
	condSlot.Size = condTy.Size
	f.spStmtStore(condSlot, m, condTy)

	type caseInfo struct {
		label string
		value *ASTNode // nil for default
		body  []*ASTNode
	}
	var cases []caseInfo
	var defaultBody []*ASTNode
	var defaultLabel string
	hasDefault := false
	for _, c := range n.Children[1:] {
		if c == nil || c.Type != NodeCase {
			continue
		}
		if c.Value == "default" {
			hasDefault = true
			defaultLabel = f.localLabel("switch_default")
			defaultBody = c.Children
			continue
		}
		if len(c.Children) < 1 {
			continue
		}
		cases = append(cases, caseInfo{
			label: f.localLabel("switch_case"),
			value: c.Children[0],
			body:  c.Children[1:],
		})
	}
	endLabel := f.localLabel("switch_end")

	// Dispatch chain.
	for _, c := range cases {
		kv := f.genRVal(c.value)
		km := f.materialize(kv)
		f.spStmtCmpGoto(condSlot, condTy, km, c.label)
	}
	if hasDefault {
		f.encJmp(defaultLabel)
	} else {
		f.encJmp(endLabel)
	}

	f.loopStack = append(f.loopStack, loopCtx{breakLabel: endLabel, isSwitch: true})
	var serr error
	for _, c := range cases {
		f.defineLabel(c.label)
		for _, st := range c.body {
			if st == nil {
				continue
			}
			if err := f.genStmt(st); err != nil {
				serr = err
				break
			}
		}
		if serr != nil {
			break
		}
	}
	if serr == nil && hasDefault {
		f.defineLabel(defaultLabel)
		for _, st := range defaultBody {
			if st == nil {
				continue
			}
			if err := f.genStmt(st); err != nil {
				serr = err
				break
			}
		}
	}
	f.loopStack = f.loopStack[:len(f.loopStack)-1]
	if serr != nil {
		return serr
	}
	f.defineLabel(endLabel)
	f.spillAll()
	return nil
}

// spStmtCmpGoto emits "if (condSlot == kv) goto label" for an integer or
// float switch condition. Integer comparison is full-width 64-bit: both
// sides are width-correct (loads sign/zero-extend, immediates arrive via
// movl/movabs), matching C promotion of the compared values.
func (f *funcState) spStmtCmpGoto(condSlot Addr, condTy CType, kv SVal, label string) {
	if condTy.IsFloat {
		// Allocate the case value first, then load the condition into a
		// scratch that cannot alias it (a KXMM case value may already sit
		// in xmm0/xmm1, e.g. a call result; the round-robin phase can hand
		// that register back and the load would destroy the comparator).
		var xk int
		if kv.Kind == KXMM {
			xk = kv.Reg
		} else {
			xk = f.scratchXMM()
			f.encIntToXMM(xk, kv)
		}
		xc := f.scratchXMMNot(xk)
		ld := condSlot
		ld.Size = condTy.Size
		f.encMovXMMMem(xc, ld, true)
		f.encUcomisd(xc, xk)
		skip := f.localLabel("sw_nan")
		f.encJcc(0x8A, skip) // jp (0F 8A): unordered (NaN) never equals
		f.encJcc(ccE, label)
		f.defineLabel(skip)
		return
	}
	k := kv
	if k.Kind != KReg {
		k = f.materialize(kv)
	}
	if k.Kind != KReg {
		panic(unsupported("switch case value", nil))
	}
	// Cond load: byte loads must avoid regs 4-7 (see spStmtByteReg);
	// keep clear of a live case-value register.
	r := f.scratchReg()
	ld := condSlot
	ld.Size = condTy.Size
	if condTy.Size == 1 {
		r = spStmtByteReg
		if k.Reg == spStmtByteReg {
			r = spStmtByteReg2
		}
	}
	f.encMovRegMem(r, ld, condTy)
	f.encALURegReg("cmp", r, k.Reg)
	f.encJcc(ccE, label)
}

// ---------------------------------------------------------------------------
// Return
// ---------------------------------------------------------------------------

func (f *funcState) spStmtReturn(n *ASTNode) error {
	if len(n.Children) == 0 {
		f.encJmp(f.retLabel)
		f.spillAll()
		return nil
	}
	v := f.genRVal(n.Children[0])
	v = f.spStmtMaybeConvert(v, f.retTy)
	switch {
	case f.sret:
		// Large struct: copy the value to the hidden return buffer.
		// The epilogue loads rax from the buffer; nothing more needed.
		if v.Kind != KMem {
			return unsupported("large struct return value", n)
		}
		if v.Mem.RegBase != REG_RBX || v.Mem.Disp != 0 {
			f.spStmtCopySret(v.Mem, f.retTy.Size)
		}
	case f.retTy.IsVoid:
		// `return <void-expr>;`: already evaluated, nothing to move.
	case f.retTy.IsFloat:
		m := f.materialize(v)
		if m.Kind != KXMM {
			return unsupported("float return value", n)
		}
		if m.Reg != 0 {
			f.encMovXMMReg(0, m.Reg)
		}
	case f.retTy.Size > 16 && spRegStructSp(f.retTy, f.sp):
		if v.Kind != KMem {
			return unsupported("register struct return value", n)
		}
		lt := CType{Name: "long", Size: 8, Signed: true}
		off := 0
		for _, reg := range []int{REG_RAX, REG_RDX, REG_RCX, REG_R8} {
			if off >= f.retTy.Size {
				break
			}
			a := v.Mem
			a.Disp += off
			a.Size = 8
			f.encMovRegMem(reg, a, lt)
			off += 8
		}
	case f.retTy.Size > 8 && exIsStructTy(f.retTy, f.sp):
		// 9-16-byte struct: SysV returns the two eightbytes in RAX:RDX.
		// `v` is a KMem (struct local) from exIdentifier; load both halves.
		// Without the RDX half the caller (exCollectCall) reads garbage
		// in ret1/ret2, e.g. bell's `tree_panel_return` 4-int struct.
		if v.Kind != KMem {
			return unsupported("small struct return value", n)
		}
		loTy := CType{Name: "long", Size: 8, Signed: true}
		lo := v.Mem
		lo.Size = 8
		hi := v.Mem
		hi.Disp += 8
		hi.Size = 8
		f.encMovRegMem(REG_RAX, lo, loTy)
		f.encMovRegMem(REG_RDX, hi, loTy)
	default:
		m := f.materialize(v)
		if m.Kind != KReg {
			return unsupported("integer return value", n)
		}
		if m.Reg != REG_RAX {
			f.encMovRegReg(REG_RAX, m.Reg, 8)
		}
	}
	f.encJmp(f.retLabel)
	f.spillAll()
	return nil
}

// ---------------------------------------------------------------------------
// Small helpers (spStmt* prefix; STMT-agent-owned)
// ---------------------------------------------------------------------------

// Fixed registers for byte-width traffic. The frozen encoder omits the REX
// prefix for registers 4-7, which selects AH..DH instead of SPL..DIL on
// 8-bit moves; R10/R11 (like all regs >= 8) always encode correctly. They
// are used only where no value spans a genRVal call (copy/zero/compare and
// single stores), so bypassing the round-robin scratch dispenser is sound.
const (
	spStmtByteReg  = REG_R10
	spStmtByteReg2 = REG_R11
)

// spStmtMaybeConvert converts v to ty, skipping the call when the value
// already has exactly that type (avoids depending on MEM's convert for the
// common identity case).
func (f *funcState) spStmtMaybeConvert(v SVal, to CType) SVal {
	if v.Kind != KVoid && v.Type == to {
		return v
	}
	return f.convert(v, to)
}

// spStmtStore writes v into a frame slot of declared type ty. Aggregates
// (>8 bytes) are byte-copied from the KMem source; small struct values
// already in a register (e.g. a <=8-byte struct call result in rax) are
// stored directly. Byte stores are bounced through R10 (see spStmtByteReg).
func (f *funcState) spStmtStore(dst Addr, v SVal, ty CType) {
	switch ty.Size {
	case 1:
		dst.Size = 1
		if v.Kind == KConst {
			f.store(dst, v)
			return
		}
		if v.Kind != KReg && v.Kind != KMem {
			panic(unsupported("byte value not in memory/register", nil))
		}
		// Byte traffic pins a fixed register, but never one that dst
		// itself uses as base/index: reusing it would clobber the
		// address being stored through (bell assets_load_texture crash:
		// value and base both ended up in R10).
		vr := spStmtByteReg
		for _, dr := range addrRegs(dst) {
			if dr == vr {
				vr = spStmtByteReg2
				break
			}
		}
		if vr == spStmtByteReg2 {
			for _, dr := range addrRegs(dst) {
				if dr == vr {
					vr = REG_RAX
					break
				}
			}
		}
		if v.Kind == KMem {
			f.encMovRegMem(vr, v.Mem, spStmtChunkTy(1))
		} else if v.Reg != vr {
			f.encMovRegReg(vr, v.Reg, 8)
		}
		bt := v.Type
		bt.Size = 1
		f.encMovMemReg(dst, vr, bt)
		return
	case 2, 4, 8:
		dst.Size = ty.Size
		// A struct-typed value arriving in a register (small struct call
		// result) stores like an integer of the same width.
		if v.Kind == KReg {
			cp := v
			cp.Type = spStmtChunkTy(ty.Size)
			f.store(dst, cp)
			return
		}
		if v.Kind == KMem {
			// The skeleton store() only accepts register/const
			// sources; materialize memory values first.
			v = f.materialize(v)
		}
		f.store(dst, v)
		return
	default:
		if v.Kind != KMem {
			panic(unsupported("aggregate value not in memory", nil))
		}
		f.spStmtCopy(dst, v.Mem, ty.Size)
	}
}

// spStmtCopy copies size bytes from src to dst. Neither address is held in
// a register across chunk iterations (scratch regs are round-robin, so a
// held reg would be clobbered on long copies); Sym bases are re-materialized
// per chunk with LEA since Sym addressing drops displacements.
func (f *funcState) spStmtCopy(dst, src Addr, size int) {
	// Reserve register bases for the whole loop (see reserveScratch):
	// per-chunk scratch picks must never re-issue a live base.
	release := f.reserveRegs(append(addrRegs(dst), addrRegs(src)...)...)
	defer release()
	off := 0
	for off < size {
		chunk := 8
		for chunk > 1 && size-off < chunk {
			chunk /= 2
		}
		sa := src
		if sa.Sym != "" {
			rb := f.scratchReg()
			if chunk == 1 {
				rb = spStmtByteReg2
			}
			f.encLeaRegMem(rb, Addr{Sym: sa.Sym, RegBase: -1, Disp: 0, Index: -1, Scale: 1, Size: 8})
			sa = Addr{RegBase: rb, Disp: off, Index: -1, Scale: 1, Size: chunk}
		} else {
			sa.Disp += off
			sa.Size = chunk
		}
		da := dst
		if da.Sym != "" {
			rb := f.scratchReg()
			if chunk == 1 {
				rb = spStmtByteReg2
			}
			f.encLeaRegMem(rb, Addr{Sym: da.Sym, RegBase: -1, Disp: 0, Index: -1, Scale: 1, Size: 8})
			da = Addr{RegBase: rb, Disp: off, Index: -1, Scale: 1, Size: chunk}
		} else {
			da.Disp += off
			da.Size = chunk
		}
		// Byte traffic uses a fixed high register (see spStmtByteReg);
		// wider chunks use the scratch dispenser.
		r := f.scratchReg()
		if chunk == 1 {
			r = spStmtByteReg
		}
		f.encMovRegMem(r, sa, spStmtChunkTy(chunk))
		f.encMovMemReg(da, r, spStmtChunkTy(chunk))
		off += chunk
	}
}

// spStmtCopySret copies a large struct return value (KMem src) into the
// hidden buffer whose pointer lives at f.sretHome. The pointer is reloaded
// from its home slot per chunk so no register is held across iterations.
func (f *funcState) spStmtCopySret(src Addr, size int) {
	ptrTy := CType{Name: "void*", Size: 8, IsPtr: true}
	pslot := f.tempSlot(8)
	pslot.Size = 8
	rp := f.scratchReg()
	f.encMovRegMem(rp, Addr{RegBase: REG_RBP, Disp: f.sretHome, Index: -1, Scale: 1, Size: 8}, ptrTy)
	f.encMovMemReg(pslot, rp, ptrTy)
	off := 0
	for off < size {
		chunk := 8
		for chunk > 1 && size-off < chunk {
			chunk /= 2
		}
		rb := f.scratchReg()
		f.encMovRegMem(rb, pslot, ptrTy)
		sa := src
		if sa.Sym != "" {
			rl := f.scratchReg()
			if chunk == 1 {
				rl = spStmtByteReg2
			}
			f.encLeaRegMem(rl, Addr{Sym: sa.Sym, RegBase: -1, Disp: 0, Index: -1, Scale: 1, Size: 8})
			sa = Addr{RegBase: rl, Disp: off, Index: -1, Scale: 1, Size: chunk}
		} else {
			sa.Disp += off
			sa.Size = chunk
		}
		// Reserve the destination-pointer register AND a scratch-based
		// source address so the source-value scratch cannot alias either.
		// ahoy_feed_target_wh returned `ahoy_feed_targets[i]` whose address
		// lived in r11; rv reused r11, so the second field load read from
		// the first field's VALUE (fault 0x15400000021) in momatoman.
		relRB := f.reserveScratch(rb)
		relSA := func() func() {
			if sa.RegBase >= 0 && sa.RegBase != REG_RBP && sa.RegBase != REG_RSP {
				return f.reserveScratch(sa.RegBase)
			}
			return func() {}
		}()
		rv := f.scratchReg()
		if chunk == 1 {
			rv = spStmtByteReg
			if rv == rb || rv == sa.RegBase {
				rv = spStmtByteReg2
			}
		}
		f.encMovRegMem(rv, sa, spStmtChunkTy(chunk))
		f.encMovMemReg(Addr{RegBase: rb, Disp: off, Index: -1, Scale: 1, Size: chunk}, rv, spStmtChunkTy(chunk))
		relSA()
		relRB()
		off += chunk
	}
}

// spStmtZero zeroes size bytes at dst (C partial-initializer semantics).
// spZeroAggregateInit reports whether n is an all-zero aggregate initializer
// (a scalar 0, or a compound literal whose every element is a scalar zero).
// Such initializers can zero the destination slot directly instead of
// materializing a temporary and copying it.
func spZeroAggregateInit(sp *SPass, n *ASTNode) bool {
	if n == nil {
		return false
	}
	if v, ok := sp.memConstUint(n); ok && v == 0 {
		return true
	}
	if n.Type != NodeCompoundLiteral || len(n.Children) == 0 {
		return false
	}
	for _, ch := range n.Children {
		if v, ok := sp.memConstUint(ch); !ok || v != 0 {
			return false
		}
	}
	return true
}

func (f *funcState) spStmtZero(dst Addr, size int) {
	off := 0
	for off < size {
		chunk := 8
		for chunk > 1 && size-off < chunk {
			chunk /= 2
		}
		da := dst
		da.Disp += off
		da.Size = chunk
		f.encMovMemImm(da, "0", spStmtChunkTy(chunk))
		off += chunk
	}
}

// spStmtChunkTy returns a copy-width CType for byte moves (unsigned so
// loads zero-extend; the same width is stored back).
func spStmtChunkTy(size int) CType {
	switch size {
	case 8:
		return CType{Name: "long", Size: 8, Signed: true}
	case 4:
		return CType{Name: "unsigned int", Size: 4}
	case 2:
		return CType{Name: "unsigned short", Size: 2}
	default:
		return CType{Name: "unsigned char", Size: 1}
	}
}

// spStmtStripQuotes removes surrounding double quotes if present. Lexer
// STRING lexemes already exclude quotes, but this keeps the helper robust
// to both shapes.
func spStmtStripQuotes(s string) string {
	if len(s) >= 2 && strings.HasPrefix(s, "\"") && strings.HasSuffix(s, "\"") {
		return s[1 : len(s)-1]
	}
	return s
}
