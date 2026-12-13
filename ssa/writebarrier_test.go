/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package ssa

import (
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/goplus/gogen/packages"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llvm"
)

func wbCallPrefix(prog Program, preserveMost bool) string {
	if preserveMost && prog.wbUsesPreserveMost() {
		return "call preserve_mostcc void @"
	}
	return "call void @"
}

func TestWriteBarrierLowering(t *testing.T) {
	t.Run("enabled_heap_and_global_stores", func(t *testing.T) {
		prog := NewProgram(&Target{OptLevel: optlevel.O2})
		prog.EnableWriteBarrier(true)
		if !prog.WriteBarrierEnabled() {
			t.Fatal("expected WriteBarrierEnabled() == true")
		}
		if !prog.NewBackendProgram().WriteBarrierEnabled() {
			t.Fatal("expected NewBackendProgram() to propagate EnableWriteBarrier")
		}

		pkg := prog.NewPackage("wbtest", "wbtest")
		ptrInt := types.NewPointer(types.Typ[types.Int])
		pairType := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "p", ptrInt, false),
			types.NewField(0, nil, "n", types.Typ[types.Int], false),
		}, nil)
		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dstPtr", types.NewPointer(ptrInt)),
				types.NewVar(0, nil, "valPtr", ptrInt),
				types.NewVar(0, nil, "dstPair", types.NewPointer(pairType)),
				types.NewVar(0, nil, "valPair", pairType),
				types.NewVar(0, nil, "dstInt", ptrInt),
			), nil, false)

		fn := pkg.NewFunc("storeAll", sig, GoDecl)
		b := fn.MakeBody(1)
		// 1. Heap/param pointer store -> must emit inline @hgc_wb_enabled check + @llgo_hgc_wb_ptr.
		b.Store(fn.Param(0), fn.Param(1))
		// 2. Flat 2-word struct store -> must extract pointer field and call @llgo_hgc_wb_ptr.
		b.Store(fn.Param(2), fn.Param(3))
		// 3. Pointer-free scalar store -> must NOT add extra barrier calls.
		b.Store(fn.Param(4), prog.IntVal(42, prog.Int()))
		// 4. Local stack alloca store -> must skip barrier (preserves mem2reg/SROA).
		local := b.Alloc(fn.Param(1).Type, false)
		b.Store(local, fn.Param(1))
		b.Return()
		b.EndBuild()

		if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid LLVM IR: %v", err)
		}
		ir := pkg.Module().String()
		pmCall := wbCallPrefix(prog, true)
		if strings.Contains(ir, "@hgc_tls_state") {
			t.Fatalf("unexpected @hgc_tls_state in scalar/pair write-barrier fast path:\n%s", ir)
		}
		if !strings.Contains(ir, "@hgc_wb_enabled") {
			t.Fatalf("expected @hgc_wb_enabled in IR:\n%s", ir)
		}
		if got := strings.Count(ir, pmCall+"llgo_hgc_wb_ptr("); got != 2 {
			t.Fatalf("expected 2 @llgo_hgc_wb_ptr calls (ptr + pair, skipping scalar & alloca), got %d:\n%s", got, ir)
		}
		if strings.Contains(ir, "llgo_hgc_wb_park()") {
			t.Fatalf("unexpected @llgo_hgc_wb_park in scalar write-barrier fast path:\n%s", ir)
		}
		if got := strings.Count(ir, `call ptr asm sideeffect "", "=r,0"(ptr`); got != 2 {
			t.Fatalf("expected 2 pointer-pin asms (one per scalar/pair pointer write), got %d:\n%s", got, ir)
		}
		if strings.Contains(ir, "@llgo_hgc_wb_struct(") {
			t.Fatalf("unexpected struct spill barrier for flat pointer/pair stores:\n%s", ir)
		}

		// Verify strict ordering and SSA def-use on the first store:
		// %pin = call ptr asm sideeffect "", "=r,0"(ptr %1) -> load @hgc_wb_enabled -> store ptr %pin, ptr %0
		idxPin := strings.Index(ir, `call ptr asm sideeffect "", "=r,0"(ptr %1)`)
		idxWB := strings.Index(ir, "load atomic volatile i32, ptr @hgc_wb_enabled")
		if !(idxPin > 0 && idxPin < idxWB) {
			t.Fatalf("write-barrier fast-path ordering invalid (pin=%d wb=%d):\n%s",
				idxPin, idxWB, ir)
		}
		if strings.Contains(ir, "store ptr %1, ptr %0") {
			t.Fatalf("store must consume opaque pinned SSA value rather than raw %%1:\n%s", ir)
		}
		if !strings.Contains(ir, ", ptr %0, align 8") {
			t.Fatalf("expected pinned store to ptr %%0:\n%s", ir)
		}
	})

	t.Run("atomic_xchg_and_cmpxchg_protected", func(t *testing.T) {
		prog := NewProgram(&Target{OptLevel: optlevel.O2})
		prog.EnableWriteBarrier(true)
		pkg := prog.NewPackage("wbatomic", "wbatomic")
		ptrInt := types.NewPointer(types.Typ[types.Int])
		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "slot", types.NewPointer(ptrInt)),
				types.NewVar(0, nil, "old", ptrInt),
				types.NewVar(0, nil, "newv", ptrInt),
			), nil, false)
		fn := pkg.NewFunc("atomicOps", sig, GoDecl)
		b := fn.MakeBody(1)
		_ = b.Atomic(OpXchg, fn.Param(0), fn.Param(2))
		_ = b.AtomicCmpXchg(fn.Param(0), fn.Param(1), fn.Param(2))
		b.Return()
		b.EndBuild()

		if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid LLVM IR: %v", err)
		}
		ir := pkg.Module().String()
		pmCall := wbCallPrefix(prog, true)
		if got := strings.Count(ir, pmCall+"llgo_hgc_wb_ptr("); got != 2 {
			t.Fatalf("expected 2 atomic @llgo_hgc_wb_ptr calls, got %d:\n%s", got, ir)
		}
		if strings.Contains(ir, "llgo_hgc_wb_park()") || strings.Contains(ir, "@hgc_tls_state") {
			t.Fatalf("unexpected crit_depth/park overhead in atomic scalar write barrier:\n%s", ir)
		}
		idxPin := strings.Index(ir, `call ptr asm sideeffect "", "=r,0"(ptr %2)`)
		idxWB := strings.Index(ir, "load atomic volatile i32, ptr @hgc_wb_enabled")
		idxXchg := strings.Index(ir, "atomicrmw xchg")
		idxCas := strings.Index(ir, "cmpxchg ptr")
		if !(idxPin > 0 && idxPin < idxWB && idxWB < idxXchg && idxXchg < idxCas) {
			t.Fatalf("atomic write-barrier ordering invalid:\n%s", ir)
		}
	})

	t.Run("aggregate_init_total_pointer_bound", func(t *testing.T) {
		prog := NewProgram(&Target{OptLevel: optlevel.O2})
		prog.EnableWriteBarrier(true)
		pkg := prog.NewPackage("wbaggbound", "wbaggbound")
		ptrInt := types.NewPointer(types.Typ[types.Int])

		makeStruct := func(n int) *types.Struct {
			flds := make([]*types.Var, n)
			for i := 0; i < n; i++ {
				flds[i] = types.NewField(0, nil, string([]byte{'p', byte('0' + i)}), ptrInt, false)
			}
			return types.NewStruct(flds, nil)
		}
		// 8 total pointer fields -> fast path (opaque "=r,0" pins, no @hgc_tls_state).
		st8 := makeStruct(8)
		fn8 := pkg.NewFunc("init8", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dst", types.NewPointer(st8)),
				types.NewVar(0, nil, "p", ptrInt),
			), nil, false), GoDecl)
		b8 := fn8.MakeBody(1)
		f8 := make([]llvm.Value, 8)
		for i := range f8 {
			f8[i] = fn8.Param(1).impl
		}
		b8.aggregateInit(fn8.Param(0).impl, prog.rawType(st8), f8...)
		b8.Return()
		b8.EndBuild()

		// 9 single-pointer fields (each field <= 8, total 9 > 8) -> MUST fall back to
		// emitWriteBarrierProtected (@hgc_tls_state + llgo_hgc_wb_park) with zero dead pins.
		st9 := makeStruct(9)
		fn9 := pkg.NewFunc("init9", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dst", types.NewPointer(st9)),
				types.NewVar(0, nil, "p", ptrInt),
			), nil, false), GoDecl)
		b9 := fn9.MakeBody(1)
		f9 := make([]llvm.Value, 9)
		for i := range f9 {
			f9[i] = fn9.Param(1).impl
		}
		b9.aggregateInit(fn9.Param(0).impl, prog.rawType(st9), f9...)
		b9.Return()
		b9.EndBuild()

		if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid LLVM IR: %v", err)
		}
		ir8 := fn8.impl.String()
		if strings.Contains(ir8, "@hgc_tls_state") || strings.Contains(ir8, "llgo_hgc_wb_park") {
			t.Fatalf("init8 (8 total pointers) unexpectedly fell back to protected crit_depth:\n%s", ir8)
		}
		if got := strings.Count(ir8, `call ptr asm sideeffect "", "=r,0"`); got != 8 {
			t.Fatalf("init8 expected 8 opaque pins, got %d:\n%s", got, ir8)
		}
		ir9 := fn9.impl.String()
		if !strings.Contains(ir9, "@hgc_tls_state") || !strings.Contains(ir9, "llgo_hgc_wb_park") {
			t.Fatalf("init9 (9 total pointers) must fall back to protected crit_depth:\n%s", ir9)
		}
		if strings.Contains(ir9, `call ptr asm sideeffect "", "=r,0"`) {
			t.Fatalf("init9 fallback must not emit dead opaque pins:\n%s", ir9)
		}
	})

	t.Run("disabled_default_bdwgc", func(t *testing.T) {
		prog := NewProgram(nil)
		if prog.WriteBarrierEnabled() {
			t.Fatal("expected WriteBarrierEnabled() == false by default")
		}
		pkg := prog.NewPackage("nowbtest", "nowbtest")
		ptrInt := types.NewPointer(types.Typ[types.Int])
		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dst", types.NewPointer(ptrInt)),
				types.NewVar(0, nil, "val", ptrInt),
			), nil, false)
		fn := pkg.NewFunc("storePtr", sig, GoDecl)
		b := fn.MakeBody(1)
		b.Store(fn.Param(0), fn.Param(1))
		b.Return()
		b.EndBuild()

		ir := pkg.Module().String()
		if strings.Contains(ir, "hgc_wb") || strings.Contains(ir, "hgc_tls_state") || strings.Contains(ir, "asm sideeffect") {
			t.Fatalf("expected zero hybridgc write barriers or TLS fences when disabled:\n%s", ir)
		}
	})

	t.Run("llvmTypePtrBytes_includes_two_word_closure_and_following_ptr", func(t *testing.T) {
		prog := NewProgram(nil)
		word := uint64(prog.GoWordSize())
		ptrInt := types.NewPointer(types.Typ[types.Int])
		closureLike := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "fn", types.Typ[types.UnsafePointer], false),
			types.NewField(0, nil, "env", types.Typ[types.UnsafePointer], false),
		}, nil)
		st := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "fn", closureLike, false),
			types.NewField(0, nil, "p", ptrInt, false),
			types.NewField(0, nil, "tag", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "pad", types.NewArray(types.Typ[types.Byte], 64), false),
		}, nil)
		// Physical layout: fn {ptr, ptr} at [0, 2*word), p at [2*word, 3*word).
		stLL := prog.storageType(prog.rawType(st))
		if got, want := prog.llvmTypePtrBytes(stLL), 3*word; got != want {
			t.Fatalf("llvmTypePtrBytes(struct{fn {ptr,ptr}; p *int; tag uint64; pad [64]byte}) = %d, want %d", got, want)
		}
		arrLL := prog.storageType(prog.rawType(types.NewArray(st, 2)))
		wantArr := prog.td.TypeAllocSize(stLL) + 3*word
		if got := prog.llvmTypePtrBytes(arrLL); got != wantArr {
			t.Fatalf("llvmTypePtrBytes([2]st) = %d, want %d", got, wantArr)
		}
		// Unaligned pointer inside packed struct falls back conservatively to totalSize.
		packed := prog.ctx.StructType([]llvm.Type{prog.tyInt8(), prog.tyVoidPtr()}, true)
		if got, want := prog.llvmTypePtrBytes(packed), prog.td.TypeAllocSize(packed); got != want {
			t.Fatalf("llvmTypePtrBytes(packed{i8, ptr}) = %d, want conservative %d", got, want)
		}
		noPtr := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "a", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "b", types.Typ[types.Float64], false),
		}, nil)
		if got := prog.llvmTypePtrBytes(prog.storageType(prog.rawType(noPtr))); got != 0 {
			t.Fatalf("llvmTypePtrBytes(scalar struct) = %d, want 0", got)
		}
	})

	t.Run("nosplit_bulk_and_aggregate_init_barriers", func(t *testing.T) {
		prog := NewProgram(&Target{OptLevel: optlevel.O2})
		prog.EnableWriteBarrier(true)
		pkg := prog.NewPackage("wbnosplit", "wbnosplit")
		ptrInt := types.NewPointer(types.Typ[types.Int])
		nested := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "a", types.NewStruct([]*types.Var{
				types.NewField(0, nil, "p", ptrInt, false),
				types.NewField(0, nil, "n", types.Typ[types.Int], false),
			}, nil), false),
			types.NewField(0, nil, "b", ptrInt, false),
		}, nil)
		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dstPtr", types.NewPointer(ptrInt)),
				types.NewVar(0, nil, "valPtr", ptrInt),
				types.NewVar(0, nil, "dstNested", types.NewPointer(nested)),
				types.NewVar(0, nil, "valNested", nested),
				types.NewVar(0, nil, "srcRaw", types.Typ[types.UnsafePointer]),
			), nil, false)
		fn := pkg.NewFunc("extraPaths", sig, GoDecl)
		b := fn.MakeBody(1)
		// Nested struct store -> recursive scalar wb_ptr at -O2.
		b.Store(fn.Param(2), fn.Param(3))
		// Aggregate init path -> emitAggregateInitWithWriteBarrier.
		b.aggregateInit(fn.Param(2).impl, prog.rawType(nested),
			b.impl.CreateExtractValue(fn.Param(3).impl, 0, ""),
			b.impl.CreateExtractValue(fn.Param(3).impl, 1, ""))
		// Small constant bulk barrier path at -O2 -> inline wb_struct + memmove.
		b.emitBulkWithWriteBarrier(fn.Param(0).impl, fn.Param(4).impl, prog.IntVal(16, prog.Uintptr()).impl, func(wb Builder) {
			wb.memmove(fn.Param(0), fn.Param(4), prog.IntVal(16, prog.Uintptr()), prog.BoolVal(false))
		})
		b.Return()
		// Insert before existing terminator -> exercises !canSplit (out-of-line store/bulk, nosplit atomic).
		b.SetBlockEx(fn.Block(0), BeforeLast, false)
		b.Store(fn.Param(0), fn.Param(1))
		_ = b.Atomic(OpXchg, fn.Param(0), fn.Param(1))
		b.emitBulkWithWriteBarrier(fn.Param(0).impl, fn.Param(4).impl, prog.IntVal(8, prog.Uintptr()).impl, func(wb Builder) {
			wb.memmove(fn.Param(0), fn.Param(4), prog.IntVal(8, prog.Uintptr()), prog.BoolVal(false))
		})
		b.aggregateInit(fn.Param(2).impl, prog.rawType(nested),
			b.impl.CreateExtractValue(fn.Param(3).impl, 0, ""),
			b.impl.CreateExtractValue(fn.Param(3).impl, 1, ""))
		b.EndBuild()

		if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid LLVM IR: %v", err)
		}
		ir := pkg.Module().String()
		pmCall := wbCallPrefix(prog, true)
		for _, want := range []string{
			`call ptr asm sideeffect "", "=r,0"(ptr`,
			"call void @llgo_hgc_wb_ptr_checked(",
			"call void @llgo_hgc_wb_struct(",
			pmCall + "llgo_hgc_store_memmove(",
			pmCall + "llgo_hgc_store_ptr(",
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("expected %q in IR:\n%s", want, ir)
			}
		}
	})

	t.Run("noptr_globals_segregated_under_hybridgc", func(t *testing.T) {
		for _, tc := range []struct {
			goos     string
			wantBSS  string
			wantData string
		}{
			{"darwin", darwinHGCNoPtrBSSSection, darwinHGCNoPtrDataSection},
			{"linux", "", ""},
		} {
			prog := NewProgram(&Target{GOOS: tc.goos, GOARCH: "arm64"})
			prog.EnableWriteBarrier(true)
			pkg := prog.NewPackage("noptrtest_"+tc.goos, "noptrtest_"+tc.goos)

			zeroBuf := pkg.NewVar("noptrtest.zeroBuf", types.NewPointer(types.NewArray(types.Typ[types.Byte], 1024)), GoDecl)
			zeroBuf.InitNil()
			if got := zeroBuf.impl.Section(); got != tc.wantBSS {
				t.Fatalf("%s zero pointer-free global section = %q, want %q", tc.goos, got, tc.wantBSS)
			}

			initVal := pkg.NewVar("noptrtest.initVal", types.NewPointer(types.Typ[types.Int64]), GoDecl)
			initVal.Init(prog.IntVal(7, prog.Int64()))
			if got := initVal.impl.Section(); got != tc.wantData {
				t.Fatalf("%s non-zero pointer-free global section = %q, want %q", tc.goos, got, tc.wantData)
			}

			ptrGlobal := pkg.NewVar("noptrtest.ptrGlobal", types.NewPointer(types.NewPointer(types.Typ[types.Int])), GoDecl)
			ptrGlobal.InitNil()
			if got := ptrGlobal.impl.Section(); got != "" {
				t.Fatalf("%s pointer-bearing global section = %q, want default empty", tc.goos, got)
			}

			customGlobal := pkg.NewVar("noptrtest.custom", types.NewPointer(types.Typ[types.Int64]), GoDecl)
			customGlobal.impl.SetSection("__DATA,__custom")
			customGlobal.Init(prog.IntVal(1, prog.Int64()))
			if got := customGlobal.impl.Section(); got != "__DATA,__custom" {
				t.Fatalf("%s custom section overwritten: %q", tc.goos, got)
			}
		}
	})

	t.Run("typed_alloc_slice_copy_append_and_edge_paths", func(t *testing.T) {
		prog := NewProgram(&Target{GOOS: "darwin", GOARCH: "arm64"})
		defer prog.Dispose()
		imp := packages.NewImporter(token.NewFileSet())
		rtPkg, err := imp.Import(PkgRuntime)
		if err != nil {
			t.Fatal(err)
		}
		if rtPkg.Scope().Lookup("AllocTypedZ") == nil {
			sig := types.NewSignatureType(nil, nil, nil,
				types.NewTuple(
					types.NewVar(token.NoPos, nil, "size", types.Typ[types.Uintptr]),
					types.NewVar(token.NoPos, nil, "ptrBytes", types.Typ[types.Uintptr]),
				),
				types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.UnsafePointer])), false)
			rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocTypedZ", sig))
		}
		prog.SetRuntime(rtPkg)
		prog.TypeSizes(types.SizesFor("gc", "arm64"))
		prog.EnableWriteBarrier(true)
		pkg := prog.NewPackage("edgewb", "edgewb")

		ptrInt := types.NewPointer(types.Typ[types.Int])
		mixed := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "n", types.Typ[types.Int64], false),
			types.NewField(0, nil, "p", ptrInt, false),
		}, nil)
		prefixStruct := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "p", ptrInt, false),
			types.NewField(0, nil, "a", types.Typ[types.Int64], false),
			types.NewField(0, nil, "b", types.Typ[types.Int64], false),
		}, nil)
		noPtrStruct := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "a", types.Typ[types.Int64], false),
			types.NewField(0, nil, "b", types.Typ[types.Int64], false),
		}, nil)
		nested := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "a", types.NewStruct([]*types.Var{
				types.NewField(0, nil, "p", ptrInt, false),
			}, nil), false),
			types.NewField(0, nil, "b", types.Typ[types.Int64], false),
		}, nil)
		slicePtr := types.NewSlice(ptrInt)

		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dstMixed", types.NewPointer(mixed)),
				types.NewVar(0, nil, "valMixed", mixed),
				types.NewVar(0, nil, "dstNoPtr", types.NewPointer(noPtrStruct)),
				types.NewVar(0, nil, "valNoPtr", noPtrStruct),
				types.NewVar(0, nil, "dstSlice", slicePtr),
				types.NewVar(0, nil, "srcSlice", slicePtr),
				types.NewVar(0, nil, "intPtr", types.NewPointer(types.Typ[types.Int64])),
				types.NewVar(0, nil, "dstNested", types.NewPointer(nested)),
				types.NewVar(0, nil, "valNested", nested),
				types.NewVar(0, nil, "rawInt", types.Typ[types.Uintptr]),
			), nil, false)
		fn := pkg.NewFunc("edgeCases", sig, GoDecl)
		b := fn.MakeBody(1)

		// AllocTypedZ (pointer prefix < total size) and AllocZ (all-pointer).
		_ = b.Alloc(prog.rawType(prefixStruct), true)
		_ = b.Alloc(prog.rawType(ptrInt), true)
		// SliceCopyPtr + AppendSlice pointer-slice fast-path bulk barrier.
		_ = b.copySlice(fn.Param(4), fn.Param(5))
		_ = b.AppendSlice(fn.Param(4), fn.Param(5), nil)
		// Non-Xchg atomic RMW (OpAdd) skips pointer WB.
		_ = b.Atomic(OpAdd, fn.Param(6), prog.IntVal(1, prog.Int64()))
		// Flat struct with pointer at field index > 0 -> CreateStructGEP path.
		b.Store(fn.Param(0), fn.Param(1))
		// GEP from non-alloca parameter -> isLocalAllocaAddr returns false through GEP+default.
		fieldGEP := b.FieldAddr(fn.Param(0), 1)
		b.Store(fieldGEP, Expr{b.impl.CreateExtractValue(fn.Param(1).impl, 1, ""), prog.rawType(ptrInt)})
		// Aggregate init with pointer-free fields and with mixed fields (split path).
		b.aggregateInit(fn.Param(2).impl, prog.rawType(noPtrStruct),
			b.impl.CreateExtractValue(fn.Param(3).impl, 0, ""),
			b.impl.CreateExtractValue(fn.Param(3).impl, 1, ""))
		b.aggregateInit(fn.Param(0).impl, prog.rawType(mixed),
			b.impl.CreateExtractValue(fn.Param(1).impl, 0, ""),
			b.impl.CreateExtractValue(fn.Param(1).impl, 1, ""))
		// Atomic WB when newVal is integer-typed while storageType has pointers.
		b.emitAtomicPtrWithWriteBarrier(fieldGEP.impl, prog.rawType(ptrInt), fn.Param(9).impl, fn.Param(9).impl, func(wb Builder, _ llvm.Value) {})
		// emitWBValue with sizeBytes == 0 on nested struct and zero-size aggregate.
		b.emitWBValue(fn.Param(7).impl, fn.Param(8).impl, 0, false, false)
		emptyArrTy := llvm.ArrayType(prog.tyVoidPtr(), 0)
		b.emitWBValue(fn.Param(7).impl, llvm.ConstNull(emptyArrTy), 0, false, false)
		b.Return()

		// No-split aggregateInit with mixed fields (exercises non-pointer field skip in no-split loop).
		b.SetBlockEx(fn.Block(0), BeforeLast, false)
		b.aggregateInit(fn.Param(0).impl, prog.rawType(mixed),
			b.impl.CreateExtractValue(fn.Param(1).impl, 0, ""),
			b.impl.CreateExtractValue(fn.Param(1).impl, 1, ""))
		b.EndBuild()

		// Helper unit checks: nil type, nil func/mismatched block, disabled bulk/aggregate paths, llvmTypePtrBytes arrays.
		if llvmTypeHasPointers(llvm.Type{}) {
			t.Fatal("llvmTypeHasPointers(nil) = true, want false")
		}
		if (&aBuilder{}).canSplitForWriteBarrier() {
			t.Fatal("zero Builder.canSplitForWriteBarrier() = true, want false")
		}
		b2 := fn.NewBuilder()
		b2.SetBlockEx(fn.Block(0), AtStart, false)
		// Force b2.blk.last mismatch against current insert block.
		extraBlk := fn.MakeBlock()
		b2.impl.SetInsertPointAtEnd(extraBlk.first)
		if b2.canSplitForWriteBarrier() {
			t.Fatal("mismatched insert block should not split")
		}
		b2.impl.SetInsertPointBefore(fn.Block(0).last.LastInstruction())
		b2.SetBlockEx(extraBlk, AtEnd, false)
		b2.Return()
		b2.EndBuild()

		// Disabled-WB fallback paths for emitBulkWithWriteBarrier and emitAggregateInitWithWriteBarrier.
		progOff := NewProgram(&Target{GOOS: "darwin", GOARCH: "arm64"})
		pkgOff := progOff.NewPackage("edgewboff", "edgewboff")
		fnOff := pkgOff.NewFunc("off", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, nil, "p", types.NewPointer(mixed))), nil, false), GoDecl)
		bo := fnOff.MakeBody(1)
		calledBulk := false
		bo.emitBulkWithWriteBarrier(fnOff.Param(0).impl, fnOff.Param(0).impl, progOff.IntVal(8, progOff.Uintptr()).impl, func(wb Builder) {
			calledBulk = true
		})
		calledAgg := false
		bo.emitAggregateInitWithWriteBarrier(fnOff.Param(0).impl, progOff.rawType(mixed), nil, func(wb Builder, _ []llvm.Value) {
			calledAgg = true
		})
		bo.Return()
		bo.EndBuild()
		if !calledBulk || !calledAgg {
			t.Fatalf("disabled-WB callbacks not invoked: bulk=%v agg=%v", calledBulk, calledAgg)
		}

		// llvmTypePtrBytes array paths: [2]*int, struct{ *int; [0]*int }, and packed unaligned [2]<{i8, *int}>.
		arr2Ptr := llvm.ArrayType(prog.tyVoidPtr(), 2)
		if got := prog.llvmTypePtrBytes(arr2Ptr); got != 16 {
			t.Fatalf("llvmTypePtrBytes([2]ptr) = %d, want 16", got)
		}
		withEmptyArr := prog.ctx.StructType([]llvm.Type{prog.tyVoidPtr(), llvm.ArrayType(prog.tyVoidPtr(), 0)}, false)
		if got := prog.llvmTypePtrBytes(withEmptyArr); got != 8 {
			t.Fatalf("llvmTypePtrBytes({ptr, [0]ptr}) = %d, want 8", got)
		}
		unalignedElem := prog.ctx.StructType([]llvm.Type{prog.Byte().ll, prog.tyVoidPtr()}, true)
		unalignedArr := llvm.ArrayType(unalignedElem, 2)
		if got, want := prog.llvmTypePtrBytes(unalignedArr), prog.td.TypeAllocSize(unalignedArr); got != want {
			t.Fatalf("llvmTypePtrBytes(unaligned [2]<{i8, ptr}>) = %d, want %d", got, want)
		}

		ir := pkg.Module().String()
		for _, want := range []string{
			"AllocTypedZ",
			"SliceCopyPtr",
			"inttoptr",
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("expected %q in IR:\n%s", want, ir)
			}
		}
	})

	t.Run("tls_address_intrinsic_and_nested_recursive_wb", func(t *testing.T) {
		prog := NewProgram(&Target{OptLevel: optlevel.O2})
		prog.EnableWriteBarrier(true)
		pkg := prog.NewPackage("nestedwb", "nestedwb")
		ptrInt := types.NewPointer(types.Typ[types.Int])
		ptrByte := types.NewPointer(types.Typ[types.Byte])
		strLike := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "data", ptrByte, false),
			types.NewField(0, nil, "len", types.Typ[types.Int], false),
		}, nil)
		sliceLike := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "data", ptrByte, false),
			types.NewField(0, nil, "len", types.Typ[types.Int], false),
			types.NewField(0, nil, "cap", types.Typ[types.Int], false),
		}, nil)
		inner := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "p", ptrInt, false),
			types.NewField(0, nil, "tag", types.Typ[types.Uint64], false),
		}, nil)
		outer := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "name", strLike, false),
			types.NewField(0, nil, "data", sliceLike, false),
			types.NewField(0, nil, "count", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "in", inner, false),
		}, nil)
		big := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "ptrs", types.NewArray(ptrInt, 10), false),
			types.NewField(0, nil, "pad", types.NewArray(types.Typ[types.Uint64], 4), false),
			types.NewField(0, nil, "tail", ptrInt, false),
		}, nil)
		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dstOuter", types.NewPointer(outer)),
				types.NewVar(0, nil, "valOuter", outer),
				types.NewVar(0, nil, "dstBig", types.NewPointer(big)),
				types.NewVar(0, nil, "valBig", big),
				types.NewVar(0, nil, "dstPtr", types.NewPointer(ptrInt)),
			), nil, false)
		fn := pkg.NewFunc("storeNested", sig, GoDecl)
		b := fn.MakeBody(1)
		// 1. Nested struct with 3 pointer leaves (string, []byte, inner.p) -> 3 scalar wb_ptr, 0 wb_struct.
		b.Store(fn.Param(0), fn.Param(1))
		// 2. Large struct with 11 pointer leaves -> sparse wb_struct_bitmap, 0 untyped wb_struct.
		b.Store(fn.Param(2), fn.Param(3))
		// 3. Storing nil into existing heap slot -> Yuasa-only wb_clear_ptr.
		b.Store(fn.Param(4), prog.Nil(prog.Pointer(prog.Int())))
		b.Return()
		b.EndBuild()

		if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid LLVM IR: %v", err)
		}
		ir := pkg.Module().String()
		pmCall := wbCallPrefix(prog, true)
		if !strings.Contains(ir, "llvm.threadlocal.address") {
			t.Fatalf("expected @llvm.threadlocal.address intrinsic in IR:\n%s", ir)
		}
		if got := strings.Count(ir, pmCall+"llgo_hgc_wb_ptr("); got != 3 {
			t.Fatalf("expected 3 recursive scalar @llgo_hgc_wb_ptr calls, got %d:\n%s", got, ir)
		}
		if got := strings.Count(ir, pmCall+"llgo_hgc_wb_struct_bitmap("); got != 1 {
			t.Fatalf("expected 1 @llgo_hgc_wb_struct_bitmap call for >8-ptr struct, got %d:\n%s", got, ir)
		}
		if strings.Contains(ir, "call void @llgo_hgc_wb_struct(") {
			t.Fatalf("unexpected untyped @llgo_hgc_wb_struct call:\n%s", ir)
		}
		if got := strings.Count(ir, pmCall+"llgo_hgc_wb_clear_ptr("); got != 1 {
			t.Fatalf("expected 1 @llgo_hgc_wb_clear_ptr call for nil store, got %d:\n%s", got, ir)
		}
	})

	t.Run("fresh_alloc_wb_elision_and_dijkstra_only", func(t *testing.T) {
		prog := NewProgram(&Target{OptLevel: optlevel.O2})
		prog.EnableWriteBarrier(true)
		rtPkg := types.NewPackage(PkgRuntime, "runtime")
		uintptrT := types.Typ[types.Uintptr]
		unsafePtr := types.Typ[types.UnsafePointer]
		bytePtr := types.NewPointer(types.Typ[types.Byte])
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocU", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocTypedZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT), types.NewVar(0, rtPkg, "ptrBytes", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocBitmapZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT), types.NewVar(0, rtPkg, "ptrBytes", uintptrT), types.NewVar(0, rtPkg, "gcdata", bytePtr)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		prog.SetRuntime(func() *types.Package { return rtPkg })

		pkg := prog.NewPackage("freshwb", "freshwb")
		ptrInt := types.NewPointer(types.Typ[types.Int])
		sparseStruct := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "a", ptrInt, false),
			types.NewField(0, nil, "pad", types.NewArray(types.Typ[types.Uint64], 4), false),
			types.NewField(0, nil, "b", ptrInt, false),
		}, nil)
		stType := prog.Type(sparseStruct, GoDecl)
		staticInt := pkg.NewVar("freshwb.staticInt", ptrInt, GoDecl)
		staticInt.InitNil()

		// 1. Fresh sparse alloc initialized only with nil + global ptr + scalar -> 0 write barriers, uses AllocBitmapZ!
		fn1 := pkg.NewFunc("freshConstOnly", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, nil, "n", types.Typ[types.Uint64])),
			types.NewTuple(types.NewVar(0, nil, "", types.NewPointer(sparseStruct))), false), GoDecl)
		b1 := fn1.MakeBody(1)
		p1 := b1.AllocU(stType)
		b1.Store(b1.FieldAddr(p1, 0), prog.Nil(prog.Pointer(prog.Int())))
		b1.Store(b1.FieldAddr(p1, 2), staticInt.Expr)
		b1.Return(p1)
		b1.EndBuild()

		// 2. Fresh alloc initialized with runtime heap ptr -> Dijkstra-only @llgo_hgc_wb_shade_ptr!
		fn2 := pkg.NewFunc("freshRuntimePtr", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, nil, "x", ptrInt)),
			types.NewTuple(types.NewVar(0, nil, "", types.NewPointer(sparseStruct))), false), GoDecl)
		b2 := fn2.MakeBody(1)
		p2 := b2.AllocU(stType)
		b2.Store(b2.FieldAddr(p2, 0), fn2.Param(0))
		b2.Return(p2)
		b2.EndBuild()

		if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid LLVM IR: %v", err)
		}
		pmCall := wbCallPrefix(prog, true)
		ir1 := fn1.impl.String()
		if !strings.Contains(ir1, "runtime.AllocBitmapZ") {
			t.Fatalf("expected AllocBitmapZ for sparse struct:\n%s", ir1)
		}
		if strings.Contains(ir1, "hgc_wb") || strings.Contains(ir1, "hgc_tls_state") {
			t.Fatalf("expected 0 write barriers when initializing fresh alloc with nil/global:\n%s", ir1)
		}
		ir2 := fn2.impl.String()
		if !strings.Contains(ir2, pmCall+"llgo_hgc_wb_shade_ptr(") {
			t.Fatalf("expected Dijkstra-only @llgo_hgc_wb_shade_ptr for fresh alloc runtime store:\n%s", ir2)
		}
		if strings.Contains(ir2, pmCall+"llgo_hgc_wb_ptr(") {
			t.Fatalf("unexpected full Yuasa+Dijkstra @llgo_hgc_wb_ptr on fresh alloc:\n%s", ir2)
		}
	})

	t.Run("llvmTypeAllocBitmap_sparse_and_dense", func(t *testing.T) {
		prog := NewProgram(nil)
		word := uint64(prog.GoWordSize())
		ptrInt := types.NewPointer(types.Typ[types.Int])
		// Sparse: word 0 = ptr, words 1..2 = uint64, word 3 = ptr -> mask 0b1001 = 0x09, dense = false.
		sparse := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "p0", ptrInt, false),
			types.NewField(0, nil, "u1", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "u2", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "p3", ptrInt, false),
		}, nil)
		sparseLL := prog.storageType(prog.rawType(sparse))
		pb, mask, dense := prog.llvmTypeAllocBitmap(sparseLL, 1)
		if pb != 4*word || dense || len(mask) != 1 || mask[0] != 0x09 {
			t.Fatalf("sparse bitmap = (pb=%d, mask=%x, dense=%v), want (pb=%d, mask=09, dense=false)",
				pb, mask, dense, 4*word)
		}
		// Repeated count=2: words 0,3,4,7 -> 0b10011001 = 0x99.
		pb2, mask2, dense2 := prog.llvmTypeAllocBitmap(sparseLL, 2)
		if pb2 != 8*word || dense2 || len(mask2) != 1 || mask2[0] != 0x99 {
			t.Fatalf("sparse count=2 bitmap = (pb=%d, mask=%x, dense=%v), want (pb=%d, mask=99, dense=false)",
				pb2, mask2, dense2, 8*word)
		}
		// Dense prefix: word 0 = ptr, word 1 = uint64 -> pb=word, mask=0x01, dense=true.
		prefix := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "p0", ptrInt, false),
			types.NewField(0, nil, "u1", types.Typ[types.Uint64], false),
		}, nil)
		prefixLL := prog.storageType(prog.rawType(prefix))
		pb3, mask3, dense3 := prog.llvmTypeAllocBitmap(prefixLL, 1)
		if pb3 != word || !dense3 || len(mask3) != 1 || mask3[0] != 0x01 {
			t.Fatalf("prefix bitmap = (pb=%d, mask=%x, dense=%v), want (pb=%d, mask=01, dense=true)",
				pb3, mask3, dense3, word)
		}
		// Closure-like {ptr, ptr} followed by uint64 and *int must preserve physical offsets.
		closureLike := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "fn", types.Typ[types.UnsafePointer], false),
			types.NewField(0, nil, "env", types.Typ[types.UnsafePointer], false),
		}, nil)
		mixed := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "pad0", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "cb", closureLike, false),
			types.NewField(0, nil, "pad3", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "arr", types.NewArray(ptrInt, 2), false),
		}, nil)
		// Words: 0=pad, 1=fn, 2=env, 3=pad, 4=arr[0], 5=arr[1] -> 0b110110 = 0x36.
		pbM, maskM, denseM := prog.llvmTypeAllocBitmap(prog.storageType(prog.rawType(mixed)), 1)
		if pbM != 6*word || denseM || len(maskM) != 1 || maskM[0] != 0x36 {
			t.Fatalf("mixed bitmap = (pb=%d, mask=%x, dense=%v), want (pb=%d, mask=36, dense=false)",
				pbM, maskM, denseM, 6*word)
		}
		if pb0, _, d0 := prog.llvmTypeAllocBitmap(prog.tyInt64(), 0); pb0 != 0 || !d0 {
			t.Fatalf("count=0 bitmap = (%d, %v), want (0, true)", pb0, d0)
		}
		if pb0, _, d0 := prog.llvmTypeAllocBitmap(prog.tyInt64(), 1); pb0 != 0 || !d0 {
			t.Fatalf("noptr bitmap = (%d, %v), want (0, true)", pb0, d0)
		}
		if pb0, _, d0 := prog.llvmTypeAllocBitmap(prog.storageType(prog.rawType(types.NewStruct(nil, nil))), 1); pb0 != 0 || !d0 {
			t.Fatalf("zero-size struct bitmap = (%d, %v), want (0, true)", pb0, d0)
		}
	})

	t.Run("nosplit_aggregate_bulk_and_fresh_escape_guards", func(t *testing.T) {
		prog := NewProgram(&Target{OptLevel: optlevel.O2})
		prog.EnableWriteBarrier(true)
		rtPkg := types.NewPackage(PkgRuntime, "runtime")
		uintptrT := types.Typ[types.Uintptr]
		unsafePtr := types.Typ[types.UnsafePointer]
		bytePtr := types.NewPointer(types.Typ[types.Byte])
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocU", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocTypedZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT), types.NewVar(0, rtPkg, "ptrBytes", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocBitmapZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT), types.NewVar(0, rtPkg, "ptrBytes", uintptrT), types.NewVar(0, rtPkg, "gcdata", bytePtr)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		prog.SetRuntime(func() *types.Package { return rtPkg })

		pkg := prog.NewPackage("nosplitwb", "nosplitwb")
		ptrInt := types.NewPointer(types.Typ[types.Int])
		pairType := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "p", ptrInt, false),
			types.NewField(0, nil, "q", ptrInt, false),
		}, nil)
		pairT := prog.Type(pairType, GoDecl)
		staticInt := pkg.NewVar("nosplitwb.staticInt", ptrInt, GoDecl)
		staticInt.InitNil()
		escapeSink := pkg.NewVar("nosplitwb.escapeSink", types.NewPointer(types.NewPointer(pairType)), GoDecl)
		escapeSink.InitNil()
		extHelper := pkg.NewFunc("extHelper", types.NewSignatureType(nil, nil, nil, nil, nil, false), CDecl)

		// 1. aggregateInit on fresh alloc (const-only elided, mixed Dijkstra-only)
		//    and on non-fresh param (full Yuasa+Dijkstra), plus bulk barrier.
		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dst", types.NewPointer(pairType)),
				types.NewVar(0, nil, "src", types.NewPointer(pairType)),
				types.NewVar(0, nil, "p", ptrInt),
				types.NewVar(0, nil, "slot", types.NewPointer(ptrInt)),
			), nil, false)
		fn := pkg.NewFunc("aggAndBulk", sig, GoDecl)
		b := fn.MakeBody(1)
		// Fresh aggregateInit with non-heap constants only -> elided.
		freshConst := b.AllocU(pairT)
		b.aggregateInit(freshConst.impl, pairT, llvm.ConstNull(prog.tyVoidPtr()), staticInt.impl)
		// Fresh aggregateInit with runtime ptr -> Dijkstra-only wb_shade_ptr.
		freshRT := b.AllocU(pairT)
		b.aggregateInit(freshRT.impl, pairT, llvm.ConstNull(prog.tyVoidPtr()), fn.Param(2).impl)
		// Fresh aggregateInit with >8 pointer-leaf field -> must pass non-nil fieldDst to wb_struct_bitmap.
		bigArrType := types.NewArray(ptrInt, 10)
		bigWrapType := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "tag", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "ptrs", bigArrType, false),
		}, nil)
		bigWrapT := prog.Type(bigWrapType, GoDecl)
		freshBig := b.AllocU(bigWrapT)
		bigVal := llvm.Undef(prog.storageType(prog.Type(bigArrType, GoDecl)))
		for i := 0; i < 10; i++ {
			bigVal = b.impl.CreateInsertValue(bigVal, fn.Param(2).impl, i, "")
		}
		b.aggregateInit(freshBig.impl, bigWrapT, llvm.ConstInt(prog.tyInt64(), 1, false), bigVal)
		// Existing param aggregateInit -> Yuasa clear_ptr + full wb_ptr.
		b.aggregateInit(fn.Param(0).impl, pairT, llvm.ConstNull(prog.tyVoidPtr()), fn.Param(2).impl)
		// Fresh alloc followed by escaping store to global -> invalidates freshness (must use wb_ptr).
		escaped := b.AllocU(pairT)
		b.impl.CreateStore(escaped.impl, escapeSink.impl)
		b.Store(b.FieldAddr(escaped, 0), fn.Param(2))
		// Fresh alloc followed by external call -> invalidates freshness (must use wb_ptr).
		afterCall := b.AllocU(pairT)
		b.Call(extHelper.Expr)
		b.Store(b.FieldAddr(afterCall, 0), fn.Param(2))
		// Fresh alloc followed by benign zero llvm.memset -> stays fresh (uses wb_shade_ptr).
		afterZero := b.AllocU(pairT)
		b.impl.CreateIntrinsic(prog.Void().ll, llvm.LookupIntrinsicID("llvm.memset"), []llvm.Value{
			afterZero.impl, llvm.ConstInt(prog.tyInt8(), 0, false), prog.IntVal(16, prog.Uintptr()).impl, prog.BoolVal(false).impl,
		}, "")
		b.Store(b.FieldAddr(afterZero, 0), fn.Param(2))
		// Bulk write barrier (normal split path).
		b.emitBulkWithWriteBarrier(fn.Param(0).impl, fn.Param(1).impl, prog.IntVal(16, prog.Uintptr()).impl, func(wb Builder) {})
		b.Return()

		// 2. No-split insertions before existing terminator (BeforeLast).
		b.SetBlockEx(fn.Block(0), BeforeLast, false)
		b.Store(fn.Param(3), fn.Param(2))
		b.Store(fn.Param(3), prog.Nil(prog.Pointer(prog.Int())))
		freshNoSplit := b.AllocU(pairT)
		b.Store(b.FieldAddr(freshNoSplit, 0), fn.Param(2))
		b.aggregateInit(fn.Param(0).impl, pairT, llvm.ConstNull(prog.tyVoidPtr()), fn.Param(2).impl)
		b.emitBulkWithWriteBarrier(fn.Param(0).impl, fn.Param(1).impl, prog.IntVal(16, prog.Uintptr()).impl, func(wb Builder) {})
		_ = b.Atomic(OpXchg, fn.Param(3), fn.Param(2))
		_ = b.Atomic(OpXchg, fn.Param(3), prog.Nil(prog.Pointer(prog.Int())))
		b.EndBuild()

		// 3. Exercise isNonHeapConst on constant struct, array, GEP expr, and non-const.
		constArr := llvm.ConstArray(prog.tyVoidPtr(), []llvm.Value{llvm.ConstNull(prog.tyVoidPtr()), staticInt.impl})
		constSt := llvm.ConstStruct([]llvm.Value{constArr, llvm.ConstInt(prog.tyInt64(), 7, false)}, false)
		constGEP := llvm.ConstInBoundsGEP(prog.tyInt8(), staticInt.impl, []llvm.Value{llvm.ConstInt(prog.tyInt32(), 0, false)})
		if !isNonHeapConst(constSt) || !isNonHeapConst(constGEP) {
			t.Fatal("expected constant struct/array/GEP of globals/nulls to satisfy isNonHeapConst")
		}
		if isNonHeapConst(fn.Param(2).impl) {
			t.Fatal("runtime parameter must not satisfy isNonHeapConst")
		}

		if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid LLVM IR: %v", err)
		}
		ir := pkg.Module().String()
		pmCall := wbCallPrefix(prog, true)
		for _, want := range []string{
			`call ptr asm sideeffect "", "=r,0"(ptr`,
			"call void @llgo_hgc_wb_ptr_checked(",
			"call void @llgo_hgc_wb_struct(",
			pmCall + "llgo_hgc_store_memmove(",
			pmCall + "llgo_hgc_wb_shade_ptr(",
			pmCall + "llgo_hgc_store_ptr(",
			pmCall + "llgo_hgc_store_ptr_const(",
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("expected %q in IR:\n%s", want, ir)
			}
		}
	})

	t.Run("out_of_line_os_oz_pkg_init_and_atomic_upgrade", func(t *testing.T) {
		// 1. -Os regular function uses out-of-line helpers with zero inline TLS crit code.
		progOs := NewProgram(&Target{GOOS: "darwin", GOARCH: "arm64", OptLevel: optlevel.Os})
		progOs.EnableWriteBarrier(true)
		rtPkg := types.NewPackage(PkgRuntime, "runtime")
		uintptrT := types.Typ[types.Uintptr]
		unsafePtr := types.Typ[types.UnsafePointer]
		bytePtr := types.NewPointer(types.Typ[types.Byte])
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocU", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocTypedZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT), types.NewVar(0, rtPkg, "ptrBytes", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocBitmapZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT), types.NewVar(0, rtPkg, "ptrBytes", uintptrT), types.NewVar(0, rtPkg, "gcdata", bytePtr)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		progOs.SetRuntime(func() *types.Package { return rtPkg })

		pkgOs := progOs.NewPackage("oswb", "oswb")
		ptrInt := types.NewPointer(types.Typ[types.Int])
		pairType := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "p", ptrInt, false),
			types.NewField(0, nil, "n", types.Typ[types.Int], false),
		}, nil)
		bigType := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "ptrs", types.NewArray(ptrInt, 6), false),
			types.NewField(0, nil, "pad", types.Typ[types.Uint64], false),
		}, nil)
		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dstPtr", types.NewPointer(ptrInt)),
				types.NewVar(0, nil, "valPtr", ptrInt),
				types.NewVar(0, nil, "dstPair", types.NewPointer(pairType)),
				types.NewVar(0, nil, "valPair", pairType),
				types.NewVar(0, nil, "dstBig", types.NewPointer(bigType)),
				types.NewVar(0, nil, "valBig", bigType),
				types.NewVar(0, nil, "srcRaw", unsafePtr),
			), nil, false)
		fnOs := pkgOs.NewFunc("oswb.storeAll", sig, GoDecl)
		b := fnOs.MakeBody(1)
		b.Store(fnOs.Param(0), fnOs.Param(1))                                    // -> store_ptr
		b.Store(fnOs.Param(0), progOs.Nil(progOs.Pointer(progOs.Int())))         // -> store_ptr_const
		b.Store(fnOs.Param(0), fnOs.Param(1)).SetOrdering(OrderingSeqConsistent) // -> store_ptr_atomic
		b.Store(fnOs.Param(0), progOs.Nil(progOs.Pointer(progOs.Int()))).SetOrdering(OrderingUnordered)
		b.Store(fnOs.Param(0), fnOs.Param(1)).SetOrdering(OrderingNotAtomic).SetVolatile(true)
		fresh := b.AllocU(progOs.Type(pairType, GoDecl))
		b.Store(b.FieldAddr(fresh, 0), fnOs.Param(1)) // -> store_ptr_fresh
		freshAtom := b.AllocU(progOs.Type(pairType, GoDecl))
		b.Store(b.FieldAddr(freshAtom, 0), fnOs.Param(1)).SetOrdering(OrderingSeqConsistent) // -> store_ptr_atomic
		b.Store(fnOs.Param(2), fnOs.Param(3))                                                // small struct -> scalar + store_ptr
		b.Store(fnOs.Param(4), fnOs.Param(5))                                                // >4 ptr struct -> store_struct_bitmap
		b.aggregateInit(fnOs.Param(2).impl, progOs.rawType(pairType),
			b.impl.CreateExtractValue(fnOs.Param(3).impl, 0, ""),
			b.impl.CreateExtractValue(fnOs.Param(3).impl, 1, ""))
		b.emitBulkWithWriteBarrier(fnOs.Param(0).impl, fnOs.Param(6).impl, progOs.IntVal(16, progOs.Uintptr()).impl, func(wb Builder) {})
		// Unaligned packed struct -> fallback llgo_hgc_store_struct.
		packedTy := progOs.ctx.StructType([]llvm.Type{progOs.tyInt8(), progOs.tyVoidPtr(), progOs.tyVoidPtr(), progOs.tyVoidPtr(), progOs.tyVoidPtr(), progOs.tyVoidPtr()}, true)
		packedVal := llvm.Undef(packedTy)
		packedVal = b.impl.CreateInsertValue(packedVal, fnOs.Param(1).impl, 1, "")
		b.emitStoreOutOfLine(fnOs.Param(6).impl, packedVal, 0, false)
		b.Return()
		b.EndBuild()

		if err := llvm.VerifyModule(pkgOs.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid -Os LLVM IR: %v", err)
		}
		irOs := pkgOs.Module().String()
		if strings.Contains(irOs, "@hgc_tls_state") || strings.Contains(irOs, "@hgc_wb_enabled") {
			t.Fatalf("expected zero inline TLS/wb_enabled code under -Os:\n%s", irOs)
		}
		for _, want := range []string{
			"call preserve_mostcc void @llgo_hgc_store_ptr(",
			"call preserve_mostcc void @llgo_hgc_store_ptr_const(",
			"call preserve_mostcc void @llgo_hgc_store_ptr_fresh(",
			"call preserve_mostcc void @llgo_hgc_store_ptr_atomic(",
			"call preserve_mostcc void @llgo_hgc_store_struct_bitmap(",
			"call preserve_mostcc void @llgo_hgc_store_struct(",
			"call preserve_mostcc void @llgo_hgc_store_memmove(",
		} {
			if !strings.Contains(irOs, want) {
				t.Fatalf("expected %q in -Os IR:\n%s", want, irOs)
			}
		}
		if got := strings.Count(irOs, "call preserve_mostcc void @llgo_hgc_store_ptr_atomic("); got != 3 {
			t.Fatalf("expected 3 upgraded @llgo_hgc_store_ptr_atomic calls, got %d:\n%s", got, irOs)
		}

		// 2. Under -O2, package init and init#1 use out-of-line helpers while
		//    methods (*.init) and init closures (init#1$1) stay inline.
		progO2 := NewProgram(&Target{GOOS: "linux", GOARCH: "amd64", OptLevel: optlevel.O2})
		progO2.EnableWriteBarrier(true)
		pkgO2 := progO2.NewPackage("example.com/p", "example.com/p")
		ptrSig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dst", types.NewPointer(ptrInt)),
				types.NewVar(0, nil, "val", ptrInt),
			), nil, false)
		for _, tc := range []struct {
			name    string
			wantOOL bool
		}{
			{"example.com/p.init", true},
			{"example.com/p.init#1", true},
			{"example.com/p.(*T).init", false},
			{"example.com/p.init#1$1", false},
		} {
			fn := pkgO2.NewFunc(tc.name, ptrSig, GoDecl)
			fb := fn.MakeBody(1)
			fb.Store(fn.Param(0), fn.Param(1))
			fb.Return()
			fb.EndBuild()
			fnIR := fn.impl.String()
			gotOOL := strings.Contains(fnIR, "@llgo_hgc_store_ptr(")
			if gotOOL != tc.wantOOL {
				t.Fatalf("%s under -O2: out-of-line=%v, want %v:\n%s", tc.name, gotOOL, tc.wantOOL, fnIR)
			}
		}
		if err := llvm.VerifyModule(pkgO2.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid -O2 init LLVM IR: %v", err)
		}
	})

	t.Run("preserve_most_target_gating", func(t *testing.T) {
		ptrInt := types.NewPointer(types.Typ[types.Int])
		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dst", types.NewPointer(ptrInt)),
				types.NewVar(0, nil, "val", ptrInt),
			), nil, false)
		for _, tc := range []struct {
			goos   string
			goarch string
			wantPM bool
		}{
			{"darwin", "arm64", true},
			{"linux", "amd64", true},
			{"linux", "arm64", true},
			{"darwin", "amd64", false},
			{"linux", "386", false},
			{"linux", "arm", false},
			{"windows", "amd64", false},
		} {
			prog := NewProgram(&Target{GOOS: tc.goos, GOARCH: tc.goarch, OptLevel: optlevel.Os})
			prog.EnableWriteBarrier(true)
			if got := prog.wbUsesPreserveMost(); got != tc.wantPM {
				t.Fatalf("%s/%s: wbUsesPreserveMost() = %v, want %v", tc.goos, tc.goarch, got, tc.wantPM)
			}
			pkg := prog.NewPackage("pm_"+tc.goos+"_"+tc.goarch, "pm")
			fn := pkg.NewFunc("store", sig, GoDecl)
			b := fn.MakeBody(1)
			b.Store(fn.Param(0), fn.Param(1))
			b.Return()
			b.EndBuild()
			if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
				t.Fatalf("%s/%s invalid IR: %v", tc.goos, tc.goarch, err)
			}
			ir := pkg.Module().String()
			gotPM := strings.Contains(ir, "preserve_mostcc")
			if gotPM != tc.wantPM {
				t.Fatalf("%s/%s: IR preserve_mostcc = %v, want %v:\n%s", tc.goos, tc.goarch, gotPM, tc.wantPM, ir)
			}
		}
	})

	t.Run("stage22_and_track1_edge_paths", func(t *testing.T) {
		// Nil-target wbUsesPreserveMost and empty-pkgPath isPackageInitFunc.
		if (&aProgram{}).wbUsesPreserveMost() {
			t.Fatal("nil-target wbUsesPreserveMost() = true, want false")
		}
		if !isPackageInitFunc("", "pkg.init") || !isPackageInitFunc("", "init#2") || isPackageInitFunc("p", "other.init") {
			t.Fatal("isPackageInitFunc edge cases failed")
		}

		prog := NewProgram(&Target{GOOS: "darwin", GOARCH: "arm64", OptLevel: optlevel.O2})
		defer prog.Dispose()
		prog.EnableWriteBarrier(true)
		rtPkg := types.NewPackage(PkgRuntime, "runtime")
		uintptrT := types.Typ[types.Uintptr]
		unsafePtr := types.Typ[types.UnsafePointer]
		rtPkg.Scope().Insert(types.NewFunc(token.NoPos, rtPkg, "AllocZ", types.NewSignatureType(nil, nil, nil,
			types.NewTuple(types.NewVar(0, rtPkg, "size", uintptrT)),
			types.NewTuple(types.NewVar(0, rtPkg, "", unsafePtr)), false)))
		prog.SetRuntime(func() *types.Package { return rtPkg })

		pkg := prog.NewPackage("edge22", "edge22")
		ptrInt := types.NewPointer(types.Typ[types.Int])
		pairPtr := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "a", ptrInt, false),
			types.NewField(0, nil, "b", ptrInt, false),
		}, nil)
		sig := types.NewSignatureType(nil, nil, nil,
			types.NewTuple(
				types.NewVar(0, nil, "dst", types.NewPointer(ptrInt)),
				types.NewVar(0, nil, "val", ptrInt),
				types.NewVar(0, nil, "fnPtr", unsafePtr),
				types.NewVar(0, nil, "raw", unsafePtr),
			), nil, false)
		fn := pkg.NewFunc("edge22.fn", sig, GoDecl)
		b := fn.MakeBody(2)

		// isZeroedHybridAllocCall edge cases: nil, indirect call, 0-arg AllocZ, non-alloc call.
		if isZeroedHybridAllocCall(llvm.Value{}) {
			t.Fatal("isZeroedHybridAllocCall(nil) = true")
		}
		voidFnTy := llvm.FunctionType(prog.tyVoidPtr(), nil, false)
		indCall := b.impl.CreateCall(voidFnTy, fn.Param(2).impl, nil, "")
		if isZeroedHybridAllocCall(indCall) || isBenignFreshAllocCall(indCall, fn.Param(0).impl) {
			t.Fatal("indirect call should not match alloc or benign helper")
		}
		if _, ok := isOutOfLineWBStoreCall(indCall); ok {
			t.Fatal("indirect call should not match OOL WB store")
		}
		otherFn := llvm.AddFunction(pkg.Module(), "custom_helper", voidFnTy)
		otherCall := b.impl.CreateCall(voidFnTy, otherFn, nil, "")
		if isZeroedHybridAllocCall(otherCall) {
			t.Fatal("ordinary call should not match alloc")
		}
		if _, ok := isOutOfLineWBStoreCall(otherCall); ok {
			t.Fatal("ordinary call should not match OOL WB store")
		}
		zeroArgAllocFn := llvm.AddFunction(pkg.Module(), "github.com/xgo-dev/llgo/runtime/internal/runtime.AllocU", voidFnTy)
		zeroArgCall := b.impl.CreateCall(voidFnTy, zeroArgAllocFn, nil, "")
		if isZeroedHybridAllocCall(zeroArgCall) {
			t.Fatal("0-arg AllocU should not match")
		}

		// isNonHeapConst edge cases: ConstGEP of global, >64-elem ConstArray, ConstStruct with bad ConstExpr, ConstantDataArray.
		gVar := llvm.AddGlobal(pkg.Module(), llvm.ArrayType(prog.tyInt8(), 4), "edge22.staticbuf")
		gVar.SetInitializer(llvm.ConstNull(llvm.ArrayType(prog.tyInt8(), 4)))
		cgep := llvm.ConstGEP(llvm.ArrayType(prog.tyInt8(), 4), gVar, []llvm.Value{
			llvm.ConstInt(prog.tyInt32(), 0, false),
			llvm.ConstInt(prog.tyInt32(), 1, false),
		})
		if !isNonHeapConst(cgep) {
			t.Fatal("ConstGEP of global should be non-heap const")
		}
		badExpr := llvm.ConstIntToPtr(llvm.ConstInt(prog.tyInt64(), 0x1000, false), prog.tyVoidPtr())
		if isNonHeapConst(badExpr) {
			t.Fatal("ConstIntToPtr should not be non-heap const")
		}
		badStruct := llvm.ConstStruct([]llvm.Value{badExpr}, false)
		if isNonHeapConst(badStruct) {
			t.Fatal("ConstStruct with ConstIntToPtr should not be non-heap const")
		}
		bigElems := make([]llvm.Value, 65)
		bigElems[0] = gVar
		for i := 1; i < len(bigElems); i++ {
			bigElems[i] = llvm.ConstNull(prog.tyVoidPtr())
		}
		if isNonHeapConst(llvm.ConstArray(prog.tyVoidPtr(), bigElems)) {
			t.Fatal(">64-element ConstArray should return false")
		}
		if !isNonHeapConst(prog.ctx.ConstString("abc", false)) {
			t.Fatal("ConstantDataArray string should be non-heap const")
		}

		// isFreshZeroedAlloc edge cases: nil, cross-block alloc, benign llvm.expect, intervening heap-ptr store, default opcode (Fence).
		if isFreshZeroedAlloc(llvm.Value{}, fn.Block(0).first) {
			t.Fatal("nil dst should not be fresh zeroed alloc")
		}
		fresh0 := b.Alloc(prog.Type(pairPtr, GoDecl), true)
		_ = b.impl.CreateIntrinsic(prog.Bool().ll, llvm.LookupIntrinsicID("llvm.expect"), []llvm.Value{
			prog.BoolVal(true).impl, prog.BoolVal(true).impl,
		}, "")
		if !isFreshZeroedAlloc(fresh0.impl, b.impl.GetInsertBlock()) {
			t.Fatal("fresh alloc with benign llvm.expect should remain fresh")
		}
		// Heap pointer store into fresh0 invalidates freshZeroedAlloc.
		b.impl.CreateStore(fn.Param(1).impl, fresh0.impl)
		if isFreshZeroedAlloc(fresh0.impl, b.impl.GetInsertBlock()) {
			t.Fatal("heap-ptr store into fresh alloc must invalidate freshZeroedAlloc")
		}
		longInit := b.Alloc(prog.Type(pairPtr, GoDecl), true)
		for i := 0; i <= freshAllocScanLimit; i++ {
			llvm.CreateLoad(b.impl, prog.tyVoidPtr(), longInit.impl)
		}
		if isFreshZeroedAlloc(longInit.impl, b.impl.GetInsertBlock()) {
			t.Fatal("long initializer exceeded the fresh allocation proof budget")
		}
		// Default opcode (AtomicRMW) invalidates freshZeroedAlloc.
		fresh1 := b.Alloc(prog.Type(pairPtr, GoDecl), true)
		b.impl.CreateAtomicRMW(llvm.AtomicRMWBinOpAdd, fn.Param(3).impl, llvm.ConstInt(prog.tyInt64(), 1, false), llvm.AtomicOrderingSequentiallyConsistent, false)
		if isFreshZeroedAlloc(fresh1.impl, b.impl.GetInsertBlock()) {
			t.Fatal("atomicrmw after fresh alloc must invalidate freshZeroedAlloc")
		}
		b.Jump(fn.Block(1))
		b.SetBlock(fn.Block(1))
		// Cross-block fresh alloc must return false.
		if isFreshZeroedAlloc(fresh0.impl, b.impl.GetInsertBlock()) {
			t.Fatal("cross-block alloc must not be considered fresh")
		}

		// collectPointerFieldPaths, gepForPath, collectOutOfLineFieldLeaves, llvmTypePointerBitmap/AllocBitmap edges.
		var paths []wbPtrFieldPath
		if !collectPointerFieldPaths(llvm.Type{}, nil, 8, &paths) || !collectPointerFieldPaths(prog.tyInt64(), nil, 8, &paths) {
			t.Fatal("collectPointerFieldPaths nil/scalar failed")
		}
		arr2Ptr := llvm.ArrayType(prog.tyVoidPtr(), 2)
		if !collectPointerFieldPaths(arr2Ptr, nil, 8, &paths) || len(paths) != 2 {
			t.Fatalf("collectPointerFieldPaths([2]ptr) len=%d, want 2", len(paths))
		}
		if b.gepForPath(prog.tyVoidPtr(), fn.Param(0).impl, nil) != fn.Param(0).impl {
			t.Fatal("gepForPath empty indices should return dst")
		}
		var oolPtrs, oolNonPtrs []wbPtrFieldPath
		if !collectOutOfLineFieldLeaves(llvm.Type{}, nil, 4, 4, &oolPtrs, &oolNonPtrs) {
			t.Fatal("collectOutOfLineFieldLeaves(nil) failed")
		}
		if !collectOutOfLineFieldLeaves(arr2Ptr, nil, 4, 4, &oolPtrs, &oolNonPtrs) || len(oolPtrs) != 2 {
			t.Fatalf("collectOutOfLineFieldLeaves([2]ptr) ptrs=%d, want 2", len(oolPtrs))
		}
		manyNonPtrs := prog.ctx.StructType([]llvm.Type{
			prog.tyInt64(), prog.tyInt64(), prog.tyInt64(), prog.tyInt64(),
			prog.tyInt64(), prog.tyInt64(), prog.tyInt64(), prog.tyInt64(),
			prog.tyInt64(), prog.tyVoidPtr(),
		}, false)
		oolPtrs, oolNonPtrs = nil, nil
		if collectOutOfLineFieldLeaves(manyNonPtrs, nil, 4, 4, &oolPtrs, &oolNonPtrs) {
			t.Fatal("too many non-pointer fields should exceed limit")
		}
		if _, _, ok := prog.llvmTypePointerBitmap(prog.ctx.StructType(nil, false)); ok {
			t.Fatal("zero-size struct should not return pointer bitmap")
		}
		withEmptyArr := prog.ctx.StructType([]llvm.Type{prog.tyVoidPtr(), llvm.ArrayType(prog.tyVoidPtr(), 0)}, false)
		if pb, _, ok := prog.llvmTypePointerBitmap(withEmptyArr); !ok || pb != 8 {
			t.Fatalf("llvmTypePointerBitmap({ptr,[0]ptr}) = (%d,%v), want (8,true)", pb, ok)
		}
		unalignedElem := prog.ctx.StructType([]llvm.Type{prog.tyInt8(), prog.tyVoidPtr()}, true)
		unalignedArr := llvm.ArrayType(unalignedElem, 2)
		if _, _, ok := prog.llvmTypePointerBitmap(unalignedArr); ok {
			t.Fatal("unaligned pointer array should not return pointer bitmap")
		}
		if pb, mask, dense := prog.llvmTypeAllocBitmap(unalignedArr, 1); pb != prog.td.TypeAllocSize(unalignedArr) || mask != nil || !dense {
			t.Fatalf("llvmTypeAllocBitmap(unaligned) = (%d,%v,%v), want fallback dense", pb, mask, dense)
		}

		// emitWBPtrSlot(freshZero=true, nil), emitStorePtrOutOfLine(freshZero=true, nil),
		// emitStoreOutOfLine(zero-size), emitWBValue(freshZero=true, {ptr, nil}),
		// and emitWBValue(>8 ptr unaligned packed struct -> llgo_hgc_wb_struct fallback).
		b.emitWBPtrSlot(fn.Param(0).impl, llvm.ConstNull(prog.tyVoidPtr()), false, true)
		b.emitStorePtrOutOfLine(fn.Param(0).impl, llvm.ConstNull(prog.tyVoidPtr()), true)
		b.emitStoreOutOfLine(fn.Param(3).impl, llvm.ConstNull(llvm.ArrayType(prog.tyVoidPtr(), 0)), 0, false)
		halfNilPair := llvm.ConstNull(prog.rawType(pairPtr).ll)
		halfNilPair = b.impl.CreateInsertValue(halfNilPair, fn.Param(1).impl, 0, "")
		b.emitWBValue(fn.Param(3).impl, halfNilPair, 0, false, true)
		wideUnalignedElems := []llvm.Type{prog.tyInt8()}
		for i := 0; i < 9; i++ {
			wideUnalignedElems = append(wideUnalignedElems, prog.tyVoidPtr())
		}
		wideUnalignedTy := prog.ctx.StructType(wideUnalignedElems, true)
		wideUnalignedVal := b.impl.CreateInsertValue(llvm.Undef(wideUnalignedTy), fn.Param(1).impl, 1, "")
		b.emitWBValue(fn.Param(3).impl, wideUnalignedVal, 0, false, false)

		b.Return()
		b.EndBuild()

		if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("invalid edge22 IR: %v", err)
		}
		if ir := pkg.Module().String(); !strings.Contains(ir, "@llgo_hgc_wb_struct(") {
			t.Fatalf("expected fallback @llgo_hgc_wb_struct in IR:\n%s", ir)
		}
	})
}
