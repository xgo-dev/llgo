// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
	if err := writeBitcodeFile(srcMod, bcPath); err != nil {
		t.Fatal(err)
	}

	// Assign functions across 3 shards: priv_helper(0)->0, avail_ext(1)->-1, pub_0..pub_5 -> 0,1,2,0,1,2
	assign := []int{0, -1, 0, 1, 2, 0, 1, 2}
	plan := planCGUShardsWithAssign(srcMod, 3, assign)
	definedPerShard := make([]int, 3)
	for shard := range 3 {
		lctx := gllvm.NewContext()
		mod, err := lctx.ParseBitcodeFile(bcPath)
		if err != nil {
			lctx.Dispose()
			t.Fatalf("shard %d parse bitcode: %v", shard, err)
		}
		if err := prepareCGUShardModule(mod, "__llgo_cgu_test_", shard, plan); err != nil {
			mod.Dispose()
			lctx.Dispose()
			t.Fatalf("shard %d prepare failed: %v", shard, err)
		}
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
		// priv_var is used ONLY by priv_helper (shard 0), so it must remain
		// unpromoted internal in shard 0 and be erased in shards 1 and 2.
		pv := mod.NamedGlobal("priv_var")
		if shard == 0 {
			if pv.IsNil() || pv.Linkage() != gllvm.InternalLinkage {
				t.Errorf("shard 0 expected local internal priv_var, got nil=%v linkage=%v", pv.IsNil(), pv.Linkage())
			}
		} else {
			if !pv.IsNil() {
				t.Errorf("shard %d unexpectedly retained single-shard global priv_var", shard)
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

func TestPrepareCGUShardModuleKeepsSingleShardPrivatesLocal(t *testing.T) {
	srcCtx := gllvm.NewContext()
	defer srcCtx.Dispose()
	srcMod := srcCtx.NewModule("cgu_locality")
	defer srcMod.Dispose()

	i32 := srcCtx.Int32Type()
	ptrTy := gllvm.PointerType(i32, 0)

	// Chained private globals used ONLY by shard 2: leaf_data -> hdr_data -> fn_s2.
	leafData := gllvm.AddGlobal(srcMod, i32, "shard2_leaf")
	leafData.SetInitializer(gllvm.ConstInt(i32, 7, false))
	leafData.SetLinkage(gllvm.PrivateLinkage)

	hdrData := gllvm.AddGlobal(srcMod, ptrTy, "shard2_hdr")
	hdrData.SetInitializer(leafData)
	hdrData.SetLinkage(gllvm.PrivateLinkage)

	// Cross-shard private global used by shard 1 and shard 2.
	sharedPriv := gllvm.AddGlobal(srcMod, i32, "shared_priv")
	sharedPriv.SetInitializer(gllvm.ConstInt(i32, 99, false))
	sharedPriv.SetLinkage(gllvm.PrivateLinkage)

	fnTy := gllvm.FunctionType(i32, nil, false)
	builder := srcCtx.NewBuilder()
	defer builder.Dispose()

	// Private function used ONLY inside shard 1.
	localFn := gllvm.AddFunction(srcMod, "shard1_local_fn", fnTy)
	localFn.SetLinkage(gllvm.InternalLinkage)
	bb := srcCtx.AddBasicBlock(localFn, "entry")
	builder.SetInsertPointAtEnd(bb)
	builder.CreateRet(gllvm.ConstInt(i32, 5, false))

	// fn0 -> shard 0 (unused private refs)
	fn0 := gllvm.AddFunction(srcMod, "fn0", fnTy)
	bb = srcCtx.AddBasicBlock(fn0, "entry")
	builder.SetInsertPointAtEnd(bb)
	builder.CreateRet(gllvm.ConstInt(i32, 1, false))

	// fn1 -> shard 1 (uses localFn and sharedPriv)
	fn1 := gllvm.AddFunction(srcMod, "fn1", fnTy)
	bb = srcCtx.AddBasicBlock(fn1, "entry")
	builder.SetInsertPointAtEnd(bb)
	v1 := builder.CreateCall(fnTy, localFn, nil, "c")
	v2 := builder.CreateLoad(i32, sharedPriv, "s")
	builder.CreateRet(builder.CreateAdd(v1, v2, "r"))

	// fn2 -> shard 2 (uses hdrData -> leafData and sharedPriv)
	fn2 := gllvm.AddFunction(srcMod, "fn2", fnTy)
	bb = srcCtx.AddBasicBlock(fn2, "entry")
	builder.SetInsertPointAtEnd(bb)
	p := builder.CreateLoad(ptrTy, hdrData, "p")
	v3 := builder.CreateLoad(i32, p, "v")
	v4 := builder.CreateLoad(i32, sharedPriv, "s")
	builder.CreateRet(builder.CreateAdd(v3, v4, "r"))

	if err := gllvm.VerifyModule(srcMod, gllvm.ReturnStatusAction); err != nil {
		t.Fatalf("source module invalid: %v", err)
	}

	bcPath := filepath.Join(t.TempDir(), "locality.bc")
	if err := writeBitcodeFile(srcMod, bcPath); err != nil {
		t.Fatal(err)
	}

	// localFn(0)->1, fn0(1)->0, fn1(2)->1, fn2(3)->2
	assign := []int{1, 0, 1, 2}
	plan := planCGUShardsWithAssign(srcMod, 3, assign)
	for shard := range 3 {
		lctx := gllvm.NewContext()
		mod, err := lctx.ParseBitcodeFile(bcPath)
		if err != nil {
			lctx.Dispose()
			t.Fatal(err)
		}
		if err := prepareCGUShardModule(mod, "__llgo_cgu_loc_", shard, plan); err != nil {
			mod.Dispose()
			lctx.Dispose()
			t.Fatalf("shard %d prepare failed: %v", shard, err)
		}
		if err := gllvm.VerifyModule(mod, gllvm.ReturnStatusAction); err != nil {
			mod.Dispose()
			lctx.Dispose()
			t.Fatalf("shard %d verify failed: %v", shard, err)
		}
		// Chained shard-2 private globals must stay private ONLY in shard 2.
		for _, name := range []string{"shard2_leaf", "shard2_hdr"} {
			g := mod.NamedGlobal(name)
			if shard == 2 {
				if g.IsNil() || g.Linkage() != gllvm.PrivateLinkage || g.Initializer().IsNil() {
					t.Errorf("shard 2 expected private defined %s", name)
				}
			} else if !g.IsNil() {
				t.Errorf("shard %d unexpectedly kept %s", shard, name)
			}
		}
		// Single-shard private function must stay internal ONLY in shard 1.
		lf := mod.NamedFunction("shard1_local_fn")
		if shard == 1 {
			if lf.IsNil() || lf.Linkage() != gllvm.InternalLinkage || lf.IsDeclaration() {
				t.Errorf("shard 1 expected internal defined shard1_local_fn")
			}
		} else if !lf.IsNil() {
			t.Errorf("shard %d unexpectedly kept shard1_local_fn", shard)
		}
		// Cross-shard shared_priv must be promoted to __llgo_cgu_loc_g0.
		promoted := mod.NamedGlobal("__llgo_cgu_loc_g0")
		if promoted.IsNil() || promoted.Linkage() != gllvm.ExternalLinkage {
			t.Errorf("shard %d expected promoted __llgo_cgu_loc_g0", shard)
		}
		if shard == 0 && promoted.Initializer().IsNil() {
			t.Errorf("shard 0 expected initializer on promoted __llgo_cgu_loc_g0")
		}
		if shard > 0 && !promoted.Initializer().IsNil() {
			t.Errorf("shard %d expected extern decl on promoted __llgo_cgu_loc_g0", shard)
		}
		mod.Dispose()
		lctx.Dispose()
	}
}

func TestModuleHasGlobalIndirectSymbolDetectsAliasAndIFunc(t *testing.T) {
	ctx := gllvm.NewContext()
	defer ctx.Dispose()
	mod := ctx.NewModule("alias_check")
	defer mod.Dispose()

	i32 := ctx.Int32Type()
	fnTy := gllvm.FunctionType(i32, nil, false)
	fn := gllvm.AddFunction(mod, "target_fn", fnTy)
	builder := ctx.NewBuilder()
	defer builder.Dispose()
	bb := ctx.AddBasicBlock(fn, "entry")
	builder.SetInsertPointAtEnd(bb)
	builder.CreateRet(gllvm.ConstInt(i32, 42, false))

	if moduleHasGlobalIndirectSymbol(mod) {
		t.Fatal("expected module without indirect symbols to return false")
	}

	gllvm.AddAlias(mod, fnTy, 0, fn, "alt_review_test")
	if !moduleHasGlobalIndirectSymbol(mod) {
		t.Fatal("expected module with function GlobalAlias to return true")
	}

	// GlobalIFunc must also be detected via resolver use-list.
	irPath := filepath.Join(t.TempDir(), "ifunc.ll")
	ir := `target triple = "x86_64-unknown-linux-gnu"
@ifunc_review_test = ifunc i32 (), ptr @resolver
define i32 @impl() {
  ret i32 42
}
define ptr @resolver() {
  ret ptr @impl
}
`
	if err := os.WriteFile(irPath, []byte(ir), 0o600); err != nil {
		t.Fatal(err)
	}
	buf, err := gllvm.NewMemoryBufferFromFile(irPath)
	if err != nil {
		t.Fatal(err)
	}
	ifuncMod, err := ctx.ParseIR(buf)
	if err != nil {
		t.Fatalf("ParseIR failed: %v", err)
	}
	defer ifuncMod.Dispose()
	if !moduleHasGlobalIndirectSymbol(ifuncMod) {
		t.Fatal("expected module with GlobalIFunc to return true")
	}

	// Absolute-address GlobalAlias pointing to inttoptr does not appear in any
	// global or function use-list; direct module alias enumeration must catch it.
	absMod := ctx.NewModule("abs_alias")
	defer absMod.Dispose()
	absPtr := gllvm.ConstIntToPtr(gllvm.ConstInt(ctx.Int64Type(), 4096, false), gllvm.PointerType(ctx.Int8Type(), 0))
	gllvm.AddAlias(absMod, ctx.Int8Type(), 0, absPtr, "absolute_review_test")
	if !moduleHasGlobalIndirectSymbol(absMod) {
		t.Fatal("expected module with absolute inttoptr GlobalAlias to return true")
	}
}

func TestModuleHasAssociatedGlobalCtorOrDtor(t *testing.T) {
	ctx := gllvm.NewContext()
	defer ctx.Dispose()
	i32 := ctx.Int32Type()
	ptrTy := gllvm.PointerType(ctx.Int8Type(), 0)
	voidFnTy := gllvm.FunctionType(ctx.VoidType(), nil, false)
	entryTy := ctx.StructType([]gllvm.Type{i32, ptrTy, ptrTy}, false)
	arrTy := gllvm.ArrayType(entryTy, 1)
	b := ctx.NewBuilder()
	defer b.Dispose()

	// Unassociated llvm.global_ctors (null 3rd field) is allowed.
	modUnassoc := ctx.NewModule("ctor_unassoc")
	defer modUnassoc.Dispose()
	ctor1 := gllvm.AddFunction(modUnassoc, "ctor1", voidFnTy)
	b.SetInsertPointAtEnd(ctx.AddBasicBlock(ctor1, "entry"))
	b.CreateRetVoid()
	g1 := gllvm.AddGlobal(modUnassoc, arrTy, "llvm.global_ctors")
	g1.SetLinkage(gllvm.AppendingLinkage)
	g1.SetInitializer(gllvm.ConstArray(entryTy, []gllvm.Value{
		ctx.ConstStruct([]gllvm.Value{
			gllvm.ConstInt(i32, 65535, false),
			ctor1,
			gllvm.ConstPointerNull(ptrTy),
		}, false),
	}))
	if moduleHasAssociatedGlobalCtorOrDtor(modUnassoc) {
		t.Fatal("expected unassociated llvm.global_ctors (null 3rd field) to be allowed")
	}

	// Associated llvm.global_ctors (non-null 3rd field) must disable sharding.
	modAssocCtor := ctx.NewModule("ctor_assoc")
	defer modAssocCtor.Dispose()
	ctor2 := gllvm.AddFunction(modAssocCtor, "ctor2", voidFnTy)
	b.SetInsertPointAtEnd(ctx.AddBasicBlock(ctor2, "entry"))
	b.CreateRetVoid()
	assocFn := gllvm.AddFunction(modAssocCtor, "assoc_fn", voidFnTy)
	b.SetInsertPointAtEnd(ctx.AddBasicBlock(assocFn, "entry"))
	b.CreateRetVoid()
	g2 := gllvm.AddGlobal(modAssocCtor, arrTy, "llvm.global_ctors")
	g2.SetLinkage(gllvm.AppendingLinkage)
	g2.SetInitializer(gllvm.ConstArray(entryTy, []gllvm.Value{
		ctx.ConstStruct([]gllvm.Value{
			gllvm.ConstInt(i32, 65535, false),
			ctor2,
			assocFn,
		}, false),
	}))
	if !moduleHasAssociatedGlobalCtorOrDtor(modAssocCtor) {
		t.Fatal("expected associated llvm.global_ctors to disable CGU sharding")
	}

	// Associated llvm.global_dtors (non-null 3rd field) must also disable sharding.
	modAssocDtor := ctx.NewModule("dtor_assoc")
	defer modAssocDtor.Dispose()
	dtor := gllvm.AddFunction(modAssocDtor, "dtor", voidFnTy)
	b.SetInsertPointAtEnd(ctx.AddBasicBlock(dtor, "entry"))
	b.CreateRetVoid()
	assocVar := gllvm.AddGlobal(modAssocDtor, i32, "assoc_var")
	assocVar.SetInitializer(gllvm.ConstInt(i32, 1, false))
	g3 := gllvm.AddGlobal(modAssocDtor, arrTy, "llvm.global_dtors")
	g3.SetLinkage(gllvm.AppendingLinkage)
	g3.SetInitializer(gllvm.ConstArray(entryTy, []gllvm.Value{
		ctx.ConstStruct([]gllvm.Value{
			gllvm.ConstInt(i32, 65535, false),
			dtor,
			assocVar,
		}, false),
	}))
	if !moduleHasAssociatedGlobalCtorOrDtor(modAssocDtor) {
		t.Fatal("expected associated llvm.global_dtors to disable CGU sharding")
	}
}

func TestModuleHasMultiMemberComdat(t *testing.T) {
	ctx := gllvm.NewContext()
	defer ctx.Dispose()
	i32 := ctx.Int32Type()
	fnTy := gllvm.FunctionType(i32, nil, false)
	b := ctx.NewBuilder()
	defer b.Dispose()

	// Single-member COMDAT group is safe.
	modSingle := ctx.NewModule("comdat_single")
	defer modSingle.Dispose()
	c1 := modSingle.Comdat("grp_single")
	c1.SetSelectionKind(gllvm.AnyComdatSelectionKind)
	f1 := gllvm.AddFunction(modSingle, "f1", fnTy)
	f1.SetComdat(c1)
	bb := ctx.AddBasicBlock(f1, "entry")
	b.SetInsertPointAtEnd(bb)
	b.CreateRet(gllvm.ConstInt(i32, 1, false))
	if moduleHasMultiMemberComdat(modSingle) {
		t.Fatal("expected single-member COMDAT group to be allowed")
	}

	// Two functions sharing a COMDAT group must disable sharding.
	f2 := gllvm.AddFunction(modSingle, "f2", fnTy)
	f2.SetComdat(c1)
	bb2 := ctx.AddBasicBlock(f2, "entry")
	b.SetInsertPointAtEnd(bb2)
	b.CreateRet(gllvm.ConstInt(i32, 2, false))
	if !moduleHasMultiMemberComdat(modSingle) {
		t.Fatal("expected two-function COMDAT group to disable CGU sharding")
	}

	// A global and a function sharing a COMDAT group must also disable sharding.
	modMixed := ctx.NewModule("comdat_mixed")
	defer modMixed.Dispose()
	cm := modMixed.Comdat("grp_mixed")
	cm.SetSelectionKind(gllvm.AnyComdatSelectionKind)
	g := gllvm.AddGlobal(modMixed, i32, "g_mixed")
	g.SetInitializer(gllvm.ConstInt(i32, 7, false))
	g.SetComdat(cm)
	fm := gllvm.AddFunction(modMixed, "f_mixed", fnTy)
	fm.SetComdat(cm)
	bbm := ctx.AddBasicBlock(fm, "entry")
	b.SetInsertPointAtEnd(bbm)
	b.CreateRet(gllvm.ConstInt(i32, 3, false))
	if !moduleHasMultiMemberComdat(modMixed) {
		t.Fatal("expected mixed global+function COMDAT group to disable CGU sharding")
	}
}

func TestModuleHasEscapingBlockAddress(t *testing.T) {
	ctx := gllvm.NewContext()
	defer ctx.Dispose()
	i32 := ctx.Int32Type()
	ptrTy := gllvm.PointerType(ctx.Int8Type(), 0)
	fnTy := gllvm.FunctionType(i32, []gllvm.Type{i32}, false)

	// Case 1: intra-function blockaddress (like Go defer indirectbr) is safe.
	modLocal := ctx.NewModule("ba_local")
	defer modLocal.Dispose()
	b := ctx.NewBuilder()
	defer b.Dispose()

	fn := gllvm.AddFunction(modLocal, "local_defer", fnTy)
	entry := ctx.AddBasicBlock(fn, "entry")
	l0 := ctx.AddBasicBlock(fn, "l0")
	l1 := ctx.AddBasicBlock(fn, "l1")
	b.SetInsertPointAtEnd(entry)
	cond := b.CreateICmp(gllvm.IntEQ, fn.Param(0), gllvm.ConstInt(i32, 0, false), "c")
	dest := b.CreateSelect(cond, gllvm.BlockAddress(fn, l0), gllvm.BlockAddress(fn, l1), "dest")
	ibr := b.CreateIndirectBr(dest, 2)
	ibr.AddDest(l0)
	ibr.AddDest(l1)
	b.SetInsertPointAtEnd(l0)
	b.CreateRet(gllvm.ConstInt(i32, 11, false))
	b.SetInsertPointAtEnd(l1)
	b.CreateRet(gllvm.ConstInt(i32, 29, false))
	if err := gllvm.VerifyModule(modLocal, gllvm.ReturnStatusAction); err != nil {
		t.Fatalf("modLocal invalid: %v", err)
	}
	if moduleHasEscapingBlockAddress(modLocal) {
		t.Fatal("expected intra-function blockaddress to be safe for CGU sharding")
	}

	// Case 2: global jump table referencing blockaddress must disable sharding.
	modGlobal := ctx.NewModule("ba_global")
	defer modGlobal.Dispose()
	dfn := gllvm.AddFunction(modGlobal, "dispatch", fnTy)
	dentry := ctx.AddBasicBlock(dfn, "entry")
	dl0 := ctx.AddBasicBlock(dfn, "l0")
	dl1 := ctx.AddBasicBlock(dfn, "l1")
	arrTy := gllvm.ArrayType(ptrTy, 2)
	jt := gllvm.AddGlobal(modGlobal, arrTy, "jt")
	jt.SetInitializer(gllvm.ConstArray(ptrTy, []gllvm.Value{
		gllvm.BlockAddress(dfn, dl0),
		gllvm.BlockAddress(dfn, dl1),
	}))
	b.SetInsertPointAtEnd(dentry)
	gep := b.CreateInBoundsGEP(arrTy, jt, []gllvm.Value{gllvm.ConstInt(i32, 0, false), dfn.Param(0)}, "slot")
	target := b.CreateLoad(ptrTy, gep, "target")
	dibr := b.CreateIndirectBr(target, 2)
	dibr.AddDest(dl0)
	dibr.AddDest(dl1)
	b.SetInsertPointAtEnd(dl0)
	b.CreateRet(gllvm.ConstInt(i32, 11, false))
	b.SetInsertPointAtEnd(dl1)
	b.CreateRet(gllvm.ConstInt(i32, 29, false))
	if err := gllvm.VerifyModule(modGlobal, gllvm.ReturnStatusAction); err != nil {
		t.Fatalf("modGlobal invalid: %v", err)
	}
	if !moduleHasEscapingBlockAddress(modGlobal) {
		t.Fatal("expected global jump table blockaddress to disable CGU sharding")
	}

	// Case 3: cross-function blockaddress must also disable sharding.
	modCross := ctx.NewModule("ba_cross")
	defer modCross.Dispose()
	cfn := gllvm.AddFunction(modCross, "callee", fnTy)
	centry := ctx.AddBasicBlock(cfn, "entry")
	cl0 := ctx.AddBasicBlock(cfn, "l0")
	b.SetInsertPointAtEnd(centry)
	b.CreateBr(cl0)
	b.SetInsertPointAtEnd(cl0)
	b.CreateRet(gllvm.ConstInt(i32, 5, false))
	retPtrTy := gllvm.FunctionType(ptrTy, nil, false)
	other := gllvm.AddFunction(modCross, "other", retPtrTy)
	oentry := ctx.AddBasicBlock(other, "entry")
	b.SetInsertPointAtEnd(oentry)
	b.CreateRet(gllvm.BlockAddress(cfn, cl0))
	if err := gllvm.VerifyModule(modCross, gllvm.ReturnStatusAction); err != nil {
		t.Fatalf("modCross invalid: %v", err)
	}
	if !moduleHasEscapingBlockAddress(modCross) {
		t.Fatal("expected cross-function blockaddress to disable CGU sharding")
	}
}

// writeMultiBBShardableFuncs appends 140 non-inlined functions that retain
// multiple basic blocks after -Os (via non-inlined conditional calls to sink),
// ensuring the compiled module stays well above the CGU 128-func / 256-BB floor.
func writeMultiBBShardableFuncs(src *strings.Builder) {
	src.WriteString("var sinkAcc = 1\n")
	src.WriteString("//go:noinline\nfunc sink(v int) int { sinkAcc ^= v; return sinkAcc }\n")
	for i := range 140 {
		fmt.Fprintf(src, "//go:noinline\nfunc fn%d(x int) int { if x < 0 { return sink(-x) + %d }; if x > 100 { return sink(x+1) + %d }; return x + %d }\n", i, i, i, i)
	}
}

func tracePackageCGUShards(t *testing.T, tracePath, pkgPath string) int {
	t.Helper()
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace %s: %v", tracePath, err)
	}
	var events []buildTraceEvent
	if err := json.Unmarshal(raw, &events); err != nil {
		t.Fatalf("decode trace %s: %v", tracePath, err)
	}
	for _, ev := range events {
		if ev.Category != "llgo.backend+publish" {
			continue
		}
		if pkg, _ := ev.Args["package"].(string); pkg == pkgPath {
			if n, ok := ev.Args["cgu_shards"].(float64); ok {
				return int(n)
			}
		}
	}
	t.Fatalf("trace %s missing cgu_shards for package %s", tracePath, pkgPath)
	return 0
}

func TestParallelCodegenSkipsModuleWithBlockAddressJumpTable(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	var src strings.Builder
	src.WriteString("package main\nimport \"os\"\n")
	src.WriteString("//go:noinline\nfunc dispatchTable(i int32) int32 { return i + 20 }\n")
	writeMultiBBShardableFuncs(&src)
	src.WriteString("func main() {\n\tsum := 0\n")
	for i := range 140 {
		fmt.Fprintf(&src, "\tsum += fn%d(1)\n", i)
	}
	src.WriteString("\tn := int32(len(os.Args))\n")
	src.WriteString("\tprintln(sum, dispatchTable(n-1)+dispatchTable(n))\n}\n")

	dir := writeMultiBuildModule(t, map[string]string{"main.go": src.String()})

	// Control arm: the exact same fixture with a no-op ModuleHook at -p=4 MUST
	// exceed the post--Os BB threshold and actually emit > 1 CGU shard.
	t.Run("control-sharded-p=4", func(t *testing.T) {
		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.BuildParallelism = 4
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		cfg.OutFile = filepath.Join(dir, "probe_ctrl"+defaultAppExt(cfg))
		cfg.ModuleHook = func(pkg Package) {}
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatalf("control build failed: %v", err)
		}
		if shards := tracePackageCGUShards(t, cfg.BuildTrace, "example.com/multibuild"); shards <= 1 {
			t.Fatalf("expected control fixture to emit >1 CGU shards at -p=4, got %d", shards)
		}
		// dispatchTable(0)+dispatchTable(1) = 20+21 = 41
		assertBuiltProgram(t, cfg.OutFile, "9870 41")
	})

	for _, p := range []int{1, 4} {
		t.Run(fmt.Sprintf("jump-table-p=%d", p), func(t *testing.T) {
			cfg := NewDefaultConf(ModeBuild)
			cfg.OptLevel = optlevel.Os
			cfg.BuildParallelism = p
			cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
			cfg.OutFile = filepath.Join(dir, fmt.Sprintf("probe_jt_p%d%s", p, defaultAppExt(cfg)))
			injected := false
			cfg.ModuleHook = func(pkg Package) {
				if pkg.Name != "main" || pkg.LPkg == nil {
					return
				}
				mod := pkg.LPkg.Module()
				lctx := mod.Context()
				for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
					if fn.IsDeclaration() || !strings.HasSuffix(fn.Name(), ".dispatchTable") {
						continue
					}
					// Replace body with a non-constant global jump table using blockaddress.
					stripLLVMFunctionBody(fn)
					fn.SetLinkage(gllvm.ExternalLinkage)
					i32 := lctx.Int32Type()
					ptrTy := gllvm.PointerType(lctx.Int8Type(), 0)
					arrTy := gllvm.ArrayType(ptrTy, 2)
					entry := lctx.AddBasicBlock(fn, "entry")
					l0 := lctx.AddBasicBlock(fn, "l0")
					l1 := lctx.AddBasicBlock(fn, "l1")
					jt := gllvm.AddGlobal(mod, arrTy, "jt_review_test")
					jt.SetGlobalConstant(false)
					jt.SetInitializer(gllvm.ConstArray(ptrTy, []gllvm.Value{
						gllvm.BlockAddress(fn, l0),
						gllvm.BlockAddress(fn, l1),
					}))
					b := lctx.NewBuilder()
					defer b.Dispose()
					b.SetInsertPointAtEnd(entry)
					slot := b.CreateInBoundsGEP(arrTy, jt, []gllvm.Value{gllvm.ConstInt(i32, 0, false), fn.Param(0)}, "slot")
					target := b.CreateLoad(ptrTy, slot, "target")
					ibr := b.CreateIndirectBr(target, 2)
					ibr.AddDest(l0)
					ibr.AddDest(l1)
					b.SetInsertPointAtEnd(l0)
					b.CreateRet(gllvm.ConstInt(i32, 11, false))
					b.SetInsertPointAtEnd(l1)
					b.CreateRet(gllvm.ConstInt(i32, 29, false))
					injected = true
					return
				}
			}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
				t.Fatalf("build with -p=%d and blockaddress jump table failed: %v", p, err)
			}
			if !injected {
				t.Fatal("expected ModuleHook to inject blockaddress jump table into dispatchTable")
			}
			if shards := tracePackageCGUShards(t, cfg.BuildTrace, "example.com/multibuild"); shards != 1 {
				t.Fatalf("expected blockaddress jump table module to fall back to 1 shard at -p=%d, got %d", p, shards)
			}
			// Runtime assertion: sum=9870 and dispatchTable(0)+dispatchTable(1)=11+29=40.
			assertBuiltProgram(t, cfg.OutFile, "9870 40")
		})
	}
}

