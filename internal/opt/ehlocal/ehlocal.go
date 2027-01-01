// Package ehlocal implements local panic/recover non-unwinding devirtualization
// over mutable GoIR. When a non-suspending function has a statically known,
// acyclic recovering defer dominating a local panic (or a tiny intra-package
// always-panicking helper call) with no intervening dynamic or conditional
// defers, ehlocal lowers the panic into a direct local branch to an inlined
// copy of the recovering defer handler, bypassing runtime.gopanic and DWARF
// unwinding while preserving exact Go 1.21+ panic(nil), Goexit, named-return,
// LIFO multi-defer, repanic, and stack-inspection semantics.
package ehlocal

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	// SymDisarmDefer is the GoIR OpIntrinsic symbol lowered in internal/lower
	// to clear static open-coded defer_mask bits (AuxInt) before entering a
	// devirtualized local recover handler.
	SymDisarmDefer = "__llgo.eh.disarmDefer"

	// SymPanicNilError is the runtime helper that materializes a boxed
	// *runtime.PanicNilError for Go 1.21+ panic(nil) without unwinding.
	SymPanicNilError = "runtime.ehPanicNilError"
)

// Stats records devirtualization counters for diagnostics and testing.
type Stats struct {
	FuncsRewritten    int
	PanicSitesDevirt  int
	HelperSitesDevirt int
	DefersElided      int
	DeferRunsElided   int
}

// Options configures local panic/recover devirtualization.
type Options struct {
	OptimizeSize bool
	Race         bool
	ReadBody     func(sym string) (goir.Func, bool)
	Debug        int
	DiagWriter   io.Writer
	SpecFacts    map[string]ipa.FuncFacts
	Stats        *Stats
}

// Run rewrites eligible non-suspending defer/recover functions in mutable pkg
// in place, cloning only functions that are actually transformed.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("ehlocal: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("ehlocal: expected mutable working package")
	}
	if pkg.PkgPath() == "runtime" {
		return nil
	}

	ac := newAnalyzeCtx(pkg, facts, opts)
	origCount := pkg.NumFuncs()
	for fi := range origCount {
		fn := pkg.FuncAt(fi)
		plan := ac.analyzeFunc(fn)
		if plan == nil {
			continue
		}
		if err := rewriteFunc(pkg, fn, plan); err != nil {
			return fmt.Errorf("ehlocal: %s: %w", fn.Sym(), err)
		}
		if opts.Stats != nil {
			opts.Stats.FuncsRewritten++
			for _, s := range plan.sites {
				if s.kind == siteDirectPanic {
					opts.Stats.PanicSitesDevirt++
				} else {
					opts.Stats.HelperSitesDevirt++
				}
			}
			if plan.elideRecDefer {
				opts.Stats.DefersElided++
			}
			if plan.elideDeferRun {
				opts.Stats.DeferRunsElided++
			}
		}
		if opts.Debug > 0 && opts.DiagWriter != nil {
			fmt.Fprintf(opts.DiagWriter, "%s: ehlocal devirt=%d elideDefer=%v elideDeferRun=%v\n",
				fn.Sym(), len(plan.sites), plan.elideRecDefer, plan.elideDeferRun)
		}
	}
	return nil
}

type panicSiteKind uint8

const (
	siteDirectPanic panicSiteKind = iota + 1
	sitePanicHelper
)

type deferInfo struct {
	bit        uint
	blk        ssa.BlockID
	pos        int
	pushID     ssa.ValueID
	sym        string
	callee     goir.Func
	isClosure  bool
	cloID      ssa.ValueID
	cloValID   ssa.ValueID
	cloMemID   ssa.ValueID
	capArgs    []ssa.ValueID
	directArgs []ssa.ValueID
	envPlan    *closureEnvPlan
	resTIDs    []goir.TypeID
}

type closureEnvPlan struct {
	skipVals map[ssa.ValueID]bool
	loadCap  map[ssa.ValueID]int
}

type panicSite struct {
	kind       panicSiteKind
	blk        ssa.BlockID
	pos        int
	valID      ssa.ValueID // OpPanic or OpCall ValueID
	payloadID  ssa.ValueID // for siteDirectPanic: original payload ValueID
	helper     goir.Func   // for sitePanicHelper: always-panicking helper Func
	innerChain []int       // indices into plan.pushes (outer-to-inner dominance order)
}

type funcPlan struct {
	rpo             []ssa.BlockID
	pushes          []deferInfo
	pushByVal       map[ssa.ValueID]int
	recIdx          int
	recAnyTID       goir.TypeID
	singleRecoverID ssa.ValueID // non-NoValue iff D has exactly 1 reachable non-loop OpRecover
	deferNoOpOnNil  bool
	elideRecDefer   bool
	elideDeferRun   bool
	dropRecClo      bool
	hasOuterDefers  bool
	sites           []panicSite
	siteByBlk       map[ssa.BlockID]*panicSite
}
