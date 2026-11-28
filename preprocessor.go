package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unsafe"
)

// Preprocessor handles C preprocessor directives
type ppCondState struct {
	active bool
	taken  bool
}

type Preprocessor struct {
	defines    map[string]string
	funcMacros map[string]*FunctionMacro // Function-like macros
	// macroSet is the union of defines+funcMacros keys for the hot
	// scanHasMacro check: one hash lookup per identifier instead of two.
	// Maintained on every define/undef (single-threaded Process path
	// updates it directly; concurrent Define also locks).
	macroSet map[string]struct{}
	// noParallelMacros is set on state-free chunks that are already being
	// processed by an outer worker pool.
	noParallelMacros bool
	includePaths     []string
	processed        map[string]bool               // Track processed files to avoid cycles
	dirStack         []string                      // Including-file directories (innermost last)
	mu               sync.RWMutex                  // For thread-safe define access
	typedefMap       map[string]*StructDef         // External typedefs from headers
	structMap        map[string]*StructDef         // External structs from headers
	functionSigs     map[string]*FunctionSignature // Function signatures from headers
	// condStack is the conditional snapshot carried between serial segments
	// by processSegment. Ordinary Process calls keep their stack local.
	condStack []ppCondState
}

type FunctionMacro struct {
	Params []string
	Body   string
}

func NewPreprocessor() *Preprocessor {
	p := &Preprocessor{
		defines:    make(map[string]string),
		funcMacros: make(map[string]*FunctionMacro),
		// NOTE: system dirs (/usr/include) are deliberately absent: glibc
		// headers use extensions (attributes, asm labels, vector types)
		// this compiler cannot parse, and inlining them breaks the TU
		// (angle includes that miss every path are stubbed as before).
		// Project headers resolve via -I, the main file's dir, or the
		// includer's dir. Do not seed a machine-specific raylib path here:
		// it can shadow the project's explicitly selected raylib headers
		// and produce layouts that disagree with the linked library.
		includePaths: []string{"."},
		processed:    make(map[string]bool),
		typedefMap:   make(map[string]*StructDef),
		structMap:    make(map[string]*StructDef),
		functionSigs: make(map[string]*FunctionSignature),
	}

	// Add standard built-in macros
	p.defines["NULL"] = "0"
	p.defines["true"] = "1"
	p.defines["false"] = "0"
	// Standard macros from skipped system headers (exact libc values).
	p.defines["EOF"] = "(-1)"
	p.defines["SEEK_SET"] = "0"
	p.defines["SEEK_CUR"] = "1"
	p.defines["SEEK_END"] = "2"
	// <time.h> clock ids from the skipped header (glibc values).
	// bell's perf.h times passes with clock_gettime(CLOCK_MONOTONIC, &ts).
	p.defines["CLOCK_REALTIME"] = "0"
	p.defines["CLOCK_MONOTONIC"] = "1"
	p.defines["CLOCK_PROCESS_CPUTIME_ID"] = "2"
	p.defines["CLOCK_THREAD_CPUTIME_ID"] = "3"
	p.defines["CLOCK_MONOTONIC_RAW"] = "4"
	p.defines["CLOCK_BOOTTIME"] = "7"
	// POSIX fd + signal surrogates from skipped <unistd.h>/<signal.h>
	// (bell's generated crash handler uses these directly).
	p.defines["STDIN_FILENO"] = "0"
	p.defines["STDOUT_FILENO"] = "1"
	p.defines["STDERR_FILENO"] = "2"
	// <unistd.h> access() mode bits (header skipped; glibc values).
	// sdl_platform.h probes ./glslc with access(path, X_OK).
	p.defines["F_OK"] = "0"
	p.defines["X_OK"] = "1"
	p.defines["W_OK"] = "2"
	p.defines["R_OK"] = "4"
	// <fcntl.h> open flags (header skipped; glibc values). Not yet used
	// by bell but cheap insurance against the same undefined-variable
	// class of failure.
	p.defines["O_RDONLY"] = "0"
	p.defines["O_WRONLY"] = "1"
	p.defines["O_RDWR"] = "2"
	p.defines["O_CREAT"] = "64"
	p.defines["O_EXCL"] = "128"
	p.defines["O_TRUNC"] = "512"
	p.defines["O_APPEND"] = "1024"
	p.defines["SIGBUS"] = "7"
	p.defines["SIG_DFL"] = "((void*)0)"
	p.defines["SA_SIGINFO"] = "4"
	p.defines["SEGV_ACCERR"] = "2"
	p.defines["FPE_INTDIV"] = "1"
	p.defines["FPE_INTOVF"] = "2"
	p.defines["FPE_FLTDIV"] = "3"
	// Integer limits (LP64) from skipped <stdint.h>/<limits.h>.
	p.defines["CHAR_BIT"] = "8"
	p.defines["INT_MAX"] = "2147483647"
	p.defines["INT_MIN"] = "(-2147483647 - 1)"
	p.defines["UINT_MAX"] = "4294967295U"
	p.defines["LONG_MAX"] = "9223372036854775807L"
	p.defines["LONG_MIN"] = "(-9223372036854775807L - 1)"
	p.defines["ULONG_MAX"] = "18446744073709551615UL"
	p.defines["LLONG_MAX"] = "9223372036854775807LL"
	p.defines["LLONG_MIN"] = "(-9223372036854775807LL - 1)"
	p.defines["ULLONG_MAX"] = "18446744073709551615ULL"
	p.defines["INT8_MIN"] = "(-128)"
	p.defines["INT8_MAX"] = "127"
	p.defines["UINT8_MAX"] = "255"
	p.defines["INT16_MIN"] = "(-32768)"
	p.defines["INT16_MAX"] = "32767"
	p.defines["UINT16_MAX"] = "65535"
	p.defines["INT32_MIN"] = "(-2147483647 - 1)"
	p.defines["INT32_MAX"] = "2147483647"
	p.defines["UINT32_MAX"] = "4294967295U"
	p.defines["INT64_MIN"] = "(-9223372036854775807L - 1)"
	p.defines["INT64_MAX"] = "9223372036854775807L"
	p.defines["UINT64_MAX"] = "18446744073709551615UL"
	p.defines["SIZE_MAX"] = "18446744073709551615UL"
	p.defines["PTRDIFF_MAX"] = "9223372036854775807L"
	p.defines["SHRT_MIN"] = "(-32768)"
	p.defines["SHRT_MAX"] = "32767"
	p.defines["USHRT_MAX"] = "65535"
	p.defines["CHAR_MIN"] = "(-128)"
	p.defines["CHAR_MAX"] = "127"
	p.defines["UCHAR_MAX"] = "255"
	p.defines["SCHAR_MIN"] = "(-128)"
	p.defines["SCHAR_MAX"] = "127"
	// glibc <sys/stat.h> compat (header skipped): st_mtime et al are
	// macros for the timespec members.
	p.defines["st_atime"] = "st_atim.tv_sec"
	p.defines["st_mtime"] = "st_mtim.tv_sec"
	p.defines["st_ctime"] = "st_ctim.tv_sec"
	// float.h constants (header skipped)
	p.defines["FLT_EPSILON"] = "1.19209290e-07F"
	p.defines["FLT_MAX"] = "3.40282347e+38F"
	p.defines["FLT_MIN"] = "1.17549435e-38F"
	// File-type test macros (glibc values; sys/stat.h skipped).
	// S_IF* type constants (glibc values; sys/stat.h skipped).
	p.defines["S_IFMT"] = "0170000"
	p.defines["S_IFDIR"] = "0040000"
	p.defines["S_IFREG"] = "0100000"
	p.defines["S_IFLNK"] = "0120000"
	p.defines["S_IFCHR"] = "0020000"
	p.defines["S_IFBLK"] = "0060000"
	p.defines["S_IFIFO"] = "0010000"
	p.defines["S_IFSOCK"] = "0140000"
	p.funcMacros["S_ISDIR"] = &FunctionMacro{Params: []string{"m"}, Body: "(((m) & 0170000) == 0040000)"}
	p.funcMacros["S_ISREG"] = &FunctionMacro{Params: []string{"m"}, Body: "(((m) & 0170000) == 0100000)"}
	p.funcMacros["S_ISLNK"] = &FunctionMacro{Params: []string{"m"}, Body: "(((m) & 0170000) == 0120000)"}
	p.funcMacros["S_ISCHR"] = &FunctionMacro{Params: []string{"m"}, Body: "(((m) & 0170000) == 0020000)"}
	p.funcMacros["S_ISBLK"] = &FunctionMacro{Params: []string{"m"}, Body: "(((m) & 0170000) == 0060000)"}
	p.funcMacros["S_ISFIFO"] = &FunctionMacro{Params: []string{"m"}, Body: "(((m) & 0170000) == 0010000)"}
	p.funcMacros["S_ISSOCK"] = &FunctionMacro{Params: []string{"m"}, Body: "(((m) & 0170000) == 0140000)"}
	// assert from skipped <assert.h>: evaluate once, abort via libc.
	p.funcMacros["assert"] = &FunctionMacro{Params: []string{"x"}, Body: "((void)((x) ? 0 : (__assert_fail(#x, \"sea\", 0, \"sea\"), 0)))"}
	// pthread statics from skipped system headers (all-zeros on glibc,
	// so `{0}` is exact and folds through global .comm/.data paths).
	p.defines["PTHREAD_MUTEX_INITIALIZER"] = "{0}"
	p.defines["PTHREAD_COND_INITIALIZER"] = "{0}"
	// pthread enum constants from the skipped <pthread.h>. glibc defines
	// these as anonymous-enum members (and self-referential #defines), so
	// when the system header is skipped they survive as plain identifiers
	// and instruction selection reports "undefined variable". Define all
	// the standard detachstate/mutex/protect/sched/cancel/scope enums with
	// their glibc numeric values (first enumerator = 0, incrementing;
	// *_NP aliases map onto the POSIX names). Covers code such as
	// pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED) in
	// bell's engine/glue.h (ahoy_anim_request).
	p.defines["PTHREAD_CREATE_JOINABLE"] = "0"
	p.defines["PTHREAD_CREATE_DETACHED"] = "1"
	p.defines["PTHREAD_MUTEX_TIMED_NP"] = "0"
	p.defines["PTHREAD_MUTEX_RECURSIVE_NP"] = "1"
	p.defines["PTHREAD_MUTEX_ERRORCHECK_NP"] = "2"
	p.defines["PTHREAD_MUTEX_ADAPTIVE_NP"] = "3"
	p.defines["PTHREAD_MUTEX_NORMAL"] = "0"
	p.defines["PTHREAD_MUTEX_RECURSIVE"] = "1"
	p.defines["PTHREAD_MUTEX_ERRORCHECK"] = "2"
	p.defines["PTHREAD_MUTEX_DEFAULT"] = "0"
	p.defines["PTHREAD_MUTEX_FAST_NP"] = "0"
	p.defines["PTHREAD_MUTEX_STALLED"] = "0"
	p.defines["PTHREAD_MUTEX_STALLED_NP"] = "0"
	p.defines["PTHREAD_MUTEX_ROBUST"] = "1"
	p.defines["PTHREAD_MUTEX_ROBUST_NP"] = "1"
	p.defines["PTHREAD_PRIO_NONE"] = "0"
	p.defines["PTHREAD_PRIO_INHERIT"] = "1"
	p.defines["PTHREAD_PRIO_PROTECT"] = "2"
	p.defines["PTHREAD_RWLOCK_PREFER_READER_NP"] = "0"
	p.defines["PTHREAD_RWLOCK_PREFER_WRITER_NP"] = "1"
	p.defines["PTHREAD_RWLOCK_PREFER_WRITER_NONRECURSIVE_NP"] = "2"
	p.defines["PTHREAD_RWLOCK_DEFAULT_NP"] = "0"
	p.defines["PTHREAD_INHERIT_SCHED"] = "0"
	p.defines["PTHREAD_EXPLICIT_SCHED"] = "1"
	p.defines["PTHREAD_SCOPE_SYSTEM"] = "0"
	p.defines["PTHREAD_SCOPE_PROCESS"] = "1"
	p.defines["PTHREAD_PROCESS_PRIVATE"] = "0"
	p.defines["PTHREAD_PROCESS_SHARED"] = "1"
	p.defines["PTHREAD_CANCEL_ENABLE"] = "0"
	p.defines["PTHREAD_CANCEL_DISABLE"] = "1"
	p.defines["PTHREAD_CANCEL_DEFERRED"] = "0"
	p.defines["PTHREAD_CANCEL_ASYNCHRONOUS"] = "1"
	// <dlfcn.h> RTLD mode flags (header skipped; glibc bits/dlfcn.h values).
	p.defines["RTLD_LAZY"] = "1"
	p.defines["RTLD_NOW"] = "2"
	p.defines["RTLD_BINDING_MASK"] = "3"
	p.defines["RTLD_NOLOAD"] = "4"
	p.defines["RTLD_DEEPBIND"] = "8"
	p.defines["RTLD_GLOBAL"] = "256"
	p.defines["RTLD_LOCAL"] = "0"
	p.defines["RTLD_NODELETE"] = "4096"
	// <sys/wait.h> + <errno.h> bits used by the generated pid-alive probe
	// (headers skipped; glibc syscall values).
	p.defines["WNOHANG"] = "1"
	p.defines["WUNTRACED"] = "2"
	p.defines["WSTOPPED"] = "2"
	p.defines["WEXITED"] = "4"
	p.defines["WCONTINUED"] = "8"
	p.defines["ECHILD"] = "10"
	p.defines["errno"] = "(*__errno_location())"
	p.defines["PTHREAD_ONCE_INIT"] = "0"
	// Standard predefined macros (C17 hosted-ish): headers key bool,
	// stdint and feature paths off these. Deliberately NOT defining
	// __GNUC__/__clang__ (their branches need GNU extensions we lack).
	// Ahoy's generated C uses this to select pthread-key-backed storage for
	// thread-local arenas when sea has no ELF TLS support yet.
	p.defines["__SEA__"] = "1"
	// glibc <unistd.h> sysconf names (header skipped). x86-64 Linux values.
	p.defines["_SC_NPROCESSORS_ONLN"] = "84"
	p.defines["_SC_NPROCESSORS_CONF"] = "83"
	p.defines["__STDC__"] = "1"
	p.defines["__STDC_VERSION__"] = "201710L"
	p.defines["__STDC_HOSTED__"] = "1"
	// LP64 x86-64 (SDL/stdint constant + printf-format branches key off
	// these; both spellings appear). Deliberately NOT __x86_64__ (would
	// enable SIMD paths) or __GNUC__ (needs GNU extensions).
	p.defines["__LP64__"] = "1"
	p.defines["_LP64"] = "1"
	// No SIMD intrinsics (we're a fast baseline compiler, not a vectorizer):
	// stb_image/stb_truetype gate their _simd paths on this and always
	// carry bit-identical scalar fallbacks.
	p.defines["STBI_NO_SIMD"] = "1"

	// <errno.h> is skipped (system header), but `errno` expands to
	// (*__errno_location()) via the define below. Single-pass needs the
	// callee signature (int* ()) to type the deref; without it the call
	// is assumed long and `*long` fails as "deref of non-pointer long"
	// (ahoy_pid_alive/ahoy_std_pid_alive). Default backend tolerates it
	// (int-typed deref still emits a load), but correct is int*.
	p.functionSigs["__errno_location"] = &FunctionSignature{
		ReturnType: "int*",
		ParamTypes: []string{},
	}

	// Build the hot existence set (one lookup per identifier in
	// scanHasMacro instead of two).
	p.macroSet = make(map[string]struct{}, len(p.defines)+len(p.funcMacros)+16)
	for k := range p.defines {
		p.macroSet[k] = struct{}{}
	}
	for k := range p.funcMacros {
		p.macroSet[k] = struct{}{}
	}

	return p
}

