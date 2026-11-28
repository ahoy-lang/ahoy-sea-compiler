package main

import (
	"strings"
	"testing"
)

func TestParseArrayCompoundLiteral(t *testing.T) {
	for _, src := range []string{
		`void f(void) { intptr_t *p = (intptr_t[]){1, 2}; }`,
		`void f(void) { intptr_t *p = (intptr_t[]){ }; }`,
		`void f(void) { int *p = (int[2]){1, 2}; }`,
	} {
		p := NewParser(src)
		ast, err := p.Parse()
		if err != nil {
			t.Fatalf("Parse(%q): %v", src, err)
		}
		var find func(*ASTNode) *ASTNode
		find = func(n *ASTNode) *ASTNode {
			if n.Type == NodeCompoundLiteral {
				return n
			}
			for _, c := range n.Children {
				if got := find(c); got != nil {
					return got
				}
			}
			return nil
		}
		var findDecl func(*ASTNode) *ASTNode
		findDecl = func(n *ASTNode) *ASTNode {
			if n.Type == NodeVarDecl && n.VarName == "p" {
				return n
			}
			for _, c := range n.Children {
				if got := findDecl(c); got != nil {
					return got
				}
			}
			return nil
		}
		if decl := findDecl(ast); decl == nil || decl.ArraySize != 0 || len(decl.Dims) != 0 {
			t.Fatalf("Parse(%q): pointer declarator became array: %#v", src, decl)
		}
		if lit := find(ast); lit == nil || !strings.Contains(lit.DataType, "[") {
			t.Fatalf("Parse(%q): compound literal = %#v", src, lit)
		}
	}
}
