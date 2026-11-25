# Plan: in-memory `.ahoy` builds + incremental debug builds

Status: Phase 1, Phase 2 (optional native subset) and Phase 3 are implemented.
Phase 2 is opt-in via `-native-ahoy` / `AHOY_SEA_NATIVE=1` and always falls
back to the C bridge.

## Goal

Make the sea compiler a first-class debug driver for Ahoy:

```sh
ccompiler game.ahoy -run                 # in-memory C bridge, no .c on disk
ccompiler game.ahoy -run -incremental    # warm run reuses the last binary
```

Release builds stay exactly as they are today:

```sh
ahoy-bin -f game.ahoy -release           # generated C -> gcc -O3
```

Everything new is opt-in or opt-out, and every new path has the old path as a
fallback. No existing `.c` build behaviour changes when no new flags are used.

## Current pipeline (baseline)

```
.ahoy
  -> ahoy-bin front-end (tokenize -> parse -> lint -> C codegen)
  -> output/<name>.c + main.h + main_<slug>.c on disk
  -> unity .c on disk
  -> ccompiler preprocess -> parse -> spass/IR -> object -> link
```

Measured cost is dominated by the C front-end and backend, not by Ahoy's
codegen. The front-end also has to run on every build, even when nothing
changed.

## Phase 1 — in-memory C bridge (implemented here)

```
.ahoy
  -> ahoy-bin -emit-c             (front-end + C codegen, no files written)
  -> unity C string in memory     (main.h inlined)
  -> ccompiler preprocess -> parse -> spass/IR -> object -> link
```

Design:

1. `ahoy-bin` gains `-emit-c`, `-emit-c-out <path|->` and
   `-emit-manifest <path>`. It runs the normal front-end and C codegen, then:
   - builds one unity C string from all generated TUs (sorted, duplicate
     `#include` and `#define AHOY_MAIN_TU` lines removed);
   - inlines `main.h` so no generated support file is needed on disk;
   - writes the C to stdout (or a path) and exits before any normal C write,
     tcc/gcc/sea invocation, or run step;
   - writes a JSON manifest describing every input the build depended on, the
     generated C hash, the output directory, and the link arguments.
2. `ccompiler` recognises `.ahoy` inputs and runs the bridge. The generated C
   string is handed directly to the existing pipeline; `sourceFile` is set to
   the virtual path (`<output-dir>/<name>_unity.c`) so quoted includes still
   resolve relative to where the C would normally live.
3. New flags on `ccompiler`:
   - `-in-memory` (default for `.ahoy`),
   - `-ahoy-legacy` (write the unity C to the normal output path, re-read it,
     and compile that file; use if the in-memory path is suspect),
   - `-ahoy-arg <arg>` (repeatable; forwarded to ahoy-bin),
   - `-single-tu`, `-fast`, `-no-ahoy-lint`, `-arena-routing <level>`,
     `-fstring-legacy`, `-no-arena-marks` (forwarded to ahoy-bin).
4. `.ahoy` builds default to the single-pass backend (same fast path
   `ahoy-bin -sea` already tries), with automatic retry on the default
   backend if single-pass rejects the generated C. `-token-pass` still wins
   when requested.

Compatibility:

- `ahoy-bin` without `-emit-c` is byte-for-byte the old behaviour.
- `ccompiler file.c` is unchanged.
- `-ahoy-legacy` reproduces the previous two-process, on-disk flow.

## Phase 3 — incremental debug builds (implemented here)

Two levels, both content-addressed and both opt-in via `-incremental`
(alias `-cache`). Disable with `-no-incremental` or `AHOY_SEA_NOCACHE=1`.

### 3a. `.ahoy` whole-program cache

The manifest from Phase 1 is stored in the cache directory. Before invoking
`ahoy-bin` on the next build, `ccompiler` validates it without parsing Ahoy:

- every `.ahoy` input file (size, mtime, content hash);
- every directory that contributed `.ahoy` files (catches new/removed files
  in a package);
