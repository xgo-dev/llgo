// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	gllvm "github.com/xgo-dev/llvm"
)

func TestPrepareCGUShardModuleVerifiesAllShards(t *testing.T) {
	srcCtx := gllvm.NewContext()
	defer srcCtx.Dispose()
	srcMod := srcCtx.NewModule("cgu_test")
	defer srcMod.Dispose()

	i32 := srcCtx.Int32Type()
	privG := gllvm.AddGlobal(srcMod, i32, "priv_var")
	privG.SetInitializer(gllvm.ConstInt(i32, 41, false))
	privG.SetLinkage(gllvm.InternalLinkage)

	extG := gllvm.AddGlobal(srcMod, i32, "ext_var")
	extG.SetInitializer(gllvm.ConstInt(i32, 1, false))
	extG.SetLinkage(gllvm.ExternalLinkage)

	fnTy := gllvm.FunctionType(i32, []gllvm.Type{i32}, false)
	builder := srcCtx.NewBuilder()
	defer builder.Dispose()

	privFn := gllvm.AddFunction(srcMod, "priv_helper", fnTy)
	privFn.SetLinkage(gllvm.InternalLinkage)
	bb := srcCtx.AddBasicBlock(privFn, "entry")
	builder.SetInsertPointAtEnd(bb)
	v := builder.CreateLoad(i32, privG, "v")
	builder.CreateRet(builder.CreateAdd(v, privFn.Param(0), "s"))

	availFn := gllvm.AddFunction(srcMod, "avail_ext", fnTy)
	availFn.SetLinkage(gllvm.AvailableExternallyLinkage)
	abb := srcCtx.AddBasicBlock(availFn, "entry")
	builder.SetInsertPointAtEnd(abb)
	builder.CreateRet(availFn.Param(0))

	for i := range 6 {
		fn := gllvm.AddFunction(srcMod, fmt.Sprintf("pub_%d", i), fnTy)
		fn.SetLinkage(gllvm.ExternalLinkage)
		ebb := srcCtx.AddBasicBlock(fn, "entry")
		builder.SetInsertPointAtEnd(ebb)
		c := builder.CreateCall(fnTy, privFn, []gllvm.Value{fn.Param(0)}, "c")
		e := builder.CreateLoad(i32, extG, "e")
		builder.CreateRet(builder.CreateAdd(c, e, "r"))
	}

	if err := gllvm.VerifyModule(srcMod, gllvm.ReturnStatusAction); err != nil {
		t.Fatalf("source module invalid: %v", err)
	}

	bcPath := filepath.Join(t.TempDir(), "test.bc")
	f, err := os.Create(bcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := gllvm.WriteBitcodeToFile(srcMod, f); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Assign functions across 3 shards: priv_helper(0)->0, avail_ext(1)->-1, pub_0..pub_5 -> 0,1,2,0,1,2
	assign := []int{0, -1, 0, 1, 2, 0, 1, 2}
	definedPerShard := make([]int, 3)
	for shard := range 3 {
		lctx := gllvm.NewContext()
		mod, err := lctx.ParseBitcodeFile(bcPath)
		if err != nil {
			lctx.Dispose()
			t.Fatalf("shard %d parse bitcode: %v", shard, err)
		}
		prepareCGUShardModule(mod, "__llgo_cgu_test_", shard, assign)
		if err := gllvm.VerifyModule(mod, gllvm.ReturnStatusAction); err != nil {
			mod.Dispose()
			lctx.Dispose()
			t.Fatalf("shard %d failed LLVM verification: %v", shard, err)
		}
		for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
			if !fn.IsDeclaration() {
				definedPerShard[shard]++
			}
		}
		if shard > 0 {
			for g := mod.FirstGlobal(); !g.IsNil(); g = gllvm.NextGlobal(g) {
				if !g.Initializer().IsNil() {
					t.Errorf("shard %d kept global initializer on %s", shard, g.Name())
				}
			}
		}
		mod.Dispose()
		lctx.Dispose()
	}
	if definedPerShard[0] != 3 || definedPerShard[1] != 2 || definedPerShard[2] != 2 {
		t.Fatalf("unexpected defined function distribution across shards: %v", definedPerShard)
	}
}

func TestNormalizeNativeActionBuffers(t *testing.T) {
	single := &aPackage{ObjBuffers: []packageArchiveBuffer{{name: "pkg.o"}, {name: packagePCLNMember}}}
	if !normalizeNativeActionBuffers(single, "pkg") || single.ObjBuffers[0].name != "_llgo_.o" {
		t.Fatalf("single buffer normalization failed: %+v", single.ObjBuffers)
	}
	multi := &aPackage{ObjBuffers: []packageArchiveBuffer{{name: "pkg.0.o"}, {name: "pkg.1.o"}, {name: packagePCLNMember}}}
	if !normalizeNativeActionBuffers(multi, "pkg") || multi.ObjBuffers[0].name != "_llgo_.0.o" || multi.ObjBuffers[1].name != "_llgo_.1.o" {
		t.Fatalf("multi buffer normalization failed: %+v", multi.ObjBuffers)
	}
	bad := &aPackage{ObjBuffers: []packageArchiveBuffer{{name: "other.o"}}}
	if normalizeNativeActionBuffers(bad, "pkg") {
		t.Fatalf("unexpectedly normalized mismatched buffer name")
	}
}

func TestParallelCodegenEndToEndLargePackage(t *testing.T) {
	t.Setenv("GOWORK", "off")
	var src strings.Builder
	src.WriteString("package main\nvar secret = 1\n")
	for i := range 140 {
		fmt.Fprintf(&src, "//go:noinline\nfunc fn%d(x int) int { if x < 0 { return -x + secret }; return x + %d }\n", i, i)
	}
	src.WriteString("func main() {\n\tsum := 0\n")
	for i := range 140 {
		fmt.Fprintf(&src, "\tsum += fn%d(1)\n", i)
	}
	src.WriteString("\tprintln(sum)\n}\n")

	dir := writeMultiBuildModule(t, map[string]string{"main.go": src.String()})
	cfg := NewDefaultConf(ModeBuild)
	cfg.OptLevel = optlevel.Os
	cfg.OutFile = filepath.Join(dir, "probe"+defaultAppExt(cfg))
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
		t.Fatal(err)
	}
	// sum_{i=0..139} (1 + i) = 140 + 139*140/2 = 9870
	assertBuiltProgram(t, cfg.OutFile, "9870")
}
