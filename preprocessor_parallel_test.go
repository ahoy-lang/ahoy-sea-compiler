package main

import (
	"os"
	"strings"
	"testing"
)

func BenchmarkLargestConditionalGap(b *testing.B) {
	source, err := os.ReadFile("../bell/output/bell_unity.c")
	if err != nil {
		b.Skip(err)
	}
	src := string(source)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, ok := largestConditionalGap(src, 0); !ok {
			b.Fatal("no conditional gap")
		}
	}
}

func TestProcessFastMatchesSerial(t *testing.T) {
	var b strings.Builder
	b.Grow(2 << 20)
	b.WriteString("#define VALUE 7\n")
	for i := 0; i < 30000; i++ {
		switch i % 97 {
		case 0:
			b.WriteString("#if defined(VALUE)\nint x = VALUE;\n#endif\n")
		case 1:
			b.WriteString("#line 42 \"generated.c\"\ncall(a, b);\n")
		default:
			b.WriteString("int ordinary_line = 1; // comment\n")
		}
	}
	src := b.String()
	serial := NewPreprocessor()
	want, err := serial.Process(src)
	if err != nil {
		t.Fatal(err)
	}
	parallel := NewPreprocessor()
	got, err := parallel.processFast(src)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("parallel preprocessing differs: got %d bytes, want %d", len(got), len(want))
	}
}

func TestProcessFastTokensMatchesSerial(t *testing.T) {
	var b strings.Builder
	b.WriteString("#define VALUE 7\n")
	for i := 0; i < 40000; i++ {
		b.WriteString("call(value, VALUE, \"literal\");\n")
	}
	src := b.String()
	serial := NewPreprocessor()
	pp, err := serial.Process(src)
	if err != nil {
		t.Fatal(err)
	}
	want := NewLexer(pp).AllTokens()
	parallel := NewPreprocessor()
	got, err := parallel.processFastTokens(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("token count = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Type != want[i].Type || got[i].Lexeme != want[i].Lexeme {
			t.Fatalf("token %d = %v/%q, want %v/%q", i, got[i].Type, got[i].Lexeme, want[i].Type, want[i].Lexeme)
		}
	}
}

func TestProcessFastMiddleWithSerialTail(t *testing.T) {
	src := "#define VALUE 7\n" +
		strings.Repeat("int middle = VALUE;\n", 90000) +
		"#define TAIL 9\nint tail = TAIL;\n"
	start, end, ok := largestStateFreeGap(src)
	if !ok || strings.Contains(src[start:end], "#define") || !strings.HasPrefix(src[end:], "#define TAIL") {
		t.Fatalf("unsafe state-free gap: start=%d end=%d ok=%v tail=%q", start, end, ok, src[end:min(end+20, len(src))])
	}
	serial := NewPreprocessor()
	want, err := serial.Process(src)
	if err != nil {
		t.Fatal(err)
	}
	parallel := NewPreprocessor()
	got, err := parallel.processFast(src)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		at := 0
		for at < len(got) && at < len(want) && got[at] == want[at] {
			at++
		}
		t.Fatalf("middle/tail preprocessing differs at %d: got %d bytes, want %d\nGOT %q\nWANT %q", at, len(got), len(want), got[max(0, at-40):min(len(got), at+80)], want[max(0, at-40):min(len(want), at+80)])
	}
	wantTokens := NewLexer(want).AllTokens()
	gotTokens, err := parallel.processFastTokens(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotTokens) != len(wantTokens) {
		t.Fatalf("token count = %d, want %d", len(gotTokens), len(wantTokens))
	}
	for i := range wantTokens {
		if gotTokens[i].Type != wantTokens[i].Type || gotTokens[i].Lexeme != wantTokens[i].Lexeme {
			t.Fatalf("token %d = %v/%q, want %v/%q", i, gotTokens[i].Type, gotTokens[i].Lexeme, wantTokens[i].Type, wantTokens[i].Lexeme)
		}
	}
}

func TestProcessFastConditionalState(t *testing.T) {
	src := "#define X 1\n#if X\n" +
		strings.Repeat("int active = X;\n", 90000) +
		"#else\n" + strings.Repeat("int inactive = 99;\n", 110000) +
		"#endif\n#define TAIL 2\nint tail = TAIL;\n"
	serial := NewPreprocessor()
	want, err := serial.Process(src)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(want, "inactive") {
		t.Fatal("serial control-flow reference unexpectedly contains inactive branch")
	}
	parallel := NewPreprocessor()
	got, err := parallel.processFast(src)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		at := 0
		for at < len(got) && at < len(want) && got[at] == want[at] {
			at++
		}
		t.Fatalf("conditional preprocessing differs at %d: got %d bytes, want %d\nGOT %q\nWANT %q", at, len(got), len(want), got[max(0, at-40):min(len(got), at+80)], want[max(0, at-40):min(len(want), at+80)])
	}
	wantTokens := NewLexer(want).AllTokens()
	gotTokens, err := parallel.processFastTokens(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotTokens) != len(wantTokens) {
		t.Fatalf("token count = %d, want %d", len(gotTokens), len(wantTokens))
	}
	for i := range wantTokens {
		if gotTokens[i].Type != wantTokens[i].Type || gotTokens[i].Lexeme != wantTokens[i].Lexeme {
			t.Fatalf("token %d = %v/%q, want %v/%q", i, gotTokens[i].Type, gotTokens[i].Lexeme, wantTokens[i].Type, wantTokens[i].Lexeme)
		}
	}
}

func TestProcessFastLineMacroFallback(t *testing.T) {
	src := "#define X 1\n" + strings.Repeat("int x = __LINE__;\n", 200000)
	serial := NewPreprocessor()
	want, err := serial.Process(src)
	if err != nil {
		t.Fatal(err)
	}
	parallel := NewPreprocessor()
	got, err := parallel.processFast(src)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatal("__LINE__ input did not use the serial fallback")
	}
}
