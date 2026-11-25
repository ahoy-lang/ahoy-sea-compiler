package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestTokenPassBasic verifies the token-stream backend (-token-pass) on a
// small deterministic C subset, comparing its exit code against gcc and
// confirming it actually uses the token backend (not the AST fallback).
func TestTokenPassBasic(t *testing.T) {
	seaBin := "./ccompiler"
	if _, err := os.Stat(seaBin); err != nil {
		seaBin = "/tmp/ccompiler_test"
	}
	src := filepath.Join(os.TempDir(), "tp_basic_test.c")
	program := `struct P { int a; int b; };
int add(int a,int b){return a+b;}
int fib(int n){if(n<2)return n;return fib(n-1)+fib(n-2);}
int main(void){
  int x=add(10,5); if(x!=15)return 1;
  if(fib(10)!=55)return 2;
  int y=0; while(y<3) y=y+1; if(y!=3)return 4;
  for(int i=0;i<3;i++){ y+=1; } if(y!=6)return 5;
  x*=2; if(x!=30)return 6;
  int t = x>20 ? 1 : 0; if(t!=1)return 7;
  struct P p; p.a=3; p.b=4; if(p.a+p.b!=7)return 8;
  struct P *q=&p; if(q->a!=3)return 9;
  int se = ({ int u=2; int w=5; u*w; }); if(se!=10)return 10;
  return 0;
}`
	if err := os.WriteFile(src, []byte(program), 0644); err != nil {
		t.Fatal(err)
	}
	seaOut := filepath.Join(os.TempDir(), "tp_basic_sea")
	gccOut := filepath.Join(os.TempDir(), "tp_basic_gcc")

	cmd := exec.Command(seaBin, src, "-o", seaOut, "-token-pass")
	cmd.Env = append(os.Environ(), "SEA_TOKENDBG=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("token-pass compile failed: %v\n%s", err, out)
	}
	if !contains(string(out), "used token backend") {
		t.Fatalf("token backend was not used (fell back to AST):\n%s", out)
	}

	cmd = exec.Command("gcc", src, "-o", gccOut)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gcc compile failed: %v\n%s", err, out)
	}

	rsea := exec.Command(seaOut)
	rsea.Run()
	rgcc := exec.Command(gccOut)
	rgcc.Run()
	if rsea.ProcessState.ExitCode() != rgcc.ProcessState.ExitCode() {
		t.Errorf("exit code mismatch: token=%d gcc=%d", rsea.ProcessState.ExitCode(), rgcc.ProcessState.ExitCode())
	}
}

// TestTokenPassFallback verifies that unsupported constructs fall back to
// the AST backend and still produce a working binary.
func TestTokenPassFallback(t *testing.T) {
	seaBin := "./ccompiler"
	if _, err := os.Stat(seaBin); err != nil {
		seaBin = "/tmp/ccompiler_test"
	}
	src := filepath.Join(os.TempDir(), "tp_fallback_test.c")
	// unsigned long long division is outside the token subset -> must fall
	// back to the AST path.
	program := `unsigned long long f(unsigned long long x){return x/3;} int main(void){return (int)f(12)-4;}`
	if err := os.WriteFile(src, []byte(program), 0644); err != nil {
		t.Fatal(err)
	}
	seaOut := filepath.Join(os.TempDir(), "tp_fb_sea")
	gccOut := filepath.Join(os.TempDir(), "tp_fb_gcc")

	cmd := exec.Command(seaBin, src, "-o", seaOut, "-token-pass")
	cmd.Env = append(os.Environ(), "SEA_TOKENDBG=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("token-pass compile failed: %v\n%s", err, out)
	}
	if !contains(string(out), "fell back to AST backend") {
		t.Fatalf("expected AST fallback:\n%s", out)
	}
	cmd = exec.Command("gcc", src, "-o", gccOut)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gcc compile failed: %v\n%s", err, out)
	}
	rsea := exec.Command(seaOut)
	rsea.Run()
	rgcc := exec.Command(gccOut)
	rgcc.Run()
	if rsea.ProcessState.ExitCode() != rgcc.ProcessState.ExitCode() {
		t.Errorf("exit code mismatch: token-fallback=%d gcc=%d", rsea.ProcessState.ExitCode(), rgcc.ProcessState.ExitCode())
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
