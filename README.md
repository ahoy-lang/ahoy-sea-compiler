# AhoySea C Compiler

`ahoy-sea-compiler` (Sea) is a fast, non-optimising C compiler for
Linux/x86-64 written in Go. It compiles the C emitted by the
[Ahoy](https://github.com/ahoy-lang/ahoy) compiler for the
[Bell](https://github.com/kyle-wannacott/bell) engine, including raylib,
SDL3, box2d, box3d and stb headers, without calling an external C compiler.

It is also usable as a standalone C compiler and as an importable Go
library. The backend targets the System V AMD64 ABI and writes ELF64
executables via its own assembler and ELF writer; only the final link uses
the system `gcc`/`ld`.

## Status

Sea is a practical, non-optimising compiler, not a complete ISO C
implementation. The current tree passes its differential suite against GCC
and compiles the ~460 KB Bell unity translation unit in roughly 0.2 s with
the single-pass backend (see [Performance](#performance)).

Three code-generation paths are available:

| Backend | Flag | Shape | Notes |
| --- | --- | --- | --- |
| Classic | default for `.c` | Preprocess → parse → IR → register allocation → text assembly → built-in assembler | Most complete; parallel select/emit; graph-colouring or linear-scan allocation |
| Single-pass | `-single-pass` | Preprocess → parse → direct x86-64 encoding (`spass`) | Fastest; TCC-style statement spilling; used by Bell's `bell-sea` wrapper |
| Token-pass | `-token-pass` | Token stream → direct encoding for a narrow subset; falls back to single-pass | Experimental; no AST for the supported slice |

`-O0` is the only implemented optimisation level. `-O1`..`-O3` are accepted
but currently do not add optimisation passes.

## Quick start

```bash
# Build the compiler. build.sh also detects a GOAMD64 level and can prefill
# Bell's shared header cache when ../bell is present.
./build.sh

# Compile and link a C program
./ccompiler program.c -o program

# Compile and run
./ccompiler program.c -run

# Fast backend
./ccompiler program.c -single-pass -o program

# Assembly only (writes output.s next to the compiler)
./ccompiler program.c -S
```

When the output path is omitted the compiler writes `a.out` (or
`$SEA_OUTPUT`). On an unsupported host the Go library returns
`ErrUnsupportedPlatform`; the CLI still preprocesses/parses but cannot
produce a native executable.

## Using Sea from Ahoy / Bell

Sea exposes the same driver interface as `ahoy-bin`, so it can be used as a
drop-in compiler for generated Ahoy C:

```bash
# From the bell repository
AHOY_BIN=$PWD/../ahoy-sea-compiler/bell-sea ./run.sh editor
```

`bell-sea` asks the real `ahoy-bin` for the unity C, then invokes Sea with
`-single-pass` by default, enables the header cache and content-addressed
executable cache, and reports the last C location after a crash. Set
`AHOY_SEA_NO_SINGLE_PASS=1` to test the classic backend, or
`SEA_BIN=/path/to/ccompiler` to select another build.

The compiler can also compile `.ahoy` files directly; the Ahoy front-end
runs in-process (or via `ahoy-bin`) and its C is fed to the Sea pipeline
without writing a temporary `.c` file. Relevant flags:

```text
-f <file.ahoy>       input spelling accepted from ahoy-bin
-in-memory           keep generated C in memory (default for .ahoy)
-ahoy-legacy         write the generated unity C to disk first
-incremental         reuse unchanged .ahoy/.c builds (alias: -cache)
-emit-ahoy-c <file>  write generated unity C and exit
-native-ahoy         experimental direct Ahoy subset (C bridge fallback)
```

## Supported C

The compiler covers the C used by Bell and its vendored libraries, including:

- `#include`, object/function-like macros, conditionals, `#pragma once`,
  include guards, `#`/`##`, variadic macros, `__VA_ARGS__`, `#line`,
  `#error`/`#warning`, and common predefined/compiler builtins.
- Integer and floating-point types, `_Bool`, pointers, fixed-size and
  multi-dimensional arrays, structs/unions with bitfield storage, enums,
  typedefs, function pointers, and pointer-to-array declarators such as
  `char (*names)[64]`.
- Functions, recursion, variadic calls, default parameter promotions,
  SysV struct passing/returns (including hidden sret pointers), and
  small-struct register classification.
- Control flow: `if`/`else`, `while`, `do`/`while`, `for`, `switch`,
  `break`, `continue`, `goto`/labels, and statement expressions.
- Initializers: designated and positional, nested struct/array braces,
  compound literals, string-literal char arrays, and static/global data.
- `sizeof`, `offsetof`, `_Alignof`, casts, comma/ternary operators,
  compound assignments, and the usual arithmetic/bitwise/comparison set.
- Thread-local storage for Ahoy task arenas through pthread keys (the
  generated `main.h` routes arena globals through `pthread_getspecific`
  when `__SEA__` is defined).

Not supported (or only partially supported): variable-length arrays,
`_Generic`, `_Atomic`/C11 atomics, `long double` arithmetic, inline
assembly, computed `goto`, wide strings, C23 features, DWARF debug info,
and arbitrary optimisation passes. Bitfields are laid out but not
individually addressable. The built-in linker exists but is not yet wired
to real inputs; linking still invokes `gcc`.

## Caches and diagnostics

- **Header cache** (`SEA_HEADER_CACHE_BUILD=1`): stores the preprocessed
  shared preamble and revalidates header mtimes/content. Edits invalidate
  correctly. Disable with `SEA_NO_HEADER_CACHE=1`.
- **Function cache** (`SEA_FNCACHE=1`): reuses machine code for unchanged
  functions across source edits.
- **Ahoy/executable cache** (`AHOY_SEA_NOCACHE=1` disables): Bell's wrapper
  keys the linked executable by generated C, flags and inputs.
- **Crash location**: `SEA_PROGRESS_FILE=/tmp/sea-progress` mirrors the
  current phase, include and C file/line into a small mmap'd file that
  survives a panic/SIGSEGV. `bell-sea` enables it automatically and prints
  the last location after a failed build.

```text
sea compiler: last C location: repos/box2d/phys2d_abi.h:64
sea compiler:   source: static float phys2d_pos_x(int slot);
sea compiler:   phase: scan-header
sea compiler:   included from: output/bell_unity.c:65
```

CPU profiles are available with `SEA_CPUPROFILE=/tmp/sea.prof`.

## Performance

Measured on an AMD Ryzen 9 5900X (24 threads, Go 1.27) against Bell's
current `output/main.c` (463 KB, includes raylib/SDL3/box2d/box3d headers):

| Path | Wall time |
| --- | ---: |
| Classic multi-pass (default) | ~0.75–0.82 s |
| `-token-pass` | ~0.34–0.35 s |
| `-single-pass` | ~0.21 s |

Compile-only benchmark (`BenchmarkCompileEditor`, classic backend, no
assembler/link): **~222 ms/op, 413 MB allocated, 2.32 M allocations**.
Phase timings and the history of the speed work are in
[SEA_SPEED.md](SEA_SPEED.md). The single-pass backend is the main
compile-time win still available for the classic path; see
[REVIEW-2026-12.md](REVIEW-2026-12.md) for the profile-backed analysis.

Build with `./build.sh` rather than a bare `go build` for the best host
code: it selects `GOAMD64=v3`/`v4` when the CPU supports AVX2/AVX-512
(`GOAMD64=v1` remains the portable default for release artefacts).

## Testing

```bash
# Unit + differential suite (compiles test_cases/*.c with GCC and each
# Sea backend, compares exit code and stdout)
go test -count=1 ./...

# A single differential case on all three backends
go test -count=1 -run 'TestCases/ptr_to_array' -v .

# Benchmark compile-only editor TU (requires ../bell/output/main.c)
go test -run '^$' -bench BenchmarkCompileEditor -benchmem .
```

The suite currently contains 105 test functions plus fixtures under
`test_cases/`. `-single-pass` and `-token-pass` are exercised by the same
differential cases as the default backend.

## Library API

```go
import sea "ccompiler"

err := sea.CompileToExecutable(source, "out", sea.Options{
    SourceFile:   "main.c",
    IncludePaths: []string{"include"},
    Defines:      []string{"BACKEND_RAYLIB"},
    SinglePass:   true,
    HeaderCache:  true,
    Libraries:    []string{"/path/to/libraylib.a"},
})
```

`CompileToExecutable` does not read `os.Args`, call `os.Exit`, or write a
temporary C file. It is linux/amd64 only and returns
`ErrUnsupportedPlatform` elsewhere.

## Source map

| File | Responsibility |
| --- | --- |
| `preprocessor.go`, `header_cache.go` | preprocessing, includes, macro expansion, shared preamble cache |
| `lexer.go`, `parser.go`, `tokenpass.go` | tokenisation, AST, token-stream subset |
| `compiler_pipeline.go` | driver, option parsing, phase orchestration |
| `instruction_selection.go`, `register_allocator.go` | classic IR selection and register allocation |
| `code_emitter.go`, `codegen.go` | x86-64 text emission |
| `spass.go`, `spass_*.go` | single-pass AST → machine-code backend |
| `fastasm.go`, `elf_object.go`, `elfinp.go` | in-process assembler and ELF64 object writer |
| `linker.go`, `elf_generator.go` | experimental built-in linker/ELF executable writer |
| `ahoy_bridge.go`, `ahoy_run.go`, `ahoy_cache.go`, `fncache.go` | `.ahoy` bridge, wrapper integration and caches |
| `native_ahoy.go`, `lib_api.go` | experimental native subset and Go library entry point |

## Documentation

- [ARCHITECTURE.md](ARCHITECTURE.md) — pipeline and ABI notes
- [SEA_SPEED.md](SEA_SPEED.md) — measured speed work and history
- [REVIEW-2026-12.md](REVIEW-2026-12.md) — December 2026 review, profile
  findings, missing features and roadmap
- [COMPILER.md](COMPILER.md), [QUICKREF.md](QUICKREF.md) — older deep dives;
  the line counts and feature lists there are historical snapshots

Many `FINAL_*`, `SESSION_*`, `*_STATUS.md` files are session logs retained
for history and are not current status.

## License

MIT. See the source files for details.
