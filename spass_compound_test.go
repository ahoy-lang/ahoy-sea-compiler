package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Regression: exAssignOp pinned the lvalue address in a frame slot but then
// used the slot itself as the target. `caps[h] *= 2` updated the pointer
// temporary, leaving the element unchanged; the Bell scene-save grow loop
// therefore spun forever in the -sea editor. Every lvalue shape goes through
// the same path, so cover indexed globals, pointer derefs, floats, bytes and
// struct members.
func TestSPassCompoundAssignmentStores(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "indexed global",
			src: `#include <stdio.h>
static int caps[4];
int main(void){ int h=1; caps[0]=1024; caps[h]=10; caps[h]*=2; printf("%d\n",caps[h]); return 0; }`,
			want: "20\n",
		},
		{
			name: "pointer deref",
			src: `#include <stdio.h>
int main(void){ int a[2]; a[1]=5; int *p=&a[1]; *p *= 3; printf("%d\n",a[1]); return 0; }`,
			want: "15\n",
		},
		{
			name: "double array",
			src: `#include <stdio.h>
int main(void){ double d[2]; d[1]=1.5; d[1]+=0.25; printf("%.2f\n",d[1]); return 0; }`,
			want: "1.75\n",
		},
		{
			name: "char array",
			src: `#include <stdio.h>
int main(void){ char c[2]; c[0]=10; c[0]+=5; printf("%d\n",(int)c[0]); return 0; }`,
			want: "15\n",
		},
		{
			name: "struct member",
			src: `#include <stdio.h>
struct S { int x; };
static struct S s;
int main(void){ s.x=7; s.x*=3; printf("%d\n",s.x); return 0; }`,
			want: "21\n",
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
			data, err := exec.Command(out).CombinedOutput()
			if err != nil {
				t.Fatalf("run: %v\n%s", err, data)
			}
			if strings.TrimRight(string(data), "\r\n") != strings.TrimRight(tc.want, "\r\n") {
				t.Fatalf("output = %q, want %q", data, tc.want)
			}
		})
	}
}
