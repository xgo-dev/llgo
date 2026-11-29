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
	"go/types"
	"strings"
	"testing"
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

	t.Run("gcPtrBytes_includes_two_word_closure", func(t *testing.T) {
		prog := NewProgram(nil)
		word := uint64(prog.GoWordSize())
		fnSig := types.NewSignatureType(nil, nil, nil, nil, nil, false)
		st := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "fn", fnSig, false),
			types.NewField(0, nil, "tag", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "pad", types.NewArray(types.Typ[types.Byte], 64), false),
		}, nil)
		if got, want := prog.gcPtrBytes(st), 2*word; got != want {
			t.Fatalf("gcPtrBytes(struct{fn func(); tag uint64; pad [64]byte}) = %d, want %d", got, want)
		}
		noPtr := types.NewStruct([]*types.Var{
			types.NewField(0, nil, "a", types.Typ[types.Uint64], false),
			types.NewField(0, nil, "b", types.Typ[types.Float64], false),
		}, nil)
		if got := prog.gcPtrBytes(noPtr); got != 0 {
			t.Fatalf("gcPtrBytes(scalar struct) = %d, want 0", got)
		}
	})

	t.Run("noptr_globals_segregated_under_hybridgc", func(t *testing.T) {
		prog := NewProgram(&Target{GOOS: "darwin", GOARCH: "arm64"})
		prog.EnableWriteBarrier(true)
		pkg := prog.NewPackage("noptrtest", "noptrtest")

		zeroBuf := pkg.NewVar("noptrtest.zeroBuf", types.NewPointer(types.NewArray(types.Typ[types.Byte], 1024)), GoDecl)
		zeroBuf.InitNil()
		if got := zeroBuf.impl.Section(); got != darwinHGCNoPtrBSSSection {
			t.Fatalf("zero pointer-free global section = %q, want %q", got, darwinHGCNoPtrBSSSection)
		}

		ptrGlobal := pkg.NewVar("noptrtest.ptrGlobal", types.NewPointer(types.NewPointer(types.Typ[types.Int])), GoDecl)
		ptrGlobal.InitNil()
		if got := ptrGlobal.impl.Section(); got != "" {
			t.Fatalf("pointer-bearing global section = %q, want default empty", got)
		}
	})
}
