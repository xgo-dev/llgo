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
	"github.com/xgo-dev/llvm"
)

func TestWriteBarrierLowering(t *testing.T) {
	t.Run("enabled_heap_and_global_stores", func(t *testing.T) {
		prog := NewProgram(nil)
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

		ir := pkg.Module().String()
		if !strings.Contains(ir, "@hgc_tls_state = external thread_local global { i32, i32 }, align 4") {
			t.Fatalf("expected thread_local @hgc_tls_state in IR:\n%s", ir)
		}
		if !strings.Contains(ir, "@hgc_wb_enabled") {
			t.Fatalf("expected @hgc_wb_enabled in IR:\n%s", ir)
		}
		if got := strings.Count(ir, "call void @llgo_hgc_wb_ptr("); got != 2 {
			t.Fatalf("expected 2 @llgo_hgc_wb_ptr calls (ptr + pair, skipping scalar & alloca), got %d:\n%s", got, ir)
		}
		if got := strings.Count(ir, "call void @llgo_hgc_wb_park()"); got != 2 {
			t.Fatalf("expected 2 @llgo_hgc_wb_park calls (one per protected write), got %d:\n%s", got, ir)
		}
		if got := strings.Count(ir, `call void asm sideeffect "", "~{memory}"()`); got != 6 {
			t.Fatalf("expected 6 compiler memory barriers (3 per protected write), got %d:\n%s", got, ir)
		}
		if strings.Contains(ir, "@llgo_hgc_wb_struct(") {
			t.Fatalf("unexpected struct spill barrier for flat pointer/pair stores:\n%s", ir)
		}

		// Verify strict bracket ordering on the first store:
		// crit_enter -> barrier -> @hgc_wb_enabled -> actual store -> barrier -> crit_restore -> @llgo_hgc_wb_park
		idxEnter := strings.Index(ir, "store volatile i32 %")
		idxWB := strings.Index(ir, "load atomic i32, ptr @hgc_wb_enabled")
		idxStore := strings.Index(ir, "store ptr %1, ptr %0")
		idxPark := strings.Index(ir, "call void @llgo_hgc_wb_park()")
		if !(idxEnter > 0 && idxEnter < idxWB && idxWB < idxStore && idxStore < idxPark) {
			t.Fatalf("write-barrier critical bracket out of order (enter=%d wb=%d store=%d park=%d):\n%s",
				idxEnter, idxWB, idxStore, idxPark, ir)
		}
	})

	t.Run("atomic_xchg_and_cmpxchg_protected", func(t *testing.T) {
		prog := NewProgram(nil)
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

		ir := pkg.Module().String()
		if got := strings.Count(ir, "call void @llgo_hgc_wb_ptr("); got != 2 {
			t.Fatalf("expected 2 atomic @llgo_hgc_wb_ptr calls, got %d:\n%s", got, ir)
		}
		if got := strings.Count(ir, "call void @llgo_hgc_wb_park()"); got != 2 {
			t.Fatalf("expected 2 @llgo_hgc_wb_park calls for xchg+cmpxchg, got %d:\n%s", got, ir)
		}
		idxWB := strings.Index(ir, "load atomic i32, ptr @hgc_wb_enabled")
		idxXchg := strings.Index(ir, "atomicrmw xchg")
		idxPark1 := strings.Index(ir, "call void @llgo_hgc_wb_park()")
		idxCas := strings.Index(ir, "cmpxchg ptr")
		idxPark2 := strings.LastIndex(ir, "call void @llgo_hgc_wb_park()")
		if !(idxWB > 0 && idxWB < idxXchg && idxXchg < idxPark1 && idxPark1 < idxCas && idxCas < idxPark2) {
			t.Fatalf("atomic write-barrier bracket out of order:\n%s", ir)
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
		prog := NewProgram(nil)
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
		// Nested struct store -> spills to temp + llgo_hgc_wb_struct.
		b.Store(fn.Param(2), fn.Param(3))
		// Aggregate init path -> emitAggregateInitWithWriteBarrier.
		b.aggregateInit(fn.Param(2).impl, prog.rawType(nested),
			b.impl.CreateExtractValue(fn.Param(3).impl, 0, ""),
			b.impl.CreateExtractValue(fn.Param(3).impl, 1, ""))
		// Bulk barrier path -> emitBulkWithWriteBarrier.
		b.emitBulkWithWriteBarrier(fn.Param(0).impl, fn.Param(4).impl, prog.IntVal(16, prog.Uintptr()).impl, func(wb Builder) {
			wb.memmove(fn.Param(0), fn.Param(4), prog.IntVal(16, prog.Uintptr()), prog.BoolVal(false))
		})
		b.Return()
		// Insert before existing terminator -> exercises !canSplit (emitWriteBarrierNoSplit).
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

		ir := pkg.Module().String()
		for _, want := range []string{
			"call void @llgo_hgc_wb_crit_enter()",
			"call void @llgo_hgc_wb_crit_exit()",
			"call void @llgo_hgc_wb_ptr_checked(",
			"call void @llgo_hgc_wb_struct(",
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
			{"linux", elfHGCNoPtrBSSSection, elfHGCNoPtrDataSection},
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
		b.emitAtomicPtrWithWriteBarrier(fieldGEP.impl, prog.rawType(ptrInt), fn.Param(9).impl, func(wb Builder) {})
		// emitWBValue with sizeBytes == 0 on nested struct and zero-size aggregate.
		b.emitWBValue(fn.Param(7).impl, fn.Param(8).impl, 0, false)
		emptyArrTy := llvm.ArrayType(prog.tyVoidPtr(), 0)
		b.emitWBValue(fn.Param(7).impl, llvm.ConstNull(emptyArrTy), 0, false)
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
		bo.emitAggregateInitWithWriteBarrier(fnOff.Param(0).impl, progOff.rawType(mixed), nil, func(wb Builder) {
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
}
