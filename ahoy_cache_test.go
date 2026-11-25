package main

import (
	"crypto/sha1"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sha1Hex(b []byte) string {
	s := sha1.Sum(b)
	return hex.EncodeToString(s[:])
}

func TestManifestInputChanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.ahoy")
	if err := os.WriteFile(path, []byte("program a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	in := manifestInput{Path: path, Size: fi.Size(), ModTime: fi.ModTime().UnixNano(), SHA1: sha1Hex(data)}
	if manifestInputChanged(in) {
		t.Fatal("unchanged input reported changed")
	}

	// Same size, newer mtime, different content -> the hash must catch it.
	time.Sleep(5 * time.Millisecond)
	if err := os.WriteFile(path, []byte("program b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if !manifestInputChanged(in) {
		t.Fatal("changed content reported unchanged")
	}

	// Same content, new mtime -> hash matches, so no rebuild.
	if err := os.WriteFile(path, []byte("program a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if manifestInputChanged(manifestInput{Path: path, Size: int64(len("program a\n")), ModTime: 1, SHA1: sha1Hex([]byte("program a\n"))}) {
		t.Fatal("touched but identical input should stay cached")
	}

	if !manifestInputChanged(manifestInput{Path: filepath.Join(dir, "missing"), Size: 1}) {
		t.Fatal("missing input should invalidate")
	}
}

func TestManifestDirChangedFiltersProgram(t *testing.T) {
	dir := t.TempDir()
	write := func(name, program string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("program "+program+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.ahoy", "p")
	write("b.ahoy", "q")

	inA := fileManifestForTest(filepath.Join(dir, "a.ahoy"))
	d := manifestDir{Path: dir, Program: "p", Entries: []manifestInput{inA}}
	if manifestDirChanged(d) {
		t.Fatal("unchanged program dir reported changed")
	}

	// A file for another program must not invalidate this cache.
	write("c.ahoy", "q")
	if manifestDirChanged(d) {
		t.Fatal("unrelated program file invalidated cache")
	}

	// A new file for the same program must invalidate it.
	write("d.ahoy", "p")
	if !manifestDirChanged(d) {
		t.Fatal("new same-program file did not invalidate cache")
	}
}

func fileManifestForTest(path string) manifestInput {
	fi, err := os.Stat(path)
	if err != nil {
		return manifestInput{Path: path}
	}
	data, _ := os.ReadFile(path)
	return manifestInput{Path: path, Size: fi.Size(), ModTime: fi.ModTime().UnixNano(), SHA1: sha1Hex(data)}
}

func TestAhoyExeKeyChangesWithHeader(t *testing.T) {
	rec := &ahoyCacheRecord{
		Version: ahoyCacheVersion,
		Manifest: ahoyManifest{
			UnitySHA1: "unity",
			Files:     []manifestInput{{Path: "/a.ahoy", SHA1: "f"}},
			Headers:   []manifestInput{{Path: "/x.h", SHA1: "h1"}},
		},
		Invocation: []string{"-f", "/a.ahoy"},
	}
	k1 := ahoyExeKey(rec, "sig")
	if k1 != ahoyExeKey(rec, "sig") {
		t.Fatal("cache key is not stable")
	}
	rec.Manifest.Headers[0].SHA1 = "h2"
	if k1 == ahoyExeKey(rec, "sig") {
		t.Fatal("header change did not change the cache key")
	}
	rec.Manifest.Headers[0].SHA1 = "h1"
	if k1 != ahoyExeKey(rec, "sig") {
		t.Fatal("restoring header hash should restore the key")
	}
}

func TestApplyManifestLinkArgs(t *testing.T) {
	opts := CompilerOptions{Defines: []string{"A=1"}}
	applyManifestLinkArgs(&opts, []string{"-I/raylib", "-DA=1", "-DB=2", "-lm", "/x/libfoo.a", "-L/x"})
	if len(opts.IncludePaths) != 1 || opts.IncludePaths[0] != "/raylib" {
		t.Fatalf("include paths: %v", opts.IncludePaths)
	}
	if len(opts.Defines) != 2 || opts.Defines[0] != "A=1" || opts.Defines[1] != "B=2" {
		t.Fatalf("defines: %v", opts.Defines)
	}
	wantLibs := []string{"-lm", "/x/libfoo.a", "-L/x"}
	if len(opts.LibraryFlags) != len(wantLibs) {
		t.Fatalf("libs: %v", opts.LibraryFlags)
	}
	for i := range wantLibs {
		if opts.LibraryFlags[i] != wantLibs[i] {
			t.Fatalf("libs: %v", opts.LibraryFlags)
		}
	}
}

func TestAhoyProgramKeyStable(t *testing.T) {
	a := ahoyProgramKey("/x/main.ahoy", []string{"-D", "A"})
	b := ahoyProgramKey("/x/main.ahoy", []string{"-D", "A"})
	if a != b {
		t.Fatal("program key is not stable")
	}
	c := ahoyProgramKey("/x/main.ahoy", []string{"-D", "B"})
	if a == c {
		t.Fatal("define change did not change the program key")
	}
}
