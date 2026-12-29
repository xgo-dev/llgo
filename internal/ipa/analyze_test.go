package ipa

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

func TestAnalyzeClosedWorldRTAMonoBiPolyAndDeadImplPruning(t *testing.T) {
	const (
		slotMono = "I.Mono#0"
		slotBi   = "I.Bi#0"
		slotPoly = "I.Poly#0"
		slotDead = "I.Uncalled#0"
	)
	salt := sha256.Sum256([]byte("rta-closed-v1"))

	app := &goir.RawSummary{
		PkgPath: "app",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{
				Sym:            "app.main",
				IsRoot:         true,
				DirectCalls:    []string{"dep.UseAll"},
				IfaceCallSlots: []string{slotMono},
			},
			{
				Sym:         "app.dead",
				DirectCalls: []string{"deadpkg.BoxExtra"},
			},
		},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: slotMono, ConcreteMethod: "(*impl.A).Mono"},
			{SlotKey: slotBi, ConcreteMethod: "(*impl.B2).Bi"},
			{SlotKey: slotBi, ConcreteMethod: "(*impl.B1).Bi"},
			{SlotKey: slotPoly, ConcreteMethod: "(*impl.P3).Poly"},
			{SlotKey: slotPoly, ConcreteMethod: "(*impl.P1).Poly"},
			{SlotKey: slotPoly, ConcreteMethod: "(*impl.P2).Poly"},
			{SlotKey: slotDead, ConcreteMethod: "(*impl.OnlyBoxed).Uncalled"},
		},
	}
	dep := &goir.RawSummary{
		PkgPath: "dep",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "dep.UseAll", IfaceCallSlots: []string{slotBi, slotPoly}},
			{Sym: "dep.DeadHelper", LocalSuspend: true},
		},
	}
	// deadpkg is only referenced by dead app.dead: its BoxedImpls MUST NOT pollute slotMono!
	deadPkg := &goir.RawSummary{
		PkgPath: "deadpkg",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "deadpkg.BoxExtra"}},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: slotMono, ConcreteMethod: "(*impl.DeadBoxed).Mono"},
		},
	}
	implPkg := &goir.RawSummary{
		PkgPath: "impl",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "(*impl.A).Mono", Escape: goir.LocalEscape{NoEscapeParamMask: 0b11, ReadOnlyParamMask: 0b10}},
			// Unboxed implementation: NEVER appears in any BoxedImpls -> must stay pruned.
			{Sym: "(*impl.Unboxed).Mono", LocalSuspend: true, LocalSafepoint: true},
			// Boxed only inside unreachable deadpkg -> must stay pruned.
			{Sym: "(*impl.DeadBoxed).Mono", LocalSuspend: true, LocalSafepoint: true},
			{Sym: "(*impl.B1).Bi", Escape: goir.LocalEscape{NoEscapeParamMask: 0b11, ReadOnlyParamMask: 0b10}},
			{Sym: "(*impl.B2).Bi", LocalSafepoint: true, Escape: goir.LocalEscape{NoEscapeParamMask: 0b01}},
			{Sym: "(*impl.P1).Poly", Escape: goir.LocalEscape{NoEscapeParamMask: 0b111, ReadOnlyParamMask: 0b110}},
			{Sym: "(*impl.P2).Poly", Escape: goir.LocalEscape{NoEscapeParamMask: 0b011, ReadOnlyParamMask: 0b010}},
			{Sym: "(*impl.P3).Poly", LocalSuspend: true, Escape: goir.LocalEscape{NoEscapeParamMask: 0b101, ReadOnlyParamMask: 0b010}},
			{Sym: "(*impl.OnlyBoxed).Uncalled"},
		},
	}

	pf := Analyze([]*goir.RawSummary{app, dep, deadPkg, implPkg}, PlanOptions{
		EntryID:         "app",
		BuildConfigSalt: salt,
	})

	// Monomorphic slot: only (*impl.A).Mono (neither Unboxed nor DeadBoxed included).
	if mono, ok := pf.IfaceSlot(slotMono).MonomorphicTarget(); !ok || mono != "(*impl.A).Mono" {
		t.Fatalf("slotMono MonomorphicTarget() = (%q, %v), want (%q, true)", mono, ok, "(*impl.A).Mono")
	}
	if _, ok := pf.IfaceSlot(slotMono).BimorphicTargets(); ok {
		t.Fatal("slotMono unexpectedly reported BimorphicTargets")
	}
	if !pf.Func("(*impl.A).Mono").Reachable() || !pf.Func("(*impl.A).Mono").IsPureLeaf() {
		t.Fatal("(*impl.A).Mono should be reachable pure leaf")
	}
	for _, deadSym := range []string{"app.dead", "dep.DeadHelper", "deadpkg.BoxExtra", "(*impl.Unboxed).Mono", "(*impl.DeadBoxed).Mono", "(*impl.OnlyBoxed).Uncalled"} {
		if pf.Func(deadSym).Reachable() {
			t.Fatalf("expected %s to be pruned (Reachable=false)", deadSym)
		}
	}
	if dpk, ok := pf.PkgFacts("deadpkg"); !ok || dpk.Reachable {
		t.Fatalf("expected deadpkg unreachable, got (%+v, %v)", dpk, ok)
	}

	// Bimorphic slot: sorted ascending [B1, B2].
	if _, ok := pf.IfaceSlot(slotBi).MonomorphicTarget(); ok {
		t.Fatal("slotBi unexpectedly reported MonomorphicTarget")
	}
	bi, ok := pf.IfaceSlot(slotBi).BimorphicTargets()
	if !ok || bi != [2]string{"(*impl.B1).Bi", "(*impl.B2).Bi"} {
		t.Fatalf("slotBi BimorphicTargets() = (%v, %v), want ([B1 B2], true)", bi, ok)
	}
	biEsc := pf.IfaceSlot(slotBi).Escape()
	if !biEsc.Known() || biEsc.ParamEscapes(0) || !biEsc.ParamEscapes(1) || biEsc.ParamReadOnly(1) {
		t.Fatalf("slotBi escape meet mismatch: known=%v esc0=%v esc1=%v ro1=%v",
			biEsc.Known(), biEsc.ParamEscapes(0), biEsc.ParamEscapes(1), biEsc.ParamReadOnly(1))
	}

	// Polymorphic slot (3 targets): neither mono nor bi; all 3 reachable; escape is 3-way meet.
	if _, ok := pf.IfaceSlot(slotPoly).MonomorphicTarget(); ok {
		t.Fatal("slotPoly must not report MonomorphicTarget")
	}
	if _, ok := pf.IfaceSlot(slotPoly).BimorphicTargets(); ok {
		t.Fatal("slotPoly must not report BimorphicTargets")
	}
	for _, sym := range []string{"(*impl.P1).Poly", "(*impl.P2).Poly", "(*impl.P3).Poly"} {
		if !pf.Func(sym).Reachable() {
			t.Fatalf("polymorphic target %s must be reachable", sym)
		}
	}
	polyEsc := pf.IfaceSlot(slotPoly).Escape()
	// NoEscape intersection: 0b111 & 0b011 & 0b101 = 0b001 (only param 0).
	// ReadOnly intersection: 0b110 & 0b010 & 0b010 = 0b010 (only param 1).
	if !polyEsc.Known() || polyEsc.ParamEscapes(0) || !polyEsc.ParamEscapes(1) || !polyEsc.ParamEscapes(2) ||
		polyEsc.ParamReadOnly(0) || !polyEsc.ParamReadOnly(1) || polyEsc.ParamReadOnly(2) {
		t.Fatalf("slotPoly 3-way escape meet mismatch: known=%v esc=(%v,%v,%v) ro=(%v,%v,%v)",
			polyEsc.Known(),
			polyEsc.ParamEscapes(0), polyEsc.ParamEscapes(1), polyEsc.ParamEscapes(2),
			polyEsc.ParamReadOnly(0), polyEsc.ParamReadOnly(1), polyEsc.ParamReadOnly(2))
	}

	// Transitive suspension from (*impl.P3).Poly -> slotPoly -> dep.UseAll -> app.main.
	for _, sym := range []string{"dep.UseAll", "app.main"} {
		ff := pf.Func(sym)
		if !ff.MaySuspend() || !ff.MaySafepoint() {
			t.Fatalf("expected %s to inherit MaySuspend/MaySafepoint from (*impl.P3).Poly", sym)
		}
	}
}

