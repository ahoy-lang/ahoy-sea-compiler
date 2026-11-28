package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreprocessorQuotedIncludePrefersIncluderDirectory(t *testing.T) {
	root := t.TempDir()
	includeDir := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "outer.h"), `#include "value.h"`)
	write(filepath.Join(root, "value.h"), `int from_local_header;`)
	write(filepath.Join(includeDir, "value.h"), `int from_include_path;`)

	p := NewPreprocessor()
	// The conflicting -I directory deliberately precedes the outer header's
	// directory. Quoted includes must still resolve beside the includer.
	p.AddIncludePath(includeDir)
	p.AddIncludePath(root)
	out, err := p.Process(`#include "outer.h"`)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !strings.Contains(out, "from_local_header") || strings.Contains(out, "from_include_path") {
		t.Fatalf("quoted include resolved incorrectly:\n%s", out)
	}
}

func TestPreprocessorAngleIncludeUsesIncludePaths(t *testing.T) {
	root := t.TempDir()
	includeDir := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "outer.h"), `#include <value.h>`)
	write(filepath.Join(root, "value.h"), `int from_local_header;`)
	write(filepath.Join(includeDir, "value.h"), `int from_include_path;`)

	p := NewPreprocessor()
	p.AddIncludePath(includeDir)
	p.AddIncludePath(root)
	out, err := p.Process(`#include "outer.h"`)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !strings.Contains(out, "from_include_path") || strings.Contains(out, "from_local_header") {
		t.Fatalf("angle include resolved incorrectly:\n%s", out)
	}
}
