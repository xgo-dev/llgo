package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestGenericDeferUnwindLinkWeakODRAndCOFFComdat verifies that synthesized
// $deferUnwind, $resumeUnwind, and $resume helpers for generic instantiations
// receive LinkWeakODR (with COFF COMDAT on Windows) instead of LinkInternal,
// preventing duplicate-symbol link errors when multiple packages instantiate
// the same generic function (such as sync.OnceValue[bool]).
func TestGenericDeferUnwindLinkWeakODRAndCOFFComdat(t *testing.T) {
	spec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}

	pkg := goir.NewPackage("demo", spec.WordSize(), spec.PtrSize())
	i32T := pkg.AddBasicType(goir.TypeInt32)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	unwSig := pkg.AddFuncType([]goir.TypeID{uptrT}, nil, directive.CallConvGo, false)
	resSig := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)

	addRetVoid := func(sym string, sig goir.TypeID, pol goir.FuncPolicy) {
		fb := pkg.NewFuncBuilder(sym, sig)
		if pol != 0 {
			fb.SetPolicy(pol)
		}
		fb.NewBlock().Set(goir.Ret())
		pkg.AddFunc(fb)
	}
	addRetZero := func(sym string, sig goir.TypeID, pol goir.FuncPolicy) {
		fb := pkg.NewFuncBuilder(sym, sig)
		if pol != 0 {
			fb.SetPolicy(pol)
		}
		b := fb.NewBlock()
		b.Set(goir.Ret(b.AddConstInt(i32T, 0).ID()))
		pkg.AddFunc(fb)
	}

	genBase := "sync.OnceValue[bool]$func1$func1"
	addRetVoid(genBase, voidSig, 0)
	addRetVoid(genBase+"$deferUnwind", unwSig, goir.PolicyWrapper)
	addRetVoid(genBase+"$resumeUnwind", unwSig, goir.PolicyWrapper|goir.PolicyCoroResumeUnwind)
	addRetZero(genBase+"$resume", resSig, goir.PolicyCoroResume)

	plainBase := "demo.Plain"
	addRetVoid(plainBase, voidSig, 0)
	addRetVoid(plainBase+"$deferUnwind", unwSig, goir.PolicyWrapper)
	addRetVoid(plainBase+"$resumeUnwind", unwSig, goir.PolicyWrapper|goir.PolicyCoroResumeUnwind)
	addRetZero(plainBase+"$resume", resSig, goir.PolicyCoroResume)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	if fn := cgu.Func(genBase); fn == nil || fn.Spec.Linkage != lir.LinkWeakODR {
		t.Fatalf("generic base %q missing or linkage != LinkWeakODR: %v", genBase, fn)
	}
	for _, sym := range []string{
		genBase + "$deferUnwind",
		genBase + "$resumeUnwind",
		genBase + "$resume",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing LIR func %q", sym)
		}
		if fn.Spec.Linkage != lir.LinkWeakODR || fn.Spec.Vis != lir.VisHidden {
			t.Fatalf("generic %q linkage/vis = (%v, %v), want (LinkWeakODR, VisHidden)", sym, fn.Spec.Linkage, fn.Spec.Vis)
		}
	}

	for _, sym := range []string{
		plainBase + "$deferUnwind",
		plainBase + "$resumeUnwind",
		plainBase + "$resume",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing LIR func %q", sym)
		}
		if fn.Spec.Linkage != lir.LinkInternal || fn.Spec.Vis != lir.VisHidden {
			t.Fatalf("non-generic %q linkage/vis = (%v, %v), want (LinkInternal, VisHidden)", sym, fn.Spec.Linkage, fn.Spec.Vis)
		}
	}

	// Verify sharding co-locates F + F$resume + F$deferUnwind + F$resumeUnwind
	// in the same shard and preserves LinkWeakODR on generic helpers.
	shards, err := lir.ShardCGU(cgu, lir.ShardOptions{
		MinFuncsToShard: 1,
		FixedBuckets:    4,
		SoloFuncWeight:  1 << 20,
	})
	if err != nil {
		t.Fatalf("ShardCGU: %v", err)
	}
	shardOf := make(map[string]string)
	for _, sc := range shards {
		for _, fn := range sc.Funcs {
			if fn.NumBlocks() == 0 {
				continue
			}
			shardOf[fn.Spec.Sym] = sc.ID
			if strings.HasPrefix(fn.Spec.Sym, genBase) && fn.Spec.Linkage != lir.LinkWeakODR {
				t.Fatalf("sharded generic %q lost LinkWeakODR: got %v", fn.Spec.Sym, fn.Spec.Linkage)
			}
			if strings.HasPrefix(fn.Spec.Sym, plainBase+"$") && fn.Spec.Linkage != lir.LinkInternal {
				t.Fatalf("sharded plain %q lost LinkInternal: got %v", fn.Spec.Sym, fn.Spec.Linkage)
			}
		}
	}
	for _, base := range []string{genBase, plainBase} {
		wantShard := shardOf[base]
		if wantShard == "" {
			t.Fatalf("missing shard for %q", base)
		}
		for _, sfx := range []string{"$resume", "$deferUnwind", "$resumeUnwind"} {
			if got := shardOf[base+sfx]; got != wantShard {
				t.Fatalf("companion %q placed in shard %q, want %q (same as %q)", base+sfx, got, wantShard, base)
			}
		}
	}

	// Verify Windows COFF emission attaches explicit comdat groups.
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	out, err := be.CompileCGU(cgu, backend.Options{Target: spec, OptLevel: backend.OptO0, EmitIR: true})
	if err != nil {
		t.Fatalf("CompileCGU: %v", err)
	}
	for _, sym := range []string{
		genBase + "$deferUnwind",
		genBase + "$resumeUnwind",
		genBase + "$resume",
	} {
		wantComdat := `$"` + sym + `" = comdat any`
		if !strings.Contains(out.IR, wantComdat) {
			t.Fatalf("windows/amd64 IR missing COFF comdat %q", wantComdat)
		}
	}
}

