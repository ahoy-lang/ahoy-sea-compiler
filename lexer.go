package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
)

type TokenType int32

const (
	EOF TokenType = iota
	IDENTIFIER
	NUMBER
	STRING
	CHAR

	// Keywords
	INT
	VOID
	CHAR_KW
	FLOAT
	DOUBLE
	UNSIGNED
	SIGNED
	LONG
	SHORT
	STRUCT
	UNION
	TYPEDEF
	ENUM
	CONST
	STATIC
	IF
	ELSE
	WHILE
	DO
	FOR
	RETURN
	BREAK
	CONTINUE
	SWITCH
	CASE
	DEFAULT
	SIZEOF
	GOTO

	// Operators
	PLUS
	MINUS
	STAR
	SLASH
	PERCENT
	ASSIGN
	PLUSASSIGN
	MINUSASSIGN
	STARASSIGN
	SLASHASSIGN
	PERCENTASSIGN
	LSHIFTASSIGN
	RSHIFTASSIGN
	BANDASSIGN
	BORASSIGN
	BXORASSIGN
	EQ
	NE
	LT
	LE
	GT
	GE
	LAND
	LOR
	LNOT
	BAND
	BOR
	BXOR
	BNOT
	LSHIFT
	RSHIFT
	INC
	DEC
	ARROW
	DOT
	QUESTION

	// Delimiters
	LPAREN
	RPAREN
	LBRACE
	RBRACE
	LBRACKET
	RBRACKET
	SEMICOLON
	COMMA
	COLON

	// Preprocessor
	INCLUDE
	DEFINE
	HASH
)

// Token is 24 bytes (down from 32): Column was write-only. Every byte
// counts at ~3M tokens per large TU (slice growth + GC scanning).
// Field order matters: the string first, then the two 32-bit fields, keeps
// Token at 24 bytes (string, TokenType, Line); Type-first pads to 32.
type Token struct {
	Lexeme string
	Type   TokenType
	Line   int32
}

type Lexer struct {
	source string
	pos    int
	line   int
	start  int
}

func NewLexer(source string) *Lexer {
	return &Lexer{
		source: source,
		pos:    0,
		line:   1,
	}
}

func lookupKeyword(lexeme string) (TokenType, bool) {
	// Switch is faster than the old map[string]TokenType hash per
	// identifier (~400k lookups on the bell TU) and has no read-lock.
	switch lexeme {
	case "int":
		return INT, true
	case "void":
		return VOID, true
	case "char":
		return CHAR_KW, true
	case "float":
		return FLOAT, true
	case "double":
		return DOUBLE, true
	case "unsigned":
		return UNSIGNED, true
	case "signed":
		return SIGNED, true
	case "long":
		return LONG, true
	case "short":
		return SHORT, true
	case "struct":
		return STRUCT, true
	case "union":
		return UNION, true
	case "typedef":
		return TYPEDEF, true
	case "enum":
		return ENUM, true
	case "const":
		return CONST, true
	case "static":
		return STATIC, true
	case "if":
		return IF, true
	case "else":
		return ELSE, true
	case "while":
		return WHILE, true
	case "do":
		return DO, true
	case "for":
		return FOR, true
	case "return":
		return RETURN, true
	case "break":
		return BREAK, true
	case "continue":
		return CONTINUE, true
	case "switch":
		return SWITCH, true
	case "case":
		return CASE, true
	case "default":
		return DEFAULT, true
	case "sizeof":
		return SIZEOF, true
	case "goto":
		return GOTO, true
	}
	return 0, false
}

var keywords = map[string]TokenType{
	"int":      INT,
	"void":     VOID,
	"char":     CHAR_KW,
	"float":    FLOAT,
	"double":   DOUBLE,
	"unsigned": UNSIGNED,
	"signed":   SIGNED,
	"long":     LONG,
	"short":    SHORT,
	"struct":   STRUCT,
	"union":    UNION,
	"typedef":  TYPEDEF,
	"enum":     ENUM,
	"const":    CONST,
	"static":   STATIC,
	"if":       IF,
	"else":     ELSE,
	"while":    WHILE,
	"do":       DO,
	"for":      FOR,
	"return":   RETURN,
	"break":    BREAK,
	"continue": CONTINUE,
	"switch":   SWITCH,
	"case":     CASE,
	"default":  DEFAULT,
	"sizeof":   SIZEOF,
	"goto":     GOTO,
}

func (l *Lexer) current() byte {
	if l.pos >= len(l.source) {
		return 0
	}
	return l.source[l.pos]
}