- every C header the generated program includes;
- `-D` defines and codegen flags;
- the `ahoy-bin` and `ccompiler` binaries and link libraries.

If everything matches, the cached executable is copied to the output path and
`ahoy-bin` is never started. This is the near-zero warm path.

On a miss, the bridge runs normally, then stores:
- `manifest-<invocation>.json` — validation data for the next run;
- `build-<key>` — the linked executable, keyed by the generated C hash, the
  Ahoy invocation, the backend flags, the compiler binary and library stats.

In addition, in-memory builds pass `-cache` to `ahoy-bin` by default, so the
existing per-file AST/validation/C-header/generated-C caches are used when
Ahoy does have to re-run.

Scope: this is whole-program incrementality. Any source or header change
correctly invalidates the build and pays the full front-end + sea cost again.
Per-TU object caching is future work because Ahoy's codegen currently treats
the program as one unit (and per-TU C would re-parse the engine headers per
TU without a precompiled-header layer).

### 3b. `.c` cache

For plain C inputs, `-incremental` caches the linked executable keyed by the
preprocessed text, backend, compiler options, compiler binary and link
libraries. Preprocessing still runs because its symbol tables feed the parser;
parse, codegen, object writing and link are skipped on a hit.

The old default pipeline is untouched when the flag is absent. A preprocessed
text cache (which would also skip preprocessing) is deliberately not included
yet: replaying a preprocessed TU requires restoring the preprocessor's struct,
typedef and function-signature tables, not just the text.

## Phase 2 — optional native Ahoy subset (implemented)

Opt in with `-native-ahoy` or `AHOY_SEA_NATIVE=1`:

```
Ahoy AST (ahoy/pkg)
  -> native_ahoy.go: subset check + typed translation
  -> sea C AST
  -> spass -> object -> link
  \-> unsupported/error: note + automatic fallback to the in-memory C bridge
```

Implemented subset:
- self-contained `.ahoy` files (imports are rejected, so Bell falls back);
- functions with `int`, `float`/`f64`, `f32`, `bool`, `char`, `string`/`str`
  and `void` params/returns;
- local declarations with explicit or literal-inferred types;
- assignment, including Ahoy's compound spelling (lowered as
  `target = target op rhs`);
- `return`, `if`/`else`, `while`, `loop while`, `loop until`, nested blocks;
- integer/float/bool/string literals, identifiers, arithmetic, comparisons,
  `and`, `or`, `not`, `is`, `is not`;
- calls to other translated Ahoy functions;
- `print(...)` -> `printf` with a generated type-aware format string.

Everything else falls back, including arrays, dicts, member access, method
calls, closures, defer, jobs, switch, for-range loops, structs, enums and C
interop. The backend is deliberately optional and is tried only after the
incremental cache, so warm C-bridge builds stay the fastest path.

The native path reuses the same C ABI through sea's C AST/spass and is tested
against the C bridge output for the subset (`native_ahoy_test.go`). It needs
the sibling `ahoy/pkg` module, wired through the `replace ahoy => ../ahoy/pkg`
directive in `go.mod`; the C bridge/cache paths never invoke the native
translator.

### Bell `-sea` play/editor freeze (fixed)

The first thing the editor's Play button does is `scene_save(...)`. Bell's
scene writer grows an `ahoy_sb_*` buffer. Under spass,
`caps[h] *= 2` in the grow loop never stored: `exAssignOp` pinned the lvalue
address in a frame slot and then used the slot itself as the load/store
address, so the pointer temporary was updated instead of `caps[h]`. The loop
therefore never advanced and the editor spun at 100% CPU. `spass_expr.go`
now reloads the pinned pointer separately for the load and the store (and
reloads it again after arithmetic, because `/`/`%` use fixed RAX/RDX).
`spass_compound_test.go` covers indexed globals, pointer derefs, doubles,
bytes and struct members. Verified with `bell/run.sh -sea editor`: Play
saves the scene, launches the game through `ahoy-bin`, and the editor stays
responsive.

