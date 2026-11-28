# Sea compiler cold-build speed work

## Current result (2026-11-28)

Sea is substantially faster than its original ~1.1s cold compile, but it is
**not yet faster than TCC** on the current Bell editor unity file.

Matched benchmark on the exact 11.5MB `bell/output/bell_unity.c` produced by
`./run.sh shot editor -sea`:

| Path | Wall mean | Compiler-reported time |
|---|---:|---:|
| TCC direct compile + link | **244.2ms** | — |
| Sea, installed Bell PCH | **387.7ms** | **366.5ms** |
| Sea, all compiler caches empty | ~460–480ms | ~410–430ms |

The Ahoy wrapper reports ~319ms for its TCC C compile. Sea's installed-PCH
compiler time is therefore still ~47ms above that reference, and process wall
time remains ~143ms above direct TCC.

An older/top-level unity layout reached ~318ms compiler time with the PCH. The
current generator keeps the large body inside nested conditionals, so Sea uses
the conservative serial-body fallback and lands at ~367ms instead.

## Retained optimizations

- Parallel preprocessing/lexing of the largest safe state-free region, with
  serial directive prefixes/tails and byte/token-equivalence tests.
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
- A stateful nested-conditional preprocessing pipeline passed race tests but
  was slower than the conservative serial fallback on Bell.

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

The current-layout gap is concentrated in the serial nested-conditional body
front end, header parsing, and direct codegen. Another ~47ms is needed just to
match the Ahoy-reported TCC compiler time, and more is needed to match direct
TCC process wall time. The next useful step is a faster conditional-aware body
pipeline or a compact cached header-token representation; the first stateful
pipeline prototype did not pay for its complexity.
