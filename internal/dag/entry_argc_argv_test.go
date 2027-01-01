package dag

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestEntryMainCGUOmitArgcArgv(t *testing.T) {
	t.Parallel()
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	hasGlobal := func(cgu *lir.CGU, sym string) bool {
		for _, g := range cgu.Globals {
			if g.Sym == sym {
				return true
			}
		}
		return false
	}
	hasAddrSym := func(fn *lir.Func, sym string) bool {
		for vi := range fn.NumValues() {
			v := fn.Value(ssa.ValueID(vi))
			if v.Op == lir.OpSymAddr && v.AuxSym == sym {
				return true
			}
		}
		return false
	}

	cguOmit, err := buildEntryMainCGUWithOpts(spec, nil, "main.main", entryMainOpts{
		noUnwind:     true,
		omitArgcArgv: true,
	})
	if err != nil {
		t.Fatalf("buildEntryMainCGUWithOpts(omitArgcArgv=true): %v", err)
	}
	if err := cguOmit.Verify(); err != nil {
		t.Fatalf("cguOmit.Verify: %v", err)
	}
	if hasGlobal(cguOmit, "__llgo_argc") || hasGlobal(cguOmit, "__llgo_argv") {
		t.Fatalf("omitArgcArgv=true unexpectedly emitted __llgo_argc/__llgo_argv globals: %+v", cguOmit.Globals)
	}
	mainOmit := cguOmit.Func("main")
	if mainOmit == nil {
		t.Fatal("missing main function in cguOmit")
	}
	if hasAddrSym(mainOmit, "__llgo_argc") || hasAddrSym(mainOmit, "__llgo_argv") {
		t.Fatal("omitArgcArgv=true unexpectedly stored to __llgo_argc/__llgo_argv in main")
	}

	cguKeep, err := buildEntryMainCGUWithOpts(spec, nil, "main.main", entryMainOpts{
		noUnwind:     true,
		omitArgcArgv: false,
	})
	if err != nil {
		t.Fatalf("buildEntryMainCGUWithOpts(omitArgcArgv=false): %v", err)
	}
	if err := cguKeep.Verify(); err != nil {
		t.Fatalf("cguKeep.Verify: %v", err)
	}
	if !hasGlobal(cguKeep, "__llgo_argc") || !hasGlobal(cguKeep, "__llgo_argv") {
		t.Fatalf("omitArgcArgv=false must emit __llgo_argc and __llgo_argv globals")
	}
	mainKeep := cguKeep.Func("main")
	if mainKeep == nil || !hasAddrSym(mainKeep, "__llgo_argc") || !hasAddrSym(mainKeep, "__llgo_argv") {
		t.Fatal("omitArgcArgv=false must store argc/argv into __llgo_argc/__llgo_argv")
	}
}

func TestReachableSummariesRefArgcArgv(t *testing.T) {
	t.Parallel()
	salt := sha256.Sum256([]byte("argc-argv-ref-gate-v1"))

	makePrepared := func(mainSum *goir.RawSummary) *preparedBuild {
		pf := ipa.Analyze([]*goir.RawSummary{mainSum}, ipa.PlanOptions{
			EntryID:         "main",
			BuildConfigSalt: salt,
		})
		return &preparedBuild{
			reachableOrder: []string{"main"},
			l2ByPkg: map[string]*l2Entry{
				"main": {pkgPath: "main", rawSummary: mainSum},
			},
			facts: pf,
		}
	}

	// 1. Minimal freestanding summary with no __llgo_argc / __llgo_argv reference.
	cleanSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "main.main", IsRoot: true, DirectCalls: []string{"puts"}},
			{Sym: "main.deadArgcReader", DataRefs: []string{"__llgo_argc"}},
		},
	}
	if reachableSummariesRefArgcArgv(makePrepared(cleanSum), nil) {
		t.Fatal("clean freestanding summary (with only unreachable deadArgcReader) must not report argc/argv ref")
	}

	// 2. Reachable function referencing //go:linkname __llgo_argc via DataRefs.
	linknameSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "main.main", IsRoot: true, DataRefs: []string{"__llgo_argc"}},
		},
	}
	if !reachableSummariesRefArgcArgv(makePrepared(linknameSum), nil) {
		t.Fatal("reachable DataRef to __llgo_argc must preserve __llgo_argc/__llgo_argv")
	}

	// 3. Package-level asm/symbol ref to __llgo_argv.
	asmRefSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, AsmRefs: []string{"__llgo_argv"}},
		Funcs: []goir.FuncSummary{
			{Sym: "main.main", IsRoot: true},
		},
	}
	if !reachableSummariesRefArgcArgv(makePrepared(asmRefSum), nil) {
		t.Fatal("AsmRefs mentioning __llgo_argv must preserve __llgo_argc/__llgo_argv")
	}
}
