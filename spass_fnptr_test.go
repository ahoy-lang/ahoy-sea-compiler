package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Regression: `(*fp)(...)` must call the function pointer value directly.
// Loading through the pointer reads code bytes and builds a bogus target.
func TestSPassExplicitFunctionPointerCalls(t *testing.T) {
	const src = `
static int hits = 0;
static void bump(void) { hits++; }
static void (*g_cb)(void) = bump;
static void invoke(void (*cb)(void)) { (*cb)(); }
int main(void) {
    invoke(bump);
    (*g_cb)();
    return hits == 2 ? 0 : 1;
}`
	dir := t.TempDir()
	out := filepath.Join(dir, "prog")
	cp := NewCompilerPipeline(src, CompilerOptions{SinglePass: true, UseFastAsm: true, NoDefaultRaylib: true})
	cp.sourceFile = filepath.Join(dir, "t.c")
	cp.outputFile = out
	if err := cp.Compile(); err != nil {
		t.Fatalf("compile: %v", err)
	}
	if err := exec.Command(out).Run(); err != nil {
		t.Fatalf("run: %v", err)
	}
}

// Regression: bell's engine/glue.h declares a local function pointer
// (`void (*finish)(void);`) inside ahoy_gfx_finish. The parser used to fail
// with "expected identifier", so `./run.sh editor -sea` could not compile
// at all. Function-pointer declarators are now parsed as plain pointers;
// casts and indirect calls through them must keep working.
func TestSPassFunctionPointers(t *testing.T) {
	const src = `#include <stdio.h>
static int twice(int x) { return x * 2; }
static int (*g_hook)(int) = twice;
static int call_local(int v) {
    int (*fn)(int);
    fn = (int (*)(int))twice;
    return fn(v);
}
int main(void) {
    int (*fn)(int);
    fn = (int (*)(int))twice;
    printf("%d %d %d\n", fn(21), call_local(6), g_hook(4));
    return 0;
}`
	dir := t.TempDir()
	out := filepath.Join(dir, "prog")
	cp := NewCompilerPipeline(src, CompilerOptions{SinglePass: true, UseFastAsm: true, NoDefaultRaylib: true})
	cp.sourceFile = filepath.Join(dir, "t.c")
	cp.outputFile = out
	if err := cp.Compile(); err != nil {
		t.Fatalf("compile: %v", err)
	}
	data, err := exec.Command(out).CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, data)
	}
	if got := strings.TrimSpace(string(data)); got != "42 12 8" {
		t.Fatalf("output = %q, want %q", got, "42 12 8")
	}
}
