package sea

import (
	"strings"
	"testing"
)

// Typed IR emits function-pointer typedefs whose return type is a large
// struct. Keeping only "void*" made indirect calls lose the hidden sret
// pointer and miscompile the editor.
func TestFnPtrTypedefKeepsReturnType(t *testing.T) {
	src := `typedef struct S { int x; } S; typedef S (*fn)(S); int main(void) { return 0; }`
	p := NewParser(src)
	if _, err := p.Parse(); err != nil {
		t.Fatal(err)
	}
	got := p.typedefs["fn"]
	if got == "" || got[len(got)-1] != '*' || !strings.Contains(got, "S") {
		t.Fatalf("fn typedef = %q, want a pointer to the struct return type", got)
	}
}

// Typed IR emits `(struct Name*){ 0 }` to zero a pointer field. Treating it as
// an aggregate looked up a struct literally named "Name*".
func TestPointerCompoundLiteralIsCast(t *testing.T) {
	src := `typedef struct S { int x; } S; void f(void) { S *p = (struct S*){ 0 }; (void)p; }`
	p := NewParser(src)
	ast, err := p.Parse()
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	var walk func(*ASTNode)
	walk = func(n *ASTNode) {
		if n.Type == NodeCompoundLiteral {
			found = true
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(ast)
	if found {
		t.Fatal("pointer compound literal was not lowered to a cast")
	}
}
