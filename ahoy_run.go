package main

// Driver for .ahoy inputs: in-memory C bridge + optional incremental cache.
// .c inputs keep the original runCompiler path untouched.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type ahoyRunConfig struct {
	Input       string
	Output      string
	Run         bool
	AsmOnly     bool
	Verbose     bool
	LegacyDisk  bool
	NativeAhoy  bool
	Quiet       bool
	Incremental bool
	NoAhoyCache bool
	EmitC       string   // debug: write the unity C here and exit
	ForwardArgs []string // codegen-affecting args forwarded to ahoy-bin
	Options     CompilerOptions
}

func formatMS(d time.Duration) string {
	ms := float64(d.Nanoseconds()) / 1e6
	if ms < 1 {
		return fmt.Sprintf("%.2fms", ms)
	}
	return fmt.Sprintf("%.1fms", ms)
}

func runAhoyProgram(path string) error {
	runPath := path
	if !filepath.IsAbs(runPath) && !strings.ContainsRune(runPath, filepath.Separator) {
		runPath = "." + string(filepath.Separator) + runPath
	}
	cmd := exec.Command(runPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	err := cmd.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		return err
	}
	return nil
}

// applyManifestLinkArgs splits ahoy-bin's sea link line into the compiler
// options that produce it.
func applyManifestLinkArgs(opts *CompilerOptions, linkArgs []string) {
	seenDefine := make(map[string]bool)
	for _, d := range opts.Defines {
		seenDefine[d] = true
	}
	for _, a := range linkArgs {
		switch {
		case strings.HasPrefix(a, "-I") && len(a) > 2:
			opts.IncludePaths = append(opts.IncludePaths, a[2:])
		case strings.HasPrefix(a, "-D") && len(a) > 2:
			d := a[2:]
			if !seenDefine[d] {
				seenDefine[d] = true
				opts.Defines = append(opts.Defines, d)
			}
		default:
			opts.LibraryFlags = append(opts.LibraryFlags, a)
		}
	}
}

func copyCachedExecutable(src, dst string) error {
	if src == dst {
		return nil
	}
	return copyExecutable(src, dst)
}

