package ipa

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func makeRuntimeSummaryForMemProfTest() *goir.RawSummary {
	return &goir.RawSummary{
		PkgPath: "runtime",
		Funcs: []goir.FuncSummary{
			{Sym: "runtime.MemProfile", IsRoot: true, DirectCalls: []string{"runtime.rtMemProfile"}},
			{Sym: "runtime.rtMemProfile", IsRoot: true},
			{Sym: "runtime.pprof_memProfileInternal", IsRoot: true, DirectCalls: []string{"runtime.rtPprofMemProfileInternal"}},
			{Sym: "runtime.rtPprofMemProfileInternal", IsRoot: true},
			{Sym: "runtime.gcAllocObject", IsRoot: true},
		},
		Reach: &goir.ReachSummary{
			InitPure: true,
		},
	}
}

func TestUsesMemProfileReachabilityAndConservatism(t *testing.T) {
	salt := sha256.Sum256([]byte("memprof-test-salt"))
	opts := PlanOptions{EntryID: "main", BuildConfigSalt: salt}
	rtSum := makeRuntimeSummaryForMemProfTest()

	depSum := &goir.RawSummary{
		PkgPath: "example.com/dep",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/dep.Helper"},
			{Sym: "example.com/dep.DeadProfiler", DirectCalls: []string{"runtime.MemProfile"}},
		},
		Reach: &goir.ReachSummary{
			Imports:  []string{"runtime"},
			InitPure: true,
		},
	}

	t.Run("plain_program_and_MemProfileRate_only_pruned", func(t *testing.T) {
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"example.com/dep.Helper"},
				DataRefs:    []string{"runtime.MemProfileRate"},
			}},
			Reach: &goir.ReachSummary{
				Imports: []string{"example.com/dep", "runtime"},
			},
		}
		facts := Analyze([]*goir.RawSummary{rtSum, depSum, mainSum}, opts)
		if facts.UsesMemProfile() {
			t.Fatal("plain program reading/writing runtime.MemProfileRate with unreachable DeadProfiler must have UsesMemProfile() == false")
		}
		if !facts.Func("runtime.MemProfile").Reachable() {
			t.Fatal("runtime.MemProfile remains seeded in runtime summary")
		}
		// Round-trip binary codec must preserve UsesMemProfile() == false.
		bin, err := facts.MarshalBinary()
		if err != nil {
			t.Fatalf("MarshalBinary: %v", err)
		}
		dec, err := UnmarshalProgramFacts(bin)
		if err != nil {
			t.Fatalf("UnmarshalProgramFacts: %v", err)
		}
		if dec.UsesMemProfile() {
			t.Fatal("decoded ProgramFacts lost UsesMemProfile() == false")
		}
	})

	t.Run("direct_call_runtime_MemProfile", func(t *testing.T) {
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"example.com/dep.Helper", "runtime.MemProfile"},
			}},
			Reach: &goir.ReachSummary{Imports: []string{"example.com/dep", "runtime"}},
		}
		facts := Analyze([]*goir.RawSummary{rtSum, depSum, mainSum}, opts)
		if !facts.UsesMemProfile() {
			t.Fatal("direct call to runtime.MemProfile must set UsesMemProfile() == true")
		}
		bin, err := facts.MarshalBinary()
		if err != nil {
			t.Fatalf("MarshalBinary: %v", err)
		}
		dec, err := UnmarshalProgramFacts(bin)
		if err != nil {
			t.Fatalf("UnmarshalProgramFacts: %v", err)
		}
		if !dec.UsesMemProfile() {
			t.Fatal("decoded ProgramFacts lost UsesMemProfile() == true")
		}
	})

	t.Run("funcval_dataref_runtime_MemProfile", func(t *testing.T) {
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{{
				Sym:      "main.main",
				IsRoot:   true,
				DataRefs: []string{"runtime.MemProfile"},
			}},
			Reach: &goir.ReachSummary{Imports: []string{"runtime"}},
		}
		if !Analyze([]*goir.RawSummary{rtSum, mainSum}, opts).UsesMemProfile() {
			t.Fatal("func value DataRef to runtime.MemProfile must set UsesMemProfile() == true")
		}
	})

	t.Run("global_funcval_table_runtime_MemProfile", func(t *testing.T) {
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{{
				Sym:      "main.main",
				IsRoot:   true,
				DataRefs: []string{"main.hooks"},
			}},
			Reach: &goir.ReachSummary{
				Imports: []string{"runtime"},
				GlobalFuncValSigs: map[string][]goir.FuncSigTarget{
					"main.hooks": {{SigKey: "func([]runtime.MemProfileRecord,bool)(int,bool)", TargetSym: "runtime.MemProfile"}},
				},
			},
		}
		if !Analyze([]*goir.RawSummary{rtSum, mainSum}, opts).UsesMemProfile() {
			t.Fatal("reachable global funcval referencing runtime.MemProfile must set UsesMemProfile() == true")
		}
	})

	t.Run("pprof_linkname_memProfileInternal", func(t *testing.T) {
		pprofSum := &goir.RawSummary{
			PkgPath: "runtime/pprof",
			Funcs: []goir.FuncSummary{{
				Sym:         "runtime/pprof.writeHeapInternal",
				DirectCalls: []string{"runtime.pprof_memProfileInternal"},
			}},
			Reach: &goir.ReachSummary{Imports: []string{"runtime"}},
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"runtime/pprof.writeHeapInternal"},
			}},
			Reach: &goir.ReachSummary{Imports: []string{"runtime/pprof"}},
		}
		if !Analyze([]*goir.RawSummary{rtSum, pprofSum, mainSum}, opts).UsesMemProfile() {
			t.Fatal("runtime/pprof calling runtime.pprof_memProfileInternal must set UsesMemProfile() == true")
		}
	})

	t.Run("interface_method_calling_MemProfile", func(t *testing.T) {
		implSum := &goir.RawSummary{
			PkgPath: "example.com/impl",
			Funcs: []goir.FuncSummary{{
				Sym:         "(*example.com/impl.Dumper).Dump",
				DirectCalls: []string{"runtime.MemProfile"},
			}},
			BoxedImpls: []goir.IfaceImpl{{
				SlotKey:        "Dump()",
				ConcreteMethod: "(*example.com/impl.Dumper).Dump",
			}},
			Reach: &goir.ReachSummary{Imports: []string{"runtime"}},
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{{
				Sym:            "main.main",
				IsRoot:         true,
				IfaceCallSlots: []string{"Dump()"},
			}},
			Reach: &goir.ReachSummary{Imports: []string{"example.com/impl"}},
		}
		if !Analyze([]*goir.RawSummary{rtSum, implSum, mainSum}, opts).UsesMemProfile() {
			t.Fatal("interface method calling runtime.MemProfile must set UsesMemProfile() == true")
		}
	})

	t.Run("asm_ref_runtime_MemProfile", func(t *testing.T) {
		asmPkg := &goir.RawSummary{
			PkgPath: "example.com/asm",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/asm.Call"}},
			Reach: &goir.ReachSummary{
				Imports: []string{"runtime"},
				AsmRefs: []string{"runtime.MemProfile"},
			},
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Funcs: []goir.FuncSummary{{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"example.com/asm.Call"},
			}},
			Reach: &goir.ReachSummary{Imports: []string{"example.com/asm"}},
		}
		if !Analyze([]*goir.RawSummary{rtSum, asmPkg, mainSum}, opts).UsesMemProfile() {
			t.Fatal("asm reference to runtime.MemProfile must set UsesMemProfile() == true")
		}
	})

	t.Run("conservative_fallbacks", func(t *testing.T) {
		var nilFacts *ProgramFacts
		if !nilFacts.UsesMemProfile() {
			t.Fatal("nil ProgramFacts must conservatively report UsesMemProfile() == true")
		}
		plainMain := &goir.RawSummary{
			PkgPath: "main",
			Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true}},
			Reach:   &goir.ReachSummary{Imports: []string{"runtime"}},
		}
		openOpts := opts
		openOpts.PluginHostOpenWorld = true
		if !Analyze([]*goir.RawSummary{rtSum, plainMain}, openOpts).UsesMemProfile() {
			t.Fatal("PluginHostOpenWorld must conservatively keep UsesMemProfile() == true")
		}
		noReachDep := &goir.RawSummary{
			PkgPath: "example.com/noreach",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/noreach.Fn"}},
		}
		mainWithNoReach := &goir.RawSummary{
			PkgPath: "main",
			Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: []string{"example.com/noreach.Fn"}}},
			Reach:   &goir.ReachSummary{Imports: []string{"example.com/noreach"}},
		}
		if !Analyze([]*goir.RawSummary{rtSum, noReachDep, mainWithNoReach}, opts).UsesMemProfile() {
			t.Fatal("missing ReachSummary must conservatively keep UsesMemProfile() == true")
		}
		if !Analyze([]*goir.RawSummary{rtSum}, PlanOptions{EntryID: "runtime", BuildConfigSalt: salt}).UsesMemProfile() {
			t.Fatal("runtime entry build must conservatively keep UsesMemProfile() == true")
		}
		pluginSum := &goir.RawSummary{
			PkgPath: "plugin",
			Funcs:   []goir.FuncSummary{{Sym: "plugin.Open"}},
			Reach:   &goir.ReachSummary{Imports: []string{"runtime"}},
		}
		mainPlugin := &goir.RawSummary{
			PkgPath: "main",
			Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: []string{"plugin.Open"}}},
			Reach:   &goir.ReachSummary{Imports: []string{"plugin"}},
		}
		if !Analyze([]*goir.RawSummary{rtSum, pluginSum, mainPlugin}, opts).UsesMemProfile() {
			t.Fatal("reachable plugin.Open must conservatively keep UsesMemProfile() == true")
		}
	})

	t.Run("slice_hash_isolates_runtime_only", func(t *testing.T) {
		mainPlain := &goir.RawSummary{
			PkgPath: "main",
			Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: []string{"example.com/dep.Helper"}}},
			Reach:   &goir.ReachSummary{Imports: []string{"example.com/dep", "runtime"}},
		}
		mainProf := &goir.RawSummary{
			PkgPath: "main",
			Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: []string{"example.com/dep.Helper", "runtime.MemProfile"}}},
			Reach:   &goir.ReachSummary{Imports: []string{"example.com/dep", "runtime"}},
		}
		fPlain := Analyze([]*goir.RawSummary{rtSum, depSum, mainPlain}, opts)
		fProf := Analyze([]*goir.RawSummary{rtSum, depSum, mainProf}, opts)
		if fPlain.UsesMemProfile() || !fProf.UsesMemProfile() {
			t.Fatalf("unexpected UsesMemProfile flags: plain=%v prof=%v", fPlain.UsesMemProfile(), fProf.UsesMemProfile())
		}
		if fPlain.SliceHash("runtime") == fProf.SliceHash("runtime") {
			t.Fatal("runtime SliceHash must differ when UsesMemProfile flips")
		}
		if fPlain.SliceHash("example.com/dep") != fProf.SliceHash("example.com/dep") {
			t.Fatal("non-runtime dep SliceHash must remain identical when only UsesMemProfile flips")
		}
	})
}