// parseRaylibHeader parses raylib.h to extract enum constants
func (p *Preprocessor) parseRaylibHeader() {
	raylibPath := "/home/lee/Documents/clibs/raylib/src/raylib.h"
	content, err := os.ReadFile(raylibPath)
	if err != nil {
		// If we can't read raylib.h, add some fallback defines
		fmt.Fprintf(os.Stderr, "Warning: Could not read %s: %v\n", raylibPath, err)
		p.addFallbackDefines()
		return
	}

	lines := strings.Split(string(content), "\n")
	inEnum := false
	enumValue := 0

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])

		// Skip comments
		if strings.HasPrefix(line, "//") || strings.HasPrefix(line, "/*") {
			continue
		}

		// Check for #define directives
		if strings.HasPrefix(line, "#define") {
			parts := strings.Fields(line)
			if len(parts) >= 3 {
				name := parts[1]
				value := strings.Join(parts[2:], " ")
				// Clean up the value
				value = strings.TrimSpace(value)
				value = strings.Split(value, "//")[0] // Remove trailing comments
				value = strings.TrimSpace(value)

				// Only add simple numeric or identifier defines
				if len(value) > 0 && (isNumeric(value) || p.isDefinedFast(value)) {
					p.defines[name] = value
				}
			}
			continue
		}

		// Check for enum start
		if strings.Contains(line, "typedef enum") || (strings.Contains(line, "enum") && strings.Contains(line, "{")) {
			inEnum = true
			enumValue = 0
			continue
		}

		// Check for enum end
		if inEnum && strings.Contains(line, "}") {
			inEnum = false
			continue
		}

		// Parse enum values
		if inEnum {
			// Remove comments
			line = strings.Split(line, "//")[0]
			line = strings.TrimSpace(line)

			if line == "" || line == "{" {
				continue
			}

			// Handle enum entries
			if strings.Contains(line, "=") {
				// Explicit value: NAME = value,
				parts := strings.Split(line, "=")
				if len(parts) >= 2 {
					name := strings.TrimSpace(parts[0])
					valueStr := strings.TrimSuffix(strings.TrimSpace(parts[1]), ",")
					valueStr = strings.TrimSpace(valueStr)

					// Parse the value (might be hex like 0x00000040)
					if strings.HasPrefix(valueStr, "0x") || strings.HasPrefix(valueStr, "0X") {
						// Hex value
						var val int
						fmt.Sscanf(valueStr, "%x", &val)
						p.defines[name] = fmt.Sprintf("%d", val)
						enumValue = val + 1
					} else {
						// Try to parse as decimal
						var val int
						n, _ := fmt.Sscanf(valueStr, "%d", &val)
						if n == 1 {
							p.defines[name] = fmt.Sprintf("%d", val)
							enumValue = val + 1
						}
					}
				}
			} else {
				// Implicit value: NAME,
				name := strings.TrimSuffix(strings.TrimSpace(line), ",")
				if name != "" && name != "{" && name != "}" {
					p.defines[name] = fmt.Sprintf("%d", enumValue)
					enumValue++
				}
			}
		}
	}
}

// addFallbackDefines adds hardcoded fallback defines if raylib.h can't be read
func (p *Preprocessor) addFallbackDefines() {
	// Add raylib log levels
	p.defines["LOG_ALL"] = "0"
	p.defines["LOG_TRACE"] = "1"
	p.defines["LOG_DEBUG"] = "2"
	p.defines["LOG_INFO"] = "3"
	p.defines["LOG_WARNING"] = "4"
	p.defines["LOG_ERROR"] = "5"
	p.defines["LOG_FATAL"] = "6"
	p.defines["LOG_NONE"] = "7"

	// Add raylib window flags
	p.defines["FLAG_VSYNC_HINT"] = "64"
	p.defines["FLAG_FULLSCREEN_MODE"] = "2"
	p.defines["FLAG_WINDOW_RESIZABLE"] = "4"
	p.defines["FLAG_WINDOW_UNDECORATED"] = "8"
	p.defines["FLAG_WINDOW_HIDDEN"] = "128"
	p.defines["FLAG_WINDOW_MINIMIZED"] = "512"
	p.defines["FLAG_WINDOW_MAXIMIZED"] = "1024"
	p.defines["FLAG_WINDOW_UNFOCUSED"] = "2048"
	p.defines["FLAG_WINDOW_TOPMOST"] = "4096"
	p.defines["FLAG_WINDOW_ALWAYS_RUN"] = "256"
	p.defines["FLAG_WINDOW_TRANSPARENT"] = "16"
	p.defines["FLAG_WINDOW_HIGHDPI"] = "8192"
	p.defines["FLAG_MSAA_4X_HINT"] = "32"
	p.defines["FLAG_INTERLACED_HINT"] = "65536"

	// Add shader uniform types
	p.defines["SHADER_UNIFORM_FLOAT"] = "0"
	p.defines["SHADER_UNIFORM_VEC2"] = "1"
	p.defines["SHADER_UNIFORM_VEC3"] = "2"
	p.defines["SHADER_UNIFORM_VEC4"] = "3"
	p.defines["SHADER_UNIFORM_INT"] = "4"
	p.defines["SHADER_UNIFORM_IVEC2"] = "5"
	p.defines["SHADER_UNIFORM_IVEC3"] = "6"
	p.defines["SHADER_UNIFORM_IVEC4"] = "7"
	p.defines["SHADER_UNIFORM_SAMPLER2D"] = "8"
}

