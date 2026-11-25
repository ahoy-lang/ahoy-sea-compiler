package main

import (
	"os"
	"strings"
	"testing"
)

func TestIsSelf(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Skip("no executable path")
	}
	if !isSelf(self) {
		t.Fatal("isSelf did not recognise own executable")
	}
	if isSelf("/definitely/not/this/binary") {
		t.Fatal("isSelf matched a missing path")
	}
}

func TestFindAhoyBinNeverReturnsSelf(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Skip("no executable path")
	}
	t.Setenv("AHOY_BIN", self)
	t.Setenv("AHOY_REAL_BIN", "")
	got, err := findAhoyBin()
	if err != nil {
		return // no real ahoy-bin in this environment; acceptable
	}
	if isSelf(got) {
		t.Fatalf("findAhoyBin returned ccompiler itself: %s", got)
	}
}

func TestBridgeDepthGuard(t *testing.T) {
	t.Setenv("AHOY_SEA_BRIDGE_DEPTH", "1")
	err := runAhoyCompiler(ahoyRunConfig{Input: "does-not-matter.ahoy"})
	if err == nil || !strings.Contains(err.Error(), "recursive") {
		t.Fatalf("expected recursion guard error, got %v", err)
	}
}
