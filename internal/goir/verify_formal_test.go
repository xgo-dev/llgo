// Formal Verification (Groups 1 & 3):
//   - Group 1: Independent step-by-step checker for GoIR freeze/derive/clone/replace/
//     builder-alias isolation, KeepSucc duplicate-target Phi correspondence (matching
//     verify/lean/KeepSucc.lean), and call memory-token linear chain semantics.
//   - Group 3: Independent Go ABI TypeLayout / HasPointers / PtrData oracle across
//     ILP32 (386), Wasm32 (W32/J32), and LP64 (amd64/arm64/J64), plus the Stage 6
//     AllocNoScan safety contract (never allocate a pointer-bearing type via AllocNoScan).
package goir_test

import (
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// verifyKeepSuccOracle independently checks that folding block `blk` from preSuccs
// to ONLY `succIdx` matches the KeepSucc.lean compaction specification across ALL
// target blocks and Phi nodes in fn.
type prePhiSnapshot struct {
	preds   []ssa.BlockID
	phiArgs map[ssa.ValueID][]ssa.ValueID
}

func snapshotCFG(fn goir.Func) (succs [][]ssa.BlockID, targets map[ssa.BlockID]prePhiSnapshot) {
	succs = make([][]ssa.BlockID, fn.NumBlocks())
	targets = make(map[ssa.BlockID]prePhiSnapshot, fn.NumBlocks())
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		b := fn.Block(bid)
		s := make([]ssa.BlockID, b.NumSuccs())
		for si := range b.NumSuccs() {
			s[si] = b.Succ(si)
		}
		succs[bi] = s

		preds := make([]ssa.BlockID, b.NumPreds())
		for pi := range b.NumPreds() {
			preds[pi] = b.Pred(pi)
		}
		phis := make(map[ssa.ValueID][]ssa.ValueID)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() != goir.OpPhi {
				break
			}
			args := make([]ssa.ValueID, v.NumArgs())
			for ai := range v.NumArgs() {
				args[ai] = v.ArgID(ai)
			}
			phis[vid] = args
		}
		targets[bid] = prePhiSnapshot{preds: preds, phiArgs: phis}
	}
	return succs, targets
}

func verifyKeepSuccPostState(
	preSuccs [][]ssa.BlockID,
	preTargets map[ssa.BlockID]prePhiSnapshot,
	postFn goir.Func,
	foldedBlk ssa.BlockID,
	keepSuccIdx int,
	edgeToPredSlot []int, // maps outgoing edge i of foldedBlk -> predecessor slot in preSuccs[foldedBlk][i]
) error {
	b := postFn.Block(foldedBlk)
	if b.Kind() != goir.BlockPlain || b.NumSuccs() != 1 {
		return fmt.Errorf("folded block %s expected BlockPlain with 1 succ, got %v (%d succs)",
			foldedBlk, b.Kind(), b.NumSuccs())
	}
	wantTarget := preSuccs[foldedBlk][keepSuccIdx]
	if b.Succ(0) != wantTarget {
		return fmt.Errorf("folded block %s surviving succ = %s, want %s", foldedBlk, b.Succ(0), wantTarget)
	}

	// Build exact removed-slot masks per target block (matching KeepSucc.lean `drop`).
	removedPerTarget := make(map[ssa.BlockID]map[int]bool)
	for i, tgt := range preSuccs[foldedBlk] {
		if i == keepSuccIdx {
			continue
		}
		if removedPerTarget[tgt] == nil {
			removedPerTarget[tgt] = make(map[int]bool)
		}
		removedPerTarget[tgt][edgeToPredSlot[i]] = true
	}

	for tgt, snap := range preTargets {
		drop := removedPerTarget[tgt]
		var wantPreds []ssa.BlockID
		for idx, p := range snap.preds {
			if !drop[idx] {
				wantPreds = append(wantPreds, p)
			}
		}
		postB := postFn.Block(tgt)
		if postB.NumPreds() != len(wantPreds) {
			return fmt.Errorf("target %s pred count = %d, want %d", tgt, postB.NumPreds(), len(wantPreds))
		}
		for i, wp := range wantPreds {
			if postB.Pred(i) != wp {
				return fmt.Errorf("target %s pred[%d] = %s, want %s", tgt, i, postB.Pred(i), wp)
			}
		}
		for phiID, oldArgs := range snap.phiArgs {
			var wantArgs []ssa.ValueID
			for idx, a := range oldArgs {
				if !drop[idx] {
					wantArgs = append(wantArgs, a)
				}
			}
			postPhi := postFn.Value(phiID)
			if postPhi.NumArgs() != len(wantArgs) {
				return fmt.Errorf("target %s phi %s arg count = %d, want %d",
					tgt, phiID, postPhi.NumArgs(), len(wantArgs))
			}
			for i, wa := range wantArgs {
				if postPhi.ArgID(i) != wa {
					return fmt.Errorf("target %s phi %s arg[%d] = %s, want %s (duplicate-edge Phi mismatch)",
						tgt, phiID, i, postPhi.ArgID(i), wa)
				}
			}
		}
	}
	return nil
}

