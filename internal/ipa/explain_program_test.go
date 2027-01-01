package ipa_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func TestExplainProgramChainsInterfacesAndTaintHubs(t *testing.T) {
	const src = `package main

type worker interface {
	Work() int
}

type fastA struct{}
type fastB struct{}
type slowC struct{ ch chan int }

//go:noinline
func (fastA) Work() int { return 1 }

//go:noinline
func (fastB) Work() int { return 2 }

//go:noinline
func (s slowC) Work() int { return <-s.ch }

type monoIface interface {
	Ping() int
}

type pinger struct{}

//go:noinline
func (pinger) Ping() int { return 42 }

//go:noinline
func runPoly(w worker) int { return w.Work() }

//go:noinline
func wrapPoly(w worker) int { return runPoly(w) }

//go:noinline
func runMono(m monoIface) int { return m.Ping() }

//go:noinline
func leafRecover() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = true
		}
	}()
	return false
}

//go:noinline
func callRecover() bool { return leafRecover() }

//go:noinline
func internalHelper(x int) int { return x*3 + 1 }

func main() {
	ch := make(chan int, 1)
	_ = wrapPoly(fastA{})
	_ = wrapPoly(fastB{})
	_ = wrapPoly(slowC{ch: ch})
	_ = runMono(pinger{})
	_ = callRecover()
	_ = internalHelper(7)
}
`
	sum := buildAttrTestSummary(t, "main", src, directive.ScopeUser)
	pd := ipa.ExplainProgram([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "main"})

	// 1. Reachability chain from main.main to leaf function.
	fdWrap := pd.Func("main.wrapPoly")
	if fdWrap == nil || !fdWrap.Reachable {
		t.Fatalf("main.wrapPoly missing or unreachable: %+v", fdWrap)
	}
	reachStr := strings.Join(fdWrap.ReachChain, " -> ")
	if !strings.Contains(reachStr, "main.main") || !strings.Contains(reachStr, "main.wrapPoly") {
		t.Fatalf("unexpected reach chain for main.wrapPoly: %s", reachStr)
	}

	// 2. MaySuspend propagation through polymorphic interface call.
	if !fdWrap.MaySuspend {
		t.Fatalf("main.wrapPoly expected MaySuspend=true, got %+v", fdWrap)
	}
	suspFmt := ipa.FormatProvenanceChain(fdWrap.SuspendChain)
	if !strings.Contains(suspFmt, "main.wrapPoly") || !strings.Contains(suspFmt, "Work") {
		t.Fatalf("unexpected formatted suspend chain: %s (raw=%v)", suspFmt, fdWrap.SuspendChain)
	}

	// 3. Interface devirtualization and concrete receiver sets.
	fdRunPoly := pd.Func("main.runPoly")
	if fdRunPoly == nil || len(fdRunPoly.IfaceCallSlots) == 0 {
		t.Fatalf("main.runPoly missing IfaceCallSlots: %+v", fdRunPoly)
	}
	polySlot := pd.IfaceSlots[fdRunPoly.IfaceCallSlots[0]]
	if polySlot == nil || polySlot.Dispatch != "polymorphic" || len(polySlot.Targets) != 3 || !polySlot.MaySuspend || len(polySlot.SuspendTargets) != 1 {
		t.Fatalf("unexpected poly slot diag: %+v", polySlot)
	}

	fdRunMono := pd.Func("main.runMono")
	if fdRunMono == nil || len(fdRunMono.IfaceCallSlots) == 0 {
		t.Fatalf("main.runMono missing IfaceCallSlots: %+v", fdRunMono)
	}
	monoSlot := pd.IfaceSlots[fdRunMono.IfaceCallSlots[0]]
	if monoSlot == nil || monoSlot.Dispatch != "monomorphic" || len(monoSlot.Targets) != 1 || monoSlot.MaySuspend {
		t.Fatalf("unexpected mono slot diag: %+v", monoSlot)
	}

	// 4. MayRecover causal chain and PkgInternal attribution.
	fdRec := pd.Func("main.callRecover")
	if fdRec == nil || !fdRec.MayRecover || len(fdRec.RecoverChain) == 0 {
		t.Fatalf("main.callRecover expected MayRecover with chain, got %+v", fdRec)
	}
	if !strings.Contains(ipa.FormatProvenanceChain(fdRec.RecoverChain), "main.leafRecover") {
		t.Fatalf("unexpected recover chain: %v", fdRec.RecoverChain)
	}
	fdInt := pd.Func("main.internalHelper")
	if fdInt == nil || !fdInt.PkgInternal || fdInt.PkgInternalReason != "internal-linkage" || !fdInt.PureLeaf {
		t.Fatalf("main.internalHelper expected PkgInternal+PureLeaf, got %+v", fdInt)
	}

	// 5. Aggregate MaySuspend taint roots & hubs.
	roots, hubs := pd.TaintHubs("MaySuspend", 5)
	if len(roots) == 0 {
		t.Fatal("expected non-empty MaySuspend taint roots")
	}
	if roots[0].AffectedCount < 2 {
		t.Fatalf("expected top MaySuspend root to affect >= 2 funcs, got %+v", roots[0])
	}
	_ = hubs

	// 6. Attribute filter normalization & matching.
	for _, tc := range []struct {
		sym  string
		attr string
		want bool
	}{
		{"main.wrapPoly", "MaySuspend", true},
		{"main.wrapPoly", "NoSuspend", false},
		{"main.internalHelper", "PkgInternal", true},
		{"main.internalHelper", "PureLeaf", true},
		{"main.callRecover", "MayRecover", true},
	} {
		got, err := pd.Func(tc.sym).MatchAttr(tc.attr)
		if err != nil || got != tc.want {
			t.Errorf("Func(%q).MatchAttr(%q) = (%v, %v), want (%v, nil)", tc.sym, tc.attr, got, err, tc.want)
		}
	}
	if _, _, err := ipa.NormalizeDiagAttr("NotAnAttr"); err == nil {
		t.Error("expected error for invalid IPA attr")
	}
}
