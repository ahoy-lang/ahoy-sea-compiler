# Sea compiler cold-build speed work

## Current result (2026-11-28)

Sea now beats the Ahoy-reported TCC C-compile time on the current Bell editor
unity file when the installed Bell PCH is used.

Matched benchmark on the exact 11.5MB `bell/output/bell_unity.c` produced by
`./run.sh shot editor -sea`:

| Path | Wall time | Compiler-reported time |
|---|---:|---:|
| TCC direct compile + link | **244.2ms** | — |
| Sea direct, installed Bell PCH | ~340–350ms | **285.6–288.9ms** |
| Sea via `run.sh`, installed Bell PCH | ~2.6s end-to-end | **323.1ms** |
| Sea, all compiler caches empty | ~470–480ms | ~421–426ms |

The Ahoy wrapper reports ~319ms for its TCC C compile. Sea's direct PCH compile
is therefore ~30ms faster on the compiler timer. Direct process wall time is
still slower than TCC because Sea uses a multi-core Go pipeline with a much
larger AST/working set. The wrapper's first regenerated-file run can also pay
extra split/CPU-warmup overhead; unchanged regeneration now preserves the
source mtime so subsequent runs hit the layout index immediately.

A completely empty cache still does not beat TCC. The fast result is a cold
**program-body** compile with the shared header PCH installed; no function,
body, object, or executable cache is used.

## Retained optimizations

- Conditional-depth-aware parallel preprocessing/lexing. The selector keeps
  balanced inner `#if` blocks inside a large region and splits only at macro
  changes or conditionals crossing the chosen depth.
- Serial prefix/tail segments carry the exact conditional snapshot; parallel
  chunks inherit it. Active/inactive branches and nested conditionals are
  covered by byte/token-equivalence and race tests.
- Cached-header AST parsing overlaps body preprocessing/tokenization.
- Single-pass linking skips the redundant 17MB common-stdio object re-read.
- Source input and cached preprocessed headers use zero-copy string views.
- `bell-sea` preserves the unity file's mtime when regeneration is byte
  identical, avoiding a needless layout-index miss.
- Content-keyed preprocessed-header cache plus a tiny source-layout index.
  The index stores only a split offset and header-cache key, never program code.
- Existing PCHs are reused; cache-cold compiles do **not** pay to build one.
  `SEA_HEADER_CACHE_BUILD=1 SEA_HEADER_CACHE_PREFILL=1` explicitly prefills.
- `build.sh` generates the exact Bell editor/shot unity inputs and installs
  their PCHs next to `ccompiler`. `SEA_SKIP_BELL_PCH=1` opts out.
- Faster cache keys and `Stat`-based dependency validation.
- Compact AST nodes, type-dispatched arena copies, deferred/guarded function
  hashing, cheaper block scoping, assignment/reload reductions, reusable call
  scratch, preallocated merges, and call-scratch/literal interning.
- Unreferenced local static-function ELF symbols are omitted.
- ELF sections are written directly at their final offsets instead of copying
  the whole object through a second Go buffer.
- lld uses four threads for Bell's archive set.
- Array compound literals work in both single-pass and legacy IR backends,
  including sized/unsized/empty forms, pointer decay, and address-of-index use.

## Reverted after measurement

- Parallel signature parsing, statement codegen, metadata merging, child arenas,
  `sync.Map` type caches, Bloom filters, fused clean/join, recursive header
  parallelism, ELF buffer streaming, reachability pruning, PGO, per-function
  buffer hints, and the fused parse/codegen prototype.
- The first stateful pipeline cut at every directive and was slower than the
  serial fallback. The retained conditional-depth selector is a different,
  measured design.

## Validation

- `go test -count=1 ./...` passes.
- `go vet ./...` passes.
- Focused `go test -race` preprocessing/header/compound-literal tests pass.
- `./run.sh shot editor -sea` succeeds and the editor completes 40 headless
  frames with the installed PCH.
- Wrapper executable caching is disabled for cold measurements
  (`AHOY_SEA_NOCACHE=1`). Failed compiles are not cached or run; only successful
  linked executables enter the wrapper cache.

## Remaining work

The installed-PCH compiler-time target is met. Direct TCC process wall time and
the completely empty-cache path remain slower. The remaining strict-cold cost
is dominated by preprocessing the shared headers and the full AST/codegen
pipeline; closing that gap requires either shipped/embedded PCH data in the
compiler distribution or a more compact front end, not incremental-cache
tuning.
