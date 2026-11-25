package main

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// Regression: a header-style `extern T name[];` followed by the real
// definition in the same TU used to leave the symbol UND. Bell's
// ahoy_shape_meshes hit this: the editor's first 3D preview dereferenced
// address 0 in ahoy_caster_shape.
func TestSPassExternThenDefinition(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "int array",
			src: `extern int g[];
int g[4] = {1, 2, 3, 4};
int main(void) { return g[2] == 3 ? 0 : 1; }`,
		},
		{
			name: "struct array",
			src: `typedef struct { int a; int b; } S;
extern S arr[];
S arr[2];
int main(void) { arr[1].a = 3; return arr[1].a == 3 ? 0 : 1; }`,
		},
		{
			name: "tentative then definition",
			src: `int g[4];
int g[4] = {5, 6, 7, 8};
int main(void) { return g[3] == 8 ? 0 : 1; }`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "prog")
			cp := NewCompilerPipeline(tc.src, CompilerOptions{SinglePass: true, UseFastAsm: true, NoDefaultRaylib: true})
			cp.sourceFile = filepath.Join(dir, "t.c")
			cp.outputFile = out
			if err := cp.Compile(); err != nil {
				t.Fatalf("compile: %v", err)
			}
			if err := exec.Command(out).Run(); err != nil {
				t.Fatalf("run: %v", err)
			}
		})
	}
}
