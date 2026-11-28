package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestFnCacheFlatRoundTrip(t *testing.T) {
	t.Setenv("SEA_FNCACHE", "1")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "fncode")
	want := map[uint64]fnCacheEntry{
		0x1234: {
			Name: "example", Hash: 0x1234, Global: true, Size: 7,
			Text: []byte{0x90, 0xc3}, Rodata: []byte("x\x00"),
			Relocs:     []ObjReloc{{Section: ".text", Offset: 1, Symbol: "puts", Type: R_X86_64_PLT32, Addend: -4}},
			Syms:       []ObjSymbol{{Name: "example", Section: ".text", Offset: 0, Global: true, Size: 7}},
			RoFixups:   []cacheRoFix{{Pos: 2, Key: ".SPS_deadbeef", Add: -4}},
			CallFixups: []cacheCallFix{{Pos: 1, Target: "helper"}},
			Strs:       []string{"hello"}, Floats: []string{"D:3ff0000000000000"},
		},
	}
	saveFnCache(path, 11, 22, 33, want)
	got := loadFnCache(path, 11, 22)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cache round trip mismatch:\n got: %#v\nwant: %#v", got, want)
	}
	if loadFnCache(path, 12, 22) != nil {
		t.Fatal("compiler mismatch should invalidate cache")
	}
	if loadFnCache(path, 11, 23) != nil {
		t.Fatal("TU mismatch should invalidate cache")
	}
}

func TestFnCacheRejectsTruncatedAndInflatedFiles(t *testing.T) {
	valid := filepath.Join(t.TempDir(), "valid")
	saveFnCache(valid, 1, 2, 3, map[uint64]fnCacheEntry{
		1: {Name: "f", Hash: 1, Text: []byte{0xc3}},
	})
	data, err := os.ReadFile(valid)
	if err != nil {
		t.Fatal(err)
	}
	for _, cut := range []int{0, 4, 20, len(data) - 1} {
		path := filepath.Join(t.TempDir(), "truncated")
		if err := os.WriteFile(path, data[:cut], 0644); err != nil {
			t.Fatal(err)
		}
		if loadFnCache(path, 1, 2) != nil {
			t.Fatalf("truncated cache (%d bytes) was accepted", cut)
		}
	}
	// Keep a valid header but claim more entries than could fit in the file.
	inflated := append([]byte(nil), data...)
	inflated[24] = 0xff
	inflated[25] = 0xff
	inflated[26] = 0xff
	inflated[27] = 0xff
	path := filepath.Join(t.TempDir(), "inflated")
	if err := os.WriteFile(path, inflated, 0644); err != nil {
		t.Fatal(err)
	}
	if loadFnCache(path, 1, 2) != nil {
		t.Fatal("inflated entry count was accepted")
	}
}