func (l *Lexer) peek(offset int) byte {
	pos := l.pos + offset
	if pos >= len(l.source) {
		return 0
	}
	return l.source[pos]
}

func (l *Lexer) advance() byte {
	if l.pos >= len(l.source) {
		return 0
	}
	ch := l.source[l.pos]
	l.pos++
	if ch == '\n' {
		l.line++
	}
	return ch
}

// skipWhitespace skips blanks and comments with direct indexing (one call
// per token; the old per-byte method calls cost ~40% of lex time).
func (l *Lexer) skipWhitespace() {
	src := l.source
	pos, line := l.pos, l.line
	n := len(src)
	for pos < n {
		c := src[pos]
		if c == ' ' || c == '\t' || c == '\r' {
			pos++
			continue
		}
		if c == '\n' {
			pos++
			line++
			continue
		}
		if c == '/' && pos+1 < n && src[pos+1] == '/' {
			for pos < n && src[pos] != '\n' {
				pos++
			}
			continue
		}
		if c == '/' && pos+1 < n && src[pos+1] == '*' {
			pos += 2
			for pos < n {
				if src[pos] == '\n' {
					pos++
					line++
					continue
				}
				if src[pos] == '*' && pos+1 < n && src[pos+1] == '/' {
					pos += 2
					break
				}
				pos++
			}
			continue
		}
		break
	}
	l.pos, l.line = pos, line
}

