package ipa

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestClosedWorldReflectMethodPruningAndUnexportedIfaceMatching(t *testing.T) {
	salt := sha256.Sum256([]byte("closed-reflect-mt-v1"))
	makeSums := func(boxSecretIface, directTypelinks bool) []*goir.RawSummary {
		boxed := []string{`*N("example.com/dep.Outer")`}
		if boxSecretIface {
			boxed = append(boxed, `*N("example.com/dep.SecretIface")`)
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/dep"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"example.com/dep.Touch"},
					BoxedTypes:  boxed,
					ReachUses: goir.ReachUses{
						UsesReflect:         true,
						UsesDirectTypeLinks: directTypelinks,
					},
				},
			},
		}
		depSum := &goir.RawSummary{
			PkgPath: "example.com/dep",
			Reach:   &goir.ReachSummary{InitPure: true},
			TypeChildren: map[string][]string{
				`*N("example.com/dep.Outer")`:       {`N("example.com/dep.Outer")`},
				`N("example.com/dep.Outer")`:        {`N("example.com/dep.Inner")`},
				`*N("example.com/dep.SecretIface")`: {`N("example.com/dep.SecretIface")`},
			},
			MethodTypeChildren: []goir.MethodTypeEdge{
				{Receiver: `N("example.com/dep.SecretIface")`, MethodKey: "iface:example.com/dep.secret"},
			},
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/dep.Touch"},
				{Sym: "(example.com/dep.Outer).Public"},
				{Sym: "(example.com/dep.Outer).deadUnexp"},
				{Sym: "(example.com/dep.Outer).secret"},
				{Sym: "(example.com/dep.Inner).Promoted"},
				{Sym: "(example.com/dep.Unboxed).NeverCalled"},
			},
		}
		return []*goir.RawSummary{mainSum, depSum}
	}

	// 1. Closed-world reflect-MT without boxing SecretIface:
	//    Outer.Public and recursive child Inner.Promoted stay reachable;
	//    unboxed Unboxed.NeverCalled and unmatched unexported Outer.deadUnexp / Outer.secret stay pruned.
	pf := Analyze(makeSums(false, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pf.Func("(example.com/dep.Outer).Public").Reachable() {
		t.Fatal("boxed Outer.Public must be reachable")
	}
	if !pf.Func("(example.com/dep.Inner).Promoted").Reachable() {
		t.Fatal("recursive child Inner.Promoted must be reachable")
	}
	if pf.Func("(example.com/dep.Unboxed).NeverCalled").Reachable() {
		t.Fatal("unboxed Unboxed.NeverCalled must stay pruned in closed world")
	}
	if pf.Func("(example.com/dep.Outer).deadUnexp").Reachable() {
		t.Fatal("unmatched unexported Outer.deadUnexp must stay pruned in closed world")
	}
	if pf.Func("(example.com/dep.Outer).secret").Reachable() {
		t.Fatal("Outer.secret must stay pruned while SecretIface is unboxed")
	}

	// 2. Boxing *SecretIface wakes Outer.secret for reflect.Type.Implements while keeping deadUnexp pruned.
	pfIface := Analyze(makeSums(true, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pfIface.Func("(example.com/dep.Outer).secret").Reachable() {
		t.Fatal("boxing *SecretIface must wake matching unexported Outer.secret")
	}
	if pfIface.Func("(example.com/dep.Outer).deadUnexp").Reachable() {
		t.Fatal("unrelated unexported Outer.deadUnexp must stay pruned")
	}

	// 3. UsesDirectTypeLinks escalates conservatively and retains all methods.
	pfOpen := Analyze(makeSums(false, true), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pfOpen.Func("(example.com/dep.Unboxed).NeverCalled").Reachable() ||
		!pfOpen.Func("(example.com/dep.Outer).deadUnexp").Reachable() {
		t.Fatal("UsesDirectTypeLinks must escalate to retain all methods")
	}
}

func TestClosedWorldReflectUnexportedMethodEdgeDoesNotLeakVisibleTypes(t *testing.T) {
	salt := sha256.Sum256([]byte("closed-reflect-unexp-edge-v1"))
	// Mirrors net/rpc/jsonrpc: *rpc.service is boxed into sync.Map, and its sole
	// unexported method (*rpc.service).call takes *rpc.Server. Because unexported
	// concrete methods are not reflect-observable unless matched by a live/visible
	// interface, *rpc.Server must NOT leak into visibleTypes while (*rpc.Server).HandleHTTP
	// stays unreachable in IPA.
	sums := []*goir.RawSummary{
		{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/rpc"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"(*example.com/rpc.Server).Register"},
					ReachUses:   goir.ReachUses{UsesReflect: true, UsesTypeLinks: true},
				},
			},
		},
		{
			PkgPath: "example.com/rpc",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/http"}},
			TypeChildren: map[string][]string{
				`*N("example.com/rpc.service")`: {`N("example.com/rpc.service")`},
				`*N("example.com/rpc.Server")`:  {`N("example.com/rpc.Server")`},
			},
			MethodTypeChildren: []goir.MethodTypeEdge{
				{
					Receiver:  `*N("example.com/rpc.service")`,
					MethodKey: `example.com/rpc.call(*example.com/rpc.Server)()`,
					Types:     []string{`*N("example.com/rpc.Server")`},
				},
				{
					Receiver:  `*N("example.com/rpc.Server")`,
					MethodKey: `HandleHTTP()()`,
				},
			},
			Funcs: []goir.FuncSummary{
				{
					Sym:        "(*example.com/rpc.Server).Register",
					BoxedTypes: []string{`*N("example.com/rpc.service")`},
				},
				{
					Sym:           "(*example.com/rpc.service).call",
					MethodSlotKey: `example.com/rpc.call(*example.com/rpc.Server)()`,
				},
				{
					Sym:           "(*example.com/rpc.Server).HandleHTTP",
					MethodSlotKey: `HandleHTTP()()`,
					DirectCalls:   []string{"example.com/http.Handle"},
				},
			},
		},
		{
			PkgPath: "example.com/http",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/http.Handle"},
			},
		},
	}

	pf := Analyze(sums, PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pf.IsReflectVisibleType(`N("example.com/rpc.Server")`) ||
		pf.IsReflectVisibleType(`*N("example.com/rpc.Server")`) {
		t.Fatalf("unexported (*rpc.service).call must NOT leak rpc.Server into visibleTypes (val=%v ptr=%v)",
			pf.IsReflectVisibleType(`N("example.com/rpc.Server")`),
			pf.IsReflectVisibleType(`*N("example.com/rpc.Server")`))
	}
	if pf.Func("(*example.com/rpc.Server).HandleHTTP").Reachable() {
		t.Fatal("unboxed (*rpc.Server).HandleHTTP must stay pruned")
	}
	if pf.Func("example.com/http.Handle").Reachable() {
		t.Fatal("callee example.com/http.Handle of unboxed Server.HandleHTTP must stay pruned")
	}
}

func TestClosedWorldReflectUnexpIfaceMethodSignatureQualifiedOrderIndependent(t *testing.T) {
	salt := sha256.Sum256([]byte("closed-reflect-unexp-order-v1"))
	// Outer is boxed BEFORE SecretIface; Outer's unexported method edge carries a
	// signature-qualified MethodSlotKey referencing *Hidden. Matching SecretIface's
	// iface:dep.secret must wake BOTH (Outer).secret and *Hidden (and Hidden.Exported).
	sums := []*goir.RawSummary{
		{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/dep"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"example.com/dep.Touch"},
					BoxedTypes:  []string{`*N("example.com/dep.Outer")`, `*N("example.com/dep.SecretIface")`},
					ReachUses:   goir.ReachUses{UsesReflect: true},
				},
			},
		},
		{
			PkgPath: "example.com/dep",
			Reach:   &goir.ReachSummary{InitPure: true},
			TypeChildren: map[string][]string{
				`*N("example.com/dep.Outer")`:       {`N("example.com/dep.Outer")`},
				`*N("example.com/dep.Hidden")`:      {`N("example.com/dep.Hidden")`},
				`*N("example.com/dep.SecretIface")`: {`N("example.com/dep.SecretIface")`},
			},
			MethodTypeChildren: []goir.MethodTypeEdge{
				{
					Receiver:  `N("example.com/dep.Outer")`,
					MethodKey: `example.com/dep.secret(*example.com/dep.Hidden)()`,
					Types:     []string{`*N("example.com/dep.Hidden")`},
				},
				{
					Receiver:  `N("example.com/dep.SecretIface")`,
					MethodKey: `iface:example.com/dep.secret`,
				},
			},
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/dep.Touch"},
				{Sym: "(example.com/dep.Outer).secret", MethodSlotKey: `example.com/dep.secret(*example.com/dep.Hidden)()`},
				{Sym: "(example.com/dep.Hidden).Exported", MethodSlotKey: `Exported()()`},
			},
		},
	}

	pf := Analyze(sums, PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pf.Func("(example.com/dep.Outer).secret").Reachable() {
		t.Fatal("expected (dep.Outer).secret reachable when SecretIface is boxed")
	}
	if !pf.IsReflectVisibleType(`*N("example.com/dep.Hidden")`) {
		t.Fatal("expected *dep.Hidden visible via matched unexported method edge")
	}
	if !pf.Func("(example.com/dep.Hidden).Exported").Reachable() {
		t.Fatal("expected (dep.Hidden).Exported reachable via matched unexported method edge")
	}
}

