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

	addRetVoid := func(sym string, sig goir.TypeID) {
		fb := pkg.NewFuncBuilder(sym, sig)
		fb.NewBlock().Set(goir.Ret())
		pkg.AddFunc(fb)
	}
	addRetZero := func(sym string, sig goir.TypeID) {
		fb := pkg.NewFuncBuilder(sym, sig)
		b := fb.NewBlock()
		b.Set(goir.Ret(b.AddConstInt(i32T, 0).ID()))
		pkg.AddFunc(fb)
	}

	genBase := "sync.OnceValue[bool]$func1$func1"
	addRetVoid(genBase, voidSig)
	addRetVoid(genBase+"$deferUnwind", unwSig)
	addRetVoid(genBase+"$resumeUnwind", unwSig)
	addRetZero(genBase+"$resume", resSig)

	plainBase := "demo.Plain"
	addRetVoid(plainBase, voidSig)
	addRetVoid(plainBase+"$deferUnwind", unwSig)
	addRetVoid(plainBase+"$resumeUnwind", unwSig)
	addRetZero(plainBase+"$resume", resSig)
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
