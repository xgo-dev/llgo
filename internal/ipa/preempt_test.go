package ipa_test

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func TestLoopPreemptIPAAndCodecRoundTrip(t *testing.T) {
	salt := sha256.Sum256([]byte("test-salt"))
	makeSummaries := func(rtInit goir.RuntimeInitFlags) []*goir.RawSummary {
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.Spin", HasLoop: true, SuppressLoopPreempt: true},
			},
			Reach: &goir.ReachSummary{InitPure: true},
		}
		userSum := &goir.RawSummary{
			PkgPath: "example.com/user",
			Funcs: []goir.FuncSummary{
				{
					Sym:         "example.com/user.Loop",
					HasLoop:     true,
					DirectCalls: []string{"runtime.Spin"},
				},
				{
					Sym:                 "example.com/user.NoSplitLoop",
					HasLoop:             true,
					SuppressLoopPreempt: true,
					InlineCandidate:     true,
					InlineBodyHash:      sha256.Sum256([]byte("nosplit-loop")),
				},
				{
					Sym:             "example.com/user.NoSuspendLoop",
					HasLoop:         true,
					LoopsNoSuspend:  true,
					InlineCandidate: true,
					InlineBodyHash:  sha256.Sum256([]byte("nosuspend-loop")),
				},
			},
			Reach: &goir.ReachSummary{InitPure: true},
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"example.com/user.Loop", "example.com/user.NoSplitLoop", "example.com/user.NoSuspendLoop"},
					ReachUses:   goir.ReachUses{RuntimeInit: rtInit},
				},
			},
			Reach: &goir.ReachSummary{
				Imports:  []string{"example.com/user"},
				InitPure: true,
			},
		}
		return []*goir.RawSummary{rtSum, userSum, mainSum}
	}

	// 1. PlanKey changes when EnableLoopPreempt toggles.
	deps := map[string][32]byte{"example.com/user": sha256.Sum256([]byte("u"))}
	entry := sha256.Sum256([]byte("m"))
	kOff := ipa.PlanKey(deps, entry, ipa.PlanOptions{EntryID: "main", EnableLoopPreempt: false, BuildConfigSalt: salt})
	kOn := ipa.PlanKey(deps, entry, ipa.PlanOptions{EntryID: "main", EnableLoopPreempt: true, BuildConfigSalt: salt})
	if kOff == kOn {
		t.Fatal("PlanKey must distinguish EnableLoopPreempt=false vs true")
	}

	// 2. Without UsesGoSpawn (even with channel-only UsesConcurrency), EnableLoopPreempt=true stays inactive.
	factsSingle := ipa.Analyze(makeSummaries(goir.UsesConcurrency), ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   salt,
	})
	if factsSingle.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == false without UsesGoSpawn")
	}
	if factsSingle.Func("example.com/user.Loop").MaySuspend() {
		t.Fatal("user.Loop must not be MaySuspend when LoopPreemptActive == false")
	}

	// 3. With UsesGoSpawn, EnableLoopPreempt=true activates loop preemption on user.Loop
	//    and propagates MaySuspend to main.main, while keeping runtime.Spin and NoSplitLoop non-suspending.
	sumsConc := makeSummaries(goir.UsesConcurrency | goir.UsesGoSpawn)
	factsConc := ipa.Analyze(sumsConc, ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   salt,
	})
	if !factsConc.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == true with UsesGoSpawn")
	}
	if !factsConc.Func("example.com/user.Loop").MaySuspend() {
		t.Fatal("expected user.Loop MaySuspend == true")
	}
	if !factsConc.Func("main.main").MaySuspend() {
		t.Fatal("expected main.main MaySuspend == true via user.Loop")
	}
	if factsConc.Func("runtime.Spin").MaySuspend() {
		t.Fatal("runtime.Spin must stay MaySuspend == false")
	}
	if factsConc.Func("example.com/user.NoSplitLoop").MaySuspend() {
		t.Fatal("NoSplitLoop (SuppressLoopPreempt) must stay MaySuspend == false")
	}
	noSuspFF := factsConc.Func("example.com/user.NoSuspendLoop")
	if noSuspFF.MaySuspend() {
		t.Fatal("NoSuspendLoop (LoopsNoSuspend) must stay MaySuspend == false")
	}
	if !noSuspFF.MaySafepoint() {
		t.Fatal("NoSuspendLoop (LoopsNoSuspend) must keep MaySafepoint == true for GC STW soundness")
	}

	// 4. SliceHash for example.com/user must differ between inactive and active loop preemption.
	if factsSingle.SliceHash("example.com/user") == factsConc.SliceHash("example.com/user") {
		t.Fatal("SliceHash must invalidate when LoopPreemptActive changes")
	}

	// 5. Binary codec round-trip preserves LoopPreemptActive and SuppressLoopPreempt on inline summaries.
	raw, err := factsConc.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	dec, err := ipa.UnmarshalProgramFacts(raw)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	if !dec.LoopPreemptActive() {
		t.Fatal("decoded ProgramFacts lost LoopPreemptActive == true")
	}
	inl, ok := dec.InlineCandidate("example.com/user.NoSplitLoop")
	if !ok || !inl.SuppressLoopPreempt {
		t.Fatalf("decoded InlineCandidate lost SuppressLoopPreempt: ok=%v fs=%+v", ok, inl)
	}
	inlNS, ok := dec.InlineCandidate("example.com/user.NoSuspendLoop")
	if !ok || !inlNS.LoopsNoSuspend {
		t.Fatalf("decoded InlineCandidate lost LoopsNoSuspend: ok=%v fs=%+v", ok, inlNS)
	}
	if dec.ComputeSliceHash(sumsConc[1], salt) != factsConc.SliceHash("example.com/user") {
		t.Fatal("decoded SliceHash mismatch")
	}
}

