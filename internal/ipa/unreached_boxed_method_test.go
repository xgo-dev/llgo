package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// TestUnreachedPkgBoxedMethodRetainedWhenLive verifies that when reachable code
// boxes a concrete type from an otherwise unreached dependency package (pure
// init, no direct function calls) and references a matching interface method in
// IfaceMethodNames (e.g. interface/embed1 and interface/embed3), IPA retains
// the matching concrete method and marks its declaring package reachable
// regardless of worklist discovery order, while pruning non-matching methods.
func TestUnreachedPkgBoxedMethodRetainedWhenLive(t *testing.T) {
	dep := &goir.RawSummary{
		PkgPath: "test/embed0",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "(test/embed0.T).m", MethodSlotKey: "test/embed0.m()()"},
			{Sym: "(test/embed0.M1).foo", MethodSlotKey: "test/embed0.foo()()"},
			{Sym: "(test/embed0.M2).foo", MethodSlotKey: "test/embed0.foo(int)()"},
			{Sym: "test/embed0.deadHelper"},
		},
	}

	t.Run("SingleFuncBoxedAndIfaceMethodName", func(t *testing.T) {
		mainPkg := &goir.RawSummary{
			PkgPath:           "main",
			HasFuncBoxedImpls: true,
			Reach:             &goir.ReachSummary{InitPure: true, Imports: []string{"test/embed0"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:              "main.main",
					IsRoot:           true,
					IfaceMethodNames: []string{"test/embed0.m()()", "test/embed0.foo(int)()"},
					BoxedImpls: []goir.IfaceImpl{
						{SlotKey: "test/embed0.m()()", ConcreteMethod: "(test/embed0.T).m", Receiver: "test/embed0.T"},
						{SlotKey: "test/embed0.foo()()", ConcreteMethod: "(test/embed0.M1).foo", Receiver: "main.X4"},
						{SlotKey: "test/embed0.foo(int)()", ConcreteMethod: "(test/embed0.M2).foo", Receiver: "main.X6"},
					},
				},
			},
		}

		pf := ipa.Analyze([]*goir.RawSummary{dep, mainPkg}, ipa.PlanOptions{EntryID: "main"})
		if df, ok := pf.PkgFacts("test/embed0"); !ok || !df.Reachable {
			t.Fatalf("test/embed0 expected reachable, got ok=%v reachable=%v", ok, df.Reachable)
		}
		if !pf.Func("(test/embed0.T).m").Reachable() {
			t.Fatal("(test/embed0.T).m must be reachable when boxed with live interface method")
		}
		if !pf.Func("(test/embed0.M2).foo").Reachable() {
			t.Fatal("(test/embed0.M2).foo must be reachable when promoted into boxed X6 and matched by I2")
		}
		if pf.Func("(test/embed0.M1).foo").Reachable() {
			t.Fatal("(test/embed0.M1).foo (wrong signature) must remain unreachable")
		}
		if pf.Func("test/embed0.deadHelper").Reachable() {
			t.Fatal("test/embed0.deadHelper must remain unreachable")
		}
	})

	t.Run("BoxedDiscoveredBeforeIfaceMethodName", func(t *testing.T) {
		// Box p.T in main.boxer before main.assertor introduces the bare method
		// key "test/embed0.m" to test both worklist discovery orders.
		mainPkg := &goir.RawSummary{
			PkgPath:           "main",
			HasFuncBoxedImpls: true,
			Reach:             &goir.ReachSummary{InitPure: true, Imports: []string{"test/embed0"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"main.boxer", "main.assertor"},
				},
				{
					Sym: "main.boxer",
					BoxedImpls: []goir.IfaceImpl{
						{SlotKey: "test/embed0.m()()", ConcreteMethod: "(test/embed0.T).m", Receiver: "test/embed0.T"},
					},
				},
				{
					Sym:              "main.assertor",
					IfaceMethodNames: []string{"test/embed0.m"},
				},
			},
		}

		pf := ipa.Analyze([]*goir.RawSummary{mainPkg, dep}, ipa.PlanOptions{EntryID: "main"})
		if !pf.Func("(test/embed0.T).m").Reachable() {
			t.Fatal("(test/embed0.T).m must be reachable when IfaceMethodNames arrives after BoxedImpls")
		}
		if df, ok := pf.PkgFacts("test/embed0"); !ok || !df.Reachable {
			t.Fatalf("test/embed0 expected reachable, got ok=%v reachable=%v", ok, df.Reachable)
		}
	})

	t.Run("EmptyInterfaceBoxWithoutLiveMethodStaysPruned", func(t *testing.T) {
		mainPkg := &goir.RawSummary{
			PkgPath:           "main",
			HasFuncBoxedImpls: true,
			Reach:             &goir.ReachSummary{InitPure: true, Imports: []string{"test/embed0"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:    "main.main",
					IsRoot: true,
					BoxedImpls: []goir.IfaceImpl{
						{SlotKey: "test/embed0.m()()", ConcreteMethod: "(test/embed0.T).m", Receiver: "test/embed0.T"},
					},
				},
			},
		}

		pf := ipa.Analyze([]*goir.RawSummary{dep, mainPkg}, ipa.PlanOptions{EntryID: "main"})
		if pf.Func("(test/embed0.T).m").Reachable() {
			t.Fatal("(test/embed0.T).m must remain pruned when boxed only into any with no live method names")
		}
		if df, ok := pf.PkgFacts("test/embed0"); ok && df.Reachable {
			t.Fatal("test/embed0 must remain unreachable when no method or symbol is live")
		}
	})
}
