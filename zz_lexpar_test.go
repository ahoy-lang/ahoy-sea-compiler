package main

import (
	"strings"
	"testing"
)

// Parallel lexing must produce exactly the serial token stream. The source
// deliberately has strings containing // and /*, hex/float literals, char
// constants, preprocessor lines, and blank lines (comments/continuations
// are already removed before AllTokens in the real pipeline).
func TestParallelLexerMatchesSerial(t *testing.T) {
	var b strings.Builder
	b.WriteString("#line 1 \"gen.c\"\n")
	for i := 0; i < 40000; i++ {
		b.WriteString("int f")
		b.WriteString(itoaSp(i))
		b.WriteString("(int x) { char* s = \"a//b/*c*/d\"; if (x) return 0x1f + 'a'; else return x - 1; }\n")
		if i%97 == 0 {
			b.WriteString("\n#line 123 \"other.ahoy\"\n\n")
		}
	}
	src := b.String()
	if len(src) < (1 << 20) {
		t.Fatalf("fixture too small: %d", len(src))
	}
	serial := NewLexer(src).allTokensSerial()
	parallel := NewLexer(src).AllTokens()
	if len(serial) != len(parallel) {
		t.Fatalf("token count serial=%d parallel=%d", len(serial), len(parallel))
	}
	for i := range serial {
		if serial[i].Type != parallel[i].Type || serial[i].Lexeme != parallel[i].Lexeme || serial[i].Line != parallel[i].Line {
			t.Fatalf("token %d differs: serial=%+v parallel=%+v", i, serial[i], parallel[i])
		}
	}
}