// Helper to check if a string is numeric
func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return len(s) > 2
	}
	if strings.HasPrefix(s, "-") {
		s = s[1:]
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Define adds a preprocessor define.
func (p *Preprocessor) Define(name, value string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.defineFast(name, value)
}

// defineFast is the serial directive path. Public Define keeps the lock for
// callers that may run concurrently with preprocessing.
func (p *Preprocessor) defineFast(name, value string) {
	p.defines[name] = value
	if p.macroSet == nil {
		p.macroSet = make(map[string]struct{}, 16)
	}
	p.macroSet[name] = struct{}{}
}

func (p *Preprocessor) AddIncludePath(path string) {
	p.includePaths = append(p.includePaths, path)
}

func (p *Preprocessor) IsDefined(name string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.defines[name]
	if ok {
		return true
	}
	_, ok = p.funcMacros[name]
	return ok
}

// isDefinedFast is for serial directive processing. Macro expansion workers
// are joined before directives run, so taking the public API's RWMutex here
// only adds atomic traffic on header-heavy cold compiles.
func (p *Preprocessor) isDefinedFast(name string) bool {
	_, defined := p.macroSet[name]
	return defined
}

// evaluateIfCondition evaluates a #if condition
func (p *Preprocessor) evaluateIfCondition(condition string) bool {
	condition = strings.TrimSpace(condition)

	// General expression evaluator first (handles defined(), !, &&, ||,
	// comparisons, parens). Legacy shortcuts below only fire when it
	// declines (they're subsumed otherwise).
	if v, ok := p.evalPPExpr(condition, 0); ok {
		return v != 0
	}

	// Handle: defined(X) or defined X
	if strings.HasPrefix(condition, "defined") {
		rest := strings.TrimSpace(condition[7:])

		// Check for defined(X)
		if strings.HasPrefix(rest, "(") {
			closeIdx := strings.Index(rest, ")")
			if closeIdx > 0 {
				name := strings.TrimSpace(rest[1:closeIdx])
				return p.isDefinedFast(name)
			}
		} else {
			// Check for defined X
			parts := strings.Fields(rest)
			if len(parts) > 0 {
				return p.isDefinedFast(parts[0])
			}
		}
		return false
	}

	// Handle: !defined(X) or !defined X
	if strings.HasPrefix(condition, "!") {
		rest := strings.TrimSpace(condition[1:])
		if strings.HasPrefix(rest, "defined") {
			return !p.evaluateIfCondition(rest)
		}
	}

	// Handle numeric comparisons: 0, 1, etc.
	if condition == "0" {
		return false
	}
	if condition == "1" {
		return true
	}

	// Try to evaluate as a macro reference
	if p.isDefinedFast(condition) {
		value := p.defines[condition]
		if value == "0" {
			return false
		}
		return true
	}

	// Default: undefined macros are false
	return false
}

// evalPPExpr evaluates an #if expression to an integer (0/1 for truth).
// Supports defined(), !, &&, ||, ==, !=, <, <=, >, >=, parens, numbers
// (hex/octal/U-L suffixes), and macro references (undefined = 0, per C).
// depth guards recursive macro expansion.
func (p *Preprocessor) evalPPExpr(s string, depth int) (int64, bool) {
	if depth > 32 {
		return 0, false
	}
	t := &ppTokens{src: s}
	v, ok := t.parseOr(p, depth)
	if !ok {
		return 0, false
	}
	t.skipSpaces()
	if t.pos != len(t.src) {
		return 0, false
	}
	return v, true
}

type ppTokens struct {
	src string
	pos int
}

func (t *ppTokens) skipSpaces() {
	for t.pos < len(t.src) && (t.src[t.pos] == ' ' || t.src[t.pos] == '\t') {
		t.pos++
	}
}

func (t *ppTokens) peekOp(ops ...string) string {
	t.skipSpaces()
	for _, op := range ops {
		if strings.HasPrefix(t.src[t.pos:], op) {
			return op
		}
	}
	return ""
}

func (t *ppTokens) parseOr(p *Preprocessor, depth int) (int64, bool) {
	left, ok := t.parseAnd(p, depth)
	if !ok {
		return 0, false
	}
	for {
		if t.peekOp("||") == "" {
			return left, true
		}
		t.pos += 2
		right, ok := t.parseAnd(p, depth)
		if !ok {
			return 0, false
		}
		if left != 0 || right != 0 {
			left = 1
		} else {
			left = 0
		}
	}
}

func (t *ppTokens) parseAnd(p *Preprocessor, depth int) (int64, bool) {
	left, ok := t.parseCmp(p, depth)
	if !ok {
		return 0, false
	}
	for {
		if t.peekOp("&&") == "" {
			return left, true
		}
		t.pos += 2
		right, ok := t.parseCmp(p, depth)
		if !ok {
			return 0, false
		}
		if left != 0 && right != 0 {
			left = 1
		} else {
			left = 0
		}
	}
}

func (t *ppTokens) parseCmp(p *Preprocessor, depth int) (int64, bool) {
	left, ok := t.parseUnary(p, depth)
	if !ok {
		return 0, false
	}
	for {
		op := t.peekOp("==", "!=", ">=", "<=", ">", "<")
		if op == "" {
			return left, true
		}
		t.pos += len(op)
		right, ok := t.parseUnary(p, depth)
		if !ok {
			return 0, false
		}
		switch op {
		case "==":
			if left == right {
				left = 1
			} else {
				left = 0
			}
		case "!=":
			if left != right {
				left = 1
			} else {
				left = 0
			}
		case ">=":
			if left >= right {
				left = 1
			} else {
				left = 0
			}
		case "<=":
			if left <= right {
				left = 1
			} else {
				left = 0
			}
		case ">":
			if left > right {
				left = 1
			} else {
				left = 0
			}
		case "<":
			if left < right {
				left = 1
			} else {
				left = 0
			}
		}
	}
}

func (t *ppTokens) parseUnary(p *Preprocessor, depth int) (int64, bool) {
	t.skipSpaces()
	if t.pos < len(t.src) && t.src[t.pos] == '!' {
		t.pos++
		v, ok := t.parseUnary(p, depth)
		if !ok {
			return 0, false
		}
		if v == 0 {
			return 1, true
		}
		return 0, true
	}
	if strings.HasPrefix(t.src[t.pos:], "defined") {
		rest := t.src[t.pos+len("defined"):]
		if len(rest) > 0 && !isIdentifierChar(rest[0]) {
			t.pos += len("defined")
			t.skipSpaces()
			name := ""
			if t.pos < len(t.src) && t.src[t.pos] == '(' {
				t.pos++
				t.skipSpaces()
				start := t.pos
				for t.pos < len(t.src) && isIdentifierChar(t.src[t.pos]) {
					t.pos++
				}
				name = t.src[start:t.pos]
				t.skipSpaces()
				if t.pos < len(t.src) && t.src[t.pos] == ')' {
					t.pos++
				} else {
					return 0, false
				}
			} else {
				start := t.pos
				for t.pos < len(t.src) && isIdentifierChar(t.src[t.pos]) {
					t.pos++
				}
				name = t.src[start:t.pos]
			}
			if p.isDefinedFast(name) {
				return 1, true
			}
			return 0, true
		}
	}
	if t.pos < len(t.src) && t.src[t.pos] == '(' {
		t.pos++
		v, ok := t.parseOr(p, depth)
		if !ok {
			return 0, false
		}
		t.skipSpaces()
		if t.pos >= len(t.src) || t.src[t.pos] != ')' {
			return 0, false
		}
		t.pos++
		return v, true
	}
	start := t.pos
	for t.pos < len(t.src) && (isIdentifierChar(t.src[t.pos])) {
		t.pos++
	}
	if t.pos == start {
		return 0, false
	}
	tok := t.src[start:t.pos]
	stripped := tok
	for len(stripped) > 0 && (stripped[len(stripped)-1] == 'u' || stripped[len(stripped)-1] == 'U' ||
		stripped[len(stripped)-1] == 'l' || stripped[len(stripped)-1] == 'L') {
		stripped = stripped[:len(stripped)-1]
	}
	if v, err := strconv.ParseUint(stripped, 0, 64); err == nil {
		return int64(v), true
	}
	if val, defined := p.defines[tok]; defined {
		if val == "" {
			return 1, true
		}
		return p.evalPPExpr(val, depth+1)
	}
	return 0, true
}

// seaPPTrace logs preprocessor decisions when SEA_PPTRACE=1 (debugging
// nondeterminism).
func seaPPTrace(format string, args ...interface{}) {
	if envSeaPPTrace {
		fmt.Fprintf(os.Stderr, "[PP] "+format+"\n", args...)
	}
}

// fastProcess handles the common Ahoy-generated unity shape: the only
// directives are `#line`/`#pragma` (which Process ignores) and no macro in
// a code line is defined. It avoids the full per-line directive/macro
// machinery while producing byte-identical output.
func (p *Preprocessor) fastProcess(source string, max int) (string, bool) {
	if strings.Contains(source, "__LINE__") || strings.Contains(source, "__FILE__") {
		return "", false
	}
	// A single scan of raw lines for real directives; generated editor C
	// has ~36k `#line` lines and only a handful of harmless ones. Iterate
	// by offsets instead of strings.Split, which allocated a large header
	// slice in every parallel chunk only to fall back at the first #if.
	for pos := 0; pos < len(source); {
		end := strings.IndexByte(source[pos:], '\n')
		if end < 0 {
			end = len(source) - pos
		}
		raw := source[pos : pos+end]
		pos += end
		if pos < len(source) && source[pos] == '\n' {
			pos++
		}
		i := 0
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= len(raw) || raw[i] != '#' {
			continue
		}
		j := i + 1
		for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
			j++
		}
		rest := raw[j:]
		if strings.HasPrefix(rest, "line") || strings.HasPrefix(rest, "pragma") {
			continue
		}
		return "", false // real directive: use the full path
	}
	lines := joinLogicalLinesSlice(splitCleanedLines(source))
	var b strings.Builder
	if len(source) < max {
		b.Grow(len(source))
	}
	for _, line := range lines {
		if startsWithDirective(line) {
			continue
		}
		if len(p.macroSet) > 0 && p.hasMacroInline(line) {
			return "", false // a real macro use: full expansion needed
		}
		b.WriteString(line)
		b.WriteByte('\n')
		if b.Len() > max {
			return "", false
		}
	}
	return b.String(), true
}

func ppDirective(line string) string {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r') {
		i++
	}
	if i >= len(line) || line[i] != '#' {
		return ""
	}
	i++
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	start := i
	for i < len(line) && ((line[i] >= 'a' && line[i] <= 'z') || (line[i] >= 'A' && line[i] <= 'Z')) {
		i++
	}
	return line[start:i]
}

// cloneReadOnly shares the macro/type tables for a suffix that contains no
// state-changing directives. Each clone has its own mutex and builder state.
func (p *Preprocessor) cloneReadOnly() *Preprocessor {
	return &Preprocessor{
		defines: p.defines, funcMacros: p.funcMacros, macroSet: p.macroSet,
		includePaths: p.includePaths, processed: p.processed, dirStack: p.dirStack,
		typedefMap: p.typedefMap, structMap: p.structMap, functionSigs: p.functionSigs,
		condStack:        append([]ppCondState(nil), p.condStack...),
		noParallelMacros: true,
	}
}

func parallelPPBounds(source string, workers int) [][2]int {
	target := len(source) / workers
	if target < 256<<10 {
		target = 256 << 10
		workers = len(source) / target
		if workers < 2 {
			return nil
		}
	}
	var bounds [][2]int
	start, next, depth := 0, target, 0
	for pos := 0; pos < len(source); {
		end := strings.IndexByte(source[pos:], '\n')
		if end < 0 {
			end = len(source) - pos
		}
		line := source[pos : pos+end]
		pos += end
		if pos < len(source) && source[pos] == '\n' {
			pos++
		}
		switch ppDirective(line) {
		case "if", "ifdef", "ifndef":
			depth++
		case "endif":
			depth--
		}
		if pos >= next && depth == 0 && len(bounds) < workers-1 {
			bounds = append(bounds, [2]int{start, pos})
			start = pos
			next += target
		}
	}
	if depth != 0 || start >= len(source) {
		return nil
	}
	bounds = append(bounds, [2]int{start, len(source)})
	return bounds
}

// largestStateFreeGap finds the longest region between macro-state directives
// (define/undef/include). Both boundaries must be outside conditionals so the
// region can be split again at balanced #if lines. This handles both old
// unity files (one large suffix) and newer files with runtime includes after
// the generated body.
func largestStateFreeGap(source string) (start, end int, ok bool) {
	type boundary struct {
		before int
		after  int
		cond   int
	}
	type directiveEvent struct {
		before int
		after  int
		delta  int
		state  bool
	}
	var events []directiveEvent
	add := func(pattern string) {
		for search := 0; search < len(source); {
			rel := strings.Index(source[search:], pattern)
			if rel < 0 {
				return
			}
			hash := search + rel
			// A directive's '#' must be the first non-whitespace byte on
			// its physical line. This rejects #if text inside C strings.
			lineStart := hash - 1
			for lineStart >= 0 && source[lineStart] != '\n' {
				lineStart--
			}
			lineStart++
			valid := true
			for i := lineStart; i < hash; i++ {
				if source[i] != ' ' && source[i] != '\t' && source[i] != '\r' {
					valid = false
					break
				}
			}
			if valid {
				lineEnd := strings.IndexByte(source[hash:], '\n')
				if lineEnd < 0 {
					lineEnd = len(source) - hash
				} else {
					lineEnd += hash
				}
				next := lineEnd
				if next < len(source) {
					next++
				}
				switch ppDirective(source[hash:lineEnd]) {
				case "if", "ifdef", "ifndef":
					events = append(events, directiveEvent{before: lineStart, after: next, delta: 1})
				case "endif":
					events = append(events, directiveEvent{before: lineStart, after: next, delta: -1})
				case "define", "undef", "include":
					events = append(events, directiveEvent{before: lineStart, after: next, state: true})
				}
			}
			search = hash + 1
		}
	}
	// Exact spellings cover normal directives. The whitespace forms cover
	// `# define`, `#  ifdef`, and tab-separated directives without scanning
	// every generated #line.
	add("#if")
	add("#endif")
	add("#define")
	add("#undef")
	add("#include")
	add("# ")
	add("#\t")
	sort.Slice(events, func(i, j int) bool { return events[i].before < events[j].before })
	var states []boundary
	cond := 0
	for _, ev := range events {
		cond += ev.delta
		if ev.state {
			states = append(states, boundary{before: ev.before, after: ev.after, cond: cond})
		}
	}
	best := 256 << 10
	consider := func(a, b int) {
		if b-a <= best {
			return
		}
		gap := source[a:b]
		if strings.Contains(gap, "__LINE__") || strings.Contains(gap, "__FILE__") {
			return
		}
		start, end, best = a, b, b-a
	}
	if len(states) == 0 {
		if cond == 0 {
			consider(0, len(source))
		}
	} else {
		if states[0].cond == 0 {
			consider(0, states[0].before)
		}
		for i := 0; i+1 < len(states); i++ {
			if states[i].cond == 0 && states[i+1].cond == 0 {
				consider(states[i].after, states[i+1].before)
			}
		}
		if cond == 0 && states[len(states)-1].cond == 0 {
			consider(states[len(states)-1].after, len(source))
		}
	}
	return start, end, best > 256<<10
}

func conditionalRegionSplittable(source string) bool {
	if len(source) < 512<<10 {
		return false
	}
	depth := 0
	splittable := false
	for pos := 0; pos < len(source); {
		end := strings.IndexByte(source[pos:], '\n')
		if end < 0 {
			end = len(source) - pos
		}
		line := source[pos : pos+end]
		pos += end
		if pos < len(source) && source[pos] == '\n' {
			pos++
		}
		switch ppDirective(line) {
		case "if", "ifdef", "ifndef":
			depth++
		case "endif":
			depth--
			if depth < 0 {
				return false
			}
		}
		if depth == 0 && pos >= 256<<10 && pos <= len(source)-(256<<10) {
			splittable = true
		}
	}
	return depth == 0 && splittable
}