func TestClosedWorldSliceHashTracksForeignUnexpBoxedImplReachability(t *testing.T) {
	salt := sha256.Sum256([]byte("closed-reflect-boxed-unexp-slicehash-v1"))
	makeSums := func(callForeignUnexp bool) []*goir.RawSummary {
		mainCalls := []string{"example.com/user.Box"}
		if callForeignUnexp {
			mainCalls = append(mainCalls, "(*example.com/dep.Base).hidden")
		}
		return []*goir.RawSummary{
			{
				PkgPath: "main",
				Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/user", "example.com/dep"}},
				Funcs: []goir.FuncSummary{
					{
						Sym:         "main.main",
						IsRoot:      true,
						DirectCalls: mainCalls,
						ReachUses:   goir.ReachUses{UsesReflect: true},
					},
				},
			},
			{
				PkgPath:           "example.com/user",
				Reach:             &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/dep"}},
				HasFuncBoxedImpls: true,
				BoxedImpls: []goir.IfaceImpl{
					{
						SlotKey:        "example.com/dep.hidden()()",
						ConcreteMethod: "(*example.com/dep.Base).hidden",
						Receiver:       "*example.com/user.Wrap",
					},
				},
				Funcs: []goir.FuncSummary{
					{Sym: "example.com/user.Box"},
				},
			},
			{
				PkgPath: "example.com/dep",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs: []goir.FuncSummary{
					{Sym: "(*example.com/dep.Base).hidden"},
				},
			},
		}
	}

	pfPruned := Analyze(makeSums(false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	pfLive := Analyze(makeSums(true), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pfPruned.Func("(*example.com/dep.Base).hidden").Reachable() {
		t.Fatal("expected (*dep.Base).hidden pruned in baseline")
	}
	if !pfLive.Func("(*example.com/dep.Base).hidden").Reachable() {
		t.Fatal("expected (*dep.Base).hidden live when directly called")
	}
	if pfPruned.SliceHash("example.com/user") == pfLive.SliceHash("example.com/user") {
		t.Fatal("example.com/user SliceHash must change when foreign unexported BoxedImpl reachability changes")
	}
}