// runAhoyCompiler is the .ahoy equivalent of runCompiler's .c path.
func runAhoyCompiler(cfg ahoyRunConfig) error {
	// Hard recursion guard: the real ahoy-bin ignores this variable, but if a
	// child ccompiler is ever spawned by mistake it stops here instead of
	// forking another copy.
	if os.Getenv("AHOY_SEA_BRIDGE_DEPTH") != "" {
		return fmt.Errorf("recursive .ahoy bridge invocation (AHOY_BIN likely points at ccompiler; set AHOY_REAL_BIN)")
	}
	start := time.Now()
	input, err := filepath.Abs(cfg.Input)
	if err != nil {
		return fmt.Errorf("resolving %s: %w", cfg.Input, err)
	}
	if _, err := os.Stat(input); err != nil {
		return fmt.Errorf("input not found: %s", cfg.Input)
	}

	// Args that change the generated C. -cache only affects front-end speed,
	// so it is excluded from the cache identity and added separately.
	codegenArgs := make([]string, 0, len(cfg.ForwardArgs)+2*len(cfg.Options.Defines))
	for _, d := range cfg.Options.Defines {
		codegenArgs = append(codegenArgs, "-D", d)
	}
	codegenArgs = append(codegenArgs, cfg.ForwardArgs...)

	emitArgs := append([]string{}, codegenArgs...)
	if cfg.Quiet {
		emitArgs = append(emitArgs, "-quiet")
	}
	if cfg.Incremental && !cfg.NoAhoyCache && !cacheDisabledByEnv() {
		emitArgs = append(emitArgs, "-cache")
	}

	compilerPath, _ := os.Executable()

	// Backend selection mirrors ahoy-bin -sea: try single-pass first unless
	// the caller picked a backend (or AHOY_SEA_NO_SINGLE_PASS is set), with a
	// default-pipeline retry on failure.
	seaOpts := cfg.Options
	backend, autoFallback := selectAhoyBackend(seaOpts, cfg.AsmOnly)
	switch backend {
	case "auto", "spass":
		seaOpts.SinglePass = true
	case "token":
		seaOpts.TokenPass = true
	}
	userLibs := append([]string{}, cfg.Options.LibraryFlags...)
	seaSig := seaBuildSignature(backend, cfg.Options, compilerPath, userLibs)

	// Fast path: nothing changed since the last successful build. No ahoy-bin
	// process, no parse, no codegen, no link.
	if cfg.Incremental && !cfg.LegacyDisk && !cfg.AsmOnly && cfg.EmitC == "" && !cacheDisabledByEnv() {
		ahoyBin, _ := findAhoyBin() // a valid cache does not need it to exist
		keyArgs := ahoyCacheKeyArgs(codegenArgs, backend)
		if exe, _ := cachedAhoyExecutable(input, keyArgs, codegenArgs, seaSig, ahoyBin); exe != "" {
			if err := copyCachedExecutable(exe, cfg.Output); err != nil {
				return fmt.Errorf("installing cached executable: %w", err)
			}
			fmt.Printf("✓ Compiled .ahoy to %s (cached: %s, total: %s)\n",
				cfg.Output, formatMS(0), formatMS(time.Since(start)))
			if cfg.Run {
				fmt.Println("Running program:")
				fmt.Println("==================")
				err := runAhoyProgram(cfg.Output)
				fmt.Println("==================")
				return err
			}
			return nil
		}
	}

	// Optional Phase 2 native fast path. It is deliberately tried after the
	// incremental cache (a warm cache is still faster) and before the C
	// bridge. Any unsupported construct falls back with a note.
	if cfg.NativeAhoy && !cfg.LegacyDisk && !cfg.AsmOnly && cfg.EmitC == "" {
		nativeStart := time.Now()
		handled, nerr := tryNativeAhoy(input, cfg)
		if handled && nerr == nil {
			fmt.Printf("✓ Compiled .ahoy to %s (native: %s, total: %s)\n",
				cfg.Output, formatMS(time.Since(nativeStart)), formatMS(time.Since(start)))
			if !cfg.Run {
				return nil
			}
			fmt.Println("Running program:")
			fmt.Println("==================")
			err = runAhoyProgram(cfg.Output)
			fmt.Println("==================")
			return err
		}
		if nerr != nil {
			fmt.Fprintf(os.Stderr, "(native Ahoy: %v; falling back to the in-memory C bridge)\n", nerr)
		}
	}

	manifestFile, err := os.CreateTemp("", "ahoy-sea-manifest-*.json")
	if err != nil {
		return err
	}
	manifestPath := manifestFile.Name()
	manifestFile.Close()
	defer os.Remove(manifestPath)

	bridge, err := emitAhoyUnity(input, emitArgs, manifestPath)
	if err != nil {
		return err
	}
	if cfg.EmitC != "" {
		if dir := filepath.Dir(cfg.EmitC); dir != "" && dir != "." {
			os.MkdirAll(dir, 0755)
		}
		if err := os.WriteFile(cfg.EmitC, []byte(bridge.Source), 0644); err != nil {
			return fmt.Errorf("writing %s: %w", cfg.EmitC, err)
		}
		fmt.Printf("✓ Wrote unity C: %s (%d bytes)\n", cfg.EmitC, len(bridge.Source))
		return nil
	}

	outDir, err := filepath.Abs(bridge.Manifest.OutputDir)
	if err != nil {
		outDir = bridge.Manifest.OutputDir
	}
	virtualName := strings.TrimSuffix(bridge.Manifest.PrimaryTU, ".c") + "_unity.c"
	virtualPath := filepath.Join(outDir, virtualName)
	sourceText := bridge.Source

	// Fallback mode: materialise the unity C and re-read it, exercising the
	// same on-disk shape the old flow produced.
	if cfg.LegacyDisk {
		os.MkdirAll(outDir, 0755)
		if err := os.WriteFile(virtualPath, []byte(sourceText), 0644); err != nil {
			return fmt.Errorf("writing %s: %w", virtualPath, err)
		}
		data, err := os.ReadFile(virtualPath)
		if err != nil {
			return err
		}
		sourceText = string(data)
	}

	seaOpts = cfg.Options
	backend, autoFallback = selectAhoyBackend(seaOpts, cfg.AsmOnly)
	switch backend {
	case "auto", "spass":
		seaOpts.SinglePass = true
	case "token":
		seaOpts.TokenPass = true
	}
	if cfg.AsmOnly {
		seaOpts.SinglePass = false
		seaOpts.TokenPass = false
		backend = "default"
	}
	// Apply the manifest's link line (raylib/SDL/box2d paths and libraries)
	// exactly as ahoy-bin -sea would pass it, then append user flags.
	userInclude := append([]string{}, seaOpts.IncludePaths...)
	userDefines := append([]string{}, seaOpts.Defines...)
	userLibFlags := append([]string{}, seaOpts.LibraryFlags...)
	seaOpts.IncludePaths = nil
	seaOpts.Defines = append([]string{}, userDefines...)
	seaOpts.LibraryFlags = nil
	applyManifestLinkArgs(&seaOpts, bridge.Manifest.LinkArgs)
	seaOpts.IncludePaths = append(seaOpts.IncludePaths, userInclude...)
	seaOpts.LibraryFlags = append(seaOpts.LibraryFlags, userLibFlags...)

	if dir := filepath.Dir(cfg.Output); dir != "" && dir != "." {
		os.MkdirAll(dir, 0755)
	}

	compileOnce := func(opts CompilerOptions) error {
		cp := NewCompilerPipeline(sourceText, opts)
		cp.sourceFile = virtualPath
		cp.outputFile = cfg.Output
		if err := cp.Compile(); err != nil {
			return err
		}
		if os.Getenv("SEA_PPONLY") != "" {
			return nil
		}
		if cfg.AsmOnly {
			asmFile := cfg.Output
			if asmFile == "a.out" {
				asmFile = "output.s"
			}
			if err := cp.WriteAssembly(asmFile); err != nil {
				return err
			}
			fmt.Printf("✓ Assembly generated: %s\n", asmFile)
			return nil
		}
		if !opts.SinglePass && !opts.TokenPass {
			if err := cp.AssembleAndLink(cfg.Output); err != nil {
				return err
			}
		}
		return nil
	}

	compileStart := time.Now()
	err = compileOnce(seaOpts)
	if err != nil && autoFallback && seaOpts.SinglePass {
		fmt.Println("(single-pass backend unsupported, retrying with default)")
		seaOpts.SinglePass = false
		backend = "auto" // still the auto path: cache the result as auto
		err = compileOnce(seaOpts)
	}
	if err != nil {
		return err
	}
	compileTime := time.Since(compileStart)
	if cfg.AsmOnly {
		return nil
	}

	if cfg.Incremental && !cfg.LegacyDisk && cfg.Output != "" && !cacheDisabledByEnv() {
		rec := &ahoyCacheRecord{
			Version:      ahoyCacheVersion,
			Invocation:   append([]string{}, codegenArgs...),
			SeaSignature: seaSig,
			Manifest:     *bridge.Manifest,
		}
		rec.Key = ahoyExeKey(rec, seaSig)
		if storeErr := storeAhoyExecutable(cfg.Output, rec.Key); storeErr != nil {
			if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
				fmt.Fprintf(os.Stderr, "sea cache: store executable failed: %v\n", storeErr)
			}
		} else {
			keyArgs := ahoyCacheKeyArgs(codegenArgs, backend)
			programKey := ahoyProgramKey(input, keyArgs)
			if storeErr := storeAhoyCacheRecord(programKey, rec); storeErr != nil {
				if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
					fmt.Fprintf(os.Stderr, "sea cache: store manifest failed: %v\n", storeErr)
				}
			} else if os.Getenv("AHOY_SEA_INC_DEBUG") != "" {
				fmt.Fprintf(os.Stderr, "sea cache: stored key %s\n", rec.Key)
			}
		}
	}

	fmt.Printf("✓ Compiled .ahoy to %s (%s: %s, total: %s)\n",
		cfg.Output, backendLabel(backend, seaOpts), formatMS(compileTime), formatMS(time.Since(start)))
	if !cfg.Run {
		return nil
	}
	fmt.Println("Running program:")
	fmt.Println("==================")
	err = runAhoyProgram(cfg.Output)
	fmt.Println("==================")
	return err
}

