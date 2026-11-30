package sea

// RunCLI runs the ccompiler command-line driver. It exists so the CLI lives in
// cmd/ccompiler while the compiler remains importable as a Go library.
// Library users call CompileToExecutable instead; RunCLI reads os.Args and may
// exit the process.
func RunCLI() {
	runCompiler()
}