// isIdentChar reports identifier bytes (ASCII C; the old unicode package
// calls cost ~5% of lex time with zero benefit).
func isIdentChar(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func (l *Lexer) NextToken() Token {
	l.skipWhitespace()

	l.start = l.pos
	startLine := l.line

	ch := l.current()

	if ch == 0 {
		return Token{Type: EOF, Line: int32(l.line)}
	}

	// Preprocessor directives
	if ch == '#' {
		src := l.source
		start := l.pos
		pos := start + 1
		for pos < len(src) && src[pos] != '\n' {
			pos++
		}
		l.pos = pos
		directiveLine := src[start:pos]
		return Token{Type: HASH, Lexeme: directiveLine, Line: int32(startLine)}
	}

	// Identifiers and keywords (direct scan: no per-byte method calls,
	// no line/column branches — identifiers never span lines).
	if isIdentStart(ch) {
		src := l.source
		start := l.pos
		pos := start + 1
		for pos < len(src) && isIdentChar(src[pos]) {
			pos++
		}
		l.pos = pos
		lexeme := src[start:pos]

		if tokenType, ok := lookupKeyword(lexeme); ok {
			return Token{Type: tokenType, Lexeme: lexeme, Line: int32(startLine)}
		}
		return Token{Type: IDENTIFIER, Lexeme: lexeme, Line: int32(startLine)}
	}

	// Numbers
	if ch >= '0' && ch <= '9' {
		src := l.source
		n := len(src)
		start := l.pos
		pos := start + 1
		for pos < n {
			c := src[pos]
			if (c >= '0' && c <= '9') || c == '.' || c == 'x' ||
				c == 'X' || (c >= 'a' && c <= 'f') ||
				(c >= 'A' && c <= 'F') {
				pos++
			} else {
				break
			}
		}
		l.pos = pos
		// Decimal exponent: e/E [+-]? digits (e.g. 1e-5). Not for hex
		// (0xE5's E is a digit) — and a bare trailing e/E stays as-is
		// only if no digits follow (garbage in, error out downstream).
		lex := l.source[start:l.pos]
		isHex := strings.HasPrefix(lex, "0x") || strings.HasPrefix(lex, "0X")
		if !isHex && len(lex) > 0 && (lex[len(lex)-1] == 'e' || lex[len(lex)-1] == 'E') {
			// Peek: optional sign then required digit.
			j := l.pos
			if j < len(l.source) && (l.source[j] == '+' || l.source[j] == '-') {
				j++
			}
			if j < len(l.source) && l.source[j] >= '0' && l.source[j] <= '9' {
				for j < len(l.source) && l.source[j] >= '0' && l.source[j] <= '9' {
					j++
				}
				l.pos = j
			}
		}
		// Handle suffixes like L, U, UL, F (float), etc.
		for l.pos < len(l.source) {
			c := l.source[l.pos]
			if c == 'L' || c == 'U' || c == 'l' || c == 'u' || c == 'F' || c == 'f' {
				l.pos++
			} else {
				break
			}
		}
		return Token{Type: NUMBER, Lexeme: l.source[start:l.pos], Line: int32(startLine)}
	}

	// Strings
	if ch == '"' {
		src := l.source
		n := len(src)
		start := l.pos + 1
		pos := start
		for pos < n && src[pos] != '"' {
			if src[pos] == '\\' {
				pos += 2
				continue
			}
			if src[pos] == '\n' {
				l.line++
			}
			pos++
		}
		if pos > n {
			pos = n // trailing backslash at EOF: match advance() clamping
		}
		lexeme := src[start:pos]
		if pos < n {
			pos++ // closing "
		}
		l.pos = pos
		// C adjacent string literal concatenation: "a" "b" is one token
		// "ab" (the token backend's call parser, and the AST parser's
		// expression parser, both expect one literal per token).
		for {
			j := l.pos
			for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\n' || src[j] == '\r') {
				if src[j] == '\n' {
					l.line++
				}
				j++
			}
			if j >= n || src[j] != '"' {
				break
			}
			start2 := j + 1
			pos2 := start2
			for pos2 < n && src[pos2] != '"' {
				if src[pos2] == '\\' {
					pos2 += 2
					continue
				}
				if src[pos2] == '\n' {
					l.line++
				}
				pos2++
			}
			if pos2 > n {
				pos2 = n
			}
			lexeme += src[start2:pos2]
			if pos2 < n {
				pos2++
			}
			l.pos = pos2
		}
		return Token{Type: STRING, Lexeme: lexeme, Line: int32(startLine)}
	}

	// Character literals
	if ch == '\'' {
		l.advance()
		start := l.pos
		if l.current() == '\\' {
			l.advance()
		}
		l.advance()
		lexeme := l.source[start:l.pos]
		l.advance() // closing '
		return Token{Type: CHAR, Lexeme: lexeme, Line: int32(startLine)}
	}

	// Two-character operators
	l.advance()
	switch ch {
	case '+':
		if l.current() == '+' {
			l.advance()
			return Token{Type: INC, Lexeme: "++", Line: int32(startLine)}
		}
		if l.current() == '=' {
			l.advance()
			return Token{Type: PLUSASSIGN, Lexeme: "+=", Line: int32(startLine)}
		}
		return Token{Type: PLUS, Lexeme: "+", Line: int32(startLine)}
	case '-':
		if l.current() == '-' {
			l.advance()
			return Token{Type: DEC, Lexeme: "--", Line: int32(startLine)}
		}
		if l.current() == '>' {
			l.advance()
			return Token{Type: ARROW, Lexeme: "->", Line: int32(startLine)}
		}
		if l.current() == '=' {
			l.advance()
			return Token{Type: MINUSASSIGN, Lexeme: "-=", Line: int32(startLine)}
		}
		return Token{Type: MINUS, Lexeme: "-", Line: int32(startLine)}
	case '*':
		if l.current() == '=' {
			l.advance()
			return Token{Type: STARASSIGN, Lexeme: "*=", Line: int32(startLine)}
		}
		return Token{Type: STAR, Lexeme: "*", Line: int32(startLine)}
	case '/':
		if l.current() == '=' {
			l.advance()
			return Token{Type: SLASHASSIGN, Lexeme: "/=", Line: int32(startLine)}
		}
		return Token{Type: SLASH, Lexeme: "/", Line: int32(startLine)}
	case '%':
		if l.current() == '=' {
			l.advance()
			return Token{Type: PERCENTASSIGN, Lexeme: "%=", Line: int32(startLine)}
		}
		return Token{Type: PERCENT, Lexeme: "%", Line: int32(startLine)}
	case '=':
		if l.current() == '=' {
			l.advance()
			return Token{Type: EQ, Lexeme: "==", Line: int32(startLine)}
		}
		return Token{Type: ASSIGN, Lexeme: "=", Line: int32(startLine)}
	case '!':
		if l.current() == '=' {
			l.advance()
			return Token{Type: NE, Lexeme: "!=", Line: int32(startLine)}
		}
		return Token{Type: LNOT, Lexeme: "!", Line: int32(startLine)}
	case '<':
		if l.current() == '=' {
			l.advance()
			return Token{Type: LE, Lexeme: "<=", Line: int32(startLine)}
		}
		if l.current() == '<' {
			l.advance()
			if l.current() == '=' {
				l.advance()
				return Token{Type: LSHIFTASSIGN, Lexeme: "<<=", Line: int32(startLine)}
			}
			return Token{Type: LSHIFT, Lexeme: "<<", Line: int32(startLine)}
		}
		return Token{Type: LT, Lexeme: "<", Line: int32(startLine)}
	case '>':
		if l.current() == '=' {
			l.advance()
			return Token{Type: GE, Lexeme: ">=", Line: int32(startLine)}
		}
		if l.current() == '>' {
			l.advance()
			if l.current() == '=' {
				l.advance()
				return Token{Type: RSHIFTASSIGN, Lexeme: ">>=", Line: int32(startLine)}
			}
			return Token{Type: RSHIFT, Lexeme: ">>", Line: int32(startLine)}
		}
		return Token{Type: GT, Lexeme: ">", Line: int32(startLine)}
	case '&':
		if l.current() == '&' {
			l.advance()
			return Token{Type: LAND, Lexeme: "&&", Line: int32(startLine)}
		}
		if l.current() == '=' {
			l.advance()
			return Token{Type: BANDASSIGN, Lexeme: "&=", Line: int32(startLine)}
		}
		return Token{Type: BAND, Lexeme: "&", Line: int32(startLine)}
	case '|':
		if l.current() == '|' {
			l.advance()
			return Token{Type: LOR, Lexeme: "||", Line: int32(startLine)}
		}
		if l.current() == '=' {
			l.advance()
			return Token{Type: BORASSIGN, Lexeme: "|=", Line: int32(startLine)}
		}
		return Token{Type: BOR, Lexeme: "|", Line: int32(startLine)}
	case '^':
		if l.current() == '=' {
			l.advance()
			return Token{Type: BXORASSIGN, Lexeme: "^=", Line: int32(startLine)}
		}
		return Token{Type: BXOR, Lexeme: "^", Line: int32(startLine)}
	case '~':
		return Token{Type: BNOT, Lexeme: "~", Line: int32(startLine)}
	case '.':
		return Token{Type: DOT, Lexeme: ".", Line: int32(startLine)}
	case '?':
		return Token{Type: QUESTION, Lexeme: "?", Line: int32(startLine)}
	case '(':
		return Token{Type: LPAREN, Lexeme: "(", Line: int32(startLine)}
	case ')':
		return Token{Type: RPAREN, Lexeme: ")", Line: int32(startLine)}
	case '{':
		return Token{Type: LBRACE, Lexeme: "{", Line: int32(startLine)}
	case '}':
		return Token{Type: RBRACE, Lexeme: "}", Line: int32(startLine)}
	case '[':
		return Token{Type: LBRACKET, Lexeme: "[", Line: int32(startLine)}
	case ']':
		return Token{Type: RBRACKET, Lexeme: "]", Line: int32(startLine)}
	case ';':
		return Token{Type: SEMICOLON, Lexeme: ";", Line: int32(startLine)}
	case ',':
		return Token{Type: COMMA, Lexeme: ",", Line: int32(startLine)}
	case ':':
		return Token{Type: COLON, Lexeme: ":", Line: int32(startLine)}
	}

	return Token{Type: EOF, Lexeme: string(ch), Line: int32(startLine)}
}