// TestUserLinknameResumeSuffixNotMisclassified verifies that user-defined
// functions //go:linkname'd with a "$resume" or "$resumeUnwind" suffix (even
// when non-suspending and matching the (ptr,ptr,ptr)->int32 ABI signature!)
// are NOT misclassified as Stage 5 companions because they lack positive
// PolicyCoroResume / PolicyCoroResumeUnwind provenance:
//  1. Both keep LinkExternal (never forced LinkInternal).
//  2. main.F$resume uses runtime.tlsPtr() for GC shadow pushes (never treats
//     user Param(0) as tls) and registers user pointer params as GC roots.
//  3. OpFuncAddr("main.F$resume") interns a Go funcval (main.F$resume$fval)
//     rather than returning a raw code pointer.
func TestUserLinknameResumeSuffixNotMisclassified(t *testing.T) {
	// Use linux/386 (non-swiftself TLS) so runtime.tlsPtr() is directly
	// observable in LIR and unmistakably distinct from user Param(0).
	spec, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("main", spec.WordSize(), spec.PtrSize())
	u8T := pkg.AddBasicType(goir.TypeUint8)
	ptrByte := pkg.AddPointerType(u8T)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	userResSig := pkg.AddFuncType([]goir.TypeID{ptrByte, ptrByte, ptrByte}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	userUnwSig := pkg.AddFuncType([]goir.TypeID{ptrByte}, nil, directive.CallConvGo, false)
	getFnSig := pkg.AddFuncType(nil, []goir.TypeID{userResSig}, directive.CallConvGo, false)

	pkg.NewFunc("main.safepoint", voidSig)
	symSP := pkg.InternSymbol("main.safepoint")

	// User non-suspending func(a, b, c *byte) int32 linknamed "main.F$resume".
	fbRes := pkg.NewFuncBuilder("main.F$resume", userResSig)
	b0 := fbRes.NewBlock()
	m0 := fbRes.InitMem()
	p0 := fbRes.Param(0)
	_, m1 := b0.AddCall(m0, symSP, nil)
	loaded, _ := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{u8T}, p0)
	zext := b0.AddOp(goir.OpConvert, i32T, ssa.NoValue, 0, 0, i32T, loaded[0].ID())
	b0.Set(goir.Ret(zext.ID()))
	pkg.AddFunc(fbRes)

	// User non-suspending func(a *byte) linknamed "main.F$resumeUnwind".
	fbUnw := pkg.NewFuncBuilder("main.F$resumeUnwind", userUnwSig)
	fbUnw.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbUnw)

	// Caller taking function value of main.F$resume via OpFuncAddr.
	symUserRes := pkg.InternSymbol("main.F$resume")
	fbGet := pkg.NewFuncBuilder("main.GetResumeFn", getFnSig)
	gb := fbGet.NewBlock()
	fnVal := gb.AddOp(goir.OpFuncAddr, userResSig, ssa.NoValue, 0, symUserRes, 0)
	gb.Set(goir.Ret(fnVal.ID()))
	pkg.AddFunc(fbGet)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	for _, sym := range []string{"main.F$resume", "main.F$resumeUnwind"} {
		lf := cgu.Func(sym)
		if lf == nil {
			t.Fatalf("missing lowered func %q", sym)
		}
		if lf.Spec.Linkage != lir.LinkExternal {
			t.Fatalf("user linknamed %q got linkage=%v, want LinkExternal", sym, lf.Spec.Linkage)
		}
	}

	lfRes := cgu.Func("main.F$resume")
	if got := countCallSym(lfRes, "runtime.tlsPtr"); got == 0 {
		t.Fatal("user main.F$resume omitted runtime.tlsPtr() (wrongly treated user Param(0) as tls)")
	}
	sawPush := false
	for bi := range lfRes.NumBlocks() {
		blk := lfRes.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && strings.HasPrefix(v.AuxSym, "runtime.gcPush") {
				sawPush = true
				arg0 := lfRes.Value(v.ArgID(0))
				if arg0.Op == lir.OpParam && arg0.AuxInt == 0 {
					t.Fatalf("user main.F$resume passed user Param(0) as tls to %s", v.AuxSym)
				}
			}
		}
	}
	if !sawPush {
		t.Fatal("user main.F$resume missing gcPush for live user *byte param across safepoint")
	}

	lfGet := cgu.Func("main.GetResumeFn")
	if lfGet == nil {
		t.Fatal("missing main.GetResumeFn")
	}
	sawFval := false
	for bi := range lfGet.NumBlocks() {
		blk := lfGet.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpSymAddr {
				if v.AuxSym == "main.F$resume$fval" {
					sawFval = true
				} else if v.AuxSym == "main.F$resume" {
					t.Fatal("OpFuncAddr(main.F$resume) emitted raw code symbol instead of Go funcval")
				}
			}
		}
	}
	if !sawFval {
		t.Fatal("OpFuncAddr(main.F$resume) did not emit main.F$resume$fval")
	}
}