func TestAnalyzeMultiHopRTAAndNeedsAllMethodTables(t *testing.T) {
	salt := sha256.Sum256([]byte("multihop-rta-v1"))
	makeSums := func(useReflect bool, deadReflect bool) []*goir.RawSummary {
		return []*goir.RawSummary{
			{
				PkgPath: "app",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs: []goir.FuncSummary{
					{
						Sym:            "app.main",
						IsRoot:         true,
						IfaceCallSlots: []string{"I.M"},
						ReachUses:      goir.ReachUses{UsesReflect: useReflect},
					},
					{
						Sym:       "app.dead",
						ReachUses: goir.ReachUses{UsesReflect: deadReflect, RuntimeInit: goir.UsesConcurrency},
					},
				},
				BoxedImpls: []goir.IfaceImpl{
					{SlotKey: "I.M", ConcreteMethod: "(*hop1.A).M"},
					{SlotKey: "Unused.U", ConcreteMethod: "(*hop1.ReflectOnly).U"},
				},
			},
			{
				PkgPath: "hop1",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs: []goir.FuncSummary{
					{Sym: "(*hop1.A).M", IfaceCallSlots: []string{"J.N"}},
					{Sym: "(*hop1.ReflectOnly).U"},
				},
				BoxedImpls: []goir.IfaceImpl{
					{SlotKey: "J.N", ConcreteMethod: "(*hop2.B).N"},
				},
			},
			{
				PkgPath: "hop2",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs: []goir.FuncSummary{
					{Sym: "(*hop2.B).N", LocalSuspend: true},
				},
			},
		}
	}

	// Dead function with UsesReflect must NOT force NeedsAllMethodTables or retain ReflectOnly.U.
	pfNoReflect := Analyze(makeSums(false, true), PlanOptions{EntryID: "app", BuildConfigSalt: salt})
	if pfNoReflect.ProgramCaps().NeedsAllMethodTables() {
		t.Fatal("dead function UsesReflect must not trigger NeedsAllMethodTables")
	}
	if pfNoReflect.ProgramCaps().RuntimeInitFlags&goir.UsesConcurrency != 0 {
		t.Fatal("dead function UsesConcurrency must not pollute RuntimeInitFlags")
	}
	if pfNoReflect.Func("(*hop1.ReflectOnly).U").Reachable() {
		t.Fatal("uncalled ReflectOnly.U should stay pruned when NeedsAllMethodTables=false")
	}
	// Multi-hop RTA must discover (*hop2.B).N through hop1.BoxedImpls and propagate MaySuspend back to app.main.
	if !pfNoReflect.Func("(*hop2.B).N").Reachable() {
		t.Fatal("multi-hop RTA missed (*hop2.B).N")
	}
	if !pfNoReflect.Func("app.main").MaySuspend() || !pfNoReflect.Func("(*hop1.A).M").MaySuspend() {
		t.Fatal("multi-hop RTA failed to propagate MaySuspend back to app.main")
	}

	// Live UsesReflect must force NeedsAllMethodTables=true, retain ReflectOnly.U, and set UsesPanic|UsesAlloc.
	pfReflect := Analyze(makeSums(true, false), PlanOptions{EntryID: "app", BuildConfigSalt: salt})
	if !pfReflect.ProgramCaps().NeedsAllMethodTables() {
		t.Fatal("live UsesReflect must set NeedsAllMethodTables=true")
	}
	if !pfReflect.Func("(*hop1.ReflectOnly).U").Reachable() {
		t.Fatal("NeedsAllMethodTables=true must retain boxed (*hop1.ReflectOnly).U")
	}
	wantFlags := goir.UsesPanic | goir.UsesAlloc
	if pfReflect.ProgramCaps().RuntimeInitFlags&wantFlags != wantFlags {
		t.Fatalf("UsesReflect must imply UsesPanic|UsesAlloc, got %v", pfReflect.ProgramCaps().RuntimeInitFlags)
	}
	if pfNoReflect.SliceHash("hop1") == pfReflect.SliceHash("hop1") {
		t.Fatal("NeedsAllMethodTables flip must invalidate hop1 SliceHash")
	}
}

func TestAnalyzeOpenWorldPluginHostVectorAndBimorphicGuard(t *testing.T) {
	salt := sha256.Sum256([]byte("analyze-open-world-v1"))
	app := &goir.RawSummary{
		PkgPath: "app",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "app.F", DirectCalls: []string{"dep.G"}},
			{Sym: "app.CallBi", IfaceCallSlots: []string{"I.Bi"}},
		},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "I.M", ConcreteMethod: "impl.A.M"},
			{SlotKey: "I.Bi", ConcreteMethod: "impl.A.Bi"},
			{SlotKey: "I.Bi", ConcreteMethod: "impl.B.Bi"},
		},
	}
	dep := &goir.RawSummary{
		PkgPath: "dep",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "dep.G", IfaceCallSlots: []string{"I.M"}}},
	}
	impl := &goir.RawSummary{
		PkgPath: "impl",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "impl.A.M", Escape: goir.LocalEscape{NoEscapeParamMask: 1 << 0}},
			{Sym: "impl.A.Bi"},
			{Sym: "impl.B.Bi"},
		},
	}
	sums := []*goir.RawSummary{app, dep, impl}

	pfClosed := Analyze(sums, PlanOptions{EntryID: "app", BuildConfigSalt: salt})
	if err := verifyPropagationVector(
		pfClosed,
		false,
		[]expectedFuncProp{
			{sym: "impl.A.M", maySuspend: false, maySafepoint: false},
			{sym: "dep.G", maySuspend: false, maySafepoint: false},
			{sym: "app.F", maySuspend: false, maySafepoint: false},
		},
		[]expectedIfaceSlot{
			{slot: "I.M", wantMono: true, monoSym: "impl.A.M", wantBi: false},
			{slot: "I.Bi", wantMono: false, wantBi: true},
		},
	); err != nil {
		t.Fatalf("Analyze closed-world vector failed: %v", err)
	}

	pfOpen := Analyze(sums, PlanOptions{
		EntryID:             "app",
		PluginHostOpenWorld: true,
		BuildConfigSalt:     salt,
	})
	if err := verifyPropagationVector(
		pfOpen,
		true,
		[]expectedFuncProp{
			{sym: "impl.A.M", maySuspend: false, maySafepoint: false},
			{sym: "dep.G", maySuspend: true, maySafepoint: true},
			{sym: "app.F", maySuspend: true, maySafepoint: true},
			{sym: "app.CallBi", maySuspend: true, maySafepoint: true},
		},
		[]expectedIfaceSlot{
			{slot: "I.M", wantMono: false, wantBi: false},
			{slot: "I.Bi", wantMono: false, wantBi: false},
		},
	); err != nil {
		t.Fatalf("Analyze open-world vector failed: %v", err)
	}
	if pfOpen.IfaceSlot("I.M").Escape().Known() {
		t.Fatal("open-world IfaceSlot.Escape() must remain conservative unknown")
	}
	if pfOpen.SliceHash("dep") == pfClosed.SliceHash("dep") {
		t.Fatal("open-world toggle failed to invalidate dep SliceHash")
	}
	if pfOpen.SliceHash("app") == pfClosed.SliceHash("app") {
		t.Fatal("open-world transitive propagation failed to invalidate app SliceHash")
	}
}

func TestAnalyzeFactoryReturnSpecializationAndInvalidation(t *testing.T) {
	const writeSlot = "hash.Hash.Write([]u8->int,error,)#0"
	salt := sha256.Sum256([]byte("factory-devirt-v1"))

	build := func(factoryRetType string, openWorld bool, sharedStd []string) *ProgramFacts {
		app := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:            "app.main",
					IsRoot:         true,
					DirectCalls:    []string{"factory.NewHash", "factory.NewVal", "std/io.UseFactory"},
					IfaceCallSlots: []string{writeSlot},
				},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: writeSlot, ConcreteMethod: "(*hash.SHA256).Write"},
				{SlotKey: writeSlot, ConcreteMethod: "(*hash.SHA512).Write"},
				{SlotKey: writeSlot, ConcreteMethod: "(*hash.MD5).Write"},
				{SlotKey: writeSlot, ConcreteMethod: "(hash.ValReader).Write"},
				{SlotKey: writeSlot, ConcreteMethod: "(*hash.PtrOnly).Write"},
			},
		}
		stdIO := &goir.RawSummary{
			PkgPath: "std/io",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:            "std/io.UseFactory",
					DirectCalls:    []string{"factory.NewHash"},
					IfaceCallSlots: []string{writeSlot},
				},
			},
		}
		factory := &goir.RawSummary{
			PkgPath: "factory",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "factory.NewHash", FactoryReturnType: factoryRetType},
				// Value type hash.PtrOnly must NOT match (*hash.PtrOnly).Write;
				// pointer type *hash.ValReader DOES match promoted (hash.ValReader).Write.
				{Sym: "factory.NewVal", FactoryReturnType: "*hash.ValReader"},
				{Sym: "factory.NewBadVal", FactoryReturnType: "hash.PtrOnly", IsRoot: true},
			},
		}
		hashPkg := &goir.RawSummary{
			PkgPath: "hash",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "(*hash.SHA256).Write"},
				{Sym: "(*hash.SHA512).Write"},
				{Sym: "(*hash.MD5).Write"},
				{Sym: "(hash.ValReader).Write"},
				{Sym: "(*hash.PtrOnly).Write"},
			},
		}
		return Analyze([]*goir.RawSummary{app, stdIO, factory, hashPkg}, PlanOptions{
			EntryID:             "app",
			KeepAllSafeStd:      sharedStd,
			PluginHostOpenWorld: openWorld,
			BuildConfigSalt:     salt,
		})
	}

	pf256 := build("*hash.SHA256", false, []string{"std/io"})
	pf512 := build("*hash.SHA512", false, []string{"std/io"})
	pfOpen := build("*hash.SHA256", true, []string{"std/io"})

	// Globally polymorphic slot (5 implementations): no mono/bi devirt.
	if _, ok := pf256.IfaceSlot(writeSlot).MonomorphicTarget(); ok {
		t.Fatal("expected globally polymorphic writeSlot to have no MonomorphicTarget")
	}
	if _, ok := pf256.IfaceSlot(writeSlot).BimorphicTargets(); ok {
		t.Fatal("expected globally polymorphic writeSlot to have no BimorphicTargets")
	}

	// Factory specialization devirtualizes factory.NewHash -> (*hash.SHA256).Write for user app!
	if tgt, ok := pf256.FactoryMethodForPkg("app", "factory.NewHash", writeSlot); !ok || tgt != "(*hash.SHA256).Write" {
		t.Fatalf("app FactoryMethodForPkg = (%q, %v), want ((*hash.SHA256).Write, true)", tgt, ok)
	}
	// Promoted value-receiver method on *hash.ValReader resolves cleanly.
	if tgt, ok := pf256.FactoryMethodForPkg("app", "factory.NewVal", writeSlot); !ok || tgt != "(hash.ValReader).Write" {
		t.Fatalf("promoted value-receiver factory = (%q, %v), want ((hash.ValReader).Write, true)", tgt, ok)
	}
	// Non-pointer value receiver hash.PtrOnly must NOT match (*hash.PtrOnly).Write.
	if tgt, ok := pf256.FactoryMethodForPkg("app", "factory.NewBadVal", writeSlot); ok {
		t.Fatalf("value receiver unexpectedly matched pointer method: %q", tgt)
	}

	// Shared stdlib package MUST disable factory devirtualization.
	if tgt, ok := pf256.FactoryMethodForPkg("std/io", "factory.NewHash", writeSlot); ok {
		t.Fatalf("shared stdlib std/io must not devirtualize via FactoryMethodForPkg, got %q", tgt)
	}
	// Open-world plugin host MUST disable factory devirtualization completely.
	if tgt, ok := pfOpen.FactoryMethod("factory.NewHash", writeSlot); ok {
		t.Fatalf("open-world host must disable FactoryMethod, got %q", tgt)
	}
	if tgt, ok := pfOpen.FactoryMethodForPkg("app", "factory.NewHash", writeSlot); ok {
		t.Fatalf("open-world host must disable FactoryMethodForPkg, got %q", tgt)
	}

	// Changing factory return type (*hash.SHA256 -> *hash.SHA512) MUST invalidate app SliceHash
	// while preserving shared stdlib std/io SliceHash!
	if tgt, ok := pf512.FactoryMethodForPkg("app", "factory.NewHash", writeSlot); !ok || tgt != "(*hash.SHA512).Write" {
		t.Fatalf("pf512 FactoryMethodForPkg = (%q, %v), want ((*hash.SHA512).Write, true)", tgt, ok)
	}
	if pf256.SliceHash("app") == pf512.SliceHash("app") {
		t.Fatal("changing factory return type failed to invalidate caller app SliceHash")
	}
	if pf256.SliceHash("std/io") != pf512.SliceHash("std/io") {
		t.Fatal("changing factory return type unnecessarily invalidated shared stdlib std/io SliceHash")
	}
}

