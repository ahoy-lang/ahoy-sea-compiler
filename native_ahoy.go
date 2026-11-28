package main

// Optional Phase 2 backend: a native fast path for a small, clearly bounded
// subset of Ahoy. It lowers the ahoy/pkg AST directly into sea's C AST and
// reuses spass (no generated C text, no C parser). Anything outside the
// subset falls back to the in-memory C bridge; -native-ahoy is opt-in.
//
// Supported today:
//   - self-contained .ahoy files (no imports, no structs/enums/globals)
//   - functions with int/float/f32/bool/char/string/void params + returns
//   - local declarations with explicit or literal-inferred types
//   - assignment (+ compound assignments as plain target = target op rhs)
//   - return, if/else, while, loop while, loop until, nested blocks
//   - integer/float/bool/string literals, identifiers, arithmetic,
//     comparisons, and/or/not/is/is not
//   - calls to other translated functions
//   - print(...) lowered to printf with a generated format string
//
// Everything else (arrays, dicts, member access, method calls, closures,
// defer, jobs, imports, switch, for-range, structs, enums, C interop, ...)
// returns an "unsupported" error and the caller continues with the C bridge.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ahoy"
)

type nativeTranslator struct {
	file       string
	funcSigs   map[string]*FunctionSignature
	funcReturn map[string]string // Ahoy function name -> C return spelling
	scopes     []map[string]string
	funcs      []*ASTNode
}

func (t *nativeTranslator) unsupported(format string, args ...interface{}) error {
	return fmt.Errorf("native Ahoy: "+format, args...)
}

// tryNativeAhoy returns handled=true when it attempted a native build. An
// error means the subset rejected the program (or codegen/link failed) and
// the caller should continue with the in-memory C bridge.
func tryNativeAhoy(input string, cfg ahoyRunConfig) (bool, error) {
	if cfg.AsmOnly || cfg.EmitC != "" {
		return false, nil
	}
	data, err := os.ReadFile(input)
	if err != nil {
		return false, nil
	}
	tokens := ahoy.Tokenize(string(data))
	ast, diags := ahoy.ParseSyntaxWithPath(tokens, input)
	if ast == nil || len(diags) > 0 {
		return true, fmt.Errorf("front-end reported %d syntax diagnostic(s)", len(diags))
	}
	// Cheap shape gate before the (relatively expensive) semantic pass:
	// real projects like Bell start with imports/structs and must fall back
	// immediately.
	for _, child := range ast.Children {
		switch child.Type {
		case ahoy.NODE_PROGRAM_DECLARATION:
		case ahoy.NODE_FUNCTION:
			if child.Method != nil {
				return true, fmt.Errorf("native Ahoy: methods are not supported yet")
			}
		default:
			return true, fmt.Errorf("native Ahoy: top-level construct type %d is not supported", child.Type)
		}
	}
	// Do not let the native fast path hide ordinary semantic errors: if the
	// normal checker has anything fatal to say, let the C bridge report it.
	if _, sem := ahoy.ParseLintWithPath(tokens, input); len(sem) > 0 {
		for _, d := range sem {
			if d.Severity != "warning" {
				return true, fmt.Errorf("semantic checker found errors; using the C bridge for diagnostics")
			}
		}
	}
	tr := &nativeTranslator{
		file:       input,
		funcSigs:   map[string]*FunctionSignature{},
		funcReturn: map[string]string{},
	}
	cAst, err := tr.translateProgram(ast)
	if err != nil {
		return true, err
	}
	return true, buildNativeProgram(cAst, tr, cfg)
}

