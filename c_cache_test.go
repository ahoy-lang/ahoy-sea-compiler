package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCCacheKeyChanges(t *testing.T) {
	opts := CompilerOptions{}
	k1 := cCacheKey("int main(){}", "default", opts, "/bin/cc")
	if k1 != cCacheKey("int main(){}", "default", opts, "/bin/cc") {
		t.Fatal("cache key is not stable")
	}
	if k1 == cCacheKey("int main(){return 1;}", "default", opts, "/bin/cc") {
		t.Fatal("source change did not change the key")
	}
	if k1 == cCacheKey("int main(){}", "spass", opts, "/bin/cc") {
		t.Fatal("backend change did not change the key")
	}
	opts.Defines = []string{"X=1"}
	if k1 == cCacheKey("int main(){}", "default", opts, "/bin/cc") {
		t.Fatal("define change did not change the key")
	}
}

func TestTryCachedCExecutableCopies(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv("AHOY_SEA_CACHE_DIR", cacheDir)
	t.Setenv("AHOY_SEA_NOCACHE", "")

	pp := "int main(){return 0;}"
	opts := CompilerOptions{Incremental: true}
	compilerPath, _ := os.Executable()
	key := cCacheKey(pp, "default", opts, compilerPath)
	cached := cCachePath(key)
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, []byte("fake-binary"), 0755); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "out")
	cp := NewCompilerPipeline(pp, opts)
	cp.outputFile = out
	if !cp.tryCachedCExecutable(pp, "default") {
		t.Fatal("expected cache hit")
	}
	if !cp.cacheHit {
		t.Fatal("cacheHit not set")
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "fake-binary" {
		t.Fatalf("unexpected output: %q", data)
	}

	// A changed preprocessed TU must miss.
	cp2 := NewCompilerPipeline(pp, opts)
	cp2.outputFile = filepath.Join(t.TempDir(), "out2")
	if cp2.tryCachedCExecutable(pp+" ", "default") {
		t.Fatal("expected cache miss for changed source")
	}
}
