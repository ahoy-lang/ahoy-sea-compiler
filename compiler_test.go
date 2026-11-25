package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

var (
	hexPtrRe   = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	decPtrRe   = regexp.MustCompile(`[0-9]{9,}`)
	decValueRe = regexp.MustCompile(`value=[0-9]+`)
)

// normalizeRunOutput makes pointer values and one fixture's raw decimal
// heap address stable across compilers/ASLR (the same normalization the
// Ahoy port's differential gate uses).
func normalizeRunOutput(s string) string {
	s = hexPtrRe.ReplaceAllString(s, "0xPTR")
	s = decPtrRe.ReplaceAllString(s, "DECPTR")
	// test_stmt_expr prints an intptr_t as `value=%ld`; heap addresses can
	// be 8 or 9 digits depending on ASLR, so normalize the whole field.
	s = decValueRe.ReplaceAllString(s, "value=DECPTR")
	return s
}

func runProgram(path string) (int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path)
	out, err := cmd.Output()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	return code, normalizeRunOutput(string(out))
}

var testBackends = []struct {
	name string
	args []string
}{
	{"default", nil},
	{"single-pass", []string{"-single-pass"}},
	{"token-pass", []string{"-token-pass"}},
}

// TestCases compares the exit code of each test_cases/*.c program when
// compiled by ahoy-sea against gcc. This mirrors the tcc test philosophy:
// the compiler is only correct if its output matches the reference compiler.
func TestCases(t *testing.T) {
	seaBin := "./ccompiler"
	if _, err := os.Stat(seaBin); err != nil {
		// Fall back to the prebuilt test binary.
		seaBin = "/tmp/ccompiler_test"
	}
	files, err := filepath.Glob("test_cases/*.c")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Skip("no test cases found")
	}
	for _, f := range files {
		f := f
		t.Run(filepath.Base(f), func(t *testing.T) {
			gccOut := filepath.Join(os.TempDir(), "gcc_"+filepath.Base(f))
			cmd := exec.Command("gcc", "-w", f, "-lm", "-o", gccOut)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("gcc compile failed: %v\n%s", err, out)
			}
			rcGcc, outGcc := runProgram(gccOut)

			for _, backend := range testBackends {
				seaOut := filepath.Join(os.TempDir(), "sea_"+backend.name+"_"+filepath.Base(f))
				args := append([]string{f}, backend.args...)
				args = append(args, "-o", seaOut)
				cmd := exec.Command(seaBin, args...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s compile failed: %v\n%s", backend.name, err, out)
				}
				rcSea, outSea := runProgram(seaOut)
				if rcSea != rcGcc {
					t.Errorf("%s: exit code sea=%d gcc=%d", backend.name, rcSea, rcGcc)
				}
				if outSea != outGcc {
					t.Errorf("%s: stdout mismatch\n sea=%q\ngcc=%q", backend.name, outSea, outGcc)
				}
			}
		})
	}
}

func TestBasicCompile(t *testing.T) {
	src := filepath.Join(os.TempDir(), "basic.c")
	os.WriteFile(src, []byte("#include <stdio.h>\nint main(){printf(\"hi\\n\");return 0;}\n"), 0644)
	out := filepath.Join(os.TempDir(), "basic_sea")
	seaBin := "./ccompiler"
	if _, err := os.Stat(seaBin); err != nil {
		seaBin = "/tmp/ccompiler_test"
	}
	cmd := exec.Command(seaBin, src, "-o", out)
	if outb, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile failed: %v\n%s", err, outb)
	}
	r := exec.Command(out)
	b, _ := r.Output()
	if string(b) != "hi\n" {
		t.Errorf("output = %q, want %q", string(b), "hi\n")
	}
	_ = fmt.Sprint
}
