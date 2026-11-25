package main

import (
	"fmt"
	"os"
	"testing"
)

func countNodes(n *ASTNode) int {
	if n == nil {
		return 0
	}
	c := 1
	for _, k := range n.Children {
		c += countNodes(k)
	}
	return c
}

func dumpAST(n *ASTNode, depth int, sb *[]string) {
	if n == nil || depth > 6 {
		return
	}
	*sb = append(*sb, fmt.Sprintf("%*s%v|%s|%s|%q", depth*2, "", n.Type, n.Name, n.VarName, n.Value))
	for _, k := range n.Children {
		dumpAST(k, depth+1, sb)
	}
}

func parseOne(t *testing.T, src, tag string) *ASTNode {
	t.Helper()
	os.Setenv("SEA_PARSE_PARALLEL", tag)
	defer os.Unsetenv("SEA_PARSE_PARALLEL")
	cp := NewCompilerPipeline(src, CompilerOptions{})
	cp.sourceFile = "/home/lee/Documents/gridstone/output/main_unity.c"
	pre, err := cp.runPreprocessor()
	if err != nil {
		t.Fatalf("pp: %v", err)
	}
	if err := cp.runParser(pre); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return cp.ast
}

func TestASTCompare(t *testing.T) {
	src, err := os.ReadFile("/home/lee/Documents/gridstone/output/main_unity.c")
	if err != nil {
		t.Skip(err)
	}
	seq := parseOne(t, string(src), "0")
	par := parseOne(t, string(src), "1")
	t.Logf("seq nodes=%d top=%d", countNodes(seq), len(seq.Children))
	t.Logf("par nodes=%d top=%d", countNodes(par), len(par.Children))
	var s1, s2 []string
	dumpAST(seq, 0, &s1)
	dumpAST(par, 0, &s2)
	if len(s1) != len(s2) {
		t.Logf("dump len differs: seq=%d par=%d", len(s1), len(s2))
	}
	n := len(s1)
	if len(s2) < n {
		n = len(s2)
	}
	diffs := 0
	for i := 0; i < n && i < 4000; i++ {
		if s1[i] != s2[i] {
			if diffs < 10 {
				t.Logf("diff at %d:\n  seq: %s\n  par: %s", i, s1[i], s2[i])
			}
			diffs++
		}
	}
	t.Logf("total diffs (first %d): %d", n, diffs)
}