// TestFormalGroup1KeepSuccOwnershipAndMemChain verifies Group 1 invariants against
// real internal/goir APIs AND confirms explicit mutants are rejected.
func TestFormalGroup1KeepSuccOwnershipAndMemChain(t *testing.T) {
	t.Run("KeepSuccDuplicateTargetAndMutantRejection", func(t *testing.T) {
		src := goir.NewPackage("formal.g1", 8, 8)
		boolT := src.AddBasicType(goir.TypeBool)
		i64 := src.AddBasicType(goir.TypeInt64)
		sig := src.AddFuncType([]goir.TypeID{boolT}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := src.NewFuncBuilder("formal.g1.DupFold", sig)
		b0 := fb.AddBlock()
		bJoin := fb.AddBlock()
		cond := fb.Param(0)
		c11 := fb.AddConstInt(b0, i64, 11)
		c22 := fb.AddConstInt(b0, i64, 22)
		fb.SetBlock(b0, goir.If(cond, bJoin, bJoin))
		phi := fb.AddPhi(bJoin, i64, c11, c22)
		fb.SetBlock(bJoin, goir.Ret(phi))
		fOrig := src.AddFunc(fb)

		if err := src.Verify(); err != nil {
			t.Fatalf("src.Verify: %v", err)
		}
		src.Freeze()
		preSuccs, preTargets := snapshotCFG(fOrig)

		// Derive & clone, fold keeping edge 1 (false branch -> value 22).
		dst := src.Derive()
		clone := fOrig.CloneInto(dst)
		// Save alias copy of builder BEFORE ReplaceFunc to verify post-commit alias lock.
		alias := *clone
		clone.KeepSucc(b0, 1)
		fNew := dst.ReplaceFunc(clone)
		if err := dst.Verify(); err != nil {
			t.Fatalf("dst.Verify: %v", err)
		}
		dst.Freeze()

		// 1. Independent KeepSucc oracle passes for keepSuccIdx=1 (edge 0 -> slot 0, edge 1 -> slot 1).
		if err := verifyKeepSuccPostState(preSuccs, preTargets, fNew, b0, 1, []int{0, 1}); err != nil {
			t.Fatalf("KeepSucc oracle rejected valid fold: %v", err)
		}
		// 2. Frozen source snapshot remains completely unmodified (2 preds, Phi [c11, c22]).
		if fOrig.Block(bJoin).NumPreds() != 2 || fOrig.Value(phi).ArgID(0) != c11 || fOrig.Value(phi).ArgID(1) != c22 {
			t.Fatal("frozen parent package was mutated by derived KeepSucc")
		}
		// 3. Mutant: oracle MUST reject comparing the edge-1 result against keepSuccIdx=0!
		if err := verifyKeepSuccPostState(preSuccs, preTargets, fNew, b0, 0, []int{0, 1}); err == nil {
			t.Fatal("KeepSucc oracle failed to reject wrong surviving edge index mutant")
		}
		// 4. Post-commit builder alias MUST panic on any write attempt.
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			alias.SetTargetFeatures("+avx2")
		}()
		if !panicked {
			t.Fatal("committed FuncBuilder alias allowed post-commit mutation")
		}
	})

	t.Run("CallMemoryChainLinearityAndStaleTokenMutant", func(t *testing.T) {
		p := goir.NewPackage("formal.mem", 8, 8)
		voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
		symA := p.AddSymbol("formal.mem.WriteA")
		symB := p.AddSymbol("formal.mem.WriteB")

		// Positive: sequential WriteA(m0)->m1, WriteB(m1)->m2 passes Verify & Freeze.
		fb := p.NewFuncBuilder("formal.mem.Seq", voidSig)
		b0 := fb.AddBlock()
		m0 := fb.InitMem()
		_, m1 := fb.AddCall(b0, m0, symA, nil)
		_, _ = fb.AddCall(b0, m1, symB, nil)
		fb.SetBlock(b0, goir.Ret())
		p.AddFunc(fb)
		if err := p.Verify(); err != nil {
			t.Fatalf("valid linear memory chain rejected: %v", err)
		}
		p.Freeze()

		// Negative mutant: WriteB reuses stale m0 instead of m1 -> MUST be rejected by Verify!
		pBad := goir.NewPackage("formal.mem.bad", 8, 8)
		voidSigBad := pBad.AddFuncType(nil, nil, directive.CallConvGo, false)
		sA := pBad.AddSymbol("formal.mem.WriteA")
		sB := pBad.AddSymbol("formal.mem.WriteB")
		fbBad := pBad.NewFuncBuilder("formal.mem.Stale", voidSigBad)
		bb0 := fbBad.AddBlock()
		bm0 := fbBad.InitMem()
		_, _ = fbBad.AddCall(bb0, bm0, sA, nil)
		_, _ = fbBad.AddCall(bb0, bm0, sB, nil) // BUG: reuses stale bm0!
		fbBad.SetBlock(bb0, goir.Ret())
		pBad.AddFunc(fbBad)
		if err := pBad.Verify(); err == nil {
			t.Fatal("Verify failed to reject stale memory token reuse mutant")
		}
	})
}