func (t *nativeTranslator) translateProgram(ast *ahoy.ASTNode) (*ASTNode, error) {
	if ast == nil || ast.Type != ahoy.NODE_PROGRAM {
		return nil, t.unsupported("no program node")
	}
	// Pass 1: validate shape and record signatures so forward calls resolve.
	type fnInfo struct {
		node   *ahoy.ASTNode
		params []string
		pty    []string
		ret    string
		body   *ahoy.ASTNode
	}
	var infos []fnInfo
	haveMain := false
	for _, child := range ast.Children {
		switch child.Type {
		case ahoy.NODE_PROGRAM_DECLARATION:
			continue
		case ahoy.NODE_IMPORT_STATEMENT:
			return nil, t.unsupported("imports are not supported yet")
		case ahoy.NODE_FUNCTION:
			if child.Method != nil {
				return nil, t.unsupported("methods are not supported yet")
			}
			if len(child.Children) != 2 {
				return nil, t.unsupported("function %q has no body", child.Value)
			}
			paramsBlock, body := child.Children[0], child.Children[1]
			if paramsBlock.Type != ahoy.NODE_BLOCK || body.Type != ahoy.NODE_BLOCK {
				return nil, t.unsupported("function %q has an unsupported shape", child.Value)
			}
			ret, ok := nativeCType(child.DataType)
			if !ok {
				return nil, t.unsupported("return type %q of %q", child.DataType, child.Value)
			}
			if ret == "" {
				ret = "void"
			}
			var pnames, ptypes []string
			seen := map[string]bool{}
			for _, p := range paramsBlock.Children {
				if p.Type != ahoy.NODE_IDENTIFIER || p.Value == "" {
					return nil, t.unsupported("parameter shape in %q", child.Value)
				}
				if seen[p.Value] {
					return nil, t.unsupported("duplicate parameter %q", p.Value)
				}
				seen[p.Value] = true
				pt, ok := nativeCType(p.DataType)
				if !ok || pt == "void" {
					return nil, t.unsupported("parameter type %q of %q", p.DataType, p.Value)
				}
				pnames = append(pnames, p.Value)
				ptypes = append(ptypes, pt)
			}
			if child.Value == "main" {
				if len(pnames) != 0 {
					return nil, t.unsupported("main with parameters")
				}
				haveMain = true
			}
			if child.Value == "__ahoy_native_main" || child.Value == "printf" {
				return nil, t.unsupported("reserved function name %q", child.Value)
			}
			if _, dup := t.funcSigs[child.Value]; dup {
				return nil, t.unsupported("duplicate function %q", child.Value)
			}
			t.funcSigs[child.Value] = &FunctionSignature{ReturnType: ret, ParamTypes: append([]string{}, ptypes...)}
			t.funcReturn[child.Value] = ret
			infos = append(infos, fnInfo{node: child, params: pnames, pty: ptypes, ret: ret, body: body})
		default:
			return nil, t.unsupported("top-level construct type %d is not supported", child.Type)
		}
	}
	if len(infos) == 0 {
		return nil, t.unsupported("no functions")
	}

	// printf is the only external used by the subset.
	t.funcSigs["printf"] = &FunctionSignature{ReturnType: "int", ParamTypes: []string{"char*", "..."}}

	prog := &ASTNode{Type: NodeProgram}
	for _, info := range infos {
		fn, err := t.translateFunction(info.node, info.params, info.pty, info.ret, info.body)
		if err != nil {
			return nil, err
		}
		prog.Children = append(prog.Children, fn)
		if info.node.Value == "main" {
			prog.Children = append(prog.Children, nativeMainWrapper())
		}
	}
	if !haveMain {
		return nil, t.unsupported("no main function")
	}
	return prog, nil
}

func (t *nativeTranslator) translateFunction(fn *ahoy.ASTNode, pnames, ptypes []string, ret string, body *ahoy.ASTNode) (*ASTNode, error) {
	name := fn.Value
	if name == "main" {
		name = "__ahoy_native_main"
	}
	t.pushScope()
	for i, p := range pnames {
		t.declare(p, ptypes[i])
	}
	blk, err := t.translateBlock(body)
	t.popScope()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", fn.Value, err)
	}
	return &ASTNode{
		Type:            NodeFunction,
		Name:            name,
		ASTFunctionMeta: &ASTFunctionMeta{ReturnType: ret, Params: append([]string{}, pnames...), ParamTypes: append([]string{}, ptypes...)},
		Children:        []*ASTNode{blk},
	}, nil
}