func TestAnalyzeSharedStdlibReuseAndInvalidation(t *testing.T) {
	salt := sha256.Sum256([]byte("analyze-shared-std-v1"))
	const slot = "io.Reader.Read"

	stdHTTP := &goir.RawSummary{
		PkgPath: "std/http",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "std/http.Serve", DirectCalls: []string{"std/io.Copy"}},
			{Sym: "std/http.UnusedByEntryA"},
		},
	}
	stdIO := &goir.RawSummary{
		PkgPath: "std/io",
		Reach: &goir.ReachSummary{
			InitPure: true,
			InitStmts: []goir.InitStmtSummary{
				{Pure: true, Defines: []string{"std/io.ErrEOF"}},
			},
		},
		Funcs: []goir.FuncSummary{
			{Sym: "std/io.Copy", IfaceCallSlots: []string{slot}},
			{Sym: "std/io.Extra", DataRefs: []string{"std/io.ErrEOF"}},
		},
	}
	stdUnused := &goir.RawSummary{
		PkgPath: "std/unused",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "std/unused.Dead"}},
	}
	entryA := &goir.RawSummary{
		PkgPath: "entryA",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "entryA.main", IsRoot: true, DirectCalls: []string{"std/http.Serve"}, IfaceCallSlots: []string{slot}},
		},
		BoxedImpls: []goir.IfaceImpl{{SlotKey: slot, ConcreteMethod: "impl.A.Read"}},
	}
	entryB := &goir.RawSummary{
		PkgPath: "entryB",
		Reach:   &goir.ReachSummary{InitPure: true, ReachUses: goir.ReachUses{UsesReflect: true}},
		Funcs: []goir.FuncSummary{
			{Sym: "entryB.main", IsRoot: true, DirectCalls: []string{"std/http.Serve", "std/io.Extra"}, IfaceCallSlots: []string{slot}},
		},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: slot, ConcreteMethod: "impl.A.Read"},
			{SlotKey: slot, ConcreteMethod: "impl.B.Read"},
		},
	}
	implA := &goir.RawSummary{
		PkgPath: "implA",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "impl.A.Read"}},
	}
	implB := &goir.RawSummary{
		PkgPath: "implB",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "impl.B.Read", LocalSuspend: true, LocalSafepoint: true}},
	}

	t.Run("FullClosureIdenticalSliceHashAndUnusedStdPruned", func(t *testing.T) {
		keep := []string{"std/http", "std/io", "std/unused"}
		pfA := Analyze([]*goir.RawSummary{entryA, stdHTTP, stdIO, stdUnused, implA}, PlanOptions{
			EntryID:         "entryA",
			KeepAllSafeStd:  keep,
			BuildConfigSalt: salt,
		})
		pfB := Analyze([]*goir.RawSummary{entryB, stdHTTP, stdIO, stdUnused, implA, implB}, PlanOptions{
			EntryID:         "entryB",
			KeepAllSafeStd:  keep,
			BuildConfigSalt: salt,
		})

		// Both shared stdlib packages MUST produce identical SliceHash across entries,
		// even though entryB calls std/io.Extra, adds impl.B.Read, and enables UsesReflect!
		for _, pkg := range []string{"std/http", "std/io"} {
			if pfA.SliceHash(pkg) != pfB.SliceHash(pkg) {
				t.Fatalf("shared %s SliceHash diverged:\n  A=%x\n  B=%x", pkg, pfA.SliceHash(pkg), pfB.SliceHash(pkg))
			}
			if !pfA.IsSharedStdPkg(pkg) || !pfB.IsSharedStdPkg(pkg) {
				t.Fatalf("expected %s IsSharedStdPkg=true", pkg)
			}
			if !pfA.NeedsAllMethodTablesForPkg(pkg) {
				t.Fatalf("shared %s must retain all method tables", pkg)
			}
			if _, ok := pfA.IfaceSlotForPkg(pkg, slot).MonomorphicTarget(); ok {
				t.Fatalf("shared %s must not devirtualize %s", pkg, slot)
			}
		}
		// Shared stdlib retains all functions (entry-independent reachability).
		if !pfA.Func("std/http.UnusedByEntryA").Reachable() || !pfA.Func("std/io.Extra").Reachable() {
			t.Fatal("KeepAllSafeStd must retain all functions in reachable shared stdlib packages")
		}
		// Unreachable KeepAllSafeStd package stays pruned and not marked KeepAllSafeStd.
		if pk, ok := pfA.PkgFacts("std/unused"); !ok || pk.Reachable || pk.KeepAllSafeStd {
			t.Fatalf("unreachable std/unused must stay pruned, got (%+v, %v)", pk, ok)
		}
		// Concrete impl boxed by entryA and invoked only via interface remains reachable.
		if !pfA.Func("impl.A.Read").Reachable() {
			t.Fatal("impl.A.Read must remain reachable")
		}
		// User entries keep their own entry-specific closed-world optimizations.
		if mono, ok := pfA.IfaceSlotForPkg("entryA", slot).MonomorphicTarget(); !ok || mono != "impl.A.Read" {
			t.Fatalf("entryA lost closed-world mono devirt: (%q, %v)", mono, ok)
		}
		if pfA.NeedsAllMethodTablesForPkg("entryA") {
			t.Fatal("entryA should prune method tables")
		}
		if _, ok := pfB.IfaceSlotForPkg("entryB", slot).BimorphicTargets(); !ok {
			t.Fatal("entryB expected bimorphic targets")
		}
	})

	t.Run("PartialSharedInvalidatesOnNonSharedCalleeFlip", func(t *testing.T) {
		keep := []string{"std/http"} // std/io is NOT shared!
		pfA := Analyze([]*goir.RawSummary{entryA, stdHTTP, stdIO, implA}, PlanOptions{
			EntryID:         "entryA",
			KeepAllSafeStd:  keep,
			BuildConfigSalt: salt,
		})
		pfB := Analyze([]*goir.RawSummary{entryB, stdHTTP, stdIO, implA, implB}, PlanOptions{
			EntryID:         "entryB",
			KeepAllSafeStd:  keep,
			BuildConfigSalt: salt,
		})
		if pfA.Func("std/io.Copy").MaySuspend() || !pfB.Func("std/io.Copy").MaySuspend() {
			t.Fatalf("non-shared std/io.Copy MaySuspend = (A=%v, B=%v), want (false, true)",
				pfA.Func("std/io.Copy").MaySuspend(), pfB.Func("std/io.Copy").MaySuspend())
		}
		if pfA.Func("std/http.Serve").MaySuspend() || !pfB.Func("std/http.Serve").MaySuspend() {
			t.Fatalf("std/http.Serve MaySuspend = (A=%v, B=%v), want (false, true)",
				pfA.Func("std/http.Serve").MaySuspend(), pfB.Func("std/http.Serve").MaySuspend())
		}
		if pfA.SliceHash("std/http") == pfB.SliceHash("std/http") {
			t.Fatal("partial shared std/http must invalidate when non-shared callee std/io.Copy flips MaySuspend")
		}
	})

	t.Run("SharedInvalidatesOnHasCCallbackFlip", func(t *testing.T) {
		stdPure := &goir.RawSummary{
			PkgPath: "std/pure",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "std/pure.Add"}},
		}
		e0 := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "app.main", IsRoot: true, DirectCalls: []string{"std/pure.Add"}}},
		}
		e1 := &goir.RawSummary{
			PkgPath:      "app",
			Reach:        &goir.ReachSummary{InitPure: true},
			Funcs:        []goir.FuncSummary{{Sym: "app.main", IsRoot: true, DirectCalls: []string{"std/pure.Add"}}},
			HasCCallback: true,
		}
		pf0 := Analyze([]*goir.RawSummary{e0, stdPure}, PlanOptions{EntryID: "app", KeepAllSafeStd: []string{"std/pure"}, BuildConfigSalt: salt})
		pf1 := Analyze([]*goir.RawSummary{e1, stdPure}, PlanOptions{EntryID: "app", KeepAllSafeStd: []string{"std/pure"}, BuildConfigSalt: salt})
		if pf0.HasCCallback() || !pf1.HasCCallback() {
			t.Fatalf("HasCCallback = (%v, %v), want (false, true)", pf0.HasCCallback(), pf1.HasCCallback())
		}
		if pf0.SliceHash("std/pure") == pf1.SliceHash("std/pure") {
			t.Fatal("HasCCallback flip must invalidate shared std/pure SliceHash")
		}
	})
}