func TestParallelCodegenSkipsModuleWithFunctionAlias(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	var src strings.Builder
	src.WriteString("package main\n")
	writeMultiBBShardableFuncs(&src)
	src.WriteString("func main() {\n\tsum := 0\n")
	for i := range 140 {
		fmt.Fprintf(&src, "\tsum += fn%d(1)\n", i)
	}
	src.WriteString("\tprintln(sum)\n}\n")

	dir := writeMultiBuildModule(t, map[string]string{"main.go": src.String()})
	for _, p := range []int{1, 4} {
		t.Run(fmt.Sprintf("p=%d", p), func(t *testing.T) {
			cfg := NewDefaultConf(ModeBuild)
			cfg.OptLevel = optlevel.Os
			cfg.BuildParallelism = p
			cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
			cfg.OutFile = filepath.Join(dir, fmt.Sprintf("probe_p%d%s", p, defaultAppExt(cfg)))
			aliasAdded := false
			cfg.ModuleHook = func(pkg Package) {
				if pkg.Name != "main" || pkg.LPkg == nil {
					return
				}
				mod := pkg.LPkg.Module()
				for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
					if !fn.IsDeclaration() && strings.HasSuffix(fn.Name(), ".fn0") {
						gllvm.AddAlias(mod, fn.GlobalValueType(), 0, fn, "alt_review_test")
						aliasAdded = true
						return
					}
				}
			}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
				t.Fatalf("build with -p=%d and function alias failed: %v", p, err)
			}
			if !aliasAdded {
				t.Fatal("expected ModuleHook to inject function alias alt_review_test")
			}
			if shards := tracePackageCGUShards(t, cfg.BuildTrace, "example.com/multibuild"); shards != 1 {
				t.Fatalf("expected alias module to fall back to 1 shard at -p=%d, got %d", p, shards)
			}
			assertBuiltProgram(t, cfg.OutFile, "9870")
		})
	}
}

