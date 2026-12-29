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