// AllTokens lexes the (already preprocessed) translation unit. Large TUs
// are split at newline boundaries and lexed on all cores: comments and
// backslash continuations are gone by this point, and a raw newline can
// never occur inside a C string/char literal, so a line boundary is a
// safe token boundary.
func (l *Lexer) AllTokens() []Token {
	if len(l.source) >= (1<<20) && runtime.GOMAXPROCS(0) > 1 && os.Getenv("SEA_LEX_PARALLEL") != "0" {
		return allTokensParallel(l.source)
	}
	return l.allTokensSerial()
}

func allTokensParallel(source string) []Token {
	workers := runtime.GOMAXPROCS(0)
	if workers > 24 {
		workers = 24 // more workers only duplicate chunk slices on current TUs
	}
	const chunkMin = 512 << 10
	if workers < 2 || len(source) < chunkMin*2 {
		return NewLexer(source).allTokensSerial()
	}
	target := len(source) / workers
	if target < chunkMin {
		target = chunkMin
		workers = len(source) / target
		if workers < 2 {
			return NewLexer(source).allTokensSerial()
		}
	}
	type lexChunk struct{ start, end, line int }
	chunks := make([]lexChunk, 0, workers+1)
	pos, line := 0, 1
	for pos < len(source) && len(chunks) < workers {
		end := pos + target
		if end >= len(source) {
			end = len(source)
		} else if i := strings.IndexByte(source[end:], '\n'); i >= 0 {
			end += i + 1
		} else {
			end = len(source)
		}
		chunks = append(chunks, lexChunk{pos, end, line})
		line += strings.Count(source[pos:end], "\n")
		pos = end
	}
	if pos < len(source) {
		chunks = append(chunks, lexChunk{pos, len(source), line})
		line += strings.Count(source[pos:], "\n")
	}
	results := make([][]Token, len(chunks))
	var wg sync.WaitGroup
	for i := range chunks {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := chunks[i]
			lx := NewLexer(source[c.start:c.end])
			lx.line = c.line
			toks := lx.allTokensSerial()
			// Each chunk emits an EOF terminator; keep only the final one.
			if n := len(toks); n > 0 && toks[n-1].Type == EOF {
				toks = toks[:n-1]
			}
			results[i] = toks
		}(i)
	}
	wg.Wait()
	total := 0
	for _, r := range results {
		total += len(r)
	}
	if total > 8000000 {
		total = 8000000
	}
	out := make([]Token, 0, total+1)
	for _, r := range results {
		remain := total - len(out)
		if remain <= 0 {
			break
		}
		if len(r) > remain {
			r = r[:remain]
		}
		out = append(out, r...)
	}
	out = append(out, Token{Type: EOF, Lexeme: "", Line: int32(line)})
	return out
}