func TestAnalyzeCyclesIndirectUnknownAndRuntimePolicies(t *testing.T) {
	salt := sha256.Sum256([]byte("cycles-indirect-unknown-v1"))

	app := &goir.RawSummary{
		PkgPath: "app",
		Reach: &goir.ReachSummary{
			InitPure: true,
			AsmRefs:  []string{"app.asmTarget"},
			SymbolRefs: map[string][]string{
				"app.globalTable": {"app.viaGlobal"},
			},
		},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "app.main",
				IsRoot:      true,
				DirectCalls: []string{"app.cycA", "app.suspCycA", "app.callIndirect", "app.callUnknown", "runtime.FastHelper"},
				DataRefs:    []string{"app.globalTable"},
			},
			// Pure recursive cycle A -> B -> A
			{Sym: "app.cycA", DirectCalls: []string{"app.cycB"}},
			{Sym: "app.cycB", DirectCalls: []string{"app.cycA"}},
			// Suspending recursive cycle A -> B -> A
			{Sym: "app.suspCycA", DirectCalls: []string{"app.suspCycB"}},
			{Sym: "app.suspCycB", DirectCalls: []string{"app.suspCycA"}, LocalSuspend: true},
			// Indirect function-value call: func run(f func()) { f() }
			{Sym: "app.callIndirect", DirectCalls: []string{"app.runFunc"}},
			{Sym: "app.runFunc", HasIndirectCall: true},
			// Unknown external callee
			{Sym: "app.callUnknown", DirectCalls: []string{"ext.Missing"}},
			// Reached only through AsmRefs / SymbolRefs
			{Sym: "app.asmTarget"},
			{Sym: "app.viaGlobal"},
		},
	}
	rtPkg := &goir.RawSummary{
		PkgPath: "runtime",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{
				Sym:             "runtime.FastHelper",
				InlineCandidate: true,
				InlineBodyHash:  sha256.Sum256([]byte("rt-fast")),
			},
			{
				Sym: "runtime.ImplicitHook", // Never directly called, kept by SeedAllFuncsInReach!
			},
		},
	}

	pf := Analyze([]*goir.RawSummary{app, rtPkg}, PlanOptions{EntryID: "app", BuildConfigSalt: salt})

	// Pure recursion terminates with MaySuspend=false, MaySafepoint=false.
	for _, sym := range []string{"app.cycA", "app.cycB"} {
		ff := pf.Func(sym)
		if !ff.Reachable() || ff.MaySuspend() || ff.MaySafepoint() {
			t.Fatalf("pure cycle %s = (reach=%v, susp=%v, sp=%v), want (true, false, false)",
				sym, ff.Reachable(), ff.MaySuspend(), ff.MaySafepoint())
		}
	}
	// Suspending recursion propagates cleanly to both nodes.
	for _, sym := range []string{"app.suspCycA", "app.suspCycB"} {
		ff := pf.Func(sym)
		if !ff.MaySuspend() || !ff.MaySafepoint() || ff.IsPureLeaf() {
			t.Fatalf("suspending cycle %s = (susp=%v, sp=%v, leaf=%v), want (true, true, false)",
				sym, ff.MaySuspend(), ff.MaySafepoint(), ff.IsPureLeaf())
		}
	}
	// Indirect call and unknown external callee conservatively mark callers (true, true, false).
	for _, sym := range []string{"app.runFunc", "app.callIndirect", "app.callUnknown", "ext.Missing"} {
		ff := pf.Func(sym)
		if !ff.MaySuspend() || !ff.MaySafepoint() || ff.IsPureLeaf() {
			t.Fatalf("indirect/unknown %s = (susp=%v, sp=%v, leaf=%v), want (true, true, false)",
				sym, ff.MaySuspend(), ff.MaySafepoint(), ff.IsPureLeaf())
		}
	}
	// AsmRefs and SymbolRefs reachability.
	for _, sym := range []string{"app.asmTarget", "app.viaGlobal"} {
		ff := pf.Func(sym)
		if !ff.Reachable() || !ff.IsPureLeaf() {
			t.Fatalf("%s expected reachable pure leaf, got reach=%v leaf=%v", sym, ff.Reachable(), ff.IsPureLeaf())
		}
	}
	// runtime package policy: demand-driven runtime seeding prunes uncalled
	// internal hooks (runtime.ImplicitHook) in user builds while KeepAllSafeStd
	// retains all runtime functions; SkipCrossPkgInline suppresses
	// InlineCandidate publication for runtime.FastHelper.
	if pf.Func("runtime.ImplicitHook").Reachable() {
		t.Fatal("runtime.ImplicitHook must be pruned under demand-driven runtime roots")
	}
	if !pf.Func("runtime.FastHelper").Reachable() {
		t.Fatal("runtime.FastHelper must be kept when directly called")
	}
	if _, ok := pf.InlineCandidate("runtime.FastHelper"); ok {
		t.Fatal("runtime.FastHelper must NOT be published as InlineCandidate (SkipCrossPkgInline)")
	}
	pfKeepRT := Analyze([]*goir.RawSummary{app, rtPkg}, PlanOptions{EntryID: "app", KeepAllSafeStd: []string{"runtime"}, BuildConfigSalt: salt})
	if !pfKeepRT.Func("runtime.ImplicitHook").Reachable() {
		t.Fatal("runtime.ImplicitHook must be kept when runtime is in KeepAllSafeStd")
	}
}

