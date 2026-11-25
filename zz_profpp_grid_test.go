package main

import (
	"os"
	"testing"
)

func TestProfPPGrid(t *testing.T) {
	src, err := os.ReadFile("/home/lee/Documents/gridstone/output/main_unity.c")
	if err != nil {
		t.Skip(err)
	}
	cp := NewCompilerPipeline(string(src), CompilerOptions{})
	cp.sourceFile = "/home/lee/Documents/gridstone/output/main_unity.c"
	for i := 0; i < 10; i++ {
		if _, err := cp.runPreprocessor(); err != nil {
			t.Fatal(err)
		}
	}
}
