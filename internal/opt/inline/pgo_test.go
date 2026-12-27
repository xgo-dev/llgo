package inline_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/target"
)

func buildPGOTestPackage(t *testing.T) *goir.Package {
	t.Helper()
	p := goir.NewPackage("example.com/pgoinl", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fileIdx := p.InternSrcFile("pgoinl.go")

	// Medium-sized callee: ~110 inline cost (> DefaultMaxCost=80, <= DefaultHotMaxCost=320).
	buildMedium := func(sym string, noInline bool) {
		fb := p.NewFuncBuilder(sym, sig)
		if noInline {
			fb.AddPolicy(goir.PolicyNoInline)
		}
		b := fb.NewBlock()
		acc := fb.Param(0)
		one := b.AddConstInt(i64, 1)
		for range 55 {
			acc = b.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, acc, one.ID()).ID()
			acc = b.AddOp(goir.OpXor, i64, 0, 0, 0, 0, acc, one.ID()).ID()
		}
		b.Set(goir.Ret(acc))
		fn := p.AddFunc(fb)
		c := inline.ComputeCost(fn)
		if !noInline && (c <= inline.DefaultMaxCost || c > inline.DefaultHotMaxCost) {
			t.Fatalf("%s cost = %d, want in (%d, %d]", sym, c, inline.DefaultMaxCost, inline.DefaultHotMaxCost)
		}
	}

	buildMedium("example.com/pgoinl.Medium", false)
	buildMedium("example.com/pgoinl.NoInlineMedium", true)

	// Recursive medium-sized function (must NEVER inline into itself even with PGO).
	symRec := p.AddSymbol("example.com/pgoinl.RecMedium")
	recFB := p.NewFuncBuilder("example.com/pgoinl.RecMedium", sig)
	rb := recFB.NewBlock()
	rRes, _ := rb.AddCall(recFB.InitMem(), symRec, []goir.TypeID{i64}, recFB.Param(0))
	rb.Set(goir.Ret(rRes[0].ID()))
	_ = p.AddFunc(recFB)

	symMed := p.AddSymbol("example.com/pgoinl.Medium")
	symNoInl := p.AddSymbol("example.com/pgoinl.NoInlineMedium")

	// Caller with two call sites to Medium (line 20 = hot, line 50 = cold),
	// plus a call to NoInlineMedium (line 60 = hot in profile, but //go:noinline).
	callerFB := p.NewFuncBuilder("example.com/pgoinl.HotAndColdCaller", sig)
	cb := callerFB.NewBlock()
	v1, m1 := cb.AddCall(callerFB.InitMem(), symMed, []goir.TypeID{i64}, callerFB.Param(0))
	callerFB.Value(v1[0].ID()).Arg(0).SetLoc(goir.SrcLoc{FileIdx: fileIdx, Line: 20, Col: 5})
	v2, m2 := cb.AddCall(m1.ID(), symMed, []goir.TypeID{i64}, v1[0].ID())
	callerFB.Value(v2[0].ID()).Arg(0).SetLoc(goir.SrcLoc{FileIdx: fileIdx, Line: 50, Col: 5})
	v3, _ := cb.AddCall(m2.ID(), symNoInl, []goir.TypeID{i64}, v2[0].ID())
	callerFB.Value(v3[0].ID()).Arg(0).SetLoc(goir.SrcLoc{FileIdx: fileIdx, Line: 60, Col: 5})
	cb.Set(goir.Ret(v3[0].ID()))
	_ = p.AddFunc(callerFB)

	// Separate cold caller whose edge is below the hotness threshold.
	coldFB := p.NewFuncBuilder("example.com/pgoinl.ColdCaller", sig)
	coldB := coldFB.NewBlock()
	cv, _ := coldB.AddCall(coldFB.InitMem(), symMed, []goir.TypeID{i64}, coldFB.Param(0))
	coldB.Set(goir.Ret(cv[0].ID()))
	_ = p.AddFunc(coldFB)

	p.Freeze()
	return p
}