func TestParallelCodegenSkipsModuleWithAbsoluteAlias(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("COFF does not support absolute inttoptr global aliases")
	}
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	var src strings.Builder
	src.WriteString("package main\n")
	writeMultiBBShardableFuncs(&src)
	src.WriteString("func main() {\n\tsum := 0\n")
	for i := range 140 {
		fmt.Fprintf(&src, "\tsum += fn%d(1)\n", i)
	}
	src.WriteString("\tprintln(sum)\n}\n")

	dir := writeMultiBuildModule(t, map[string]string{"main.go": src.String()})
	for _, p := range []int{1, 4} {
		t.Run(fmt.Sprintf("p=%d", p), func(t *testing.T) {
			cfg := NewDefaultConf(ModeBuild)
			cfg.OptLevel = optlevel.Os
			cfg.BuildParallelism = p
			cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
			cfg.OutFile = filepath.Join(dir, fmt.Sprintf("probe_abs_p%d%s", p, defaultAppExt(cfg)))
			aliasAdded := false
			cfg.ModuleHook = func(pkg Package) {
				if pkg.Name != "main" || pkg.LPkg == nil {
					return
				}
				mod := pkg.LPkg.Module()
				lctx := mod.Context()
				absPtr := gllvm.ConstIntToPtr(gllvm.ConstInt(lctx.Int64Type(), 4096, false), gllvm.PointerType(lctx.Int8Type(), 0))
				gllvm.AddAlias(mod, lctx.Int8Type(), 0, absPtr, "absolute_review_test")
				aliasAdded = true
			}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
				t.Fatalf("build with -p=%d and absolute alias failed: %v", p, err)
			}
			if !aliasAdded {
				t.Fatal("expected ModuleHook to inject absolute_review_test")
			}
			if shards := tracePackageCGUShards(t, cfg.BuildTrace, "example.com/multibuild"); shards != 1 {
				t.Fatalf("expected absolute alias module to fall back to 1 shard at -p=%d, got %d", p, shards)
			}
			assertBuiltProgram(t, cfg.OutFile, "9870")
		})
	}
}

