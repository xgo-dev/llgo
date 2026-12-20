// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.
// See LICENSE for details.

package build

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	llvmenv "github.com/xgo-dev/llgo/xtool/env/llvm"
	"github.com/xgo-dev/llvm"
)

func nativePGOMachine(t *testing.T) llvm.TargetMachine {
	t.Helper()
	if err := llvm.InitializeNativeTarget(); err != nil {
		t.Fatal(err)
	}
	if err := llvm.InitializeNativeAsmPrinter(); err != nil {
		t.Fatal(err)
	}
	triple := llvm.DefaultTargetTriple()
	target, err := llvm.GetTargetFromTriple(triple)
	if err != nil {
		t.Fatal(err)
	}
	tm := target.CreateTargetMachine(triple, "", "", llvm.CodeGenLevelDefault, llvm.RelocPIC, llvm.CodeModelDefault)
	t.Cleanup(tm.Dispose)
	return tm
}

func parsePGOModule(t *testing.T, tm llvm.TargetMachine, ir string) llvm.Module {
	t.Helper()
	source := filepath.Join(t.TempDir(), "workload.ll")
	if err := os.WriteFile(source, []byte(ir), 0644); err != nil {
		t.Fatal(err)
	}
	buf, err := llvm.NewMemoryBufferFromFile(source)
	if err != nil {
		t.Fatal(err)
	}
	ctx := llvm.NewContext()
	t.Cleanup(ctx.Dispose)
	mod, err := ctx.ParseIR(buf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mod.Dispose)
	layout := tm.CreateTargetData()
	defer layout.Dispose()
	mod.SetTarget(tm.Triple())
	mod.SetDataLayout(layout.String())
	return mod
}

// Differently optimized instantiations of one Go generic can coexist at link
// time. A shared counter would silently count some calls in both CFG records.
func TestLinkOnceProfilesKeepIndependentCounters(t *testing.T) {
	nativePGOConfig(t)
	dir := t.TempDir()
	bin := llvmenv.New("").BinDir()
	clang := filepath.Join(bin, "clang")
	if out, err := exec.Command(clang, "--version").Output(); err != nil || !strings.Contains(string(out), "version "+llvm.Version) {
		t.Skipf("requires Clang and profile runtime matching LLVM %s", llvm.Version)
	}
	tm := nativePGOMachine(t)
	const common = `
		declare void @hot()
		declare void @cold()
		@called = external global ptr
		@%s = global ptr @duplicate
		define linkonce void @duplicate(i1 %%cond) noinline {
		  %%fn = load ptr, ptr @called
		  call void %%fn()
		  %s
		}`
	var objects []string
	for _, fn := range []struct{ name, body string }{
		{"first", "br i1 %cond, label %t, label %f\nt: call void @hot()\nret void\nf: call void @cold()\nret void"},
		{"second", "call void @cold()\nret void"},
	} {
		mod := parsePGOModule(t, tm, fmt.Sprintf(common, fn.name, fn.body))
		if _, err := (&llvmProfile{Generate: true}).runPipeline(mod, tm, "default<O2>"); err != nil {
			t.Fatal(err)
		}
		obj, err := tm.EmitToMemoryBuffer(mod, llvm.ObjectFile)
		if err != nil {
			t.Fatal(err)
		}
		defer obj.Dispose()
		path := filepath.Join(dir, fn.name+".o")
		if err := os.WriteFile(path, obj.Bytes(), 0644); err != nil {
			t.Fatal(err)
		}
		objects = append(objects, path)
	}
	main := filepath.Join(dir, "main.c")
	if err := os.WriteFile(main, []byte(`
		void hot(void){} void cold(void){} void (*called)(void) = hot;
		extern void (*first)(_Bool); extern void (*second)(_Bool);
		int main(void) { first(0); second(1); return 0; }
	`), 0644); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(dir, "train")
	if out, err := exec.Command(clang, append(objects, main, "-fprofile-generate", "-o", app)...).CombinedOutput(); err != nil {
		t.Fatalf("link: %v\n%s", err, out)
	}
	raw, indexed := filepath.Join(dir, "train.profraw"), filepath.Join(dir, "merged.profdata")
	cmd := exec.Command(app)
	cmd.Env = append(os.Environ(), "LLVM_PROFILE_FILE="+raw)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("train: %v\n%s", err, out)
	}
	profdata := filepath.Join(bin, "llvm-profdata")
	if out, err := exec.Command(profdata, "merge", "-o", indexed, raw).CombinedOutput(); err != nil {
		t.Fatalf("merge: %v\n%s", err, out)
	}
	out, err := exec.Command(profdata, "show", "--counts", "--ic-targets", "--function=duplicate", indexed).CombinedOutput()
	if err != nil {
		t.Fatalf("show: %v\n%s", err, out)
	}
	counts := string(out)
	firstPrevails := strings.Contains(counts, "Block counts: [1, 1]") && strings.Contains(counts, "Block counts: [0]")
	secondPrevails := strings.Contains(counts, "Block counts: [0, 0]") && strings.Contains(counts, "Block counts: [2]")
	if !firstPrevails && !secondPrevails {
		t.Fatalf("want two CFG records with only the prevailing body accounting for two calls:\n%s", out)
	}
	if !regexp.MustCompile(`\[\s*0,\s*hot,\s*2\s*\]`).Match(out) || strings.Count(counts, "hot,") != 1 {
		t.Fatalf("indirect target should have two hits in only one CFG:\n%s", out)
	}
}