func TestAnalyzeInitPruningAndMissingReachFallback(t *testing.T) {
	salt := sha256.Sum256([]byte("init-prune-v1"))

	t.Run("PureUnusedImportsAndSelectiveInitStmtPruning", func(t *testing.T) {
		mainPkg := &goir.RawSummary{
			PkgPath: "main",
			Reach: &goir.ReachSummary{
				Imports:  []string{"pureunused", "selective"},
				InitPure: true,
			},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"selective.Use"},
				},
			},
		}
		pureUnused := &goir.RawSummary{
			PkgPath: "pureunused",
			Reach: &goir.ReachSummary{
				InitPure: true,
				InitStmts: []goir.InitStmtSummary{
					{Pure: true, Defines: []string{"pureunused.G"}, Refs: []string{"pureunused.initG"}, ReachUses: goir.ReachUses{UsesReflect: true}},
				},
			},
			Funcs: []goir.FuncSummary{{Sym: "pureunused.initG"}},
		}
		selective := &goir.RawSummary{
			PkgPath: "selective",
			Reach: &goir.ReachSummary{
				InitPure: true,
				InitStmts: []goir.InitStmtSummary{
					{Pure: true, Defines: []string{"selective.UsedG"}, Refs: []string{"selective.makeUsed"}},
					{Pure: true, Defines: []string{"selective.DeadG"}, Refs: []string{"selective.makeDead"}, ReachUses: goir.ReachUses{UsesReflect: true}},
				},
			},
			Funcs: []goir.FuncSummary{
				{Sym: "selective.Use", DataRefs: []string{"selective.UsedG"}},
				{Sym: "selective.makeUsed"},
				{Sym: "selective.makeDead"},
			},
		}

		pf := Analyze([]*goir.RawSummary{mainPkg, pureUnused, selective}, PlanOptions{EntryID: "main", BuildConfigSalt: salt})

		if pk, ok := pf.PkgFacts("pureunused"); !ok || pk.Reachable || pk.ReachableInit {
			t.Fatalf("pureunused must be completely pruned, got (%+v, %v)", pk, ok)
		}
		if pf.Func("pureunused.initG").Reachable() {
			t.Fatal("pureunused.initG must stay unreachable")
		}
		if pf.ProgramCaps().NeedsAllMethodTables() {
			t.Fatal("pruned init statements must not trigger UsesReflect / NeedsAllMethodTables")
		}

		selFacts, ok := pf.PkgFacts("selective")
		if !ok || !selFacts.Reachable || !selFacts.ReachableInit {
			t.Fatalf("selective expected reachable init, got (%+v, %v)", selFacts, ok)
		}
		if !slices.Equal(selFacts.PrunedInitStmts, []uint32{1}) {
			t.Fatalf("selective PrunedInitStmts = %v, want [1]", selFacts.PrunedInitStmts)
		}
		if !pf.Func("selective.makeUsed").Reachable() || pf.Func("selective.makeDead").Reachable() {
			t.Fatal("selective init statement ref liveness mismatch")
		}

		mainFacts, _ := pf.PkgFacts("main")
		if !mainFacts.ReachableInit || !slices.Equal(mainFacts.InitCalls, []string{"selective.init"}) {
			t.Fatalf("main InitCalls = %v (ReachableInit=%v), want [selective.init] (true)",
				mainFacts.InitCalls, mainFacts.ReachableInit)
		}
	})

	t.Run("TransitiveSideEffectInitChain", func(t *testing.T) {
		mainPkg := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{Imports: []string{"mid"}, InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true}},
		}
		midPkg := &goir.RawSummary{
			PkgPath: "mid",
			Reach:   &goir.ReachSummary{Imports: []string{"leaf"}, InitPure: true},
		}
		leafPkg := &goir.RawSummary{
			PkgPath: "leaf",
			Reach: &goir.ReachSummary{
				InitPure: false,
				InitStmts: []goir.InitStmtSummary{
					{Pure: false, Refs: []string{"leaf.register"}},
				},
			},
			Funcs: []goir.FuncSummary{
				{Sym: "leaf.init"},
				{Sym: "leaf.register"},
			},
		}

		pf := Analyze([]*goir.RawSummary{mainPkg, midPkg, leafPkg}, PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		for _, pkg := range []string{"main", "mid", "leaf"} {
			pk, ok := pf.PkgFacts(pkg)
			if !ok || !pk.Reachable || !pk.ReachableInit {
				t.Fatalf("%s expected Reachable=true, ReachableInit=true, got (%+v, %v)", pkg, pk, ok)
			}
		}
		if mf, _ := pf.PkgFacts("main"); !slices.Equal(mf.InitCalls, []string{"mid.init"}) {
			t.Fatalf("main InitCalls = %v, want [mid.init]", mf.InitCalls)
		}
		if midF, _ := pf.PkgFacts("mid"); !slices.Equal(midF.InitCalls, []string{"leaf.init"}) {
			t.Fatalf("mid InitCalls = %v, want [leaf.init]", midF.InitCalls)
		}
		if !pf.Func("leaf.init").Reachable() || !pf.Func("leaf.register").Reachable() {
			t.Fatal("leaf init and register must remain reachable")
		}
	})

	t.Run("PureZeroInitOmitsForcedAllocAndMissingReachFallsBackConservatively", func(t *testing.T) {
		pureMain := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true}},
		}
		pfPure := Analyze([]*goir.RawSummary{pureMain}, PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		if pfPure.ProgramCaps().RuntimeInitFlags != 0 {
			t.Fatalf("pure zero-init binary RuntimeInitFlags = %v, want 0", pfPure.ProgramCaps().RuntimeInitFlags)
		}

		missingReach := &goir.RawSummary{
			PkgPath: "main",
			Reach:   nil, // Missing metadata
			Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true}},
		}
		pfMissing := Analyze([]*goir.RawSummary{missingReach}, PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		if !pfMissing.ProgramCaps().NeedsAllMethodTables() || pfMissing.ProgramCaps().RuntimeInitFlags != goir.AllRuntimeInit {
			t.Fatalf("missing Reach metadata caps = %+v, want NeedsAllMethodTables=true & AllRuntimeInit", pfMissing.ProgramCaps())
		}
		if pk, _ := pfMissing.PkgFacts("main"); !pk.ReachableInit {
			t.Fatal("missing Reach metadata must conservatively retain init")
		}
	})
}

func TestAnalyzeEscapeMeetCoarseExactAndInlinePublication(t *testing.T) {
	salt := sha256.Sum256([]byte("escape-inline-v1"))

	// Build real goir.Package functions to verify FuncBodyHash policy sensitivity with Analyze.
	buildPolicyHash := func(pol goir.FuncPolicy) [32]byte {
		p := goir.NewPackage("dep", 8, 8)
		i64 := p.AddBasicType(goir.TypeInt64)
		sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("dep.Small", sig)
		fb.SetPolicy(pol)
		b := fb.AddBlock()
		fb.SetBlock(b, goir.Ret(fb.Param(0)))
		fn := p.AddFunc(fb)
		p.Freeze()
		return goir.FuncBodyHash(fn)
	}

	hPlain := buildPolicyHash(0)
	hNoInline := buildPolicyHash(goir.PolicyNoInline)
	hUintptr := buildPolicyHash(goir.PolicyUintptrEscapes)

	makeSums := func(cand bool, bodyHash [32]byte) []*goir.RawSummary {
		return []*goir.RawSummary{
			{
				PkgPath: "app",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs: []goir.FuncSummary{
					{Sym: "app.main", IsRoot: true, DirectCalls: []string{"dep.Small"}, IfaceCallSlots: []string{"I.Mixed", "I.MissingTarget"}},
				},
				BoxedImpls: []goir.IfaceImpl{
					{SlotKey: "I.Mixed", ConcreteMethod: "dep.ExactImpl"},
					{SlotKey: "I.Mixed", ConcreteMethod: "dep.CoarseImpl"},
					{SlotKey: "I.MissingTarget", ConcreteMethod: "dep.ExactImpl"},
					{SlotKey: "I.MissingTarget", ConcreteMethod: "ext.NoSummary"},
				},
			},
			{
				PkgPath: "dep",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs: []goir.FuncSummary{
					{
						Sym:             "dep.Small",
						InlineCandidate: cand,
						InlineBodyHash:  bodyHash,
						Escape: goir.LocalEscape{
							NoEscapeParamMask: 1 << 0,
							ReadOnlyParamMask: 1 << 0,
							RetSlotParamMasks: []uint64{1 << 0, 0, 0}, // trailing zeros normalized
						},
					},
					{
						Sym:             "dep.DeadInline",
						InlineCandidate: true,
						InlineBodyHash:  hPlain,
					},
					{
						// Param 0: exact slot 0; Param 1: exact slot 1.
						Sym: "dep.ExactImpl",
						Escape: goir.LocalEscape{
							NoEscapeParamMask: 0b11,
							ReadOnlyParamMask: 0b11,
							RetAliasParamMask: 0b11,
							RetSlotParamMasks: []uint64{0b01, 0b10},
						},
					},
					{
						// Param 0: no return alias; Param 1: coarse-only return alias (no per-slot bits!).
						Sym: "dep.CoarseImpl",
						Escape: goir.LocalEscape{
							NoEscapeParamMask: 0b11,
							ReadOnlyParamMask: 0b01,
							RetAliasParamMask: 0b10,
						},
					},
				},
			},
		}
	}

	pfPlain := Analyze(makeSums(true, hPlain), PlanOptions{EntryID: "app", BuildConfigSalt: salt})
	pfUintptr := Analyze(makeSums(true, hUintptr), PlanOptions{EntryID: "app", BuildConfigSalt: salt})
	pfNoInline := Analyze(makeSums(false, hNoInline), PlanOptions{EntryID: "app", BuildConfigSalt: salt})

	// Reachable candidate published with deep-cloned, trailing-zero-trimmed RetSlotParamMasks.
	cand, ok := pfPlain.InlineCandidate("dep.Small")
	if !ok || cand.InlineBodyHash != hPlain || len(cand.Escape.RetSlotParamMasks) != 1 {
		t.Fatalf("unexpected InlineCandidate dep.Small: ok=%v hashMatch=%v slots=%v",
			ok, cand.InlineBodyHash == hPlain, cand.Escape.RetSlotParamMasks)
	}
	cand.Escape.RetSlotParamMasks[0] = 0xdead
	cand2, _ := pfPlain.InlineCandidate("dep.Small")
	if cand2.Escape.RetSlotParamMasks[0] != 1<<0 {
		t.Fatal("InlineCandidate leaked mutable RetSlotParamMasks slice")
	}
	// Dead candidate must NOT be published.
	if _, ok := pfPlain.InlineCandidate("dep.DeadInline"); ok {
		t.Fatal("unreachable dep.DeadInline must not be published in InlineCandidate")
	}
	// PolicyUintptrEscapes and PolicyNoInline changes invalidate caller app SliceHash.
	if pfPlain.SliceHash("app") == pfUintptr.SliceHash("app") {
		t.Fatal("PolicyUintptrEscapes BodyHash change failed to invalidate caller app SliceHash")
	}
	if pfPlain.SliceHash("app") == pfNoInline.SliceHash("app") {
		t.Fatal("disabling InlineCandidate for PolicyNoInline failed to invalidate caller app SliceHash")
	}

	// Mixed exact + coarse meetEscape on I.Mixed:
	//   - Param 0 stays EXACT (slot 0 = true, slot 1 = false) and ReadOnly = true!
	//   - Param 1 degrades to COARSE (HasExactReturnSlots(1) = false, slot 0 = true, slot 1 = true, slot 2 = true) and ReadOnly = false!
	mixedEsc := pfPlain.IfaceSlot("I.Mixed").Escape()
	if !mixedEsc.Known() {
		t.Fatal("I.Mixed escape should be known")
	}
	if !mixedEsc.HasExactReturnSlots(0) || !mixedEsc.ParamAliasesReturnSlot(0, 0) || mixedEsc.ParamAliasesReturnSlot(0, 1) || !mixedEsc.ParamReadOnly(0) {
		t.Fatalf("I.Mixed param 0 (exact) mismatch: exact=%v s0=%v s1=%v ro=%v",
			mixedEsc.HasExactReturnSlots(0), mixedEsc.ParamAliasesReturnSlot(0, 0), mixedEsc.ParamAliasesReturnSlot(0, 1), mixedEsc.ParamReadOnly(0))
	}
	if mixedEsc.HasExactReturnSlots(1) || !mixedEsc.ParamAliasesReturnSlot(1, 0) || !mixedEsc.ParamAliasesReturnSlot(1, 1) || !mixedEsc.ParamAliasesReturnSlot(1, 2) || mixedEsc.ParamReadOnly(1) {
		t.Fatalf("I.Mixed param 1 (coarse) mismatch: exact=%v s0=%v s1=%v s2=%v ro=%v",
			mixedEsc.HasExactReturnSlots(1), mixedEsc.ParamAliasesReturnSlot(1, 0), mixedEsc.ParamAliasesReturnSlot(1, 1), mixedEsc.ParamAliasesReturnSlot(1, 2), mixedEsc.ParamReadOnly(1))
	}

	// Missing target summary in I.MissingTarget must degrade slot escape to conservative unknown.
	if pfPlain.IfaceSlot("I.MissingTarget").Escape().Known() {
		t.Fatal("interface slot with missing target summary must degrade escape to Known()==false")
	}
}