func (l *Lexer) allTokensSerial() []Token {
	// Preallocate: dense generated code runs ~1 token per 3 bytes;
	// real TUs (headers + long lines) run ~1 per 8-10 (bell unity 13MB
	// -> 2M tokens). len/3 over-reserves 2-3x on large TUs (103MB memset
	// for unity); len/4 is the sweet spot (dense still grows once, large
	// saves 25MB zeroing + GC). Cap keeps pathological inputs bounded.
	want := len(l.source) / 4
	if want > 8000000 {
		want = 8000000
	}
	tokens := make([]Token, 0, want)
	// Safety cap against a runaway lexer. Bell's generated TU is ~1.8M
	// tokens, so keep plenty of headroom (2M used to truncate the stream
	// deep inside a function, yielding a bogus "expected }" parse error
	// at a fake EOF). 8M tokens (~192MB) is the hard ceiling: beyond it
	// we fail fast instead of growing toward 40GB.
	maxTokens := 8000000
	for {
		tok := l.NextToken()
		if tok.Type == EOF {
			if tok.Lexeme == "" {
				tokens = append(tokens, tok) // keep terminator: parser needs it
				break                        // real end of input
			}
			// Unknown byte (the old code ended the whole translation
			// unit here, silently dropping everything after). Skip it.
			l.advance()
			continue
		}
		tokens = append(tokens, tok)
		if len(tokens) > maxTokens {
			// Add EOF and break
			tokens = append(tokens, Token{Type: EOF, Lexeme: "", Line: int32(l.line)})
			break
		}
	}
	return tokens
}

func (t TokenType) String() string {
	names := map[TokenType]string{
		EOF: "EOF", IDENTIFIER: "IDENTIFIER", NUMBER: "NUMBER", STRING: "STRING", CHAR: "CHAR",
		INT: "INT", VOID: "VOID", CHAR_KW: "CHAR_KW", FLOAT: "FLOAT", DOUBLE: "DOUBLE",
		STRUCT: "STRUCT", TYPEDEF: "TYPEDEF", ENUM: "ENUM", CONST: "CONST", STATIC: "STATIC",
		IF: "IF", ELSE: "ELSE", WHILE: "WHILE", DO: "DO", FOR: "FOR", RETURN: "RETURN",
		BREAK: "BREAK", CONTINUE: "CONTINUE", SWITCH: "SWITCH", CASE: "CASE", DEFAULT: "DEFAULT",
		SIZEOF: "SIZEOF", PLUS: "PLUS", MINUS: "MINUS", STAR: "STAR", SLASH: "SLASH",
		PERCENT: "PERCENT", ASSIGN: "ASSIGN", EQ: "EQ", NE: "NE", LT: "LT", LE: "LE",
		GT: "GT", GE: "GE", LAND: "LAND", LOR: "LOR", LNOT: "LNOT", BAND: "BAND",
		BOR: "BOR", BXOR: "BXOR", BNOT: "BNOT", LSHIFT: "LSHIFT", RSHIFT: "RSHIFT",
		INC: "INC", DEC: "DEC", ARROW: "ARROW", DOT: "DOT", QUESTION: "QUESTION",
		LPAREN: "LPAREN", RPAREN: "RPAREN", LBRACE: "LBRACE", RBRACE: "RBRACE",
		LBRACKET: "LBRACKET", RBRACKET: "RBRACKET", SEMICOLON: "SEMICOLON", COMMA: "COMMA",
		COLON: "COLON", INCLUDE: "INCLUDE", DEFINE: "DEFINE", HASH: "HASH",
	}
	if name, ok := names[t]; ok {
		return name
	}
	return fmt.Sprintf("UNKNOWN(%d)", t)
}