The same investigation fixed four more backend faults that the Bell 2D shot
hit after the scene writer:

- **Assignment conversion clobbered computed destinations.** Converting an
  int RHS to char/bool materialised it through the scratch dispenser, which
  could reuse the register holding `px[...]`; Bell's light2d texture builder
  then stored through address 255. `exAssignStore` now pins computed
  addresses before conversion and reloads them immediately before the store.
- **External large-struct arguments kept a register-based source address
  live across later argument evaluation.** `DrawTexturePro(..., WHITE)` read
  `ahoy_l2_tmp.texture` through a clobbered register. Large external struct
  args are now copied to a frame temp at argument-evaluation time.
- **C `bool` was sized as 4 bytes.** The parser mapped `bool` to `int`, so
  Box2D structs (`b2WorldDef`, `b2BodyDef`, `b2ShapeDef`) were laid out too
  large and `b2CreateWorld` read past `b2DefaultWorldDef`. `bool` is now
  1 byte (matching `_Bool` and glibc).
- **API macros leaked into return types.** Header signatures parsed as
  `B2_API b2WorldDef b2DefaultWorldDef(void)` failed `ctypeOf`, so sea skipped
  the SysV sret pointer. `B2_API`/`RLAPI`/`SDL_DECLSPEC`-style tokens are now
  stripped before storing a signature.
- **External small-struct returns used the wrong registers.** SysV returns
  float-only eightbytes in XMM0/XMM1 (`b2Vec2`, `b2Rot`, raylib `Vector2`);
  sea collected every struct from RAX/RDX. Box2D positions/velocities came
  out as NaNs. `exCollectCall` now classifies each eightbyte and reads
  XMM0/XMM1 or RAX/RDX for external calls (internal sea ABI unchanged).
- **Extern declaration swallowed a later definition.** `glue.h` declares
  `extern Mesh ahoy_shape_meshes[];` and later defines
  `Mesh ahoy_shape_meshes[8];`. The stale `IsExternal` flag made the
  definition another extern, leaving the symbol UND; the editor's first 3D
  preview dereferenced address 0 in `ahoy_caster_shape`. A non-extern
  definition now supersedes the earlier extern entry (type, size, array
  dims and storage), covered by `spass_global_test.go`.
- **spass lost outer locals after block shadowing.** `{ double r; ... }`
  replaced a function's `Renderer r` in the flat locals map permanently.
  Blocks now snapshot/restore their immediate declarations (and NoScope
  multi-declarator groups) on exit. This fixed a class of wrong-slot
  accesses across Bell (the editor/game code shadows short names heavily).

After these fixes the Bell 2D `DEMO_SHOT` run completes all 90 frames and
prints its summary (`frames: 90`, 39 spawned nodes) under spass. The default
IR pipeline still has a separate tilemap-array crash; use the default
spass/auto path for Bell.

## Using it

```sh
# Direct driver (positional source, like the old ccompiler):
ccompiler game.ahoy -run
ccompiler game.ahoy -run -incremental
ccompiler game.ahoy -token-pass -incremental -run
ccompiler game.ahoy -native-ahoy -run        # Phase 2 subset, falls back
AHOY_SEA_NATIVE=1 ccompiler game.ahoy -run   # same via env

# Drop-in AHOY_BIN for bell/run.sh (accepts ahoy-bin's -f/-r spelling):
AHOY_BIN=/path/to/ahoy-sea-compiler/ccompiler bell/run.sh shot 2d
AHOY_BIN=/path/to/ahoy-sea-compiler/ccompiler bell/run.sh shot 2d -cache

# When AHOY_BIN points at ccompiler, ccompiler locates the real ahoy-bin
# itself. Override explicitly if it is somewhere unusual:
AHOY_REAL_BIN=/path/to/ahoy-bin AHOY_BIN=/path/to/ccompiler ...

# Backend selection (default: single-pass, then default on failure):
AHOY_SEA_BACKEND=token|spass|default|auto
AHOY_SEA_NO_SINGLE_PASS=1     # same as AHOY_SEA_BACKEND=default
AHOY_SEA_NOCACHE=1            # disable both cache layers
AHOY_SEA_CACHE_DIR=<dir>      # relocate the cache
AHOY_SEA_CACHE_MAX_MB=4096    # executable cache size cap (default 4 GiB)
AHOY_SEA_CACHE_MAX_FILES=64   # newest executables kept
AHOY_SEA_INC_DEBUG=1          # cache hit/miss decisions on stderr
```