// largestConditionalGap finds a large region at one conditional depth. Inner
// balanced #if blocks remain inside the region; macro-state changes and
// conditionals that enter/leave the chosen depth are hard boundaries.
func largestConditionalGap(source string, baseDepth int) (start, end int, ok bool) {
	if baseDepth < 0 || baseDepth > 64 {
		return 0, 0, false
	}
	const maxLevels = 65
	var open [maxLevels]bool
	var regionStart [maxLevels]int
	for level := 0; level <= baseDepth; level++ {
		open[level] = true
	}
	best := 256 << 10
	consider := func(a, b int) {
		if b-a <= best {
			return
		}
		gap := source[a:b]
		if !conditionalRegionSplittable(gap) {
			return
		}
		start, end, best = a, b, b-a
	}
	depth, maxDepth := baseDepth, baseDepth
	lineStart := 0
	for i := 0; i < len(source); i++ {
		if source[i] != '#' {
			if source[i] == '\n' {
				lineStart = i + 1
			}
			continue
		}
		valid := true
		for j := lineStart; j < i; j++ {
			if source[j] != ' ' && source[j] != '\t' && source[j] != '\r' {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		lineEnd := i
		for lineEnd < len(source) && source[lineEnd] != '\n' {
			lineEnd++
		}
		pos := lineEnd
		if pos < len(source) {
			pos++
		}
		directiveLineStart := lineStart
		dir := ppDirective(source[i:lineEnd])
		i = lineEnd
		lineStart = pos
		if dir == "" || dir == "line" || dir == "pragma" {
			continue
		}
		before := depth
		stateChange := false
		switch dir {
		case "if", "ifdef", "ifndef":
			depth++
		case "endif":
			depth--
			if depth < 0 {
				return 0, 0, false
			}
		case "define", "undef", "include":
			stateChange = true
		}
		if depth > maxDepth {
			maxDepth = depth
		}
		for level := 0; level <= maxDepth; level++ {
			if stateChange {
				if depth >= level {
					if open[level] {
						consider(regionStart[level], directiveLineStart)
					}
					open[level] = true
					regionStart[level] = pos
				}
				continue
			}
			switch dir {
			case "if", "ifdef", "ifndef":
				if before < level && depth >= level {
					open[level] = true
					regionStart[level] = pos
				}
			case "endif":
				if before >= level && depth < level {
					if open[level] {
						consider(regionStart[level], directiveLineStart)
					}
					open[level] = false
				}
			case "else", "elif":
				if before == level {
					if open[level] {
						consider(regionStart[level], directiveLineStart)
					}
					open[level] = depth >= level
					regionStart[level] = pos
				}
			}
		}
	}

	for level := 0; level <= maxDepth; level++ {
		if open[level] {
			consider(regionStart[level], len(source))
		}
	}
	return start, end, best > 256<<10
}

// processFast parallelizes the largest region at a stable conditional depth.
// Serial prefix/tail segments evaluate directives and carry the conditional
// snapshot; balanced inner #if blocks remain inside the parallel middle.
func (p *Preprocessor) processFast(source string) (string, error) {
	const minParallel = 1 << 20
	if len(source) < minParallel || runtime.GOMAXPROCS(0) < 2 || os.Getenv("SEA_PP_PARALLEL") == "0" ||
		strings.Contains(source, "__LINE__") || strings.Contains(source, "__FILE__") {
		return p.processSegment(source)
	}
	start, end, ok := largestConditionalGap(source, len(p.condStack))
	if !ok {
		return p.processSegment(source)
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 24 {
		workers = 24
	}
	middle := source[start:end]
	bounds := parallelPPBounds(middle, workers)
	if len(bounds) < 2 {
		return p.processSegment(source)
	}
	prefix := ""
	if start > 0 {
		var err error
		prefix, err = p.processSegment(source[:start])
		if err != nil {
			return "", err
		}
	}
	parts := make([]string, len(bounds))
	errs := make([]error, len(bounds))
	var wg sync.WaitGroup
	for i, span := range bounds {
		wg.Add(1)
		go func(i int, span [2]int) {
			defer wg.Done()
			parts[i], errs[i] = p.cloneReadOnly().processSegment(middle[span[0]:span[1]])
		}(i, span)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return "", err
		}
	}
	tail := ""
	if end < len(source) {
		var err error
		tail, err = p.processFast(source[end:])
		if err != nil {
			return "", err
		}
	}
	var out strings.Builder
	out.Grow(len(source))
	segments := make([]string, 0, len(parts)+2)
	if strings.Trim(prefix, "\n") != "" {
		segments = append(segments, prefix)
	}
	for _, part := range parts {
		if strings.Trim(part, "\n") != "" {
			segments = append(segments, part)
		}
	}
	if strings.Trim(tail, "\n") != "" {
		segments = append(segments, tail)
	}
	for i, segment := range segments {
		if i < len(segments)-1 {
			segment = strings.TrimSuffix(segment, "\n")
			out.WriteString(segment)
			if segment != "" && !strings.HasSuffix(segment, "\n") && !strings.HasPrefix(segments[i+1], "\n") {
				out.WriteByte('\n')
			}
		} else {
			out.WriteString(segment)
		}
	}
	return out.String(), nil
}

// processFastTokens pipelines preprocessing and lexing for each parallel
// middle chunk, avoiding a separate whole-TU lex pass. Chunk lexers stay
// serial because the outer chunks already occupy the worker pool.
func (p *Preprocessor) processFastTokens(source string) ([]Token, error) {
	const minParallel = 1 << 20
	if len(source) < minParallel || runtime.GOMAXPROCS(0) < 2 || os.Getenv("SEA_PP_PARALLEL") == "0" ||
		strings.Contains(source, "__LINE__") || strings.Contains(source, "__FILE__") {
		pp, err := p.processSegment(source)
		if err != nil {
			return nil, err
		}
		return NewLexer(pp).AllTokens(), nil
	}
	start, end, ok := largestConditionalGap(source, len(p.condStack))
	if !ok {
		pp, err := p.processSegment(source)
		if err != nil {
			return nil, err
		}
		return NewLexer(pp).AllTokens(), nil
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 24 {
		workers = 24
	}
	middle := source[start:end]
	bounds := parallelPPBounds(middle, workers)
	if len(bounds) < 2 {
		pp, err := p.processSegment(source)
		if err != nil {
			return nil, err
		}
		return NewLexer(pp).AllTokens(), nil
	}
	var prefixTokens []Token
	if start > 0 {
		prefixPP, err := p.processSegment(source[:start])
		if err != nil {
			return nil, err
		}
		prefixTokens = NewLexer(prefixPP).AllTokens()
		if n := len(prefixTokens); n > 0 && prefixTokens[n-1].Type == EOF {
			prefixTokens = prefixTokens[:n-1]
		}
	}
	parts := make([][]Token, len(bounds))
	errs := make([]error, len(bounds))
	var wg sync.WaitGroup
	for i, span := range bounds {
		wg.Add(1)
		go func(i int, span [2]int) {
			defer wg.Done()
			pp, err := p.cloneReadOnly().processSegment(middle[span[0]:span[1]])
			if err != nil {
				errs[i] = err
				return
			}
			toks := NewLexer(pp).allTokensSerial()
			if n := len(toks); n > 0 && toks[n-1].Type == EOF {
				toks = toks[:n-1]
			}
			parts[i] = toks
		}(i, span)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	var tailTokens []Token
	if end < len(source) {
		var err error
		tailTokens, err = p.processFastTokens(source[end:])
		if err != nil {
			return nil, err
		}
		if n := len(tailTokens); n > 0 && tailTokens[n-1].Type == EOF {
			tailTokens = tailTokens[:n-1]
		}
	}
	total := len(prefixTokens) + len(tailTokens)
	for _, toks := range parts {
		total += len(toks)
	}
	if total > 8000000 {
		total = 8000000
	}
	out := make([]Token, 0, total+1)
	out = append(out, prefixTokens...)
	for _, toks := range parts {
		remain := total - len(out)
		if remain <= 0 {
			break
		}
		if len(toks) > remain {
			toks = toks[:remain]
		}
		out = append(out, toks...)
	}
	out = append(out, tailTokens...)
	out = append(out, Token{Type: EOF})
	return out, nil
}

func (p *Preprocessor) Process(source string) (string, error) {
	return p.process(source, false)
}

// processSegment carries conditional state across serial prefix/tail segments.
func (p *Preprocessor) processSegment(source string) (string, error) {
	return p.process(source, true)
}

func (p *Preprocessor) process(source string, persistCond bool) (string, error) {
	// RAM guard: refuse pathological inputs up front instead of growing
	// toward 40GB. Real TUs: bell.c is 138KB source -> 3.6MB
	// preprocessed; gridstone unity is ~7MB. 32MB source / 64MB output
	// is 4-8x headroom; beyond that is a runaway include/macro loop.
	const maxPPSource = 32 << 20
	const maxPPOutput = 64 << 20
	if len(source) > maxPPSource {
		return "", fmt.Errorf("preprocessor input too large (%d bytes, limit %d): possible include loop", len(source), maxPPSource)
	}
	if persistCond && len(p.condStack) > 0 && !p.condStack[len(p.condStack)-1].active {
		// Fall through: a serial tail may contain #endif/#else even though
		// the current branch is inactive.
	} else if os.Getenv("SEA_PP_NOFAST") == "" {
		if out, ok := p.fastProcess(source, maxPPOutput); ok {
			return out, nil
		}
	}
	lines := joinLogicalLinesSlice(splitCleanedLines(source))
	var result strings.Builder
	// Pre-grow to source size (most TUs expand modestly); avoids
	// repeated regrowth while still bounded by maxPPOutput below.
	if len(source) < maxPPOutput {
		result.Grow(len(source))
	}

	// Stack for conditional compilation. Segmented processing restores the
	// outer snapshot; ordinary Process/include calls start at top level.
	condStack := []ppCondState{{active: true, taken: false}}
	if persistCond {
		condStack = append(condStack, p.condStack...)
	}

	// Macro expansion is read-only with respect to preprocessor state;
	// directives are the only writers. Collect active non-directive lines
	// between directives and expand them in parallel, then append the
	// chunks in order. The old per-line WriteString loop was the largest
	// single-threaded cost (runtime.memmove in profiles).
	pending := make([]string, 0, 1024)
	overflow := false
	flushPending := func() {
		if len(pending) == 0 {
			return
		}
		if len(pending) == 1 {
			result.WriteString(p.expandMacros(pending[0]))
			result.WriteByte('\n')
		} else {
			workers := runtime.GOMAXPROCS(0)
			if p.noParallelMacros {
				workers = 1
			}
			if workers > len(pending) {
				workers = len(pending)
			}
			chunks := make([][]byte, workers)
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				lo := w * len(pending) / workers
				hi := (w + 1) * len(pending) / workers
				wg.Add(1)
				go func(w, lo, hi int) {
					defer wg.Done()
					need := hi - lo
					for _, line := range pending[lo:hi] {
						need += len(line)
					}
					b := make([]byte, 0, need)
					for _, line := range pending[lo:hi] {
						b = append(b, p.expandMacros(line)...)
						b = append(b, '\n')
					}
					chunks[w] = b
				}(w, lo, hi)
			}
			wg.Wait()
			for _, b := range chunks {
				result.Write(b)
			}
		}
		if result.Len() > maxPPOutput {
			overflow = true
		}
		pending = pending[:0]
	}

	for i, line := range lines {
		if progressActive {
			progressHere(i+1, "preprocess")
		}
		// Substitute predefined context macros (best-effort, per line).
		// Guarded by Contains: ReplaceAll scans the whole line even on
		// miss, and __LINE__/__FILE__ almost never appear (~500k lines
		// flow through here on the editor TU).
		if strings.Contains(line, "__LINE__") {
			line = strings.ReplaceAll(line, "__LINE__", strconv.Itoa(i+1))
		}
		if strings.Contains(line, "__FILE__") {
			line = strings.ReplaceAll(line, "__FILE__", "\"main.c\"")
		}
		// Fast directive check without TrimSpace alloc: skip leading
		// spaces/tabs, check for '#'. TrimSpace (which scans both ends
		// and allocates a substring header per line) only runs for
		// actual directives (a few hundred) not all 100k lines.
		j := 0
		for j < len(line) && (line[j] == ' ' || line[j] == '\t' || line[j] == '\r') {
			j++
		}
		isDirective := j < len(line) && line[j] == '#'
		var trimmed string
		if isDirective {
			trimmed = strings.TrimSpace(line)
			// #line/#pragma have no case in the directive switch below
			// (they are ignored). The generated bell unity has ~36k
			// #line lines; skip the Fields allocation for all of them.
			if trimmed == "#line" || strings.HasPrefix(trimmed, "#line ") ||
				trimmed == "#pragma" || strings.HasPrefix(trimmed, "#pragma ") {
				continue
			}
		}

		// Handle preprocessor directives
		if isDirective && strings.HasPrefix(trimmed, "#") {
			flushPending()
			if overflow {
				return "", fmt.Errorf("preprocessed output exceeded %d bytes at line %d: possible include/macro loop", maxPPOutput, i+1)
			}
			// Whitespace may appear between # and the directive
			// (`# define X` is valid C and SDL uses it).
			directive := strings.Fields("#" + strings.TrimSpace(trimmed[1:]))
			if len(directive) == 0 {
				continue
			}

			cmd := directive[0]

			switch cmd {
			case "#include":
				if !condStack[len(condStack)-1].active {
					continue
				}

				if len(directive) < 2 {
					return "", fmt.Errorf("line %d: #include requires filename", i+1)
				}

				filename := includePathToken(directive)
				originalFilename := ""
				if len(directive) > 1 {
					originalFilename = directive[1]
				}
				seaPPTrace("include@%d %q active=%v condDepth=%d", i+1, filename, condStack[len(condStack)-1].active, len(condStack))

				// Angle-bracket headers: try include paths first (project
				// headers like <SDL3/SDL_gpu.h> resolve via -I); only skip
				// when truly unfindable (real system headers).
				if strings.HasPrefix(originalFilename, "<") {
					if content, err := p.processInclude(filename, false); err == nil {
						result.WriteString(content)
						result.WriteString("\n")
						continue
					}
					result.WriteString(fmt.Sprintf("// Skipped system header: %s\n", originalFilename))
					continue
				}

				// Read and process included file
				content, err := p.processInclude(filename, true)
				if err != nil {
					// For now, just skip includes we can't find
					result.WriteString(fmt.Sprintf("// Skipped: #include %s\n", filename))
					continue
				}

				result.WriteString(content)
				result.WriteString("\n")

			case "#define":
				if !condStack[len(condStack)-1].active {
					continue
				}

				if len(directive) < 2 {
					return "", fmt.Errorf("line %d: #define requires name", i+1)
				}

				// Parse the full line to handle function-like macros
				// Format: #define NAME(params) body
				// or: #define NAME value
				restOfLine := strings.TrimSpace(line[strings.Index(line, directive[1]):])

				// Check if it's a function-like macro
				if len(restOfLine) > 0 && strings.Contains(restOfLine, "(") {
					// C rule: the `(` must IMMEDIATELY follow the name.
					// `NAME (body)` (space) and `NAME OTHER(...)` (parens
					// later in the body, e.g. SDL_WINDOW_HIDDEN) are
					// OBJECT macros. Take the first token, then check.
					tokEnd := 0
					for tokEnd < len(restOfLine) && isIdentifierChar(restOfLine[tokEnd]) {
						tokEnd++
					}
					name := restOfLine[:tokEnd]
					parenIdx := strings.Index(restOfLine, "(")

					// Check if paren is immediately after name (no space = function macro)
					if parenIdx == len(name) {
						// Function-like macro
						closeParenIdx := strings.Index(restOfLine, ")")
						if closeParenIdx > parenIdx {
							// Extract parameters
							paramsStr := restOfLine[parenIdx+1 : closeParenIdx]
							params := []string{}
							if strings.TrimSpace(paramsStr) != "" {
								for _, param := range strings.Split(paramsStr, ",") {
									params = append(params, strings.TrimSpace(param))
								}
							}

							// Extract body (everything after closing paren).
							// A trailing // comment is NOT part of the macro
							// (it would comment out the invocation line).
							body := stripDefineComment(strings.TrimSpace(restOfLine[closeParenIdx+1:]))

							if envSeaPP {
								fmt.Fprintf(os.Stderr, "MACRO %s(%v) = %q\n", name, params, body)
							}
							seaPPTrace("definemacro %q(%v)", name, params)
							p.funcMacros[name] = &FunctionMacro{
								Params: params,
								Body:   body,
							}
							if p.macroSet == nil {
								p.macroSet = make(map[string]struct{}, 16)
							}
							p.macroSet[name] = struct{}{}
							continue
						}
					}
				}

				// Simple object-like macro (comments stripped: see above).
				name := directive[1]
				value := ""
				if len(directive) > 2 {
					value = stripDefineComment(strings.Join(directive[2:], " "))
				}

				seaPPTrace("define %q = %q", name, value)
				p.defineFast(name, value)
				// Don't output the #define itself

			case "#ifdef":
				if len(directive) < 2 {
					return "", fmt.Errorf("line %d: #ifdef requires name", i+1)
				}

				name := directive[1]
				active := condStack[len(condStack)-1].active && p.isDefinedFast(name)
				condStack = append(condStack, ppCondState{active: active, taken: active})

			case "#ifndef":
				if len(directive) < 2 {
					return "", fmt.Errorf("line %d: #ifndef requires name", i+1)
				}

				name := directive[1]
				active := condStack[len(condStack)-1].active && !p.isDefinedFast(name)
				seaPPTrace("ifndef@%d %s defined=%v -> active=%v", i+1, name, p.isDefinedFast(name), active)
				condStack = append(condStack, ppCondState{active: active, taken: active})

			case "#else":
				if len(condStack) <= 1 {
					return "", fmt.Errorf("line %d: #else without #ifdef/#ifndef", i+1)
				}

				parent := condStack[len(condStack)-2].active
				current := &condStack[len(condStack)-1]
				current.active = parent && !current.taken

			case "#endif":
				if len(condStack) <= 1 {
					return "", fmt.Errorf("line %d: #endif without #ifdef/#ifndef", i+1)
				}

				condStack = condStack[:len(condStack)-1]

			case "#if":
				// Parse #if expression
				// For now, support: #if defined(X) and #if !defined(X)
				restOfLine := strings.TrimSpace(line[strings.Index(line, "#if")+3:])
				condition := p.evaluateIfCondition(restOfLine)
				active := condStack[len(condStack)-1].active && condition
				condStack = append(condStack, ppCondState{active: active, taken: active})

			case "#elif":
				if len(condStack) <= 1 {
					return "", fmt.Errorf("line %d: #elif without #if", i+1)
				}

				// Only evaluate if parent is active and no previous branch was taken
				parent := condStack[len(condStack)-2].active
				current := &condStack[len(condStack)-1]

				if parent && !current.taken {
					restOfLine := strings.TrimSpace(line[strings.Index(line, "#elif")+5:])
					condition := p.evaluateIfCondition(restOfLine)
					current.active = condition
					if condition {
						current.taken = true
					}
				} else {
					current.active = false
				}

			case "#undef":
				if !condStack[len(condStack)-1].active {
					continue
				}

				if len(directive) < 2 {
					continue
				}

				name := directive[1]
				delete(p.defines, name)
				delete(p.funcMacros, name)
				delete(p.macroSet, name)

			case "#pragma":
				// Ignore pragmas

			default:
				// Unknown directive - skip
			}

			continue
		}

		// Only include line if we're in an active block
		if condStack[len(condStack)-1].active {
			pending = append(pending, line)
		}
	}
	flushPending()
	if overflow {
		return "", fmt.Errorf("preprocessed output exceeded %d bytes: possible include/macro loop", maxPPOutput)
	}

	if persistCond {
		p.condStack = append(p.condStack[:0], condStack[1:]...)
	}
	return result.String(), nil
}

func (p *Preprocessor) processInclude(filename string, quoted bool) (string, error) {
	// Check if already processed (avoid cycles)
	if p.processed[filename] {
		seaPPTrace("processInclude(%q): already processed (raw)", filename)
		return "", nil
	}

	// Try to find the file
	var fullPath string
	var found bool

	// If filename is an absolute path, try it directly first
	if filepath.IsAbs(filename) {
		if _, err := os.Stat(filename); err == nil {
			fullPath = filename
			found = true
		}
	}

	// Quoted includes resolve beside the including file before any -I path.
	// This matters when a project vendors a newer raylib/cgltf header than the
	// stale default clibs path: the linked library and parsed layout must come
	// from the same raylib tree.
	if quoted && !found && len(p.dirStack) > 0 {
		testPath := filepath.Join(p.dirStack[len(p.dirStack)-1], filename)
		if _, err := os.Stat(testPath); err == nil {
			fullPath = testPath
			found = true
		}
	}

	// Otherwise search include paths in order.
	if !found {
		for _, searchPath := range p.includePaths {
			testPath := filepath.Join(searchPath, filename)
			if _, err := os.Stat(testPath); err == nil {
				fullPath = testPath
				found = true
				break
			}
		}
	}

	// Angle includes use -I paths first; retain the includer directory as a
	// fallback for project layouts that rely on it.
	if !quoted && !found && len(p.dirStack) > 0 {
		testPath := filepath.Join(p.dirStack[len(p.dirStack)-1], filename)
		if _, err := os.Stat(testPath); err == nil {
			fullPath = testPath
			found = true
		}
	}

	if !found {
		seaPPTrace("processInclude(%q): NOT FOUND", filename)
		return "", fmt.Errorf("include file not found: %s", filename)
	}

	// Canonicalize for the cycle guard: the same file requested under
	// different spellings ("x.h" vs "./x.h" vs absolute) must still
	// hit the guard, or two headers including each other recurse forever
	// (this OOMed the machine on bell's headers).
	if abs, err := filepath.Abs(fullPath); err == nil {
		fullPath = abs
	}
	if p.processed[fullPath] {
		seaPPTrace("processInclude(%q): canonical %q already processed", filename, fullPath)
		return "", nil
	}

	// Read file. Track this header (and the include chain) for crash reports:
	// a SIGSEGV/panic in an incomplete parser still names the header+line.
	progressEnter(fullPath, 1, "include")
	defer progressLeave()
	content, err := os.ReadFile(fullPath)
	if err != nil {
		return "", err
	}

	// Mark as processed
	seaPPTrace("processInclude(%q): processing canonical %q", filename, fullPath)
	p.processed[fullPath] = true

	// Push this file's directory for relative nested includes.
	// RAM guard: cap include nesting depth (a cycle that escapes the
	// processed-guard, e.g. via symlinked spellings, recursed until the
	// machine OOMed on bell's headers). 64 is far above any real depth.
	if len(p.dirStack) > 64 {
		return "", fmt.Errorf("include nesting too deep (possible cycle) at %s", filename)
	}
	p.dirStack = append(p.dirStack, filepath.Dir(fullPath))
	defer func() { p.dirStack = p.dirStack[:len(p.dirStack)-1] }()

	// Extract types and function signatures from this header
	// (Do this BEFORE processing to catch declarations before they're preprocessed away)
	p.ExtractTypesFromHeader(fullPath, content)

	// Process all files the same way
	return p.Process(string(content))
}

// joinLogicalLines merges code lines with unbalanced open parens (multiline
// macro invocations and calls) so textual expansion sees whole invocations.
// Consumed newlines are re-emitted as blank lines, preserving line numbers.
// Directive lines never merge. Comments can't unbalance: strings are masked
// and // comments stripped for counting (matching C, where // ends at its
// own newline... which we preserve by stripping only joined-away ones).
func joinLogicalLines(source string) string {
	return strings.Join(joinLogicalLinesSlice(strings.Split(source, "\n")), "\n")
}

// startsWithDirective is the hot check in joinLogicalLinesSlice: unlike
// HasPrefix(TrimSpace(line), "#") it never scans trailing whitespace and
// never allocates a substring header (190k lines on the bell unity TU).
func startsWithDirective(line string) bool {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return i < len(line) && line[i] == '#'
}

// joinLogicalLinesSlice is the allocation-free core of joinLogicalLines:
// it takes already-split lines and returns merged lines without the
// Join+re-Split round-trip that Process used to do (two 3.6MB strings +
// 100k-slice allocs per TU). Process and processHeaderSimple use this
// directly.
func joinLogicalLinesSlice(lines []string) []string {
	out := make([]string, 0, len(lines))
	i := 0
	for i < len(lines) {
		line := lines[i]
		if startsWithDirective(line) {
			out = append(out, line)
			i++
			continue
		}
		// Most generated-code lines have no // comment at all; skip the
		// quote-aware scan unless one is present.
		merged := line
		if strings.Index(line, "//") >= 0 {
			merged = stripLineComment(line)
		}
		// Fast path: no parens means depth 0 without masking/scanning.
		if strings.IndexAny(merged, "()") < 0 {
			out = append(out, merged)
			i++
			continue
		}
		consumed := 0
		for parenDepthMasked(merged) > 0 && i+consumed+1 < len(lines) {
			nxt := lines[i+consumed+1]
			if startsWithDirective(nxt) {
				break
			}
			if consumed > 500 {
				break
			}
			consumed++
			piece := nxt
			if strings.Index(nxt, "//") >= 0 {
				piece = stripLineComment(nxt)
			}
			merged += " " + piece
		}
		out = append(out, merged)
		for k := 0; k < consumed; k++ {
			out = append(out, "")
		}
		i += 1 + consumed
	}
	return out
}

// stripLineComment removes a // comment honoring string literals. Scans
// inline instead of allocating a masked copy of every line (the old
// maskStrings call was ~7% of preprocessor time on the bell unity).
func stripLineComment(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' || c == '\'' {
			q := c
			i++
			for i < len(s) {
				if s[i] == '\\' {
					i += 2
					continue
				}
				if s[i] == q {
					break
				}
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(s) && s[i+1] == '/' {
			return s[:i]
		}
	}
	return s
}

// analysisMask blanks string/char contents and /* */ comments for
// structural scanning (paren counting).
func analysisMask(s string) string {
	m := maskStrings(s)
	// Blank /* ... */ spans (may be unterminated on one line).
	for {
		start := strings.Index(m, "/*")
		if start < 0 {
			break
		}
		end := strings.Index(m[start+2:], "*/")
		if end < 0 {
			// Unterminated: blank to end of this analysis unit.
			b := []byte(m)
			for k := start; k < len(b); k++ {
				b[k] = ' '
			}
			m = string(b)
			break
		}
		b := []byte(m)
		for k := start; k < start+2+end+2 && k < len(b); k++ {
			b[k] = ' '
		}
		m = string(b)
	}
	return m
}

// parenDepthMasked counts unbalanced open parens in one pass, skipping
// string/char literals and comments inline. Replaces the
// analysisMask+parenDepth pair (two allocations + three scans per line).
func parenDepthMasked(s string) int {
	d := 0
	i, n := 0, len(s)
	for i < n {
		c := s[i]
		if c == '"' || c == '\'' {
			q := c
			i++
			for i < n {
				if s[i] == '\\' {
					i += 2
					continue
				}
				if s[i] == q {
					i++
					break
				}
				i++
			}
			continue
		}
		if c == '/' && i+1 < n {
			if s[i+1] == '/' {
				break // rest is a line comment
			}
			if s[i+1] == '*' {
				i += 2
				for i < n {
					if s[i] == '*' && i+1 < n && s[i+1] == '/' {
						i += 2
						break
					}
					i++
				}
				continue
			}
		}
		if c == '(' {
			d++
		} else if c == ')' {
			d--
		}
		i++
	}
	return d
}

// parenDepth counts unbalanced open parens.
func parenDepth(s string) int {
	d := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '(' {
			d++
		} else if s[i] == ')' {
			d--
		}
	}
	return d
}

// stripComments removes /* */ and // comments (phase 3, before macro
// expansion in phase 4 — matching C). Newlines are preserved exactly so
// line numbers survive. Contents of strings/chars are untouched, so
// apostrophes in comments can no longer corrupt string-aware matching
// (e.g. `bell's` masking everything to the next quote).
// splitCleanedLines fuses joinContinuedLines + stripComments + Split into
// one scan: C translation phase 2 continuations are removed, // and /* */
// comments are blanked (newlines preserved), then the buffer is split.
// This avoids two full-source ReplaceAll copies and one extra scan per TU.
func splitCleanedLines(source string) []string {
	cleaned := make([]byte, 0, len(source))
	i, n, run := 0, len(source), 0
	// Ordinary text dominates (generated C has few quotes/comments), so
	// copy it in bulk instead of one byte per iteration. `run` marks the
	// start of the pending ordinary run, flushed before any special case.
	flush := func(upto int) {
		if upto > run {
			cleaned = append(cleaned, source[run:upto]...)
		}
	}
	for i < n {
		c := source[i]
		if c == '\\' {
			if i+1 < n && source[i+1] == '\n' {
				flush(i)
				i += 2
				run = i
				continue
			}
			if i+2 < n && source[i+1] == '\r' && source[i+2] == '\n' {
				flush(i)
				i += 3
				run = i
				continue
			}
			i++
			continue
		}
		if c == '"' || c == '\'' {
			flush(i)
			q := c
			cleaned = append(cleaned, c)
			i++
			for i < n {
				d := source[i]
				if d == '\\' && i+1 < n && source[i+1] == '\n' {
					i += 2
					continue
				}
				if d == '\\' && i+2 < n && source[i+1] == '\r' && source[i+2] == '\n' {
					i += 3
					continue
				}
				cleaned = append(cleaned, d)
				i++
				if d == '\\' && i < n {
					cleaned = append(cleaned, source[i])
					i++
					continue
				}
				if d == q {
					break
				}
			}
			run = i
			continue
		}
		if c == '/' && i+1 < n && (source[i+1] == '/' || source[i+1] == '*') {
			flush(i)
			if source[i+1] == '/' {
				i += 2
				for i < n && source[i] != '\n' {
					i++
				}
			} else {
				i += 2
				for i < n {
					if source[i] == '*' && i+1 < n && source[i+1] == '/' {
						i += 2
						break
					}
					if source[i] == '\\' && i+1 < n && source[i+1] == '\n' {
						i += 2
						continue
					}
					if source[i] == '\\' && i+2 < n && source[i+1] == '\r' && source[i+2] == '\n' {
						i += 3
						continue
					}
					if source[i] == '\n' {
						cleaned = append(cleaned, '\n')
					} else {
						cleaned = append(cleaned, ' ')
					}
					i++
				}
			}
			run = i
			continue
		}
		i++
	}
	flush(n)
	// The byte slice is never mutated after this point. Point the split
	// strings directly at it instead of copying 12MB into an immutable
	// string first; the string headers keep the backing array alive.
	return strings.Split(unsafe.String(unsafe.SliceData(cleaned), len(cleaned)), "\n")
}

func stripComments(source string) string {
	var out strings.Builder
	out.Grow(len(source))
	i, n, start := 0, len(source), 0
	for i < n {
		c := source[i]
		if c == '"' || c == '\'' {
			q := c
			i++
			for i < n {
				if source[i] == '\\' {
					i += 2
					continue
				}
				if source[i] == q {
					i++
					break
				}
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && (source[i+1] == '/' || source[i+1] == '*') {
			// Copy the run of ordinary text before the comment in one
			// WriteString instead of one WriteByte per byte (the old path
			// wrote ~15MB byte-by-byte on the bell unity).
			out.WriteString(source[start:i])
			if source[i+1] == '/' {
				// Line comment: skip to newline (keep the newline).
				for i < n && source[i] != '\n' {
					i++
				}
			} else {
				// Block comment: blank it, preserving newlines.
				i += 2
				for i < n {
					if source[i] == '*' && i+1 < n && source[i+1] == '/' {
						i += 2
						break
					}
					if source[i] == '\n' {
						out.WriteByte('\n')
					} else {
						out.WriteByte(' ')
					}
					i++
				}
			}
			start = i
			continue
		}
		i++
	}
	out.WriteString(source[start:])
	return out.String()
}

// joinContinuedLines folds backslash-newline continuations (C phase 2).
// Without this, multi-line #if conditions evaluate truncated (dropping
// whole blocks) and the stray backslashes leak into code and kill the
// lexer (which used to return EOF on unknown bytes, silently ending the
// entire translation unit).
func joinContinuedLines(source string) string {
	// Handle \r\n and \n continuations.
	source = strings.ReplaceAll(source, "\\\r\n", "")
	return strings.ReplaceAll(source, "\\\n", "")
}

func (p *Preprocessor) processHeaderSimple(source string) (string, error) {
	lines := joinLogicalLinesSlice(splitCleanedLines(source))
	var result strings.Builder

	condStack := []ppCondState{{active: true, taken: false}}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "#") {
			// Whitespace may appear between # and the directive
			// (`# define X` is valid C and SDL uses it).
			directive := strings.Fields("#" + strings.TrimSpace(trimmed[1:]))
			if len(directive) == 0 {
				continue
			}

			cmd := directive[0]

			switch cmd {
			case "#include":
				if !condStack[len(condStack)-1].active {
					continue
				}

				if len(directive) < 2 {
					continue
				}

				filename := includePathToken(directive)

				// Recursively include
				content, err := p.processInclude(filename, strings.HasPrefix(directive[1], `"`))
				if err != nil {
					// Skip system headers we can't find
					result.WriteString(fmt.Sprintf("// Skipped: #include %s\n", filename))
					continue
				}

				result.WriteString(content)
				result.WriteString("\n")

			case "#define":
				if !condStack[len(condStack)-1].active {
					continue
				}

				if len(directive) < 2 {
					continue
				}

				name := directive[1]
				value := ""
				if len(directive) > 2 {
					value = stripDefineComment(strings.Join(directive[2:], " "))
				}

				p.defineFast(name, value)
				// Don't output the #define itself

			case "#ifdef":
				if len(directive) < 2 {
					continue
				}

				name := directive[1]
				active := condStack[len(condStack)-1].active && p.isDefinedFast(name)
				condStack = append(condStack, ppCondState{active: active, taken: active})

			case "#ifndef":
				if len(directive) < 2 {
					continue
				}

				name := directive[1]
				active := condStack[len(condStack)-1].active && !p.isDefinedFast(name)
				condStack = append(condStack, ppCondState{active: active, taken: active})

			case "#else":
				if len(condStack) <= 1 {
					continue
				}

				parent := condStack[len(condStack)-2].active
				current := &condStack[len(condStack)-1]
				current.active = parent && !current.taken

			case "#endif":
				if len(condStack) <= 1 {
					continue
				}

				condStack = condStack[:len(condStack)-1]

			default:
				// Keep other directives as comments
				if condStack[len(condStack)-1].active {
					result.WriteString("// ")
					result.WriteString(trimmed)
					result.WriteString("\n")
				}
			}

			continue
		}

		// Copy non-directive lines if active, with macro expansion
		if condStack[len(condStack)-1].active {
			expanded := p.expandMacros(line)
			result.WriteString(expanded)
			result.WriteString("\n")
		}
	}

	return result.String(), nil
}

// stripDefineComment removes // and /* */ comments from a #define body.
// The comment is NOT part of the macro: keeping it would comment out the
// rest of whichever line invokes the macro (e.g. RMAPI ... -> inline //...).
// Quote-aware so "http://..." values survive.
func stripDefineComment(s string) string {
	var out strings.Builder
	inStr := false
	esc := false
	i := 0
	for i < len(s) {
		c := s[i]
		if inStr {
			out.WriteByte(c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			i++
			continue
		}
		if c == '"' {
			inStr = true
			out.WriteByte(c)
			i++
			continue
		}
		if c == '/' && i+1 < len(s) && s[i+1] == '/' {
			break
		}
		if c == '/' && i+1 < len(s) && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				break
			}
			out.WriteByte(' ')
			i += end + 4
			continue
		}
		out.WriteByte(c)
		i++
	}
	return strings.TrimSpace(out.String())
}

// includePathToken extracts the file path from a split #include directive.
// Only the first token is the path (trailing // or /* */ comments belong
// to the line, not the filename); surrounding quotes/angles are stripped.
func includePathToken(directive []string) string {
	if len(directive) < 2 {
		return ""
	}
	return strings.Trim(directive[1], `"<>`)
}

func (p *Preprocessor) expandMacros(line string) string {
	// No lock: Process is single-threaded (all defines/undefs happen on
	// this goroutine); the old per-line RLock cost ~10ms of atomics on
	// the bell TU for zero benefit. Public Define/IsDefined keep their
	// locks for callers on other goroutines.

	// Fast path: most lines reference no macro at all. Single inline scan
	// (quote-aware, no mask allocation, one hash per identifier) avoids
	// the O(#macros) substring search per line that the naive loop
	// performs (2410 macros x 88k lines was the hotspot).
	if !p.hasMacroInline(line) {
		return line
	}

	// RAM guard: a self-referential macro (e.g. #define X X+Y) would
	// otherwise double the line every pass toward gigabytes. Cap a single
	// expanded line at 64KB; beyond that return as-is (caller keeps the
	// capped text, no unbounded growth).
	const maxExpandedLine = 64 << 10
	result := line
	for iter := 0; iter < 50; iter++ {
		next, again := p.expandPass(result)
		result = next
		if len(result) > maxExpandedLine {
			return result[:maxExpandedLine]
		}
		if !again {
			break
		}
	}
	return result
}

// hasMacroInline reports whether line contains a macro identifier outside
// string/char literals, in one pass with no allocation. Replaces
// maskStrings+scanHasMacro (two scans + mask alloc on quoted lines) for
// the 95%-miss fast path.
func (p *Preprocessor) hasMacroInline(s string) bool {
	i, n := 0, len(s)
	for i < n {
		c := s[i]
		if c == '"' || c == '\'' {
			q := c
			i++
			for i < n {
				if s[i] == '\\' {
					i += 2
					continue
				}
				if s[i] == q {
					i++
					break
				}
				i++
			}
			continue
		}
		if isIdentifierChar(c) {
			start := i
			i++
			for i < n && isIdentifierChar(s[i]) {
				i++
			}
			if _, ok := p.macroSet[s[start:i]]; ok {
				return true
			}
			continue
		}
		i++
	}
	return false
}

// scanHasMacro reports whether any identifier outside strings is a known macro.
func (p *Preprocessor) scanHasMacro(masked string) bool {
	// Single-set lookup: one hash per identifier instead of two
	// (defines miss + funcMacros miss on every non-macro word).
	i := 0
	for i < len(masked) {
		if isIdentifierChar(masked[i]) {
			start := i
			for i < len(masked) && isIdentifierChar(masked[i]) {
				i++
			}
			if _, ok := p.macroSet[masked[start:i]]; ok {
				return true
			}
		} else {
			i++
		}
	}
	return false
}

// expandPass performs one left-to-right macro expansion pass.
func (p *Preprocessor) expandPass(line string) (string, bool) {
	// Quote-aware single pass: copy string/char literals verbatim instead
	// of allocating a masked copy of the whole line (maskStrings was ~21%
	// of preprocessor time on the bell unity, mostly on quoted lines).
	var b strings.Builder
	b.Grow(len(line) + 8)
	i := 0
	changed := false
	again := false
	for i < len(line) {
		c := line[i]
		if c == '"' || c == '\'' {
			q := c
			b.WriteByte(c)
			i++
			for i < len(line) {
				if line[i] == '\\' && i+1 < len(line) {
					b.WriteByte(line[i])
					b.WriteByte(line[i+1])
					i += 2
					continue
				}
				end := line[i] == q
				b.WriteByte(line[i])
				i++
				if end {
					break
				}
			}
			continue
		}
		if !isIdentifierChar(c) {
			b.WriteByte(c)
			i++
			continue
		}
		start := i
		for i < len(line) && isIdentifierChar(line[i]) {
			i++
		}
		name := line[start:i]
		// function-like macro: name followed by (
		if macro, ok := p.funcMacros[name]; ok {
			j := i
			for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
				j++
			}
			if j < len(line) && line[j] == '(' {
				expansion, next := p.substituteCall(line, j, macro)
				b.WriteString(expansion)
				i = next
				changed = true
				if p.hasMacroInline(expansion) {
					again = true
				}
				continue
			}
			// not an invocation; emit name as-is
			b.WriteString(name)
			continue
		}
		// object-like macro
		if val, ok := p.defines[name]; ok {
			b.WriteString(val)
			changed = true
			if p.hasMacroInline(val) {
				again = true
			}
			continue
		}
		b.WriteString(name)
	}
	if !changed {
		return line, false
	}
	return b.String(), again
}

// substituteCall expands a function-like macro invocation whose '(' is at
// openIdx in line/masked. Returns the expansion and the index just past the
// matching ')'.
func (p *Preprocessor) substituteCall(line string, openIdx int, macro *FunctionMacro) (string, int) {
	j := openIdx + 1 // skip (
	depth := 1
	var args []string
	var cur strings.Builder
	cur.Grow(32)
	hasContent := false
	for j < len(line) && depth > 0 {
		c := line[j]
		// A quoted argument is copied verbatim; commas and parens inside
		// it are not argument separators. This replaces the old masked
		// copy of the line with an inline quote skip.
		if c == '"' || c == '\'' {
			q := c
			cur.WriteByte(c)
			j++
			for j < len(line) {
				if line[j] == '\\' && j+1 < len(line) {
					cur.WriteByte(line[j])
					cur.WriteByte(line[j+1])
					j += 2
					continue
				}
				end := line[j] == q
				cur.WriteByte(line[j])
				j++
				if end {
					break
				}
			}
			hasContent = true
			continue
		}
		if c == '(' {
			depth++
			cur.WriteByte(c)
			hasContent = true
		} else if c == ')' {
			depth--
			if depth == 0 {
				if hasContent || len(args) > 0 {
					args = append(args, strings.TrimSpace(cur.String()))
				}
				break
			}
			cur.WriteByte(c)
			hasContent = true
		} else if c == ',' && depth == 1 {
			args = append(args, strings.TrimSpace(cur.String()))
			cur.Reset()
			hasContent = false
		} else {
			cur.WriteByte(c)
			// NOTE: original tracked emptiness via currentArg != ""; a
			// whitespace-only arg still counts as content there. Preserve
			// that: any consumed char marks content.
			hasContent = true
		}
		j++
	}

	expansion := macro.Body
	for idx, param := range macro.Params {
		if idx < len(args) {
			expansion = stringifyParam(expansion, param, args[idx])
		}
	}
	for idx, param := range macro.Params {
		if idx < len(args) {
			expansion = replaceIdentifier(expansion, param, args[idx])
		}
	}
	expansion = pasteTokens(expansion)
	return expansion, j + 1
}

// maskStrings blanks the contents of "..." and '...' literals (length
// preserved) so textual macro processing never matches identifiers,
// parens, commas, # or ## inside them (e.g. "#?RADIANCE\n" or a
// single-letter param inside a message string).
func maskStrings(s string) string {
	// Fast path: lines without quotes (the vast majority) need no work
	// and no allocation. IndexAny does one scan instead of two IndexByte.
	if strings.IndexAny(s, "\"'") < 0 {
		return s
	}
	b := []byte(s)
	i := 0
	for i < len(b) {
		if b[i] == '"' || b[i] == '\'' {
			q := b[i]
			j := i + 1
			for j < len(b) {
				if b[j] == '\\' {
					j += 2
					continue
				}
				if b[j] == q {
					break
				}
				j++
			}
			for k := i + 1; k < j && k < len(b); k++ {
				b[k] = ' '
			}
			i = j + 1
		} else {
			i++
		}
	}
	return string(b)
}

// stringifyParam replaces #param with the quoted argument text (C #
// operator). Skips ## (handled separately by pasteTokens).
func stringifyParam(body, param, arg string) string {
	// Match on masked text (strings blanked), splice from original.
	masked := maskStrings(body)
	var out strings.Builder
	i := 0
	for i < len(body) {
		if masked[i] == '#' {
			if i+1 < len(masked) && masked[i+1] == '#' {
				out.WriteString("##")
				i += 2
				continue
			}
			j := i + 1
			for j < len(masked) && (masked[j] == ' ' || masked[j] == '\t') {
				j++
			}
			if strings.HasPrefix(masked[j:], param) {
				k := j + len(param)
				if (j == 0 || !isIdentifierChar(masked[j-1])) && (k >= len(masked) || !isIdentifierChar(masked[k])) {
					out.WriteString(strconv.Quote(arg))
					i = k
					continue
				}
			}
		}
		out.WriteByte(body[i])
		i++
	}
	return out.String()
}

func pasteTokens(s string) string {
	for {
		masked := maskStrings(s)
		idx := strings.Index(masked, "##")
		if idx < 0 {
			return s
		}
		left := strings.TrimRight(s[:idx], " \t")
		right := strings.TrimLeft(s[idx+2:], " \t")
		if left == "" || right == "" {
			return s
		}
		s = left + right
	}
}

func replaceIdentifier(text, identifier, replacement string) string {
	masked := maskStrings(text)
	var result strings.Builder
	i := 0

	for i < len(text) {
		// Check if we found the identifier (outside strings)
		if strings.HasPrefix(masked[i:], identifier) {
			// Check if it's a complete identifier (not part of another word)
			if (i == 0 || !isIdentifierChar(masked[i-1])) &&
				(i+len(identifier) >= len(masked) || !isIdentifierChar(masked[i+len(identifier)])) {
				result.WriteString(replacement)
				i += len(identifier)
				continue
			}
		}

		result.WriteByte(text[i])
		i++
	}

	return result.String()
}

func isIdentifierChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// isDeclIdent reports whether s is shaped like a C identifier (used to
// validate scavenged header declarations).
// isAPIMacroToken reports whether a leading return-type token is an export
// macro (B2_API, RLAPI, SDL_DECLSPEC, SDLCALL, ...) rather than a type.
func isAPIMacroToken(s string) bool {
	u := strings.ToUpper(s)
	if u == "RLAPI" || u == "SDLCALL" || u == "CALLBACK" {
		return true
	}
	if strings.HasSuffix(u, "_API") || strings.Contains(u, "DECLSPEC") || strings.Contains(u, "VISIBILITY") {
		return true
	}
	return false
}

func isDeclIdent(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isIdentifierChar(c) {
			return false
		}
		if i == 0 && c >= '0' && c <= '9' {
			return false
		}
	}
	return true
}