// ahoyCacheKeyArgs adds the backend label to the codegen identity so caches
// for different backends do not overwrite each other.
func ahoyCacheKeyArgs(codegenArgs []string, backend string) []string {
	out := make([]string, 0, len(codegenArgs)+1)
	out = append(out, codegenArgs...)
	out = append(out, "backend="+backend)
	return out
}

// selectAhoyBackend returns the cache label and whether a single-pass
// failure should retry with the full pipeline.
func selectAhoyBackend(opts CompilerOptions, asmOnly bool) (backend string, autoFallback bool) {
	if asmOnly {
		return "default", false
	}
	if opts.TokenPass {
		return "token", false
	}
	if opts.SinglePass {
		return "spass", false
	}
	switch strings.ToLower(os.Getenv("AHOY_SEA_BACKEND")) {
	case "token", "token-pass":
		return "token", false
	case "spass", "single-pass":
		return "spass", false
	case "default", "ast":
		return "default", false
	}
	if os.Getenv("AHOY_SEA_NO_SINGLE_PASS") != "" {
		return "default", false
	}
	return "auto", true
}

func backendLabel(backend string, opts CompilerOptions) string {
	if opts.TokenPass {
		return "token-pass"
	}
	if opts.SinglePass {
		return "single-pass"
	}
	if backend == "auto" {
		return "sea auto"
	}
	return "sea"
}