func TestAnalyzeEdgeCasesNilEmptyAndMeetEscapeLaws(t *testing.T) {
	// Empty & nil summary slices must return a valid conservative ProgramFacts without panicking.
	for _, sums := range [][]*goir.RawSummary{nil, {}, {nil, nil}} {
		pf := Analyze(sums, PlanOptions{EntryID: "missing"})
		if pf == nil {
			t.Fatal("Analyze returned nil ProgramFacts")
		}
		if ff := pf.Func("any.Sym"); !ff.MaySuspend() || !ff.MaySafepoint() || ff.IsPureLeaf() || ff.Escape().Known() {
			t.Fatalf("empty Analyze unknown Func fallback mismatch: %+v", ff)
		}
		if pf.SliceHash("missing") != ([32]byte{}) {
			t.Fatal("missing package must have zero SliceHash")
		}
	}

	// Interface call cycle A -> I.M -> B -> A must converge cleanly without looping.
	cycPkg := &goir.RawSummary{
		PkgPath: "cyc",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "cyc.main", IsRoot: true, IfaceCallSlots: []string{"I.Loop"}},
			{Sym: "(*cyc.Impl).Loop", DirectCalls: []string{"cyc.main"}, LocalSafepoint: true},
		},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "I.Loop", ConcreteMethod: "(*cyc.Impl).Loop"},
		},
	}
	pfCyc := Analyze([]*goir.RawSummary{nil, cycPkg, nil}, PlanOptions{EntryID: "cyc"})
	if ff := pfCyc.Func("cyc.main"); !ff.Reachable() || ff.MaySuspend() || !ff.MaySafepoint() {
		t.Fatalf("iface cycle cyc.main = (reach=%v, susp=%v, sp=%v), want (true, false, true)",
			ff.Reachable(), ff.MaySuspend(), ff.MaySafepoint())
	}

	// Algebraic laws of meetEscape (idempotence, commutativity, associativity).
	eExact := escapeSummaryFromLocal(goir.LocalEscape{
		NoEscapeParamMask: 0b111, ReadOnlyParamMask: 0b101,
		RetAliasParamMask: 0b011, RetSlotParamMasks: []uint64{0b001, 0b010},
		EnvFieldNoEscapeMask: 0b11, ContentEscapeParamMask: 0b010,
	})
	eCoarse := escapeSummaryFromLocal(goir.LocalEscape{
		NoEscapeParamMask: 0b011, ReadOnlyParamMask: 0b111,
		RetAliasParamMask:    0b010,
		EnvFieldNoEscapeMask: 0b01, ContentEscapeParamMask: 0b001,
	})
	eOther := escapeSummaryFromLocal(goir.LocalEscape{
		NoEscapeParamMask: 0b101, ReadOnlyParamMask: 0b001,
		RetAliasParamMask: 0b100, RetSlotParamMasks: []uint64{0, 0, 0b100},
		EnvFieldNoEscapeMask: 0b11, ContentEscapeParamMask: 0b100,
	})
	eqEscape := func(a, b EscapeSummary) bool {
		return a.known == b.known &&
			a.noEscapeParamMask == b.noEscapeParamMask &&
			a.readOnlyParamMask == b.readOnlyParamMask &&
			a.retAliasParamMask == b.retAliasParamMask &&
			a.envFieldNoEscapeMask == b.envFieldNoEscapeMask &&
			a.contentEscapeParamMask == b.contentEscapeParamMask &&
			slices.Equal(a.retSlotParamMasks, b.retSlotParamMasks)
	}
	if !eqEscape(meetEscape(eExact, eExact), eExact) || !eqEscape(meetEscape(eCoarse, eCoarse), eCoarse) {
		t.Fatal("meetEscape violated idempotence")
	}
	if !eqEscape(meetEscape(eExact, eCoarse), meetEscape(eCoarse, eExact)) {
		t.Fatal("meetEscape violated commutativity")
	}
	lhs := meetEscape(meetEscape(eExact, eCoarse), eOther)
	rhs := meetEscape(eExact, meetEscape(eCoarse, eOther))
	if !eqEscape(lhs, rhs) {
		t.Fatalf("meetEscape violated associativity:\n  lhs=%+v\n  rhs=%+v", lhs, rhs)
	}
	if meetEscape(eExact, EscapeSummary{}).Known() || meetEscape(EscapeSummary{}, eExact).Known() {
		t.Fatal("meetEscape with unknown summary must yield unknown")
	}
}

