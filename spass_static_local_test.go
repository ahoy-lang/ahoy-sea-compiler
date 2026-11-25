package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Regression: function-static locals must live in .bss/.data, not on the
// frame. Bell's ahoy_xf_ok() returns a `static AhoyArray* a` guarded by a
// one-shot `static int ready`; with a frame slot each call rebuilt an empty
// array, so a later `ok[i] = false` tripped Ahoy's bounds check.
func TestSPassStaticLocalsPersist(t *testing.T) {
	const src = `#include <stdio.h>
static int next_id(void) {
    static int counter;
    counter = counter + 1;
    return counter;
}
static const char* tag(void) {
    static const char digits[] = "0123456789abcdef";
    return digits;
}
int main(void) {
    printf("%d %d %d %s\n", next_id(), next_id(), next_id(), tag());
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
	if got := strings.TrimSpace(string(data)); got != "1 2 3 0123456789abcdef" {
		t.Fatalf("output = %q, want %q", got, "1 2 3 0123456789abcdef")
	}
}