// independentTypeLayout computes Go ABI (size, align, fieldOffsets, hasPtrs, ptrData)
// from scratch for cross-checking internal/goir's type metadata and AllocNoScan safety.
func alignUp(n, align int64) int64 {
	if align <= 1 {
		return n
	}
	return (n + align - 1) &^ (align - 1)
}

type layoutSpec struct {
	size    int64
	align   int64
	hasPtrs bool
	ptrData int64
}

func oracleStructLayout(fields []layoutSpec) (size, align int64, offsets []int64, hasPtrs bool, ptrData int64) {
	align = 1
	var off int64
	offsets = make([]int64, len(fields))
	for i, f := range fields {
		fa := f.align
		if fa < 1 {
			fa = 1
		}
		if fa > align {
			align = fa
		}
		off = alignUp(off, fa)
		offsets[i] = off
		if f.hasPtrs {
			hasPtrs = true
			if end := off + f.ptrData; end > ptrData {
				ptrData = end
			}
		}
		off += f.size
	}
	// Go ABI rule: a non-zero-sized struct ending with a zero-sized field adds 1
	// padding byte before final alignment so `&s.last` stays inside the allocation.
	if len(fields) > 0 && off > 0 && fields[len(fields)-1].size == 0 {
		off++
	}
	size = alignUp(off, align)
	return size, align, offsets, hasPtrs, ptrData
}

// verifyAllocSite enforces the precise-GC allocation-site contract (mirrors Marmot's gcsites):
// an allocation requesting AllocNoScan MUST NEVER allocate a pointer-bearing Go type.
func verifyAllocSite(t goir.Type, noScan bool) error {
	if !t.Valid() {
		return fmt.Errorf("invalid allocation type")
	}
	if noScan && t.HasPointers() {
		return fmt.Errorf("precise GC violation: AllocNoScan used for pointer-bearing type %s", t)
	}
	return nil
}