func TestAnalyzeReviewRegressions(t *testing.T) {
	salt := sha256.Sum256([]byte("review-regressions-v1"))

	t.Run("IsRootFallbackStillSeedsRuntime", func(t *testing.T) {
		// EntryID is empty and no "main" package exists: IsRoot in lib seeds
		// lib.Exported, and package runtime (plus its core entrypoints) MUST still
		// be marked reachable even when lib does not list runtime in Reach.Imports,
		// while uncalled runtime helpers stay pruned under demand-driven seeding.
		lib := &goir.RawSummary{
			PkgPath: "lib",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "lib.Exported", IsRoot: true},
				{Sym: "lib.Dead"},
			},
		}
		rt := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.init"},
				{Sym: "runtime.ImplicitHook"},
			},
		}
		pf := Analyze([]*goir.RawSummary{lib, rt}, PlanOptions{BuildConfigSalt: salt})
		if !pf.Func("lib.Exported").Reachable() {
			t.Fatal("lib.Exported (IsRoot) must be reachable")
		}
		if pf.Func("lib.Dead").Reachable() {
			t.Fatal("lib.Dead should remain pruned")
		}
		if !pf.Func("runtime.init").Reachable() {
			t.Fatal("runtime.init must be seeded when IsRoot fallback activates reachability")
		}
		if pf.Func("runtime.ImplicitHook").Reachable() {
			t.Fatal("uncalled runtime.ImplicitHook should be pruned under demand-driven runtime roots")
		}
		if rpk, ok := pf.PkgFacts("runtime"); !ok || !rpk.Reachable {
			t.Fatalf("runtime PkgFacts = (%+v, %v), want Reachable=true", rpk, ok)
		}
	})

	t.Run("UnmatchedEntryIDFallsBackConservatively", func(t *testing.T) {
		// Non-empty summaries where opts.EntryID does not match any PkgPath
		// (e.g. typo or variant mismatch app vs app.test) MUST retain all
		// packages/functions/inits and runtime caps conservatively rather than
		// silently pruning the entire program.
		app := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "app.Run", DirectCalls: []string{"dep.Work"}}},
		}
		dep := &goir.RawSummary{
			PkgPath: "dep",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "dep.Work"}},
		}
		pf := Analyze([]*goir.RawSummary{app, dep}, PlanOptions{
			EntryID:         "app.test", // Absent from summaries!
			BuildConfigSalt: salt,
		})
		for _, pkg := range []string{"app", "dep"} {
			pk, ok := pf.PkgFacts(pkg)
			if !ok || !pk.Reachable || !pk.ReachableInit {
				t.Fatalf("unmatched EntryID pruned %s: (%+v, %v), want Reachable=true, ReachableInit=true", pkg, pk, ok)
			}
		}
		for _, sym := range []string{"app.Run", "dep.Work"} {
			if !pf.Func(sym).Reachable() {
				t.Fatalf("unmatched EntryID pruned function %s", sym)
			}
		}
		if !pf.ProgramCaps().NeedsAllMethodTables() || pf.ProgramCaps().RuntimeInitFlags != goir.AllRuntimeInit {
			t.Fatalf("unmatched EntryID caps = %+v, want NeedsAllMethodTables=true & AllRuntimeInit", pf.ProgramCaps())
		}
	})

	t.Run("UnreachableFuncIsConservativeAndSliceHashImmuneToDeadCallee", func(t *testing.T) {
		// Dead functions in a reachable package MUST expose conservative
		// unknownFuncFacts via Func(sym) even if a caller does not check Reachable(),
		// while leaving the package's SliceHash completely immune to edits of dead callees.
		makeSums := func(deadCalleeSusp bool) []*goir.RawSummary {
			return []*goir.RawSummary{
				{
					PkgPath: "app",
					Reach:   &goir.ReachSummary{InitPure: true},
					Funcs: []goir.FuncSummary{
						{Sym: "app.main", IsRoot: true},
						{Sym: "app.deadCaller", DirectCalls: []string{"deadpkg.Target"}},
						{Sym: "app.deadPureLeaf", Escape: goir.LocalEscape{NoEscapeParamMask: 1 << 0}},
					},
				},
				{
					PkgPath: "deadpkg",
					Reach:   &goir.ReachSummary{InitPure: true},
					Funcs: []goir.FuncSummary{
						{Sym: "deadpkg.Target", LocalSuspend: deadCalleeSusp, LocalSafepoint: deadCalleeSusp},
					},
				},
			}
		}
		pf0 := Analyze(makeSums(false), PlanOptions{EntryID: "app", BuildConfigSalt: salt})
		pf1 := Analyze(makeSums(true), PlanOptions{EntryID: "app", BuildConfigSalt: salt})

		for _, sym := range []string{"app.deadCaller", "app.deadPureLeaf"} {
			ff := pf0.Func(sym)
			if ff.Reachable() || !ff.MaySuspend() || !ff.MaySafepoint() || ff.IsPureLeaf() || ff.Escape().Known() {
				t.Fatalf("unreachable %s must expose conservative unknownFuncFacts, got reach=%v susp=%v sp=%v leaf=%v escKnown=%v",
					sym, ff.Reachable(), ff.MaySuspend(), ff.MaySafepoint(), ff.IsPureLeaf(), ff.Escape().Known())
			}
		}
		if pf0.SliceHash("app") != pf1.SliceHash("app") {
			t.Fatal("editing unreachable callee deadpkg.Target perturbed reachable app SliceHash")
		}
	})

	t.Run("InvertedFactoryIndexEdgeCasesAndScale", func(t *testing.T) {
		const (
			slotA = "I.A#0"
			slotB = "I.B#0"
			n     = 256
		)
		funcs := make([]goir.FuncSummary, 0, n+5)
		impls := make([]goir.IfaceImpl, 0, n+5)
		calls := make([]string, 0, n+4)
		slots := make([]string, 0, n+2)

		// Generic receiver with parens inside type argument, exact shadowing promoted, and ambiguous match.
		funcs = append(funcs,
			goir.FuncSummary{Sym: "f.NewGeneric", FactoryReturnType: "(*pkg.Box[func()])"},
			goir.FuncSummary{Sym: "f.NewShadow", FactoryReturnType: "*pkg.Both"},
			goir.FuncSummary{Sym: "f.NewAmbig", FactoryReturnType: "*pkg.Ambig"},
		)
		calls = append(calls, "f.NewGeneric", "f.NewShadow", "f.NewAmbig")
		impls = append(impls,
			goir.IfaceImpl{SlotKey: slotA, ConcreteMethod: "(*pkg.Box[func()]).M"},
			goir.IfaceImpl{SlotKey: slotA, ConcreteMethod: "(*pkg.Both).M"},
			goir.IfaceImpl{SlotKey: slotA, ConcreteMethod: "(pkg.Both).M"},
			goir.IfaceImpl{SlotKey: slotB, ConcreteMethod: "(pkg.Ambig).M"},
			goir.IfaceImpl{SlotKey: slotB, ConcreteMethod: "pkg.Ambig.M"},
		)
		slots = append(slots, slotA, slotB)

		// 256 distinct factories across 256 distinct slots (65,536 Cartesian pairs, 256 linear matches).
		for i := range n {
			fSym := fmt.Sprintf("f.New%04d", i)
			sl := fmt.Sprintf("S%04d.M#0", i)
			mSym := fmt.Sprintf("(*pkg.T%04d).M", i)
			funcs = append(funcs,
				goir.FuncSummary{Sym: fSym, FactoryReturnType: fmt.Sprintf("*pkg.T%04d", i)},
				goir.FuncSummary{Sym: mSym},
			)
			calls = append(calls, fSym)
			slots = append(slots, sl)
			impls = append(impls, goir.IfaceImpl{SlotKey: sl, ConcreteMethod: mSym})
		}
		funcs = append(funcs,
			goir.FuncSummary{Sym: "(*pkg.Box[func()]).M"},
			goir.FuncSummary{Sym: "(*pkg.Both).M"},
			goir.FuncSummary{Sym: "(pkg.Both).M"},
			goir.FuncSummary{Sym: "(pkg.Ambig).M"},
			goir.FuncSummary{Sym: "pkg.Ambig.M"},
			goir.FuncSummary{Sym: "app.main", IsRoot: true, DirectCalls: calls, IfaceCallSlots: slots},
		)

		pf := Analyze([]*goir.RawSummary{{
			PkgPath:    "app",
			Reach:      &goir.ReachSummary{InitPure: true},
			Funcs:      funcs,
			BoxedImpls: impls,
		}}, PlanOptions{EntryID: "app", BuildConfigSalt: salt})

		if tgt, ok := pf.FactoryMethod("f.NewGeneric", slotA); !ok || tgt != "(*pkg.Box[func()]).M" {
			t.Fatalf("generic factory = (%q, %v), want ((*pkg.Box[func()]).M, true)", tgt, ok)
		}
		if tgt, ok := pf.FactoryMethod("f.NewShadow", slotA); !ok || tgt != "(*pkg.Both).M" {
			t.Fatalf("exact-over-promoted factory = (%q, %v), want ((*pkg.Both).M, true)", tgt, ok)
		}
		if tgt, ok := pf.FactoryMethod("f.NewAmbig", slotB); ok {
			t.Fatalf("ambiguous promoted factory must be omitted, got %q", tgt)
		}
		for _, i := range []int{0, 1, n / 2, n - 1} {
			fSym := fmt.Sprintf("f.New%04d", i)
			sl := fmt.Sprintf("S%04d.M#0", i)
			want := fmt.Sprintf("(*pkg.T%04d).M", i)
			if tgt, ok := pf.FactoryMethod(fSym, sl); !ok || tgt != want {
				t.Fatalf("scale factory %s/%s = (%q, %v), want (%q, true)", fSym, sl, tgt, ok, want)
			}
		}
	})
}

func TestAnalyzeOrderIndependenceAndChain4096(t *testing.T) {
	salt := sha256.Sum256([]byte("order-indep-4096-v1"))

	pfCaller := Analyze(makeChainSummary(4096, true), PlanOptions{EntryID: "chain", BuildConfigSalt: salt})
	pfCallee := Analyze(makeChainSummary(4096, false), PlanOptions{EntryID: "chain", BuildConfigSalt: salt})

	for _, idx := range []int{0, 1, 2048, 4094, 4095} {
		sym := fmt.Sprintf("chain.F%04d", idx)
		fc := pfCaller.Func(sym)
		fe := pfCallee.Func(sym)
		if !fc.Reachable() || !fc.MaySuspend() || !fc.MaySafepoint() ||
			!fe.Reachable() || !fe.MaySuspend() || !fe.MaySafepoint() {
			t.Fatalf("%s mismatch: callerFirst=(%v,%v,%v) calleeFirst=(%v,%v,%v)",
				sym, fc.Reachable(), fc.MaySuspend(), fc.MaySafepoint(),
				fe.Reachable(), fe.MaySuspend(), fe.MaySafepoint())
		}
	}
	if pfCaller.SliceHash("chain") != pfCallee.SliceHash("chain") {
		t.Fatal("4096-node chain SliceHash depended on function ordering")
	}

	// Multi-package reversed order check (packages, funcs, BoxedImpls, Imports, KeepAllSafeStd).
	makeMulti := func(rev bool) (*ProgramFacts, []string) {
		p1 := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{Imports: []string{"depA", "depB"}, InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "app.main", IsRoot: true, DirectCalls: []string{"depA.F", "depB.G"}, IfaceCallSlots: []string{"I.M"}},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "I.M", ConcreteMethod: "(*depA.T).M"},
				{SlotKey: "I.M", ConcreteMethod: "(*depB.U).M"},
			},
		}
		p2 := &goir.RawSummary{
			PkgPath: "depA",
			Reach:   &goir.ReachSummary{InitPure: false},
			Funcs:   []goir.FuncSummary{{Sym: "depA.F"}, {Sym: "(*depA.T).M"}},
		}
		p3 := &goir.RawSummary{
			PkgPath: "depB",
			Reach:   &goir.ReachSummary{InitPure: false},
			Funcs:   []goir.FuncSummary{{Sym: "depB.G"}, {Sym: "(*depB.U).M", LocalSuspend: true}},
		}
		sums := []*goir.RawSummary{p1, p2, p3}
		keep := []string{"depA", "depB"}
		if rev {
			slices.Reverse(p1.Reach.Imports)
			slices.Reverse(p1.Funcs[0].DirectCalls)
			slices.Reverse(p1.BoxedImpls)
			slices.Reverse(p2.Funcs)
			slices.Reverse(p3.Funcs)
			slices.Reverse(sums)
			slices.Reverse(keep)
		}
		return Analyze(sums, PlanOptions{EntryID: "app", KeepAllSafeStd: keep, BuildConfigSalt: salt}), []string{"app", "depA", "depB"}
	}

	pfFwd, pkgs := makeMulti(false)
	pfRev, _ := makeMulti(true)
	for _, pkg := range pkgs {
		if pfFwd.SliceHash(pkg) != pfRev.SliceHash(pkg) {
			t.Fatalf("package %s SliceHash changed under reversed input order", pkg)
		}
	}
	if bi1, ok1 := pfFwd.IfaceSlot("I.M").BimorphicTargets(); !ok1 {
		t.Fatal("expected bimorphic I.M")
	} else if bi2, ok2 := pfRev.IfaceSlot("I.M").BimorphicTargets(); !ok2 || bi1 != bi2 {
		t.Fatalf("bimorphic targets depended on input order: %v vs %v", bi1, bi2)
	}
}

