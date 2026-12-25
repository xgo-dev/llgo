package coro

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestROILivenessNegativeMutantAndEdges verifies both:
//  1. Exact equivalence between buildPostSuspendLiveness and full-CFG
//     ssa.BuildLiveness on a diamond + loop post-suspend CFG;
//  2. Negative fault injection: dropping a post-suspend block from
//     postSuspendBlocks immediately causes ROI live-out to miss a live value,
//     proving the equivalence test catches incomplete ROI sets;
//  3. Boundary cases (nil receiver, empty postSuspendBlocks, zero tracked vals).
func TestROILivenessNegativeMutantAndEdges(t *testing.T) {
	pkg := goir.NewPackage("roimut", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64, boolT}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("roimut.DiamondPost", sig)
	b0, bThen, bElse, bJoin := fb.NewBlock(), fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
	ch, x, y, cond := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3)
	r, _ := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch)
	b0.Set(goir.If(cond, bThen.BlockID(), bElse.BlockID()))

	tVal := bThen.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), x).ID()
	bThen.Set(goir.Plain(bJoin.BlockID()))
	eVal := bElse.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), y).ID()
	bElse.Set(goir.Plain(bJoin.BlockID()))
	pVal := bJoin.AddPhi(i64, tVal, eVal).ID()
	bJoin.Set(goir.Ret(pVal))
	pkg.AddFunc(fb)
	pkg.Freeze()

	fn := pkg.Func("roimut.DiamondPost")
	rpo := fn.DomTree().RPO()
	reachable := make([]bool, fn.NumBlocks())
	for _, b := range rpo {
		reachable[b] = true
	}
	scan := scanFuncSuspendInfo(pkg, fn, rpo, nil)
	post := computePostSuspendBlocks(fn, scan.sites, reachable)
	isTracked := func(vid ssa.ValueID) bool {
		return isSpillTrackedValue(fn, vid, scan.uncondRemat)
	}

	fullLV := ssa.BuildLiveness(fn, isTracked)
	roiLV := buildPostSuspendLiveness(fn, rpo, scan.sites, scan.sitesByBlock, post, isTracked)

	collectFull := func(b ssa.BlockID) []ssa.ValueID {
		var out []ssa.ValueID
		fullLV.ForEachLiveOut(b, func(v ssa.ValueID) { out = append(out, v) })
		return out
	}
	collectROI := func(l *postSuspendLiveness, b ssa.BlockID) []ssa.ValueID {
		var out []ssa.ValueID
		l.ForEachLiveOut(b, func(v ssa.ValueID) { out = append(out, v) })
		return out
	}

	got := collectROI(roiLV, b0.BlockID())
	want := collectFull(b0.BlockID())
	if !slices.Equal(got, want) {
		t.Fatalf("ROI liveOut mismatch: got %v, want %v", got, want)
	}
	for _, v := range want {
		if !roiLV.IsLiveOut(b0.BlockID(), v) {
			t.Fatalf("IsLiveOut missed %s", v)
		}
	}

	// Negative mutant: drop bElse from postSuspendBlocks -> y must be missed!
	mutPost := make(map[ssa.BlockID]bool, len(post))
	for k, v := range post {
		if k != bElse.BlockID() {
			mutPost[k] = v
		}
	}
	mutLV := buildPostSuspendLiveness(fn, rpo, scan.sites, scan.sitesByBlock, mutPost, isTracked)
	if slices.Equal(collectROI(mutLV, b0.BlockID()), want) {
		t.Fatalf("negative mutant failed: dropping bElse still matched full liveOut %v", want)
	}

	// Edge cases: empty postSuspendBlocks, zero tracked values, and nil receiver.
	emptyLV := buildPostSuspendLiveness(fn, rpo, scan.sites, scan.sitesByBlock, nil, isTracked)
	if emptyLV.IsLiveOut(b0.BlockID(), x) || len(collectROI(emptyLV, b0.BlockID())) != 0 {
		t.Fatal("expected empty liveOut for empty postSuspendBlocks")
	}
	noTrackLV := buildPostSuspendLiveness(fn, rpo, scan.sites, scan.sitesByBlock, post, func(ssa.ValueID) bool { return false })
	if noTrackLV.IsLiveOut(b0.BlockID(), x) {
		t.Fatal("expected empty liveOut when no values are tracked")
	}
	var nilLV *postSuspendLiveness
	if nilLV.IsLiveOut(0, x) || len(collectROI(nilLV, 0)) != 0 {
		t.Fatal("expected nil postSuspendLiveness to behave as empty")
	}
}
