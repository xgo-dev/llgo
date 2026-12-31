package ipa

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestClosedWorldReceiverScopedLiveMethodNamesGate(t *testing.T) {
	t.Parallel()
	salt := sha256.Sum256([]byte("receiver-scoped-live-methods-v1"))

	// Test both discovery orders:
	// (A) liveMethodNames ("String") discovered before boxing LiveBoxed
	// (B) boxing LiveBoxed discovered before liveMethodNames ("String")
	for _, boxFirst := range []bool{false, true} {
		name := "live_name_before_box"
		if boxFirst {
			name = "box_before_live_name"
		}
		t.Run(name, func(t *testing.T) {
			mainCalls := []string{"example.com/fmtlike.Print", "example.com/dep.UseAll"}
			if boxFirst {
				mainCalls = []string{"example.com/dep.UseAll", "example.com/fmtlike.Print"}
			}
			sums := []*goir.RawSummary{
				{
					PkgPath: "main",
					Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/fmtlike", "example.com/dep"}},
					Funcs: []goir.FuncSummary{
						{Sym: "main.main", IsRoot: true, DirectCalls: mainCalls},
					},
				},
				{
					PkgPath: "example.com/fmtlike",
					Reach:   &goir.ReachSummary{InitPure: true},
					Funcs: []goir.FuncSummary{
						{
							Sym:              "example.com/fmtlike.Print",
							IfaceMethodNames: []string{"String"},
							ReachUses:        goir.ReachUses{UsesDynamicIfaceAssert: true},
						},
					},
				},
				{
					PkgPath: "example.com/dep",
					Reach:   &goir.ReachSummary{InitPure: true},
					Funcs: []goir.FuncSummary{
						{
							Sym:        "example.com/dep.UseAll",
							BoxedTypes: []string{`N("example.com/dep.LiveBoxed")`},
						},
						{Sym: "(example.com/dep.LiveBoxed).String", MethodSlotKey: "String()string"},
						{Sym: "(example.com/dep.DeadUnboxed).String", MethodSlotKey: "String()string"},
					},
				},
			}
			pf := Analyze(sums, PlanOptions{EntryID: "main", BuildConfigSalt: salt})
			if !pf.Func("(example.com/dep.LiveBoxed).String").Reachable() {
				t.Fatal("boxed receiver LiveBoxed.String must be retained")
			}
			if pf.Func("(example.com/dep.DeadUnboxed).String").Reachable() {
				t.Fatal("unboxed DeadUnboxed.String must stay pruned in closed world")
			}
		})
	}
}