// isStmtKeyword reports whether s is a C statement keyword that can never
// appear in a declaration's return type (return/if/else/for/...). Guards
// the header declaration scavenger against lines like `return sinf(x);`.
func isStmtKeyword(s string) bool {
	switch s {
	case "return", "if", "else", "for", "while", "do", "switch",
		"case", "default", "goto", "break", "continue", "sizeof",
		"typedef", "_Static_assert":
		return true
	}
	return false
}

// ProcessFile is a convenience function to preprocess a file
func (p *Preprocessor) ProcessFile(filename string) (string, error) {
	content, err := os.ReadFile(filename)
	if err != nil {
		return "", err
	}

	return p.Process(string(content))
}

// ExtractTypesFromHeader parses a header file to extract typedef and struct definitions.
// content is the already-read file body (processInclude reads each
// header once; re-reading here doubled header I/O).
func (p *Preprocessor) ExtractTypesFromHeader(filename string, content []byte) error {
	lines := strings.Split(string(content), "\n")

	// First pass: collect all struct and typedef definitions
	for i := 0; i < len(lines); i++ {
		if progressActive {
			progressHere(i+1, "scan-header")
		}
		line := strings.TrimSpace(lines[i])

		// Match: typedef struct { ... } TypeName;
		if strings.HasPrefix(line, "typedef struct") {
			// Collect multi-line struct definition
			structDef := line
			braceCount := strings.Count(line, "{") - strings.Count(line, "}")

			for braceCount > 0 && i+1 < len(lines) {
				i++
				if progressActive {
					progressHere(i+1, "scan-header")
				}
				nextLine := strings.TrimSpace(lines[i])
				structDef += " " + nextLine
				braceCount += strings.Count(nextLine, "{") - strings.Count(nextLine, "}")
			}

			// Parse the typedef
			p.parseTypedefStruct(structDef)
		} else if strings.HasPrefix(line, "typedef ") && !strings.Contains(line, "{") {
			// Simple typedef alias: typedef OldType NewType;
			p.parseSimpleTypedef(line)
		}
		// Also extract function declarations for tracking return types
		// Look for RLAPI function declarations (raylib API functions)
		if strings.Contains(line, "RLAPI ") || (strings.Contains(line, "(") && strings.Contains(line, ");")) {
			p.parseFunctionDeclaration(line)
		}
	}

	// Second pass: resolve struct sizes now that all structs are known
	p.resolveStructSizes()

	return nil
}