func TestPGOInliningBoostAndDiscipline(t *testing.T) {
	p := buildPGOTestPackage(t)

	// 1. Without PGO: Medium exceeds DefaultMaxCost=80 and stays outlined everywhere.
	workNoPGO := p.Derive()
	if err := inline.Run(workNoPGO, nil, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run without PGO: %v", err)
	}
	workNoPGO.Freeze()
	if n := strings.Count(workNoPGO.Func("example.com/pgoinl.HotAndColdCaller").String(), "Call "); n != 3 {
		t.Fatalf("without PGO expected 3 calls preserved, got %d:\n%s", n, workNoPGO.Func("example.com/pgoinl.HotAndColdCaller").String())
	}

	// 2. Build a synthetic gzipped CPU pprof marking line 20 hot (95%),
	//    line 60 (NoInlineMedium) hot (4%), RecMedium recursive (0.8%),
	//    and ColdCaller -> Medium cold (0.2%).
	rawProf, err := pgo.EncodeSynthetic(pgo.SyntheticSpec{
		Gzip: true,
		Samples: []pgo.SyntheticSample{
			{
				Frames: []pgo.SyntheticFrame{
					{FuncName: "example.com/pgoinl.Medium", Line: 10},
					{FuncName: "example.com/pgoinl.HotAndColdCaller", Line: 20},
				},
				Value: 950,
			},
			{
				Frames: []pgo.SyntheticFrame{
					{FuncName: "example.com/pgoinl.NoInlineMedium", Line: 10},
					{FuncName: "example.com/pgoinl.HotAndColdCaller", Line: 60},
				},
				Value: 40,
			},
			{
				Frames: []pgo.SyntheticFrame{
					{FuncName: "example.com/pgoinl.RecMedium", Line: 5},
					{FuncName: "example.com/pgoinl.RecMedium", Line: 5},
				},
				Value: 8,
			},
			{
				Frames: []pgo.SyntheticFrame{
					{FuncName: "example.com/pgoinl.Medium", Line: 10},
					{FuncName: "example.com/pgoinl.ColdCaller", Line: 90},
				},
				Value: 2,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	prof, err := pgo.ParseBytes(rawProf)
	if err != nil {
		t.Fatal(err)
	}

	// Test both explicit Options.PGO and scoped BindPGO(spec, prof).
	specA, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	specB := *specA

	for _, tc := range []struct {
		name string
		run  func(work *goir.Package) error
	}{
		{
			name: "explicit_options_pgo",
			run: func(work *goir.Package) error {
				return inline.Run(work, nil, inline.Options{
					MaxCost: inline.DefaultMaxCost,
					PGO:     prof,
				})
			},
		},
		{
			name: "bound_target_spec_pgo",
			run: func(work *goir.Package) error {
				unbind := inline.BindPGO(&specB, prof)
				defer unbind()
				return inline.Run(work, nil, inline.Options{
					Target:  &specB,
					MaxCost: inline.DefaultMaxCost,
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := p.Derive()
			if err := tc.run(work); err != nil {
				t.Fatalf("inline.Run: %v", err)
			}
			if err := work.Verify(); err != nil {
				t.Fatalf("work.Verify: %v", err)
			}
			work.Freeze()

			hotDump := work.Func("example.com/pgoinl.HotAndColdCaller").String()
			// Line 20 Medium call MUST be inlined; line 50 cold Medium call and line 60 NoInlineMedium MUST remain.
			if got := strings.Count(hotDump, "[example.com/pgoinl.Medium]"); got != 1 {
				t.Fatalf("expected exactly 1 remaining Medium call (line 50 cold site), got %d:\n%s", got, hotDump)
			}
			if !strings.Contains(hotDump, "[example.com/pgoinl.NoInlineMedium]") {
				t.Fatalf("NoInlineMedium must never be inlined even when PGO-hot:\n%s", hotDump)
			}
			// ColdCaller's 0.2% edge must remain out-of-line.
			coldDump := work.Func("example.com/pgoinl.ColdCaller").String()
			if !strings.Contains(coldDump, "[example.com/pgoinl.Medium]") {
				t.Fatalf("ColdCaller must keep Medium out-of-line:\n%s", coldDump)
			}
			// Recursive function must remain recursive.
			recDump := work.Func("example.com/pgoinl.RecMedium").String()
			if !strings.Contains(recDump, "[example.com/pgoinl.RecMedium]") {
				t.Fatalf("RecMedium must not inline itself:\n%s", recDump)
			}
		})
	}

	// After unbind, specB must no longer see the bound PGO profile.
	workAfterUnbind := p.Derive()
	if err := inline.Run(workAfterUnbind, nil, inline.Options{
		Target:  &specB,
		MaxCost: inline.DefaultMaxCost,
	}); err != nil {
		t.Fatal(err)
	}
	workAfterUnbind.Freeze()
	if got := strings.Count(workAfterUnbind.Func("example.com/pgoinl.HotAndColdCaller").String(), "[example.com/pgoinl.Medium]"); got != 2 {
		t.Fatalf("after unbind expected both Medium calls preserved, got %d", got)
	}
}