func TestLoopPreemptPrecisionOSFinalizerAndAllMT(t *testing.T) {
	salt := sha256.Sum256([]byte("preempt-precision-salt"))

	build := func(boxWaitGroup, userFinalizer bool) []*goir.RawSummary {
		var mainBoxed []string
		mainCalls := []string{"os.newFile", "reflect.ValueOf", "sync.touch", "(*unique.canonMap[net/netip.addrDetail]).LoadOrStore"}
		if boxWaitGroup {
			mainBoxed = append(mainBoxed, `*N("sync.WaitGroup")`)
		} else {
			mainBoxed = append(mainBoxed, `N("main.Item")`)
		}
		if userFinalizer {
			mainCalls = append(mainCalls, "main.registerCleanup")
		}
		osSum := &goir.RawSummary{
			PkgPath: "os",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "os.newFile",
					DirectCalls: []string{"runtime.SetFinalizer"},
					ReachUses:   goir.ReachUses{RuntimeInit: goir.UsesGoSpawn | goir.UsesConcurrency},
				},
				{
					Sym:         "(*os.file).close",
					DirectCalls: []string{"runtime.SetFinalizer"},
					ReachUses:   goir.ReachUses{RuntimeInit: goir.UsesGoSpawn | goir.UsesConcurrency},
				},
			},
		}
		uniqueSum := &goir.RawSummary{
			PkgPath: "unique",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "(*unique.canonMap[net/netip.addrDetail]).LoadOrStore",
					DirectCalls: []string{"runtime.gcAddCleanup"},
					ReachUses:   goir.ReachUses{RuntimeInit: goir.UsesGoSpawn | goir.UsesConcurrency},
				},
			},
		}
		syncSum := &goir.RawSummary{
			PkgPath: "sync",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "sync.touch"},
				{
					// Reproduces Go 1.27 sync.WaitGroup.Add -> abi.Escape[*sync.WaitGroup]
					// circular self-boxing under allMTActivated!
					Sym:         "(*sync.WaitGroup).Add",
					DirectCalls: []string{"internal/abi.Escape[*sync.WaitGroup]"},
				},
				{
					Sym:        "internal/abi.Escape[*sync.WaitGroup]",
					BoxedTypes: []string{`*N("sync.WaitGroup")`},
				},
				{
					Sym:         "(*sync.WaitGroup).Go",
					DirectCalls: []string{"(*sync.WaitGroup).Add", "runtime.newproc"},
					ReachUses:   goir.ReachUses{RuntimeInit: goir.UsesGoSpawn | goir.UsesConcurrency},
				},
			},
		}
		reflectSum := &goir.RawSummary{
			PkgPath: "reflect",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:       "reflect.ValueOf",
					ReachUses: goir.ReachUses{UsesReflect: true},
				},
			},
		}
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.SetFinalizer"},
				{Sym: "runtime.gcAddCleanup"},
				{Sym: "runtime.newproc"},
			},
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"os", "unique", "sync", "reflect", "runtime"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: append(mainCalls, "main.hotLoop"),
					BoxedTypes:  mainBoxed,
				},
				{
					Sym:     "main.hotLoop",
					HasLoop: true,
				},
				{
					Sym:         "main.registerCleanup",
					DirectCalls: []string{"runtime.SetFinalizer"},
					ReachUses:   goir.ReachUses{RuntimeInit: goir.UsesGoSpawn | goir.UsesConcurrency},
				},
			},
		}
		return []*goir.RawSummary{mainSum, osSum, uniqueSum, syncSum, reflectSum, rtSum}
	}

	// 1. Single-goroutine program importing os + reflect + sync (unboxed WaitGroup):
	//    unboxed (*sync.WaitGroup).Go stays pruned in the closed type domain and LoopPreemptActive == false!
	pfSingle := ipa.Analyze(build(false, false), ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   salt,
	})
	if pfSingle.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == false for os.newFile + unboxed (*sync.WaitGroup).Go")
	}
	if pfSingle.Func("(*sync.WaitGroup).Go").Reachable() {
		t.Fatal("unboxed (*sync.WaitGroup).Go must stay pruned in closed type domain")
	}
	if pfSingle.Func("main.hotLoop").MaySuspend() {
		t.Fatal("main.hotLoop must stay MaySuspend == false when LoopPreemptActive == false")
	}

	// 2. Boxing *sync.WaitGroup under reflect makes (*sync.WaitGroup).Go reflect-callable -> active!
	pfBoxed := ipa.Analyze(build(true, false), ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   salt,
	})
	if !pfBoxed.Func("(*sync.WaitGroup).Go").Reachable() {
		t.Fatal("boxed (*sync.WaitGroup).Go must become Reachable under reflect")
	}
	if !pfBoxed.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == true when *sync.WaitGroup is boxed under reflect")
	}
	if !pfBoxed.Func("main.hotLoop").MaySuspend() {
		t.Fatal("main.hotLoop must flip to MaySuspend == true when *sync.WaitGroup is reflect-callable")
	}

	// 3. User runtime.SetFinalizer activates LoopPreemptActive == true!
	pfFinal := ipa.Analyze(build(false, true), ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   salt,
	})
	if !pfFinal.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == true when user code calls runtime.SetFinalizer")
	}
}