// parseSimpleTypedef parses a simple type alias
func (p *Preprocessor) parseSimpleTypedef(line string) {
	// Example: typedef Texture Texture2D;
	// Example: typedef struct Color Color;

	line = strings.TrimPrefix(line, "typedef")
	line = strings.TrimSpace(line)
	line = strings.TrimSuffix(line, ";")
	line = strings.TrimSpace(line)

	// Split into tokens
	tokens := strings.Fields(line)
	if len(tokens) < 2 {
		return
	}

	// Last token is the new type name
	newTypeName := tokens[len(tokens)-1]
	// Everything before is the old type
	oldType := strings.Join(tokens[:len(tokens)-1], " ")

	// For simple aliases, we just create a struct with the same definition as the original
	// If the original is in our structMap, copy it
	if existing, ok := p.structMap[oldType]; ok {
		p.typedefMap[newTypeName] = existing
		p.structMap[newTypeName] = existing
	} else {
		// Otherwise, create a placeholder struct
		// This allows the typedef to be recognized even if we don't know the full definition
		p.typedefMap[newTypeName] = &StructDef{
			Name:    newTypeName,
			Members: []StructMember{},
		}
	}
}

// parseTypedefStruct parses a typedef struct definition
func (p *Preprocessor) parseTypedefStruct(def string) {
	// Example: typedef struct { float x; float y; } Vector2;
	// Example: typedef struct Color { unsigned char r, g, b, a; } Color;
	// Example: typedef struct RenderTexture { ... } RenderTexture;

	// Find the type name (after closing brace)
	closeBraceIdx := strings.LastIndex(def, "}")
	if closeBraceIdx == -1 {
		return
	}

	afterBrace := strings.TrimSpace(def[closeBraceIdx+1:])
	afterBrace = strings.TrimSuffix(afterBrace, ";")
	afterBrace = strings.TrimSpace(afterBrace)

	typeName := afterBrace
	if typeName == "" {
		return
	}

	// Extract struct name if it exists (between "struct" and "{")
	var structName string
	openBraceIdx := strings.Index(def, "{")
	if openBraceIdx != -1 {
		beforeBrace := def[:openBraceIdx]
		beforeBrace = strings.TrimPrefix(beforeBrace, "typedef")
		beforeBrace = strings.TrimPrefix(beforeBrace, "struct")
		structName = strings.TrimSpace(beforeBrace)
	}

	// Extract member definitions between braces
	if openBraceIdx == -1 {
		return
	}

	membersStr := def[openBraceIdx+1 : closeBraceIdx]
	members := p.parseStructMembers(membersStr)

	// Calculate total size
	totalSize := 0
	for _, member := range members {
		if member.Offset+member.Size > totalSize {
			totalSize = member.Offset + member.Size
		}
	}

	// Create struct type
	structType := &StructDef{
		Name:    typeName,
		Members: members,
		Size:    totalSize,
	}

	// Store under the typedef name
	p.typedefMap[typeName] = structType
	p.structMap[typeName] = structType

	// Also store under the struct name if it exists and is different
	if structName != "" && structName != typeName {
		p.structMap[structName] = structType
	}
}