func TestParallelCodegenSkipsModuleWithAssociatedGlobalCtor(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	var src strings.Builder
	src.WriteString("package main\nvar ctorInitVal = 1\n")
	src.WriteString("//go:noinline\nfunc runCtor() { println(\"ctor-ran\"); ctorInitVal = 42 }\n")
	writeMultiBBShardableFuncs(&src)
	src.WriteString("func main() {\n\tsum := 0\n")
	for i := range 140 {
		fmt.Fprintf(&src, "\tsum += fn%d(1)\n", i)
	}
	src.WriteString("\tif sum < 0 { runCtor() }\n")
	src.WriteString("\tprintln(sum, ctorInitVal)\n}\n")

	dir := writeMultiBuildModule(t, map[string]string{"main.go": src.String()})
	for _, p := range []int{1, 4} {
		t.Run(fmt.Sprintf("p=%d", p), func(t *testing.T) {
			cfg := NewDefaultConf(ModeBuild)
			cfg.OptLevel = optlevel.Os
			cfg.BuildParallelism = p
			cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
			cfg.OutFile = filepath.Join(dir, fmt.Sprintf("probe_ctor_p%d%s", p, defaultAppExt(cfg)))
			ctorAdded := false
			cfg.ModuleHook = func(pkg Package) {
				if pkg.Name != "main" || pkg.LPkg == nil {
					return
				}
				mod := pkg.LPkg.Module()
				lctx := mod.Context()
				var ctorFn, assocFn gllvm.Value
				for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
					if fn.IsDeclaration() {
						continue
					}
					if strings.HasSuffix(fn.Name(), ".runCtor") {
						ctorFn = fn
					} else if strings.HasSuffix(fn.Name(), ".fn0") {
						assocFn = fn
					}
				}
				if ctorFn.IsNil() || assocFn.IsNil() {
					return
				}
				if runtime.GOOS == "linux" {
					comdat := mod.Comdat(assocFn.Name())
					comdat.SetSelectionKind(gllvm.AnyComdatSelectionKind)
					assocFn.SetComdat(comdat)
				}
				i32 := lctx.Int32Type()
				ptrTy := gllvm.PointerType(lctx.Int8Type(), 0)
				entryTy := lctx.StructType([]gllvm.Type{i32, ptrTy, ptrTy}, false)
				entry := lctx.ConstStruct([]gllvm.Value{
					gllvm.ConstInt(i32, 65535, false),
					ctorFn,
					assocFn,
				}, false)
				existing := mod.NamedGlobal("llvm.global_ctors")
				var elems []gllvm.Value
				if !existing.IsNil() && !existing.Initializer().IsNil() {
					init := existing.Initializer()
					for i := range init.OperandsCount() {
						elems = append(elems, init.Operand(i))
					}
					existing.EraseFromParentAsGlobal()
				}
				elems = append(elems, entry)
				g := gllvm.AddGlobal(mod, gllvm.ArrayType(entryTy, len(elems)), "llvm.global_ctors")
				g.SetLinkage(gllvm.AppendingLinkage)
				g.SetInitializer(gllvm.ConstArray(entryTy, elems))
				ctorAdded = true
			}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
				t.Fatalf("build with -p=%d and associated global ctor failed: %v", p, err)
			}
			if !ctorAdded {
				t.Fatal("expected ModuleHook to inject associated llvm.global_ctors entry")
			}
			if shards := tracePackageCGUShards(t, cfg.BuildTrace, "example.com/multibuild"); shards != 1 {
				t.Fatalf("expected associated global ctor module to fall back to 1 shard at -p=%d, got %d", p, shards)
			}
			// Runtime assertion: constructor must survive -Os, execute at startup, and set ctorInitVal = 42.
			assertBuiltProgram(t, cfg.OutFile, "ctor-ran\n9870 42")
		})
	}
}