// nativeMainWrapper links the Ahoy main (renamed) into the C entry point.
func nativeMainWrapper() *ASTNode {
	call := &ASTNode{Type: NodeCall, Name: "__ahoy_native_main"}
	return &ASTNode{
		Type:            NodeFunction,
		Name:            "main",
		ASTFunctionMeta: &ASTFunctionMeta{ReturnType: "int"},
		Children: []*ASTNode{{Type: NodeBlock, Children: []*ASTNode{
			{Type: NodeExprStmt, Children: []*ASTNode{call}},
			{Type: NodeReturn, Children: []*ASTNode{{Type: NodeNumber, Value: "0", DataType: "int"}}},
		}}},
	}
}

func (t *nativeTranslator) pushScope() { t.scopes = append(t.scopes, map[string]string{}) }
func (t *nativeTranslator) popScope()  { t.scopes = t.scopes[:len(t.scopes)-1] }
func (t *nativeTranslator) declare(name, ty string) {
	if len(t.scopes) == 0 {
		t.pushScope()
	}
	t.scopes[len(t.scopes)-1][name] = ty
}
func (t *nativeTranslator) lookup(name string) (string, bool) {
	for i := len(t.scopes) - 1; i >= 0; i-- {
		if ty, ok := t.scopes[i][name]; ok {
			return ty, true
		}
	}
	return "", false
}

func (t *nativeTranslator) translateBlock(n *ahoy.ASTNode) (*ASTNode, error) {
	if n.Type != ahoy.NODE_BLOCK {
		return nil, t.unsupported("expected block, got node type %d", n.Type)
	}
	t.pushScope()
	defer t.popScope()
	out := &ASTNode{Type: NodeBlock}
	for _, child := range n.Children {
		s, err := t.translateStmt(child)
		if err != nil {
			return nil, err
		}
		if s != nil {
			out.Children = append(out.Children, s)
		}
	}
	return out, nil
}