func TestPureStdIntrinsicsNeverSuspend(t *testing.T) {
	salt := sha256.Sum256([]byte("pure-std-intrinsics-salt"))
	mathSum := &goir.RawSummary{
		PkgPath: "math",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "math.Sqrt", DirectCalls: []string{"math.sqrt"}},
			{Sym: "math.sqrt", HasLoop: true},
			{Sym: "math.Abs"},
			{Sym: "math.Floor", DirectCalls: []string{"math.archFloor"}},
			{Sym: "math.archFloor", IsDecl: true, LocalMayPanic: true},
		},
	}
	simdSum := &goir.RawSummary{
		PkgPath: "simd/archsimd",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "(simd/archsimd.Int32x4).Add", IsDecl: true, LocalMayPanic: true},
		},
	}
	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"math", "simd/archsimd"}},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"main.advanceBodies", "main.numericOps", "main.vecAdd"},
				ReachUses:   goir.ReachUses{RuntimeInit: goir.UsesGoSpawn | goir.UsesConcurrency},
			},
			{
				Sym:            "main.advanceBodies",
				HasLoop:        true,
				LoopsNoSuspend: true,
				DirectCalls:    []string{"math.Sqrt", "math.Abs"},
			},
			{
				Sym:         "main.numericOps",
				DirectCalls: []string{"math.Sqrt", "math.Abs", "math.Floor", "math/bits.TrailingZeros64"},
			},
			{
				Sym:         "main.vecAdd",
				DirectCalls: []string{"(simd/archsimd.Int32x4).Add"},
			},
		},
	}

	pf := ipa.Analyze([]*goir.RawSummary{mainSum, mathSum, simdSum}, ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   salt,
	})
	if !pf.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == true")
	}
	for _, sym := range []string{"math.Sqrt", "math.Abs", "math.Floor", "(simd/archsimd.Int32x4).Add"} {
		ff := pf.Func(sym)
		if ff.MaySuspend() || ff.MaySafepoint() || ff.MayPanic() || !ff.IsPureLeaf() {
			t.Fatalf("%s must be pure leaf non-suspending intrinsic: susp=%v sp=%v panic=%v pure=%v",
				sym, ff.MaySuspend(), ff.MaySafepoint(), ff.MayPanic(), ff.IsPureLeaf())
		}
	}
	if pf.Func("main.advanceBodies").MaySuspend() {
		t.Fatal("main.advanceBodies (bounded loop + math.Sqrt/Abs) must stay MaySuspend == false")
	}
	if pf.Func("main.numericOps").MaySuspend() || pf.Func("main.numericOps").MaySafepoint() {
		t.Fatal("main.numericOps calling math.Sqrt/Abs/Floor/bits must be non-suspending, non-safepoint")
	}
	if pf.Func("main.vecAdd").MaySuspend() || pf.Func("main.vecAdd").MaySafepoint() {
		t.Fatal("main.vecAdd calling archsimd.Int32x4.Add must be non-suspending, non-safepoint")
	}
}