func TestUsesNumCgoCallReachabilityAndSliceHash(t *testing.T) {
	salt := sha256.Sum256([]byte("numcgocall-test-salt"))
	opts := PlanOptions{EntryID: "main", BuildConfigSalt: salt, KeepAllSafeStd: []string{"fmt"}}
	rtSum := &goir.RawSummary{
		PkgPath: "runtime",
		Funcs: []goir.FuncSummary{
			{Sym: "runtime.NumCgoCall", IsRoot: true},
		},
		Reach: &goir.ReachSummary{InitPure: true},
	}
	stdDep := &goir.RawSummary{
		PkgPath: "fmt",
		Funcs:   []goir.FuncSummary{{Sym: "fmt.Println"}},
		Reach:   &goir.ReachSummary{Imports: []string{"runtime"}, InitPure: true},
	}
	userDep := &goir.RawSummary{
		PkgPath: "example.com/cdep",
		Funcs:   []goir.FuncSummary{{Sym: "example.com/cdep.Call"}},
		Reach:   &goir.ReachSummary{Imports: []string{"runtime"}, InitPure: true},
	}
	mainPlain := &goir.RawSummary{
		PkgPath: "main",
		Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: []string{"fmt.Println", "example.com/cdep.Call"}}},
		Reach:   &goir.ReachSummary{Imports: []string{"fmt", "example.com/cdep", "runtime"}},
	}
	mainCount := &goir.RawSummary{
		PkgPath: "main",
		Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: []string{"fmt.Println", "example.com/cdep.Call", "runtime.NumCgoCall"}}},
		Reach:   &goir.ReachSummary{Imports: []string{"fmt", "example.com/cdep", "runtime"}},
	}

	fPlain := Analyze([]*goir.RawSummary{rtSum, stdDep, userDep, mainPlain}, opts)
	fCount := Analyze([]*goir.RawSummary{rtSum, stdDep, userDep, mainCount}, opts)
	if fPlain.UsesNumCgoCall() {
		t.Fatal("plain program must have UsesNumCgoCall() == false")
	}
	if !fCount.UsesNumCgoCall() {
		t.Fatal("program calling runtime.NumCgoCall must have UsesNumCgoCall() == true")
	}

	// Binary round-trip must preserve UsesNumCgoCall on both false and true.
	for _, tc := range []struct {
		name  string
		facts *ProgramFacts
		want  bool
	}{
		{"plain", fPlain, false},
		{"count", fCount, true},
	} {
		bin, err := tc.facts.MarshalBinary()
		if err != nil {
			t.Fatalf("%s MarshalBinary: %v", tc.name, err)
		}
		dec, err := UnmarshalProgramFacts(bin)
		if err != nil {
			t.Fatalf("%s UnmarshalProgramFacts: %v", tc.name, err)
		}
		if dec.UsesNumCgoCall() != tc.want {
			t.Fatalf("%s decoded UsesNumCgoCall = %v, want %v", tc.name, dec.UsesNumCgoCall(), tc.want)
		}
	}

	if fPlain.SliceHash("example.com/cdep") == fCount.SliceHash("example.com/cdep") {
		t.Fatal("non-shared user package SliceHash must flip when UsesNumCgoCall changes")
	}
	if !fPlain.IsSharedStdPkg("fmt") || !fCount.IsSharedStdPkg("fmt") {
		t.Fatalf("expected fmt to be marked shared stdlib in both analyses: plain=%v count=%v",
			fPlain.IsSharedStdPkg("fmt"), fCount.IsSharedStdPkg("fmt"))
	}
	if fPlain.SliceHash("fmt") != fCount.SliceHash("fmt") {
		t.Fatal("shared stdlib package SliceHash must remain stable when UsesNumCgoCall flips")
	}

	openOpts := opts
	openOpts.PluginHostOpenWorld = true
	if !Analyze([]*goir.RawSummary{rtSum, userDep, mainPlain}, openOpts).UsesNumCgoCall() {
		t.Fatal("PluginHostOpenWorld must conservatively report UsesNumCgoCall() == true")
	}
}
