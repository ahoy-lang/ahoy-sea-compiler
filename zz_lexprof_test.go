package main

import (
	"os"
	"testing"
	"time"
)

func TestLexPerf(t *testing.T) {
	src, err := os.ReadFile("/home/lee/Documents/gridstone/output/main_unity.c")
	if err != nil {
		t.Skip(err)
	}
	// Preprocess to match pipeline input
	p := NewPreprocessor()
	p.AddIncludePath("/home/lee/Documents/clibs/raylib/src")
	pre, err := p.Process(string(src))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("preprocessed: %d bytes", len(pre))
	start := time.Now()
	toks := NewLexer(pre).AllTokens()
	t.Logf("AllTokens: %v tokens=%d", time.Since(start), len(toks))
}
