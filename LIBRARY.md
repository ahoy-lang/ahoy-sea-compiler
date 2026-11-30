# Sea as a Go library

The repository root is an importable Go package (`package sea`, module
`ccompiler`). `cmd/ccompiler` is a thin CLI wrapper around it, so `ccompiler
file.c` keeps working exactly as before. Ahoy imports this package for its
`-typed-ir -typed-ir-backend sea` backend.

Build the CLI with:

```sh
go build -o ccompiler ./cmd/ccompiler
```

## API

```go
import sea "ccompiler"

err := sea.CompileToExecutable(cSource, "program", sea.Options{
    SourceFile:      "virtual_unity.c",
    Defines:         []string{"DEMO_SHOT"},
    SinglePass:      true,
    FunctionCache:   true,
    NoDefaultRaylib: true,
})
```

`CompileToExecutable` never reads `os.Args`, calls `os.Exit`, writes a
temporary `.c` file, or changes the process memory limit. It returns errors and
reports `ErrUnsupportedPlatform` outside linux/amd64. `RunCLI` is exported only
for `cmd/ccompiler` and is not used by library consumers.

Sea targets ELF64 / System V AMD64 only. The library cross-builds to other
platforms (crash-progress hooks become no-ops there), but native compilation
returns `ErrUnsupportedPlatform`.