func TestPlanCacheFIFOEvictionBypassAndConcurrency(t *testing.T) {
	// Nil and zero-budget caches cleanly disable storage.
	var nilCache *PlanCache
	if _, ok := nilCache.Get([32]byte{1}); ok || nilCache.Put([32]byte{1}, &ProgramFacts{}) {
		t.Fatal("nil PlanCache must be a safe no-op")
	}
	disabled := NewPlanCache(0)
	if disabled.Put([32]byte{1}, &ProgramFacts{}) || disabled.Len() != 0 || disabled.Bytes() != 0 {
		t.Fatal("zero-budget PlanCache must disable storage")
	}

	mkPlan := func(name string) ([32]byte, *ProgramFacts) {
		s := &goir.RawSummary{
			PkgPath: name,
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: name + ".main", IsRoot: true}},
		}
		opts := PlanOptions{EntryID: name}
		key := PlanKey(nil, s.Digest(), opts)
		return key, Analyze([]*goir.RawSummary{s}, opts)
	}

	k1, p1 := mkPlan("pkg1")
	k2, p2 := mkPlan("pkg2")
	k3, p3 := mkPlan("pkg3")
	sz := p1.EstimatedBytes()
	if sz <= 0 {
		t.Fatalf("expected positive EstimatedBytes, got %d", sz)
	}

	// Capacity fits exactly 2 small plans -> inserting 3rd evicts k1 (FIFO).
	cache := NewPlanCache(sz * 2)
	if !cache.Put(k1, p1) || !cache.Put(k2, p2) {
		t.Fatal("expected k1 and k2 to fit in PlanCache")
	}
	if cache.Len() != 2 || cache.Bytes() != p1.EstimatedBytes()+p2.EstimatedBytes() {
		t.Fatalf("unexpected cache size: len=%d bytes=%d", cache.Len(), cache.Bytes())
	}

	// Oversized entry bypasses storage WITHOUT evicting k1 or k2.
	bigSums := makeChainSummary(256, true)
	bigPlan := Analyze(bigSums, PlanOptions{EntryID: "chain"})
	bigKey := sha256.Sum256([]byte("big"))
	if bigPlan.EstimatedBytes() <= sz*2 {
		t.Fatalf("expected bigPlan (%d B) to exceed budget (%d B)", bigPlan.EstimatedBytes(), sz*2)
	}
	if cache.Put(bigKey, bigPlan) {
		t.Fatal("oversized plan must bypass storage")
	}
	if _, ok := cache.Get(k1); !ok {
		t.Fatal("oversized bypass must NOT evict existing k1")
	}
	if _, ok := cache.Get(k2); !ok {
		t.Fatal("oversized bypass must NOT evict existing k2")
	}

	// Inserting k3 evicts oldest k1 while retaining k2 and k3.
	if !cache.Put(k3, p3) {
		t.Fatal("expected k3 to fit after FIFO eviction")
	}
	if _, ok := cache.Get(k1); ok {
		t.Fatal("expected oldest entry k1 to be evicted")
	}
	if got, ok := cache.Get(k2); !ok || got != p2 {
		t.Fatal("expected k2 retained")
	}
	if got, ok := cache.Get(k3); !ok || got != p3 {
		t.Fatal("expected k3 retained")
	}

	// Replacing k2 keeps byte accounting exact and moves k2 to the back of the FIFO list.
	if !cache.Put(k2, p2) || cache.Len() != 2 || cache.Bytes() != p2.EstimatedBytes()+p3.EstimatedBytes() {
		t.Fatalf("replace accounting mismatch: len=%d bytes=%d", cache.Len(), cache.Bytes())
	}

	// Regression: re-Putting one key 1,000 times must NOT leak stale queue/list nodes.
	countListNodes := func(c *PlanCache) int {
		c.mu.Lock()
		defer c.mu.Unlock()
		n := 0
		for cur := c.head; cur != nil; cur = cur.next {
			n++
		}
		return n
	}
	repCache := NewPlanCache(sz * 2)
	repCache.Put(k1, p1)
	repCache.Put(k2, p2)
	for range 1000 {
		if !repCache.Put(k1, p1) {
			t.Fatal("re-Put of existing fitting key unexpectedly returned false")
		}
	}
	if repCache.Len() != 2 || repCache.Bytes() != p1.EstimatedBytes()+p2.EstimatedBytes() {
		t.Fatalf("after 1000 replaces: len=%d bytes=%d, want len=2 bytes=%d",
			repCache.Len(), repCache.Bytes(), p1.EstimatedBytes()+p2.EstimatedBytes())
	}
	if nodes := countListNodes(repCache); nodes != 2 {
		t.Fatalf("after 1000 replaces: internal FIFO list leaked nodes: got %d, want 2", nodes)
	}
	// Because k1 was moved to the back on replace, inserting k3 evicts k2 (now oldest) and keeps k1!
	if !repCache.Put(k3, p3) {
		t.Fatal("expected k3 to fit after evicting oldest k2")
	}
	if _, ok := repCache.Get(k2); ok {
		t.Fatal("expected k2 (oldest after k1 replace) to be evicted")
	}
	if _, ok := repCache.Get(k1); !ok {
		t.Fatal("expected refreshed k1 to remain cached")
	}
	if nodes := countListNodes(repCache); nodes != 2 {
		t.Fatalf("after eviction: internal FIFO list length = %d, want 2", nodes)
	}

	// Concurrent Get/Put under -race.
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 100 {
				var k [32]byte
				k[0] = byte(id)
				k[1] = byte(i % 4)
				cache.Put(k, p1)
				_, _ = cache.Get(k)
				_ = cache.Len()
				_ = cache.Bytes()
			}
		}(w)
	}
	wg.Wait()
}

// TestFormalGroup2AnalyzeEndToEnd verifies production ipa.Analyze directly against
// the Group 2 open-world propagation oracle, shared-stdlib contract, factory
// devirtualization invalidation, and PlanKey/PlanCache reuse.
func TestFormalGroup2AnalyzeEndToEnd(t *testing.T) {
	salt := sha256.Sum256([]byte("formal-analyze-e2e-v1"))
	app := &goir.RawSummary{
		PkgPath: "app",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "app.F", DirectCalls: []string{"dep.G"}}},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "I.M", ConcreteMethod: "impl.A.M"},
		},
	}
	dep := &goir.RawSummary{
		PkgPath: "dep",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "dep.G", IfaceCallSlots: []string{"I.M"}}},
	}
	impl := &goir.RawSummary{
		PkgPath: "impl",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "impl.A.M"}},
	}
	sums := []*goir.RawSummary{app, dep, impl}

	closedOpts := PlanOptions{EntryID: "app", BuildConfigSalt: salt}
	openOpts := PlanOptions{EntryID: "app", PluginHostOpenWorld: true, BuildConfigSalt: salt}

	pfClosed := Analyze(sums, closedOpts)
	if err := verifyPropagationVector(
		pfClosed,
		false,
		[]expectedFuncProp{
			{sym: "impl.A.M", maySuspend: false, maySafepoint: false},
			{sym: "dep.G", maySuspend: false, maySafepoint: false},
			{sym: "app.F", maySuspend: false, maySafepoint: false},
		},
		[]expectedIfaceSlot{
			{slot: "I.M", wantMono: true, monoSym: "impl.A.M", wantBi: false},
		},
	); err != nil {
		t.Fatalf("production Analyze closed-world vector failed: %v", err)
	}

	pfOpen := Analyze(sums, openOpts)
	if err := verifyPropagationVector(
		pfOpen,
		true,
		[]expectedFuncProp{
			{sym: "impl.A.M", maySuspend: false, maySafepoint: false},
			{sym: "dep.G", maySuspend: true, maySafepoint: true},
			{sym: "app.F", maySuspend: true, maySafepoint: true},
		},
		[]expectedIfaceSlot{
			{slot: "I.M", wantMono: false, wantBi: false},
		},
	); err != nil {
		t.Fatalf("production Analyze open-world vector failed: %v", err)
	}
	if pfOpen.SliceHash("dep") == pfClosed.SliceHash("dep") || pfOpen.SliceHash("app") == pfClosed.SliceHash("app") {
		t.Fatal("production Analyze open-world toggle failed to invalidate dep/app SliceHashes")
	}

	// PlanKey + PlanCache separates closed-world and open-world plans cleanly.
	deps := map[string][32]byte{"dep": dep.Digest(), "impl": impl.Digest()}
	kClosed := PlanKey(deps, app.Digest(), closedOpts)
	kOpen := PlanKey(deps, app.Digest(), openOpts)
	if kClosed == kOpen {
		t.Fatal("PlanKey failed to distinguish closed-world vs open-world options")
	}
	cache := NewPlanCache(1 << 20)
	cache.Put(kClosed, pfClosed)
	cache.Put(kOpen, pfOpen)
	if got, ok := cache.Get(kClosed); !ok || got != pfClosed {
		t.Fatal("PlanCache missed closed-world plan")
	}
	if got, ok := cache.Get(kOpen); !ok || got != pfOpen {
		t.Fatal("PlanCache missed open-world plan")
	}
}

func BenchmarkAnalyzeChain4096CallerFirst(b *testing.B) {
	sums := makeChainSummary(4096, true)
	opts := PlanOptions{EntryID: "chain"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = Analyze(sums, opts)
	}
}

func BenchmarkAnalyzeChain4096CalleeFirst(b *testing.B) {
	sums := makeChainSummary(4096, false)
	opts := PlanOptions{EntryID: "chain"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = Analyze(sums, opts)
	}
}