func TestUnexportedStructFieldDescriptorVsMethodPruningGate(t *testing.T) {
	t.Parallel()
	salt := sha256.Sum256([]byte("unexp-field-vs-method-gate-v1"))

	makeSums := func(useReflectCall, useTypeSynth bool) []*goir.RawSummary {
		return []*goir.RawSummary{
			{
				PkgPath: "main",
				Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/oslike", "example.com/timelike"}},
				Funcs: []goir.FuncSummary{
					{
						Sym:              "main.main",
						IsRoot:           true,
						DirectCalls:      []string{"example.com/oslike.Stat"},
						IfaceMethodNames: []string{"String"},
						ReachUses: goir.ReachUses{
							UsesDynamicIfaceAssert: true,
							UsesReflect:            useReflectCall,
							UsesMethodMetadata:     true,
							UsesReflectTypeSynth:   useTypeSynth,
						},
					},
				},
			},
			{
				PkgPath: "example.com/oslike",
				Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/timelike"}},
				TypeChildren: map[string][]string{
					`*N("example.com/oslike.fileStat")`: {`N("example.com/oslike.fileStat")`},
					`N("example.com/oslike.fileStat")`:  {`N("example.com/timelike.Time")`, `N("example.com/oslike.Exported")`},
				},
				MethodTypeChildren: []goir.MethodTypeEdge{
					{
						Receiver:  `N("example.com/oslike.fileStat")`,
						MethodKey: "unexpfield:",
						Types:     []string{`N("example.com/timelike.Time")`},
					},
					{
						Receiver:  `*N("example.com/oslike.fileStat")`,
						MethodKey: "ModTime()N(\"example.com/timelike.Time\")",
						Types:     []string{`N("example.com/timelike.Time")`},
					},
				},
				Funcs: []goir.FuncSummary{
					{
						Sym:        "example.com/oslike.Stat",
						BoxedTypes: []string{`*N("example.com/oslike.fileStat")`},
					},
					{Sym: "(example.com/oslike.Exported).String", MethodSlotKey: "String()string"},
					{Sym: "(*example.com/oslike.fileStat).ModTime", MethodSlotKey: "ModTime()N(\"example.com/timelike.Time\")"},
				},
			},
			{
				PkgPath: "example.com/timelike",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs: []goir.FuncSummary{
					{Sym: "(example.com/timelike.Time).String", MethodSlotKey: "String()string"},
				},
			},
		}
	}

	// 1. Closed-world fmt_dyn-style (no allMTActivated, no type synthesis):
	//    - timelike.Time stays reflect-visible (descriptor fidelity for fileStat.modTime),
	//    - Exported.String is retained (exported field can be boxed via reflect.Value.Interface),
	//    - timelike.Time.String stays PRUNED (unexported read-only field cannot be boxed via Interface,
	//      and ModTime() is uncalled under Level 1 UsesMethodMetadata).
	pf := Analyze(makeSums(false, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pf.IsReflectVisibleTypeForPkg("example.com/oslike", `N("example.com/timelike.Time")`) {
		t.Fatal("unexported field type timelike.Time must remain reflect-visible for struct descriptor metadata")
	}
	if !pf.Func("(example.com/oslike.Exported).String").Reachable() {
		t.Fatal("exported struct field method Exported.String must be retained")
	}
	if pf.Func("(example.com/timelike.Time).String").Reachable() {
		t.Fatal("unexported-only field type timelike.Time.String must stay pruned without allMTActivated/typeSynth")
	}

	// 2. When full reflect method tables activate, timelike.Time.String wakes up conservatively.
	pfReflect := Analyze(makeSums(true, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pfReflect.Func("(example.com/timelike.Time).String").Reachable() {
		t.Fatal("timelike.Time.String must wake up when full reflect method tables activate")
	}
}

func TestDeferredReflectMakeMethodValueGate(t *testing.T) {
	t.Parallel()
	salt := sha256.Sum256([]byte("defer-make-method-val-gate-v1"))

	makeSums := func(callMethodByName, openWorld bool) []*goir.RawSummary {
		mainCalls := []string{"reflect.valueInterface"}
		if callMethodByName {
			mainCalls = append(mainCalls, "(reflect.Value).MethodByName")
		}
		return []*goir.RawSummary{
			{
				PkgPath: "main",
				Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"reflect"}},
				Funcs: []goir.FuncSummary{
					{Sym: "main.main", IsRoot: true, DirectCalls: mainCalls},
				},
			},
			{
				PkgPath: "reflect",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs: []goir.FuncSummary{
					{
						Sym:         "reflect.valueInterface",
						DirectCalls: []string{"reflect.makeMethodValue"},
					},
					{
						Sym:         "reflect.makeMethodValue",
						DirectCalls: []string{"reflect.funcLayout"},
					},
					{Sym: "reflect.funcLayout"},
					{Sym: "(reflect.Value).MethodByName"},
				},
			},
		}
	}

	// 1. Without any flagMethod producer, reflect.makeMethodValue and reflect.funcLayout stay pruned.
	pf := Analyze(makeSums(false, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pf.Func("reflect.makeMethodValue").Reachable() {
		t.Fatal("reflect.makeMethodValue must stay pruned when no Value.Method/MethodByName/Methods is reachable")
	}
	if pf.Func("reflect.funcLayout").Reachable() {
		t.Fatal("reflect.funcLayout must stay pruned when reflect.makeMethodValue is deferred")
	}

	// 2. Reaching (reflect.Value).MethodByName immediately wakes reflect.makeMethodValue + reflect.funcLayout.
	pfWake := Analyze(makeSums(true, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pfWake.Func("reflect.makeMethodValue").Reachable() || !pfWake.Func("reflect.funcLayout").Reachable() {
		t.Fatal("reaching (reflect.Value).MethodByName must wake reflect.makeMethodValue and reflect.funcLayout")
	}

	// 3. Open-world plugin host conservatively retains reflect.makeMethodValue.
	pfOpen := Analyze(makeSums(false, true), PlanOptions{
		EntryID:             "main",
		BuildConfigSalt:     salt,
		PluginHostOpenWorld: true,
	})
	if !pfOpen.Func("reflect.makeMethodValue").Reachable() {
		t.Fatal("PluginHostOpenWorld must retain reflect.makeMethodValue")
	}
}