// parseStructMembers parses struct member declarations
func (p *Preprocessor) parseStructMembers(membersStr string) []StructMember {
	var members []StructMember
	offset := 0

	// Split by semicolon to get individual member declarations
	declarations := strings.Split(membersStr, ";")

	for _, decl := range declarations {
		decl = strings.TrimSpace(decl)
		if decl == "" {
			continue
		}

		// Parse declaration like "float x, y" or "unsigned char r"
		parts := strings.Fields(decl)
		if len(parts) < 2 {
			continue
		}

		// Build type name from all but last part
		typeParts := parts[:len(parts)-1]
		typeStr := strings.Join(typeParts, " ")

		// Last part contains variable name(s), possibly comma-separated
		namesStr := parts[len(parts)-1]
		names := strings.Split(namesStr, ",")

		memberType := p.mapTypeString(typeStr)
		// Get size for basic types only during parsing
		// Struct sizes will be calculated later
		memberSize := p.getBasicTypeSize(memberType)

		for _, name := range names {
			name = strings.TrimSpace(name)
			if name != "" {
				members = append(members, StructMember{
					Name:   name,
					Type:   memberType,
					Offset: offset,
					Size:   memberSize,
				})
				offset += memberSize
			}
		}
	}

	return members
}

// getBasicTypeSize returns size of basic types without recursion
func (p *Preprocessor) getBasicTypeSize(typ string) int {
	typ = strings.TrimSpace(typ)

	// Pointers are 8 bytes
	if strings.HasSuffix(typ, "*") {
		return 8
	}

	// Basic types
	switch typ {
	case "char", "signed char", "unsigned char":
		return 1
	case "short", "short int", "signed short", "unsigned short":
		return 2
	case "int", "signed int", "unsigned int":
		return 4
	case "long", "signed long", "unsigned long", "long long", "signed long long", "unsigned long long":
		return 8
	case "float":
		return 4
	case "double":
		return 8
	case "void":
		return 0
	default:
		// For unknown types (including other structs), use a placeholder
		// The actual size will be resolved later
		return 0
	}
}