`-release`, `-target`, `-hotreload`, `-coldreload`, `-format`, `-lint` and
`-show_leaks` still belong to ahoy-bin; ccompiler errors with a pointer instead
of silently doing something different. Release builds remain
`ahoy-bin -release` (gcc -O3).

Safety: when `AHOY_BIN` points at ccompiler, `findAhoyBin` skips itself,
`AHOY_BIN`/`AHOY_REAL_BIN` are stripped from the child environment, and
`AHOY_SEA_BRIDGE_DEPTH` makes any accidental recursive invocation fail
immediately instead of forking.

## Measured on this machine

| Build | Cold | Warm (`-incremental`) | Peak RSS |
|---|---:|---:|---:|
| `hello.ahoy` in-memory | ~20 ms | ~0.5 ms | small |
| `hello.ahoy` native subset | ~10 ms | n/a (no native cache) | small |
| Bell 2D (`shot`, token backend) | ~0.8 s | ~10 ms | ~323 MB |
| Bell 2D (`spass`, cold) | ~0.9 s | — | ~821 MB |
| Bell 2D (default pipeline, cold) | ~1.8 s | — | ~1.26 GB |
| `hello.c` | ~20 ms | ~1 ms | small |

Cold numbers are idle-machine figures; they rise with system load. Warm
validation hashes the Ahoy sources and headers (a few MB) so a same-timestamp
edit cannot be missed; the rest is copying the cached executable.

The warm column skips ahoy-bin, Ahoy parse/lint/codegen, sea preprocess/parse/
codegen and link: it validates the manifest and copies the cached executable.

Current backend status: Bell 2D now runs through spass (the default in-memory
path) and completes its 90-frame shot. The old IR pipeline still has a
separate tilemap-array crash; if you explicitly set `AHOY_SEA_BACKEND=default`
and hit it, use the default auto/spass path (or `-token-pass`) meanwhile.
A rare shutdown-only stack corruption can still appear at process teardown
under the automated shot harness; it is after the frame loop and does not
affect the editor's Play launch path.

## Verification checklist

- `go build` for `ahoy/source` and `ahoy-sea-compiler`.
- `ahoy-bin -f hello.ahoy -r` unchanged.
- `ccompiler hello.c` unchanged.
- `ccompiler hello.ahoy -run` prints the program and leaves no generated `.c`
  in the output directory.
- `ccompiler hello.ahoy -run -incremental` twice: second run reports a cache
  hit and does not invoke `ahoy-bin`.
- Edit the `.ahoy` source: cache misses and the new output is used.
- `ahoy-bin -emit-c -f hello.ahoy` emits only C on stdout.
- Arrays/dicts/strings test from `ahoy/test/input` compiles and runs through
  the bridge.
- `ccompiler hello.c -incremental` twice: second run reuses the linked binary.
- Mixing `.a`/`.o`/`.so` inputs still links.
- `AHOY_BIN=ccompiler bell/run.sh shot 2d -cache` works twice; the second run
  is warm and does not fork ccompiler recursively.
- `ccompiler hello.ahoy -native-ahoy -run` compiles through the native subset;
  an array program prints the fallback note and still runs through the C
  bridge.
- `bell/run.sh -sea editor` (bell-sea) Play/Play Game saves the scene, launches
  the game, and keeps the editor responsive (verified with an auto-play smoke
  hook; the hook was removed after testing).
- `go test ./...` in both trees passes (native, bridge, cache and spass
  compound-assignment tests are new).
