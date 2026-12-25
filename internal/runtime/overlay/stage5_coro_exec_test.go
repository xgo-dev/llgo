package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/types"
)

// compileHostStage5CoroProbeObj compiles a pure-Go package through all 7 LLGo
// stages (including real Stage 5 stackless coroutine lowering of loop-suspending
// workerA/workerB and symmetric iter.Pull producer pullProducer) to verify
// end-to-end Stage 5 F$resume + FlagDirectCall + runtime scheduler + newcoro.
func compileHostStage5CoroProbeObj(t *testing.T, be *llvm.Backend) []byte {
	t.Helper()
	spec := hostTarget()
	const probeSrc = `package coroprobe

import _ "unsafe"

//go:linkname rtGosched runtime.Gosched
func rtGosched()

//go:linkname rtNewprocFunc runtime.newprocFunc
func rtNewprocFunc(f func())

//go:linkname rtScheduleLoop runtime.rtScheduleLoop
func rtScheduleLoop()

//go:linkname rtGOMAXPROCS runtime.GOMAXPROCS
func rtGOMAXPROCS(n int) int

type rtCoro struct{}

//go:linkname rtNewcoro runtime.newcoro
func rtNewcoro(f func(*rtCoro)) *rtCoro

//go:linkname rtCoroswitch runtime.coroswitch
func rtCoroswitch(c *rtCoro)

var (
	traceLog [6]int32
	tracePos int32
	pullVal  int32
)

func workerA() {
	for i := 0; i < 3; i++ {
		if tracePos < 6 {
			traceLog[tracePos] = 1
			tracePos++
		}
		rtGosched()
	}
}

func workerB() {
	for i := 0; i < 3; i++ {
		if tracePos < 6 {
			traceLog[tracePos] = 2
			tracePos++
		}
		rtGosched()
	}
}

func pullProducer(c *rtCoro) {
	for i := int32(1); i <= 3; i++ {
		pullVal = i * 10
		rtCoroswitch(c)
	}
	pullVal = -1
}

func RunStage5CoroTests() int32 {
	// 1. Two Stage 5 loop-suspending goroutines strictly alternating via Gosched (single-P cooperative test).
	rtGOMAXPROCS(1)
	tracePos = 0
	rtNewprocFunc(workerA)
	rtNewprocFunc(workerB)
	rtScheduleLoop()
	if tracePos != 6 {
		return 10
	}
	for i := 0; i < 5; i++ {
		if traceLog[i] == traceLog[i+1] {
			return 11
		}
	}

	// 2. Symmetric Go 1.23+ iter.Pull coroutine via runtime.newcoro / coroswitch.
	pullVal = 0
	c := rtNewcoro(pullProducer)
	rtCoroswitch(c)
	if pullVal != 10 {
		return 21
	}
	rtCoroswitch(c)
	if pullVal != 20 {
		return 22
	}
	rtCoroswitch(c)
	if pullVal != 30 {
		return 23
	}
	rtCoroswitch(c)
	if pullVal != -1 {
		return 24
	}
	return 0
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "coroprobe.go", probeSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse coroprobe: %v", err)
	}
	fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeStdPatch)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeStdPatch,
		GoVersion: "go1.27",
	}).Check(fset, "coroprobe", []*ast.File{f}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(coroprobe): %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   []*directive.FileDirectives{fd},
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeStdPatch,
	}, tpkg, fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(coroprobe): %v", err)
	}
	rtSum := &goir.RawSummary{
		PkgPath: "runtime",
		Funcs: []goir.FuncSummary{
			{Sym: "runtime.Gosched", LocalSuspend: true, LocalSafepoint: true},
			{Sym: "runtime.coroswitch", LocalSuspend: true, LocalSafepoint: true},
			{Sym: "runtime.newprocFunc", LocalSuspend: false, LocalSafepoint: true},
			{Sym: "runtime.rtScheduleLoop", LocalSuspend: false, LocalSafepoint: true},
			{Sym: "runtime.GOMAXPROCS", LocalSuspend: false, LocalSafepoint: true},
			{Sym: "runtime.newcoro", LocalSuspend: false, LocalSafepoint: true},
		},
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary(), rtSum}, ipa.PlanOptions{
		EntryID:             "coroprobe",
		PluginHostOpenWorld: true,
	})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run(coroprobe): %v", err)
	}
	layouts := make(map[string]*coro.FrameLayout)
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("coro.Lower(coroprobe): %v", err)
	}
	if layouts["coroprobe.workerA"] == nil || layouts["coroprobe.workerB"] == nil || layouts["coroprobe.pullProducer"] == nil {
		t.Fatalf("expected Stage 5 stackless frame layouts for workerA, workerB, and pullProducer, got %v", layouts)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(coroprobe): %v", err)
	}
	out, err := be.CompileCGU(cgu, backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(coroprobe): %v", err)
	}
	return out.Object
}

const stage5CoroProbeHarnessC = `
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

extern int32_t run_stage5_coro_tests(void) __asm__("__SYM__coroprobe.RunStage5CoroTests");

int main(void) {
	int32_t rc = run_stage5_coro_tests();
	if (rc != 0) {
		fprintf(stderr, "FAIL: RunStage5CoroTests returned %d\n", rc);
		return 1;
	}
	printf("PASS stage5_coro_interleave_and_newcoro\n");
	return 0;
}
`