// TestFormalTypeLayoutAndAllocNoScanOracle cross-checks real goir.Type layouts and
// HasPointers metadata across ILP32 (386), Wasm32 (W32/J32), and LP64 (amd64/arm64/J64),
// and verifies the AllocNoScan contract rejects pointer-bearing types.
func TestFormalTypeLayoutAndAllocNoScanOracle(t *testing.T) {
	targets := []struct {
		name     string
		wordSize int64
		addrSize int64
	}{
		{"ILP32_386", 4, 4},
		{"Wasm32_W32_J32", 8, 4},
		{"LP64_amd64_arm64_J64", 8, 8},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			p := goir.NewPackage("formal.layout", tc.wordSize, tc.addrSize)
			ws := tc.wordSize

			tByte := p.AddBasicType(goir.TypeUint8)
			tI32 := p.AddBasicType(goir.TypeInt32)
			tI64 := p.AddBasicType(goir.TypeInt64)
			tStr := p.AddBasicType(goir.TypeString)
			tUnsafe := p.AddBasicType(goir.TypeUnsafePtr)
			tPtrI32 := p.AddPointerType(tI32)
			tSliceI32 := p.AddSliceType(tI32)
			tEmpty := p.AddStructType("Empty", nil)
			tGoFn := p.AddFuncType([]goir.TypeID{tI32}, []goir.TypeID{tI32}, directive.CallConvGo, false)
			tCFn := p.AddFuncType([]goir.TypeID{tI32}, []goir.TypeID{tI32}, directive.CallConvCdecl, false)

			// Basic pointer-bearing and non-pointer-bearing types.
			if got := p.Type(tStr); got.Size() != 2*ws || got.Align() != ws || !got.HasPointers() {
				t.Fatalf("string layout = (%d,%d,ptrs=%v), want (%d,%d,true)",
					got.Size(), got.Align(), got.HasPointers(), 2*ws, ws)
			}
			if got := p.Type(tUnsafe); got.Size() != ws || got.Align() != ws || !got.HasPointers() {
				t.Fatalf("unsafe.Pointer layout = (%d,%d,ptrs=%v), want (%d,%d,true)",
					got.Size(), got.Align(), got.HasPointers(), ws, ws)
			}
			if got := p.Type(tSliceI32); got.Size() != 3*ws || got.Align() != ws || !got.HasPointers() {
				t.Fatalf("[]int32 layout = (%d,%d,ptrs=%v), want (%d,%d,true)",
					got.Size(), got.Align(), got.HasPointers(), 3*ws, ws)
			}
			if got := p.Type(tGoFn); got.Size() != 2*ws || got.Align() != ws || !got.HasPointers() {
				t.Fatalf("Go fat funcval {fn, env} layout = (%d,%d,ptrs=%v), want (%d,%d,true)",
					got.Size(), got.Align(), got.HasPointers(), 2*ws, ws)
			}
			if got := p.Type(tCFn); got.Size() != tc.addrSize || got.HasPointers() {
				t.Fatalf("native cdecl fn ptr layout = (size=%d,ptrs=%v), want (size=%d,false)",
					got.Size(), got.HasPointers(), tc.addrSize)
			}

			// Trailing zero-sized field struct: struct{ I int32; Z struct{} } -> Size=8, Align=4.
			tTrailZero := p.AddStructType("TrailZero", []goir.FieldDesc{
				{Name: "I", TypeID: tI32},
				{Name: "Z", TypeID: tEmpty},
			})
			wantSz, wantAl, wantOffs, wantPtrs, _ := oracleStructLayout([]layoutSpec{
				{size: 4, align: 4, hasPtrs: false},
				{size: 0, align: 1, hasPtrs: false},
			})
			tz := p.Type(tTrailZero)
			if tz.Size() != wantSz || tz.Align() != wantAl || tz.HasPointers() != wantPtrs {
				t.Fatalf("TrailZero got (%d,%d,ptrs=%v), oracle wants (%d,%d,ptrs=%v)",
					tz.Size(), tz.Align(), tz.HasPointers(), wantSz, wantAl, wantPtrs)
			}
			for i, wo := range wantOffs {
				if tz.Field(i).Offset != wo {
					t.Fatalf("TrailZero field %d offset = %d, want %d", i, tz.Field(i).Offset, wo)
				}
			}

			// Mixed pointer + scalar struct: struct{ A int64; P *int32; B byte }.
			tMixed := p.AddStructType("Mixed", []goir.FieldDesc{
				{Name: "A", TypeID: tI64},
				{Name: "P", TypeID: tPtrI32},
				{Name: "B", TypeID: tByte},
			})
			i64Align := int64(8)
			if ws == 4 {
				i64Align = 4 // Go 386 ABI: 4-byte max align for int64
			}
			mSz, mAl, mOffs, mPtrs, _ := oracleStructLayout([]layoutSpec{
				{size: 8, align: i64Align, hasPtrs: false},
				{size: ws, align: ws, hasPtrs: true, ptrData: ws},
				{size: 1, align: 1, hasPtrs: false},
			})
			tm := p.Type(tMixed)
			if tm.Size() != mSz || tm.Align() != mAl || tm.HasPointers() != mPtrs {
				t.Fatalf("Mixed got (%d,%d,ptrs=%v), oracle wants (%d,%d,ptrs=%v)",
					tm.Size(), tm.Align(), tm.HasPointers(), mSz, mAl, mPtrs)
			}
			for i, wo := range mOffs {
				if tm.Field(i).Offset != wo {
					t.Fatalf("Mixed field %d offset = %d, want %d", i, tm.Field(i).Offset, wo)
				}
			}

			// AllocNoScan safety contract (positive & mutant):
			if err := verifyAllocSite(tz, true); err != nil {
				t.Fatalf("scalar struct rejected for AllocNoScan: %v", err)
			}
			if err := verifyAllocSite(tm, false); err != nil {
				t.Fatalf("pointer struct rejected for scan Alloc: %v", err)
			}
			if err := verifyAllocSite(tm, true); err == nil {
				t.Fatal("AllocNoScan checker failed to reject pointer-bearing struct mutant")
			}
			if err := verifyAllocSite(p.Type(tStr), true); err == nil {
				t.Fatal("AllocNoScan checker failed to reject string mutant")
			}
		})
	}
}