// getTypeSize returns the size in bytes of a type
func (p *Preprocessor) getTypeSize(typ string) int {
	return p.getTypeSizeHelper(typ, make(map[string]bool))
}

func (p *Preprocessor) getTypeSizeHelper(typ string, visited map[string]bool) int {
	// Prevent infinite recursion
	if visited[typ] {
		return 8 // Default to break cycle
	}
	visited[typ] = true

	typ = strings.TrimSpace(typ)

	// Pointers are 8 bytes
	if strings.HasSuffix(typ, "*") {
		return 8
	}

	// Check if it's a known struct
	if structDef, ok := p.structMap[typ]; ok {
		return structDef.Size
	}

	// Check for struct prefix
	if strings.HasPrefix(typ, "struct ") {
		structName := strings.TrimSpace(typ[7:])
		if structDef, ok := p.structMap[structName]; ok {
			return structDef.Size
		}
	}

	// Check typedef map
	if structDef, ok := p.typedefMap[typ]; ok {
		return structDef.Size
	}

	// Basic types
	switch typ {
	case "char", "signed char", "unsigned char":
		return 1
	case "short", "short int", "signed short", "unsigned short":
		return 2
	case "int", "signed int", "unsigned int":
		return 4
	case "long", "signed long", "unsigned long", "long long", "signed long long", "unsigned long long":
		return 8
	case "float":
		return 4
	case "double":
		return 8
	case "void":
		return 0
	default:
		return 8 // Default for unknown types
	}
}

// mapTypeString converts C type string to internal type
func (p *Preprocessor) mapTypeString(typeStr string) string {
	typeStr = strings.TrimSpace(typeStr)

	switch typeStr {
	case "int", "signed int":
		return "int"
	case "unsigned int", "unsigned":
		return "int" // Treat as int for now
	case "char", "signed char":
		return "char"
	case "unsigned char":
		return "char" // Treat as char for now
	case "float":
		return "float"
	case "double":
		return "double"
	case "void":
		return "void"
	default:
		// Could be a pointer or custom type
		if strings.HasSuffix(typeStr, "*") {
			return typeStr // Keep pointer notation
		}
		return typeStr // Return as-is for custom types
	}
}

// parseFunctionDeclaration parses a function declaration to extract return type
func (p *Preprocessor) parseFunctionDeclaration(line string) {
	// Clean up the line
	line = strings.TrimSpace(line)
	line = strings.ReplaceAll(line, "RLAPI ", "")
	// Drop comments: doc examples like `* int snprintf(...);` inside a
	// header comment must never become signatures.
	if idx := strings.Index(line, "//"); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	for {
		start := strings.Index(line, "/*")
		if start < 0 {
			break
		}
		end := strings.Index(line[start+2:], "*/")
		if end < 0 {
			line = strings.TrimSpace(line[:start])
			break
		}
		line = strings.TrimSpace(line[:start] + " " + line[start+2+end+2:])
	}
	// Comment continuations/leftovers never declare anything.
	if line == "" || line[0] == '*' || line[0] == '/' {
		return
	}

	// Skip if it doesn't look like a function declaration
	if !strings.Contains(line, "(") || !strings.Contains(line, ")") {
		return
	}

	// Find the function name and return type
	// Format: ReturnType FunctionName(params);
	parenIdx := strings.Index(line, "(")
	if parenIdx == -1 {
		return
	}

	beforeParen := strings.TrimSpace(line[:parenIdx])
	parts := strings.Fields(beforeParen)
	if len(parts) < 2 {
		return
	}

	// Last part is function name, everything before is return type.
	// Export/visibility macros (B2_API, RLAPI, SDL_DECLSPEC, ...) are not
	// types: leaving one in the spelling makes ctypeOf fail, which silently
	// downgraded `B2_API b2WorldDef b2DefaultWorldDef(void)` to a scalar
	// return. Sea then skipped the SysV sret pointer and Box2D wrote 96
	// bytes through a garbage RDI (Bell phys2d_init crash).
	funcName := parts[len(parts)-1]
	retParts := parts[:len(parts)-1]
	for len(retParts) > 1 && isAPIMacroToken(retParts[0]) {
		retParts = retParts[1:]
	}
	returnType := strings.Join(retParts, " ")

	// This scanner also sees non-declaration lines (local variable
	// initializers with calls like `float z1 = sinf(x);`, `return f(x);`,
	// control flow). A real prototype never has `=` before the paren,
	// and both the name and the return type must be type-like: reject
	// anything else, so garbage never shadows real signatures (or the
	// libc math tables) downstream. Observed harm: `float z1 =
	// sinf(roll*0.5f);` in raymath.h recorded sinf as returning
	// "float z1 =" with param "roll*0.5f", which zeroed every 3D light
	// direction and rotation in bell (calls read rax instead of xmm0,
	// args went in rdi instead of xmm0).
	if strings.Contains(beforeParen, "=") {
		return
	}
	if !isDeclIdent(funcName) {
		return
	}
	for _, tok := range strings.Fields(returnType) {
		t := strings.Trim(tok, "*")
		if t == "" {
			continue // lone stars: pointer declarator, fine
		}
		if !isDeclIdent(t) || isStmtKeyword(t) {
			return
		}
	}

	// Extract parameter types
	paramStart := parenIdx + 1
	paramEnd := strings.Index(line[paramStart:], ")")
	if paramEnd == -1 {
		return
	}

	paramsStr := strings.TrimSpace(line[paramStart : paramStart+paramEnd])
	var paramTypes []string

	if paramsStr != "" && paramsStr != "void" {
		// Split by comma
		params := strings.Split(paramsStr, ",")
		for _, param := range params {
			param = strings.TrimSpace(param)
			// A parameter of a real declaration is type-like words
			// (plus `...`); anything else (operators, strings,
			// parens from macro annotations or raw function-pointer
			// params) means this line is not a plain prototype.
			for _, tok := range strings.Fields(param) {
				t := strings.Trim(tok, "*")
				if t == "" || t == "..." {
					continue
				}
				if !isDeclIdent(t) || isStmtKeyword(t) {
					return
				}
			}
			// Extract just the type (remove parameter name)
			paramParts := strings.Fields(param)
			if len(paramParts) > 0 {
				// Simple heuristic: type is everything except last token (which is usually the name)
				// But if there's a *, it might be part of the type
				if len(paramParts) == 1 {
					paramTypes = append(paramTypes, paramParts[0])
				} else {
					// Take all but last unless last is a pointer indicator
					paramType := strings.Join(paramParts[:len(paramParts)-1], " ")
					paramTypes = append(paramTypes, paramType)
				}
			}
		}
	}

	// Store the function signature
	p.functionSigs[funcName] = &FunctionSignature{
		ReturnType: returnType,
		ParamTypes: paramTypes,
	}
}

// resolveStructSizes computes actual sizes of all structs after they're all parsed
func (p *Preprocessor) resolveStructSizes() {
	// Keep resolving until no changes (handles nested structs)
	maxIterations := 10
	for iter := 0; iter < maxIterations; iter++ {
		changed := false

		for _, structDef := range p.structMap {
			if structDef.Size > 0 {
				continue // Already computed
			}

			// Compute size from members
			totalSize := 0
			allResolved := true

			for i := range structDef.Members {
				member := &structDef.Members[i]
				if member.Size == 0 {
					// Try to resolve the member size
					memberSize := p.getTypeSizeHelper(member.Type, make(map[string]bool))
					if memberSize > 0 {
						member.Size = memberSize
						member.Offset = totalSize
						totalSize += memberSize
					} else {
						allResolved = false
					}
				} else {
					totalSize = member.Offset + member.Size
				}
			}

			if allResolved && totalSize > 0 {
				structDef.Size = totalSize
				changed = true
			}
		}

		if !changed {
			break
		}
	}
}