func (t *nativeTranslator) translateStmt(n *ahoy.ASTNode) (*ASTNode, error) {
	switch n.Type {
	case ahoy.NODE_VARIABLE_DECLARATION:
		return t.translateVarDecl(n)
	case ahoy.NODE_ASSIGNMENT:
		a, err := t.translateAssign(n)
		if err != nil {
			return nil, err
		}
		// Sea statements wrap expressions; a bare NodeAssignment only
		// exists as an expression child of NodeExprStmt.
		return &ASTNode{Type: NodeExprStmt, Children: []*ASTNode{a}}, nil
	case ahoy.NODE_RETURN_STATEMENT:
		if len(n.Children) == 0 {
			return &ASTNode{Type: NodeReturn}, nil
		}
		if len(n.Children) != 1 {
			return nil, t.unsupported("multi-value return")
		}
		e, _, err := t.translateExpr(n.Children[0])
		if err != nil {
			return nil, err
		}
		return &ASTNode{Type: NodeReturn, Children: []*ASTNode{e}}, nil
	case ahoy.NODE_IF_STATEMENT:
		if len(n.Children) < 2 || len(n.Children) > 3 {
			return nil, t.unsupported("if shape")
		}
		cond, _, err := t.translateExpr(n.Children[0])
		if err != nil {
			return nil, err
		}
		thenBlk, err := t.translateBlock(n.Children[1])
		if err != nil {
			return nil, err
		}
		out := &ASTNode{Type: NodeIf, Children: []*ASTNode{cond, thenBlk}}
		if len(n.Children) == 3 {
			els := n.Children[2]
			if els.Type == ahoy.NODE_IF_STATEMENT {
				inner, err := t.translateStmt(els)
				if err != nil {
					return nil, err
				}
				out.Children = append(out.Children, &ASTNode{Type: NodeBlock, Children: []*ASTNode{inner}})
			} else {
				eb, err := t.translateBlock(els)
				if err != nil {
					return nil, err
				}
				out.Children = append(out.Children, eb)
			}
		}
		return out, nil
	case ahoy.NODE_WHILE_LOOP:
		if len(n.Children) != 2 {
			return nil, t.unsupported("while shape")
		}
		cond, _, err := t.translateExpr(n.Children[0])
		if err != nil {
			return nil, err
		}
		body, err := t.translateBlock(n.Children[1])
		if err != nil {
			return nil, err
		}
		return &ASTNode{Type: NodeWhile, Children: []*ASTNode{cond, body}}, nil
	case ahoy.NODE_EXPRESSION:
		if len(n.Children) != 1 {
			return nil, t.unsupported("expression statement shape")
		}
		e, _, err := t.translateExpr(n.Children[0])
		if err != nil {
			return nil, err
		}
		return &ASTNode{Type: NodeExprStmt, Children: []*ASTNode{e}}, nil
	case ahoy.NODE_CALL:
		e, _, err := t.translateExpr(n)
		if err != nil {
			return nil, err
		}
		return &ASTNode{Type: NodeExprStmt, Children: []*ASTNode{e}}, nil
	case ahoy.NODE_BLOCK:
		return t.translateBlock(n)
	case ahoy.NODE_HALT, ahoy.NODE_NEXT:
		return nil, t.unsupported("halt/next")
	default:
		return nil, t.unsupported("statement type %d", n.Type)
	}
}

func (t *nativeTranslator) translateVarDecl(n *ahoy.ASTNode) (*ASTNode, error) {
	name := n.Value
	if name == "" {
		return nil, t.unsupported("unnamed declaration")
	}
	if _, exists := t.scopes[len(t.scopes)-1][name]; exists {
		return nil, t.unsupported("redeclaration of %q in the same scope", name)
	}
	var cty string
	if strings.TrimSpace(n.DataType) != "" {
		var ok bool
		cty, ok = nativeCType(n.DataType)
		if !ok || cty == "void" {
			return nil, t.unsupported("variable type %q", n.DataType)
		}
	}
	out := &ASTNode{Type: NodeVarDecl, VarName: name, ASTVarMeta: &ASTVarMeta{}}
	if len(n.Children) > 0 {
		if len(n.Children) != 1 {
			return nil, t.unsupported("multi-value declaration %q", name)
		}
		e, ety, err := t.translateExpr(n.Children[0])
		if err != nil {
			return nil, err
		}
		if cty == "" {
			cty = ety
		}
		if cty == "void" {
			return nil, t.unsupported("void initializer for %q", name)
		}
		out.Children = []*ASTNode{e}
	}
	if cty == "" {
		return nil, t.unsupported("cannot infer type of %q", name)
	}
	out.DataType = cty
	t.declare(name, cty)
	return out, nil
}

func (t *nativeTranslator) translateAssign(n *ahoy.ASTNode) (*ASTNode, error) {
	name := n.Value
	if name == "" {
		return nil, t.unsupported("assignment to a non-name lvalue (arrays/members/dicts)")
	}
	if len(n.Children) != 1 {
		return nil, t.unsupported("assignment shape for %q", name)
	}
	ty, ok := t.lookup(name)
	if !ok {
		return nil, t.unsupported("assignment to undeclared %q", name)
	}
	rhs, _, err := t.translateExpr(n.Children[0])
	if err != nil {
		return nil, err
	}
	_ = ty
	return &ASTNode{
		Type:     NodeAssignment,
		Operator: "=",
		Children: []*ASTNode{{Type: NodeIdentifier, VarName: name}, rhs},
	}, nil
}

