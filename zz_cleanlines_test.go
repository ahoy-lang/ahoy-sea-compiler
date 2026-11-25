package main

import (
	"os"
	"strings"
	"testing"
)

func TestSplitCleanedLinesMatchesOldChain(t *testing.T) {
	src := "#define A 1 // trailing\n" +
		"int f(void) { char* s = \"a//b /* not a comment */\"; return 0; }\n" +
		"/* block\n   comment */ int g = 1 + \\\n 2;\n" +
		"char* t = \"x\\\ny\";\n" +
		"/* cont \\\n inside */ int h;\n" +
		"int k = '\\''; // quote\n" +
		"\n"
	got := strings.Join(splitCleanedLines(src), "\n")
	want := stripComments(joinContinuedLines(src))
	if got != want {
		t.Fatalf("synthetic mismatch:\n got=%q\nwant=%q", got, want)
	}

	path := "../bell/output/bell_unity.c"
	b, err := os.ReadFile(path)
	if err != nil {
		t.Skip("no bell unity:", err)
	}
	got = strings.Join(splitCleanedLines(string(b)), "\n")
	want = stripComments(joinContinuedLines(string(b)))
	if got != want {
		// report first differing offset
		n := len(got)
		if len(want) < n {
			n = len(want)
		}
		at := -1
		for i := 0; i < n; i++ {
			if got[i] != want[i] {
				at = i
				break
			}
		}
		t.Fatalf("unity mismatch at byte %d (lens %d/%d)\n got=%.80q\nwant=%.80q", at, len(got), len(want), got[max(0, at-40):at+40], want[max(0, at-40):at+40])
	}
}