func TestParallelCodegenRespectsSchedulerBudget(t *testing.T) {
	budget := make(chan struct{}, 4)

	// Simulate 4 active package workers holding all 4 tokens of -p=4.
	for range 4 {
		budget <- struct{}{}
	}
	if got := acquireCGUExtraSlots(budget, parallelCodegenMaxCGUs-1); got != 0 {
		t.Fatalf("expected 0 extra CGU slots when all 4 package workers are busy, got %d", got)
	}

	// Release 2 package workers -> at most 2 extra CGU slots may be borrowed.
	<-budget
	<-budget
	got := acquireCGUExtraSlots(budget, parallelCodegenMaxCGUs-1)
	if got != 2 {
		t.Fatalf("expected 2 extra CGU slots when 2/4 workers are busy, got %d", got)
	}
	if len(budget) != 4 {
		t.Fatalf("expected budget completely saturated at 4, got %d", len(budget))
	}
	// Another concurrent package trying to borrow gets 0.
	if second := acquireCGUExtraSlots(budget, parallelCodegenMaxCGUs-1); second != 0 {
		t.Fatalf("expected 0 extra slots for concurrent package when budget is full, got %d", second)
	}
	releaseCGUExtraSlots(budget, got)
	if len(budget) != 2 {
		t.Fatalf("expected 2 busy slots remaining after CGU release, got %d", len(budget))
	}
	<-budget
	<-budget
	if len(budget) != 0 {
		t.Fatalf("expected empty budget after all workers finish, got %d", len(budget))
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
	t.Setenv(llgoBuildCache, "1")
	var src strings.Builder
	src.WriteString("package main\n")
	writeMultiBBShardableFuncs(&src)
	src.WriteString("//go:noinline\nfunc withDefer(x int) (res int) {\n\tdefer func() { res += 1 }()\n\treturn x\n}\n")
	src.WriteString("func main() {\n\tsum := 0\n")
	for i := range 140 {
		fmt.Fprintf(&src, "\tsum += fn%d(1)\n", i)
	}
	src.WriteString("\tprintln(withDefer(sum))\n}\n")

	dir := writeMultiBuildModule(t, map[string]string{"main.go": src.String()})
	// First build warms dependency caches so the second build compiles only main
	// with idle scheduler slots available for parallel CGU sharding.
	warmCfg := NewDefaultConf(ModeBuild)
	warmCfg.OptLevel = optlevel.Os
	warmCfg.BuildParallelism = 4
	warmCfg.OutFile = filepath.Join(dir, "probe_warm"+defaultAppExt(warmCfg))
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: warmCfg}); err != nil {
		t.Fatal(err)
	}

	cfg := NewDefaultConf(ModeBuild)
	cfg.OptLevel = optlevel.Os
	cfg.BuildParallelism = 4
	cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
	cfg.OutFile = filepath.Join(dir, "probe"+defaultAppExt(cfg))
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
		t.Fatal(err)
	}
	if shards := tracePackageCGUShards(t, cfg.BuildTrace, "example.com/multibuild"); shards <= 1 {
		t.Fatalf("expected large package with defer to emit >1 CGU shards at -p=4, got %d", shards)
	}
	// sum_{i=0..139} (1 + i) + 1 = 9871
	assertBuiltProgram(t, cfg.OutFile, "9871")
}
