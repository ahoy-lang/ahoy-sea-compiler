package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"
)

func BenchmarkHeaderFrontEnd(b *testing.B) {
	entries, err := os.ReadDir("header-cache")
	if err != nil || len(entries) == 0 {
		b.Skip("no header cache")
	}
	var data *headerCacheData
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".gob") {
			data, _ = loadHeaderCache(filepath.Join("header-cache", entry.Name()))
			break
		}
	}
	if data == nil {
		b.Skip("invalid header cache")
	}
	zr, err := gzip.NewReader(bytes.NewReader(data.CommonPP))
	if err != nil {
		b.Fatal(err)
	}
	pp, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil {
		b.Fatal(err)
	}
	src := unsafe.String(unsafe.SliceData(pp), len(pp))
	b.Run("lex", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = NewLexer(src).AllTokens()
		}
	})
	tokens := NewLexer(src).AllTokens()
	b.Run("parse", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			p := NewParserFromTokens(tokens)
			if _, err := p.Parse(); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestSplitHeaderCacheSourceLayouts(t *testing.T) {
	body := strings.Repeat("int generated_function(void) { return 1; }\n", 60000)
	for name, prefix := range map[string]string{
		"initial includes": "#include \"a.h\"\n#include \"b.h\"\nint shared;\n",
		"inlined header":   "int shared;\nstatic int helper(void) { return 1; }\n",
	} {
		t.Run(name, func(t *testing.T) {
			// Pad the prefix without adding directives so it crosses the
			// minimum size while remaining a valid top-level declaration.
			prefix += strings.Repeat("int shared_padding;\n", 10000)
			prefix += "#define VALUE 1\n"
			src := prefix + body
			common, suffix, ok := splitHeaderCacheSource(src)
			if !ok {
				t.Fatal("split rejected")
			}
			if common != prefix || suffix != body {
				t.Fatalf("wrong boundary: common=%d suffix=%d", len(common), len(suffix))
			}
		})
	}
}

func TestSplitHeaderCacheSourceMiddleGap(t *testing.T) {
	prefix := strings.Repeat("int padding;\n", 10000) + "#define START 1\n"
	middle := strings.Repeat("int f(void) { return START; }\n", 80000)
	tail := "#define END 1\nint tail = END;\n"
	common, body, ok := splitHeaderCacheSource(prefix + middle + tail)
	if !ok || common != prefix || body != middle+tail {
		t.Fatalf("split = (%d, %d, %v), want (%d, %d, true)", len(common), len(body), ok, len(prefix), len(middle)+len(tail))
	}
}

func TestSplitHeaderCacheSourceNestedBodyFallback(t *testing.T) {
	prefix := strings.Repeat("int padding;\n", 10000) + "#define START 1\n"
	body := "#if 1\n" + strings.Repeat("int f(void) { return START; }\n", 80000) + "#endif\n#define TAIL 1\n"
	common, suffix, ok := splitHeaderCacheSource(prefix + body)
	if !ok || common != prefix || suffix != body {
		t.Fatalf("split = (%d, %d, %v), want (%d, %d, true)", len(common), len(suffix), ok, len(prefix), len(body))
	}
}

func TestSplitHeaderCacheSourceIgnoresDirectiveBraces(t *testing.T) {
	prefix := strings.Repeat("int padding;\n", 10000) + "#define OPEN {\n#define CLOSE }\n"
	body := strings.Repeat("int f(void) { return 0; }\n", 80000)
	common, suffix, ok := splitHeaderCacheSource(prefix + body)
	if !ok || common != prefix || suffix != body {
		t.Fatalf("split = (%d, %d, %v), want (%d, %d, true)", len(common), len(suffix), ok, len(prefix), len(body))
	}
}