func (t *nativeTranslator) translateExpr(n *ahoy.ASTNode) (*ASTNode, string, error) {
	switch n.Type {
	case ahoy.NODE_IDENTIFIER:
		ty, ok := t.lookup(n.Value)
		if !ok {
			return nil, "", t.unsupported("unknown identifier %q", n.Value)
		}
		return &ASTNode{Type: NodeIdentifier, VarName: n.Value, DataType: ty}, ty, nil
	case ahoy.NODE_NUMBER:
		cty := "int"
		if strings.Contains(n.DataType, "float") || strings.ContainsAny(n.Value, ".eE") {
			cty = "double"
		}
		return &ASTNode{Type: NodeNumber, Value: n.Value, DataType: cty}, cty, nil
	case ahoy.NODE_STRING, ahoy.NODE_RAW_STRING:
		return &ASTNode{Type: NodeString, Value: n.Value}, "char*", nil
	case ahoy.NODE_BOOLEAN:
		v := "0"
		if n.Value == "true" || n.Value == "1" {
			v = "1"
		}
		return &ASTNode{Type: NodeNumber, Value: v, DataType: "int"}, "bool", nil
	case ahoy.NODE_UNARY_OP:
		return t.translateUnary(n)
	case ahoy.NODE_BINARY_OP:
		return t.translateBinary(n)
	case ahoy.NODE_CALL:
		return t.translateCall(n)
	default:
		return nil, "", t.unsupported("expression type %d", n.Type)
	}
}

func (t *nativeTranslator) translateUnary(n *ahoy.ASTNode) (*ASTNode, string, error) {
	if len(n.Children) != 1 {
		return nil, "", t.unsupported("unary shape")
	}
	op := n.Value
	switch op {
	case "not":
		op = "!"
	case "-", "+":
	default:
		return nil, "", t.unsupported("unary operator %q", op)
	}
	e, ty, err := t.translateExpr(n.Children[0])
	if err != nil {
		return nil, "", err
	}
	if op == "!" {
		return &ASTNode{Type: NodeUnaryOp, Operator: op, Children: []*ASTNode{e}}, "bool", nil
	}
	return &ASTNode{Type: NodeUnaryOp, Operator: op, Children: []*ASTNode{e}}, ty, nil
}

func (t *nativeTranslator) translateBinary(n *ahoy.ASTNode) (*ASTNode, string, error) {
	if len(n.Children) != 2 {
		return nil, "", t.unsupported("binary shape")
	}
	op := strings.TrimSpace(n.Value)
	cop := op
	switch op {
	case "is":
		cop = "=="
	case "is not":
		cop = "!="
	case "and":
		cop = "&&"
	case "or":
		cop = "||"
	case "+", "-", "*", "/", "%", ">", "<", ">=", "<=", "==", "!=":
	default:
		return nil, "", t.unsupported("binary operator %q", op)
	}
	l, lt, err := t.translateExpr(n.Children[0])
	if err != nil {
		return nil, "", err
	}
	r, rt, err := t.translateExpr(n.Children[1])
	if err != nil {
		return nil, "", err
	}
	if strings.HasPrefix(lt, "char*") || strings.HasPrefix(rt, "char*") {
		// String comparison/concatenation needs the Ahoy runtime helpers.
		return nil, "", t.unsupported("string operator %q", op)
	}
	resTy := "int"
	switch cop {
	case "==", "!=", ">", "<", ">=", "<=", "&&", "||":
		resTy = "bool"
	default:
		if lt == "double" || rt == "double" {
			resTy = "double"
		} else if lt == "float" || rt == "float" {
			resTy = "float"
		}
	}
	return &ASTNode{Type: NodeBinaryOp, Operator: cop, Children: []*ASTNode{l, r}}, resTy, nil
}

