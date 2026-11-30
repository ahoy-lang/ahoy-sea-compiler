package sea

import (
	"errors"
	"os"
	"runtime"
)

// ErrUnsupportedPlatform is returned when the caller asks the library to
// produce a native executable on a platform Sea does not target. Sea emits
// ELF64 / System V AMD64 code only.
var ErrUnsupportedPlatform = errors.New("sea: native compilation requires linux/amd64")

// Options configures an in-process compilation from a C source string.
// It intentionally avoids process-wide flags where possible; the few legacy
// knobs still read from the environment are set for the duration of the call
// and restored afterwards.
type Options struct {
	// Defines and IncludePaths match the CLI's -D and -I flags.
	Defines      []string
	IncludePaths []string
	// SourceFile is the virtual path used for relative #include resolution.
	SourceFile string
	// SinglePass selects the fast AST -> machine code backend (default for the
	// Ahoy integration). TokenPass falls back to SinglePass when unsupported.
	SinglePass bool
	TokenPass  bool
	// FunctionCache enables Sea's per-function machine-code cache.
	FunctionCache bool
	// HeaderCache enables the shared preprocessed-header cache.
	HeaderCache bool
	// ProgressFile enables the mmap'd crash-location file (Unix only).
	ProgressFile string
	Verbose      bool
	// NoDefaultRaylib suppresses the CLI's historical implicit -lraylib.
	NoDefaultRaylib bool
	// Libraries are passed verbatim to the linker (e.g. absolute .a paths).
	Libraries []string
}

// CompileToExecutable compiles source to a native executable at output.
// Unlike RunCLI it never reads os.Args, calls os.Exit, or writes a temporary
// .c file. Errors are returned to the caller.
func CompileToExecutable(source, output string, opts Options) error {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return ErrUnsupportedPlatform
	}
	if output == "" {
		return errors.New("sea: empty output path")
	}

	co := CompilerOptions{
		SourceFile:       opts.SourceFile,
		IncludePaths:     opts.IncludePaths,
		Defines:          opts.Defines,
		UseFastAsm:       true,
		SinglePass:       opts.SinglePass,
		TokenPass:        opts.TokenPass,
		Verbose:          opts.Verbose,
		NoDefaultRaylib:  opts.NoDefaultRaylib,
		LibraryFlags:     opts.Libraries,
		NoParallelSelect: os.Getenv("SEA_NO_PARALLEL_SELECT") != "",
		NoParallelEmit:   os.Getenv("SEA_NO_PARALLEL_EMIT") != "",
	}
	cp := NewCompilerPipeline(source, co)
	cp.outputFile = output
	progressOpen(opts.ProgressFile)

	// Sea's caches are still env-driven. Set them only around this call so the
	// library does not permanently change the host process environment.
	unset := func(name, value string) func() {
		old, had := os.LookupEnv(name)
		_ = os.Setenv(name, value)
		return func() {
			if had {
				_ = os.Setenv(name, old)
			} else {
				_ = os.Unsetenv(name)
			}
		}
	}
	restore := []func(){}
	if opts.FunctionCache {
		restore = append(restore, unset("SEA_FNCACHE", "1"))
	} else {
		restore = append(restore, unset("SEA_FNCACHE", "0"))
	}
	if opts.HeaderCache {
		restore = append(restore, unset("SEA_HEADER_CACHE_BUILD", "1"))
	}
	defer func() {
		for i := len(restore) - 1; i >= 0; i-- {
			restore[i]()
		}
	}()

	if err := cp.Compile(); err != nil {
		return err
	}
	// Single-pass and token-pass link inside Compile. The classic pipeline
	// still needs an explicit assemble+link step.
	if !co.SinglePass && !co.TokenPass && !cp.cacheHit {
		return cp.AssembleAndLink(output)
	}
	return nil
}
