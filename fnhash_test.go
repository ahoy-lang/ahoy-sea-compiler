package main

import (
	"hash/fnv"
	"io"
	"strconv"
	"testing"
)

func TestHashFnTokensMatchesReference(t *testing.T) {
	toks := []Token{
		{Type: IDENTIFIER, Lexeme: "alpha"}, {Type: LPAREN, Lexeme: "("},
		{Type: NUMBER, Lexeme: "42"}, {Type: RPAREN, Lexeme: ")"},
		{Type: STRING, Lexeme: `"a\x00b"`},
	}
	h := fnv.New64a()
	io.WriteString(h, "f")
	h.Write([]byte{0})
	io.WriteString(h, "int")
	h.Write([]byte{0})
	for i := range []string{"x"} {
		io.WriteString(h, "int")
		h.Write([]byte{0})
		io.WriteString(h, "x")
		h.Write([]byte{0})
		_ = i
	}
	for _, tok := range toks {
		v := uint16(tok.Type)
		h.Write([]byte{byte(v), byte(v >> 8)})
		io.WriteString(h, tok.Lexeme)
		h.Write([]byte{0})
	}
	if got, want := hashFnTokens("f", "int", []string{"x"}, []string{"int"}, toks, 0, len(toks)-1), h.Sum64(); got != want {
		t.Fatalf("hash = %016x, want %016x", got, want)
	}
}

func TestFastFNVMatchesReference(t *testing.T) {
	h := fnv.New64a()
	f := newFastFNV64()
	parts := []string{"struct", "Point", strconv.Itoa(16), strconv.Itoa(8)}
	for _, part := range parts {
		io.WriteString(h, part)
		h.Write([]byte{0})
		f.str(part)
	}
	joined := "x,y"
	io.WriteString(h, joined)
	h.Write([]byte{0})
	f.list([]string{"x", "y"})
	if f.sum() != h.Sum64() {
		t.Fatalf("fast FNV = %016x, want %016x", f.sum(), h.Sum64())
	}
}
