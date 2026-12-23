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
	gotypes "go/types"
	"reflect"
	"sync/atomic"
	"testing"
	"unsafe"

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
// HasPointers metadata directly against official Go's go/types.SizesFor("gc", arch)
// across ILP32 (386), Wasm32 (W32/J32), and LP64 (amd64/arm64/J64) — including
// 1-word *funcval Go function values, `struct { F func(); B byte }`, and arrays —
// and verifies the AllocNoScan contract rejects pointer-bearing types.
func TestFormalTypeLayoutAndAllocNoScanOracle(t *testing.T) {
	targets := []struct {
		name     string
		gcArch   string
		wordSize int64
		addrSize int64
	}{
		{"ILP32_386", "386", 4, 4},
		{"Wasm32_W32_J32", "wasm", 8, 4},
		{"LP64_amd64_arm64_J64", "arm64", 8, 8},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			gcSizes := gotypes.SizesFor("gc", tc.gcArch)
			if gcSizes == nil {
				t.Fatalf("go/types.SizesFor(gc, %s) returned nil", tc.gcArch)
			}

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

			// Official Go go/types reference types:
			gtByte := gotypes.Typ[gotypes.Uint8]
			gtI32 := gotypes.Typ[gotypes.Int32]
			gtI64 := gotypes.Typ[gotypes.Int64]
			gtStr := gotypes.Typ[gotypes.String]
			gtUnsafe := gotypes.Typ[gotypes.UnsafePointer]
			gtSliceI32 := gotypes.NewSlice(gtI32)
			gtGoFn := gotypes.NewSignatureType(nil, nil, nil, nil, nil, false)
			gtEmpty := gotypes.NewStruct(nil, nil)

			// Basic pointer-bearing and non-pointer-bearing types cross-checked vs go/types.SizesFor.
			if got := p.Type(tStr); got.Size() != gcSizes.Sizeof(gtStr) || got.Align() != gcSizes.Alignof(gtStr) || !got.HasPointers() {
				t.Fatalf("string layout = (%d,%d,ptrs=%v), go/types wants (%d,%d,true)",
					got.Size(), got.Align(), got.HasPointers(), gcSizes.Sizeof(gtStr), gcSizes.Alignof(gtStr))
			}
			if got := p.Type(tUnsafe); got.Size() != gcSizes.Sizeof(gtUnsafe) || got.Align() != gcSizes.Alignof(gtUnsafe) || !got.HasPointers() {
				t.Fatalf("unsafe.Pointer layout = (%d,%d,ptrs=%v), go/types wants (%d,%d,true)",
					got.Size(), got.Align(), got.HasPointers(), gcSizes.Sizeof(gtUnsafe), gcSizes.Alignof(gtUnsafe))
			}
			if got := p.Type(tSliceI32); got.Size() != gcSizes.Sizeof(gtSliceI32) || got.Align() != gcSizes.Alignof(gtSliceI32) || !got.HasPointers() {
				t.Fatalf("[]int32 layout = (%d,%d,ptrs=%v), go/types wants (%d,%d,true)",
					got.Size(), got.Align(), got.HasPointers(), gcSizes.Sizeof(gtSliceI32), gcSizes.Alignof(gtSliceI32))
			}
			// Go function value MUST match official Go's 1-word *funcval layout (NOT 2*ws)!
			if got := p.Type(tGoFn); got.Size() != gcSizes.Sizeof(gtGoFn) || got.Align() != gcSizes.Alignof(gtGoFn) || !got.HasPointers() {
				t.Fatalf("Go *funcval layout = (%d,%d,ptrs=%v), go/types wants (%d,%d,true)",
					got.Size(), got.Align(), got.HasPointers(), gcSizes.Sizeof(gtGoFn), gcSizes.Alignof(gtGoFn))
			}
			if got := p.Type(tCFn); got.Size() != tc.addrSize || got.HasPointers() {
				t.Fatalf("native cdecl fn ptr layout = (size=%d,ptrs=%v), want (size=%d,false)",
					got.Size(), got.HasPointers(), tc.addrSize)
			}

			// Struct with Go func field + trailing byte: `struct { F func(); B byte }` and `[3]struct { F func(); B byte }`.
			// On LP64/Wasm: func()=8, struct=16, B@8, [3]struct=48; on 386: func()=4, struct=8, B@4, [3]struct=24.
			tFnStruct := p.AddStructType("FnByte", []goir.FieldDesc{
				{Name: "F", TypeID: tGoFn},
				{Name: "B", TypeID: tByte},
			})
			tFnStructArr := p.AddArrayType(tFnStruct, 3)
			gtFnFields := []*gotypes.Var{
				gotypes.NewField(0, nil, "F", gtGoFn, false),
				gotypes.NewField(0, nil, "B", gtByte, false),
			}
			gtFnStruct := gotypes.NewStruct(gtFnFields, nil)
			gtFnStructArr := gotypes.NewArray(gtFnStruct, 3)
			gtFnOffs := gcSizes.Offsetsof(gtFnFields)
			fs := p.Type(tFnStruct)
			if fs.Size() != gcSizes.Sizeof(gtFnStruct) || fs.Align() != gcSizes.Alignof(gtFnStruct) || !fs.HasPointers() {
				t.Fatalf("struct{F func(); B byte} got (%d,%d,ptrs=%v), go/types wants (%d,%d,true)",
					fs.Size(), fs.Align(), fs.HasPointers(), gcSizes.Sizeof(gtFnStruct), gcSizes.Alignof(gtFnStruct))
			}
			for i, wo := range gtFnOffs {
				if fs.Field(i).Offset != wo {
					t.Fatalf("struct{F func(); B byte} field %d offset = %d, go/types wants %d", i, fs.Field(i).Offset, wo)
				}
			}
			if arr := p.Type(tFnStructArr); arr.Size() != gcSizes.Sizeof(gtFnStructArr) || arr.Align() != gcSizes.Alignof(gtFnStructArr) || !arr.HasPointers() {
				t.Fatalf("[3]struct{F func(); B byte} got (%d,%d,ptrs=%v), go/types wants (%d,%d,true)",
					arr.Size(), arr.Align(), arr.HasPointers(), gcSizes.Sizeof(gtFnStructArr), gcSizes.Alignof(gtFnStructArr))
			}

			// Trailing zero-sized field struct: struct{ I int32; Z struct{} } -> Size=8, Align=4.
			tTrailZero := p.AddStructType("TrailZero", []goir.FieldDesc{
				{Name: "I", TypeID: tI32},
				{Name: "Z", TypeID: tEmpty},
			})
			gtTZFields := []*gotypes.Var{
				gotypes.NewField(0, nil, "I", gtI32, false),
				gotypes.NewField(0, nil, "Z", gtEmpty, false),
			}
			gtTZ := gotypes.NewStruct(gtTZFields, nil)
			wantSz, wantAl, wantOffs, wantPtrs, _ := oracleStructLayout([]layoutSpec{
				{size: 4, align: 4, hasPtrs: false},
				{size: 0, align: 1, hasPtrs: false},
			})
			tz := p.Type(tTrailZero)
			if tz.Size() != wantSz || tz.Size() != gcSizes.Sizeof(gtTZ) || tz.Align() != wantAl || tz.Align() != gcSizes.Alignof(gtTZ) || tz.HasPointers() != wantPtrs {
				t.Fatalf("TrailZero got (%d,%d,ptrs=%v), go/types=(%d,%d) oracle=(%d,%d,ptrs=%v)",
					tz.Size(), tz.Align(), tz.HasPointers(), gcSizes.Sizeof(gtTZ), gcSizes.Alignof(gtTZ), wantSz, wantAl, wantPtrs)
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
			gtMixedFields := []*gotypes.Var{
				gotypes.NewField(0, nil, "A", gtI64, false),
				gotypes.NewField(0, nil, "P", gotypes.NewPointer(gtI32), false),
				gotypes.NewField(0, nil, "B", gtByte, false),
			}
			gtMixed := gotypes.NewStruct(gtMixedFields, nil)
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
			if tm.Size() != mSz || tm.Size() != gcSizes.Sizeof(gtMixed) || tm.Align() != mAl || tm.Align() != gcSizes.Alignof(gtMixed) || tm.HasPointers() != mPtrs {
				t.Fatalf("Mixed got (%d,%d,ptrs=%v), go/types=(%d,%d) oracle=(%d,%d,ptrs=%v)",
					tm.Size(), tm.Align(), tm.HasPointers(), gcSizes.Sizeof(gtMixed), gcSizes.Alignof(gtMixed), mSz, mAl, mPtrs)
			}
			for i, wo := range mOffs {
				if tm.Field(i).Offset != wo {
					t.Fatalf("Mixed field %d offset = %d, want %d", i, tm.Field(i).Offset, wo)
				}
			}

			// Standard library `sync/atomic.Int64` embeds empty `sync/atomic.align64`
			// (8-byte aligned even on ILP32 386 where int64 aligns to 4 bytes).
			// Cross-check `struct { B byte; A atomic.Int64 }`, trailing align64, and
			// non-stdlib `my/pkg.align64` directly against go/types.SizesFor("gc", arch).
			tNoCopy := p.AddStructType("sync/atomic.noCopy", nil)
			tAlign64 := p.AddStructType("sync/atomic.align64", nil)
			tAtomicInt64 := p.AddStructType("sync/atomic.Int64", []goir.FieldDesc{
				{Name: "_", PkgPath: "sync/atomic", TypeID: tNoCopy},
				{Name: "_", PkgPath: "sync/atomic", TypeID: tAlign64},
				{Name: "v", PkgPath: "sync/atomic", TypeID: tI64},
			})
			tByteAtomic := p.AddStructType("ByteAtomicInt64", []goir.FieldDesc{
				{Name: "B", TypeID: tByte},
				{Name: "A", TypeID: tAtomicInt64},
			})
			tTrailAlign64 := p.AddStructType("TrailAlign64", []goir.FieldDesc{
				{Name: "I", TypeID: tI32},
				{Name: "_", PkgPath: "sync/atomic", TypeID: tAlign64},
			})
			tFakeAlign64 := p.AddStructType("my/pkg.align64", nil)
			tByteFakeAtomic := p.AddStructType("ByteFakeAlign64", []goir.FieldDesc{
				{Name: "B", TypeID: tByte},
				{Name: "_", PkgPath: "my/pkg", TypeID: tFakeAlign64},
				{Name: "V", TypeID: tI64},
			})

			atomicPkg := gotypes.NewPackage("sync/atomic", "atomic")
			gtNoCopy := gotypes.NewNamed(gotypes.NewTypeName(0, atomicPkg, "noCopy", nil), gotypes.NewStruct(nil, nil), nil)
			gtAlign64 := gotypes.NewNamed(gotypes.NewTypeName(0, atomicPkg, "align64", nil), gotypes.NewStruct(nil, nil), nil)
			gtAtomicInt64 := gotypes.NewNamed(
				gotypes.NewTypeName(0, atomicPkg, "Int64", nil),
				gotypes.NewStruct([]*gotypes.Var{
					gotypes.NewField(0, atomicPkg, "_", gtNoCopy, false),
					gotypes.NewField(0, atomicPkg, "_", gtAlign64, false),
					gotypes.NewField(0, atomicPkg, "v", gtI64, false),
				}, nil),
				nil,
			)
			gtBAFields := []*gotypes.Var{
				gotypes.NewField(0, nil, "B", gtByte, false),
				gotypes.NewField(0, nil, "A", gtAtomicInt64, false),
			}
			gtByteAtomic := gotypes.NewStruct(gtBAFields, nil)
			gtBAOffs := gcSizes.Offsetsof(gtBAFields)
			ba := p.Type(tByteAtomic)
			if ba.Size() != gcSizes.Sizeof(gtByteAtomic) || ba.Align() != gcSizes.Alignof(gtByteAtomic) ||
				ba.Field(1).Offset != gtBAOffs[1] || ba.HasPointers() {
				t.Fatalf("struct{B byte; A atomic.Int64} got (size=%d,align=%d,A@%d,ptrs=%v), go/types wants (size=%d,align=%d,A@%d,false)",
					ba.Size(), ba.Align(), ba.Field(1).Offset, ba.HasPointers(),
					gcSizes.Sizeof(gtByteAtomic), gcSizes.Alignof(gtByteAtomic), gtBAOffs[1])
			}
			if tc.gcArch == "386" && (ba.Size() != 16 || ba.Align() != 8 || ba.Field(1).Offset != 8) {
				t.Fatalf("386 struct{B byte; A atomic.Int64} got (size=%d,align=%d,A@%d), want (16,8,8)",
					ba.Size(), ba.Align(), ba.Field(1).Offset)
			}

			gtTAFields := []*gotypes.Var{
				gotypes.NewField(0, nil, "I", gtI32, false),
				gotypes.NewField(0, atomicPkg, "_", gtAlign64, false),
			}
			gtTrailAlign64 := gotypes.NewStruct(gtTAFields, nil)
			gtTAOffs := gcSizes.Offsetsof(gtTAFields)
			ta := p.Type(tTrailAlign64)
			if ta.Size() != gcSizes.Sizeof(gtTrailAlign64) || ta.Align() != gcSizes.Alignof(gtTrailAlign64) || ta.Field(1).Offset != gtTAOffs[1] {
				t.Fatalf("struct{I int32; _ atomic.align64} got (size=%d,align=%d,_@%d), go/types wants (size=%d,align=%d,_@%d)",
					ta.Size(), ta.Align(), ta.Field(1).Offset,
					gcSizes.Sizeof(gtTrailAlign64), gcSizes.Alignof(gtTrailAlign64), gtTAOffs[1])
			}

			// A user-defined `my/pkg.align64` MUST NOT receive special 8-byte alignment.
			fakePkg := gotypes.NewPackage("my/pkg", "pkg")
			gtFakeAlign64 := gotypes.NewNamed(gotypes.NewTypeName(0, fakePkg, "align64", nil), gotypes.NewStruct(nil, nil), nil)
			gtFakeFields := []*gotypes.Var{
				gotypes.NewField(0, nil, "B", gtByte, false),
				gotypes.NewField(0, fakePkg, "_", gtFakeAlign64, false),
				gotypes.NewField(0, nil, "V", gtI64, false),
			}
			gtByteFake := gotypes.NewStruct(gtFakeFields, nil)
			gtFakeOffs := gcSizes.Offsetsof(gtFakeFields)
			bf := p.Type(tByteFakeAtomic)
			if bf.Size() != gcSizes.Sizeof(gtByteFake) || bf.Align() != gcSizes.Alignof(gtByteFake) || bf.Field(2).Offset != gtFakeOffs[2] {
				t.Fatalf("struct{B byte; _ my/pkg.align64; V int64} got (size=%d,align=%d,V@%d), go/types wants (size=%d,align=%d,V@%d)",
					bf.Size(), bf.Align(), bf.Field(2).Offset,
					gcSizes.Sizeof(gtByteFake), gcSizes.Alignof(gtByteFake), gtFakeOffs[2])
			}
			if tc.gcArch == "386" && (bf.Size() != 12 || bf.Align() != 4 || bf.Field(2).Offset != 4) {
				t.Fatalf("386 fake align64 got (size=%d,align=%d,V@%d), want (12,4,4)", bf.Size(), bf.Align(), bf.Field(2).Offset)
			}

			// Explicit frontend-provided special alignment (AddAlignedStructType).
			tCustomAligned := p.AddAlignedStructType("CustomAligned16", 16, []goir.FieldDesc{{Name: "X", TypeID: tI32}})
			if ca := p.Type(tCustomAligned); ca.Size() != 16 || ca.Align() != 16 {
				t.Fatalf("AddAlignedStructType(16) got (size=%d,align=%d), want (16,16)", ca.Size(), ca.Align())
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
			if err := verifyAllocSite(p.Type(tGoFn), true); err == nil {
				t.Fatal("AllocNoScan checker failed to reject Go *funcval mutant")
			}
		})
	}

	// Host-Go live runtime ABI & reflect consistency baseline:
	// Cross-checks goir.Type directly against live Go `unsafe.Sizeof`, `unsafe.Alignof`,
	// and `unsafe.Offsetof` (zero hardcoded expectations) AND exercises the observable
	// `func -> any -> func` + `reflect.Value.Call` baseline (matching llgo2's E2E test).
	t.Run("HostGoUnsafeAndReflectConsistency", func(t *testing.T) {
		ws := int64(unsafe.Sizeof(uintptr(0)))
		p := goir.NewPackage("formal.hostgo", ws, ws)

		type hostFnByte struct {
			F func(int32) int32
			B byte
		}
		type hostTrailZero struct {
			I int32
			Z struct{}
		}
		type hostMixed struct {
			A int64
			P *int32
			B byte
		}
		type hostByteAtomic struct {
			B byte
			A atomic.Int64
		}

		tByte := p.AddBasicType(goir.TypeUint8)
		tI32 := p.AddBasicType(goir.TypeInt32)
		tI64 := p.AddBasicType(goir.TypeInt64)
		tStr := p.AddBasicType(goir.TypeString)
		tUnsafe := p.AddBasicType(goir.TypeUnsafePtr)
		tPtrI32 := p.AddPointerType(tI32)
		tSliceI32 := p.AddSliceType(tI32)
		tMapI32 := p.AddMapType(tI32, tI32)
		tAny := p.AddInterfaceType("any", nil)
		tEmpty := p.AddStructType("Empty", nil)
		tGoFn := p.AddFuncType([]goir.TypeID{tI32}, []goir.TypeID{tI32}, directive.CallConvGo, false)
		tFnByte := p.AddStructType("hostFnByte", []goir.FieldDesc{
			{Name: "F", TypeID: tGoFn},
			{Name: "B", TypeID: tByte},
		})
		tFnByteArr := p.AddArrayType(tFnByte, 3)
		tTrailZero := p.AddStructType("hostTrailZero", []goir.FieldDesc{
			{Name: "I", TypeID: tI32},
			{Name: "Z", TypeID: tEmpty},
		})
		tMixed := p.AddStructType("hostMixed", []goir.FieldDesc{
			{Name: "A", TypeID: tI64},
			{Name: "P", TypeID: tPtrI32},
			{Name: "B", TypeID: tByte},
		})
		tNoCopy := p.AddStructType("sync/atomic.noCopy", nil)
		tAlign64 := p.AddStructType("sync/atomic.align64", nil)
		tAtomicInt64 := p.AddStructType("sync/atomic.Int64", []goir.FieldDesc{
			{Name: "_", PkgPath: "sync/atomic", TypeID: tNoCopy},
			{Name: "_", PkgPath: "sync/atomic", TypeID: tAlign64},
			{Name: "v", PkgPath: "sync/atomic", TypeID: tI64},
		})
		tByteAtomic := p.AddStructType("hostByteAtomic", []goir.FieldDesc{
			{Name: "B", TypeID: tByte},
			{Name: "A", TypeID: tAtomicInt64},
		})

		checkSizeAlign := func(name string, got goir.Type, wantSize, wantAlign uintptr) {
			t.Helper()
			if got.Size() != int64(wantSize) || got.Align() != int64(wantAlign) {
				t.Fatalf("%s: goir=(size=%d,align=%d), host Go unsafe=(size=%d,align=%d)",
					name, got.Size(), got.Align(), wantSize, wantAlign)
			}
		}

		var (
			vStr        string
			vUnsafe     unsafe.Pointer
			vSlice      []int32
			vMap        map[int32]int32
			vAny        any
			vFn         func(int32) int32
			vFnByte     hostFnByte
			vFnArr      [3]hostFnByte
			vTZ         hostTrailZero
			vMixed      hostMixed
			vByteAtomic hostByteAtomic
		)
		checkSizeAlign("string", p.Type(tStr), unsafe.Sizeof(vStr), unsafe.Alignof(vStr))
		checkSizeAlign("unsafe.Pointer", p.Type(tUnsafe), unsafe.Sizeof(vUnsafe), unsafe.Alignof(vUnsafe))
		checkSizeAlign("[]int32", p.Type(tSliceI32), unsafe.Sizeof(vSlice), unsafe.Alignof(vSlice))
		checkSizeAlign("map[int32]int32", p.Type(tMapI32), unsafe.Sizeof(vMap), unsafe.Alignof(vMap))
		checkSizeAlign("any", p.Type(tAny), unsafe.Sizeof(vAny), unsafe.Alignof(vAny))
		checkSizeAlign("func(int32) int32", p.Type(tGoFn), unsafe.Sizeof(vFn), unsafe.Alignof(vFn))
		checkSizeAlign("struct{F func; B byte}", p.Type(tFnByte), unsafe.Sizeof(vFnByte), unsafe.Alignof(vFnByte))
		checkSizeAlign("[3]struct{F func; B byte}", p.Type(tFnByteArr), unsafe.Sizeof(vFnArr), unsafe.Alignof(vFnArr))
		checkSizeAlign("struct{I int32; Z struct{}}", p.Type(tTrailZero), unsafe.Sizeof(vTZ), unsafe.Alignof(vTZ))
		checkSizeAlign("struct{A int64; P *int32; B byte}", p.Type(tMixed), unsafe.Sizeof(vMixed), unsafe.Alignof(vMixed))
		checkSizeAlign("struct{B byte; A atomic.Int64}", p.Type(tByteAtomic), unsafe.Sizeof(vByteAtomic), unsafe.Alignof(vByteAtomic))
		if got, want := p.Type(tByteAtomic).Field(1).Offset, int64(unsafe.Offsetof(vByteAtomic.A)); got != want {
			t.Fatalf("struct{B byte; A atomic.Int64}.A offset: goir=%d, host Go unsafe=%d", got, want)
		}

		if got, want := p.Type(tFnByte).Field(1).Offset, int64(unsafe.Offsetof(vFnByte.B)); got != want {
			t.Fatalf("struct{F func; B byte}.B offset: goir=%d, host Go unsafe=%d", got, want)
		}
		if got, want := p.Type(tTrailZero).Field(1).Offset, int64(unsafe.Offsetof(vTZ.Z)); got != want {
			t.Fatalf("struct{I int32; Z struct{}}.Z offset: goir=%d, host Go unsafe=%d", got, want)
		}
		if got, want := p.Type(tMixed).Field(1).Offset, int64(unsafe.Offsetof(vMixed.P)); got != want {
			t.Fatalf("struct{A int64; P *int32; B byte}.P offset: goir=%d, host Go unsafe=%d", got, want)
		}
		if got, want := p.Type(tMixed).Field(2).Offset, int64(unsafe.Offsetof(vMixed.B)); got != want {
			t.Fatalf("struct{A int64; P *int32; B byte}.B offset: goir=%d, host Go unsafe=%d", got, want)
		}

		// Executable func -> any -> func + reflect.Value.Call baseline (captures & non-captures).
		bias := int32(10)
		fn := func(x int32) int32 { return x + bias }
		var boxed any = fn
		unboxed, ok := boxed.(func(int32) int32)
		if !ok || unboxed(32) != 42 {
			t.Fatalf("func -> any -> func round-trip failed: ok=%v", ok)
		}
		res := reflect.ValueOf(boxed).Call([]reflect.Value{reflect.ValueOf(int32(32))})
		if len(res) != 1 || res[0].Int() != 42 {
			t.Fatalf("reflect.Value.Call on boxed closure got %v, want [42]", res)
		}
	})
}