func (t *nativeTranslator) translateCall(n *ahoy.ASTNode) (*ASTNode, string, error) {
	name := n.Value
	if name == "print" {
		return t.translatePrint(n)
	}
	ret, ok := t.funcReturn[name]
	if !ok {
		return nil, "", t.unsupported("external call %q (only translated Ahoy functions and print are supported)", name)
	}
	call := &ASTNode{Type: NodeCall, Name: name}
	for _, a := range n.Children {
		e, _, err := t.translateExpr(a)
		if err != nil {
			return nil, "", err
		}
		call.Children = append(call.Children, e)
	}
	return call, ret, nil
}

func (t *nativeTranslator) translatePrint(n *ahoy.ASTNode) (*ASTNode, string, error) {
	var specs []string
	call := &ASTNode{Type: NodeCall, Name: "printf"}
	args := n.Children
	if len(args) == 0 {
		specs = []string{"\\n"}
	} else {
		for i, a := range args {
			e, ty, err := t.translateExpr(a)
			if err != nil {
				return nil, "", err
			}
			var spec string
			switch ty {
			case "int", "bool":
				spec = "%d"
			case "float", "double":
				spec = "%g"
			case "char":
				spec = "%c"
			case "char*":
				spec = "%s"
			default:
				return nil, "", t.unsupported("print of %s", ty)
			}
			if i > 0 {
				specs = append(specs, " ")
			}
			specs = append(specs, spec)
			call.Children = append(call.Children, e)
		}
		if len(args) > 0 {
			specs = append(specs, "\\n")
		}
	}
	format := &ASTNode{Type: NodeString, Value: strings.Join(specs, "")}
	call.Children = append([]*ASTNode{format}, call.Children...)
	return call, "void", nil
}

// nativeCType maps Ahoy spellings to the C spelling sea understands.
func nativeCType(dt string) (string, bool) {
	s := strings.TrimSpace(dt)
	if strings.Contains(s, ",") {
		return "", false // multi-return
	}
	switch s {
	case "":
		return "", true
	case "void":
		return "void", true
	case "int", "i32", "u32", "uint":
		return "int", true
	case "long", "i64", "u64":
		return "long", true
	case "short", "i16", "u16":
		return "short", true
	case "char", "i8", "u8":
		return "char", true
	case "float", "double", "f64":
		return "double", true
	case "f32":
		return "float", true
	case "bool":
		return "bool", true
	case "string", "str":
		return "char*", true
	}
	return "", false
}

// buildNativeProgram generates and links the object from the translated AST.
func buildNativeProgram(ast *ASTNode, tr *nativeTranslator, cfg ahoyRunConfig) error {
	sp := NewSPass(map[string]*StructDef{}, map[string]string{}, map[string]int{}, tr.funcSigs, nil, cfg.Options.OptimizationLevel)
	if err := sp.genTU(ast); err != nil {
		return fmt.Errorf("native codegen: %w", err)
	}
	defer sp.startFnCacheWrite()()
	obj := sp.finish()
	if obj == nil {
		return fmt.Errorf("native codegen produced no object")
	}
	f, err := os.CreateTemp("", "ahoy_native_*.o")
	if err != nil {
		return err
	}
	objFile := f.Name()
	f.Close()
	if err := obj.WriteELF(objFile); err != nil {
		os.Remove(objFile)
		return err
	}
	if dir := filepath.Dir(cfg.Output); dir != "" && dir != "." {
		os.MkdirAll(dir, 0755)
	}
	opts := cfg.Options
	opts.NoDefaultRaylib = true
	cp := NewCompilerPipeline("", opts)
	cp.outputFile = cfg.Output
	cp.sourceFile = filepath.Join(filepath.Dir(cfg.Output), "<native-ahoy>")
	if err := cp.linkWithGCC([]string{"-no-pie", objFile, "-o", cfg.Output}, cfg.Output, time.Now(), objFile); err != nil {
		return fmt.Errorf("native link: %w", err)
	}
	return nil
}
