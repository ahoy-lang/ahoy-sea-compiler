package main

import (
	"os"
	"testing"
)

func TestDumpObject(t *testing.T) {
	src, err := os.ReadFile("/home/lee/Documents/gridstone/output/main_unity.c")
	if err != nil {
		t.Skip(err)
	}
	cp := NewCompilerPipeline(string(src), CompilerOptions{OptimizationLevel: 0, SinglePass: true})
	cp.sourceFile = "/home/lee/Documents/gridstone/output/main_unity.c"
	cp.outputFile = "/tmp/opencode/sea_obj2.o"
	pre, err := cp.runPreprocessor()
	if err != nil {
		t.Fatal(err)
	}
	if err := cp.runParser(pre); err != nil {
		t.Fatal(err)
	}
	structs, typedefs, enums, funcs := cp.symbolTables()
	sp := NewSPass(structs, typedefs, enums, funcs, nil, 0)
	if err := sp.genTU(cp.ast); err != nil {
		t.Fatal(err)
	}
	obj := sp.finish()
	if err := obj.WriteELF("/tmp/opencode/sea_obj2.o"); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote object text=%d", len(obj.Text))
}
