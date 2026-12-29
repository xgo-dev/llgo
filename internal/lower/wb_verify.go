package lower

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// targetHasNoReturnTrap reports whether the runtime overlay's osExit/panic
// path on spec is guaranteed never to return normally. Freestanding targets
// (Wasm and bare-metal) use return-flag unwinding where panic traps return
// normally with runtime.ehUnwindPtr set, so they must not mark trap decls
// noreturn.
func targetHasNoReturnTrap(spec *target.Spec) bool {
	if spec == nil || spec.IsFreestanding() {
		return false
	}
	switch spec.GOOS {
	case "darwin", "linux", "windows":
		return true
	}
	return false
}

// suppressWriteBarrier reports whether automatic heap write-barrier emission
// should be suppressed in fl. Inside package runtime, //go:nowritebarrier and
// //go:nowritebarrierrec functions mutate off-heap runtime structures (mState,
// pState, gState, workbufs) that are not managed by Go heap pointers. Outside
// package runtime, //go:nowritebarrier* is a checked prohibition: write barriers
// remain emitted so verifyNoWriteBarrierContracts rejects violations at compile
// time instead of silently dropping GC barriers on Go heap stores.
func (fl *funcLowerer) suppressWriteBarrier() bool {
	return fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoWriteBarrier()
}

func isWriteBarrierSym(sym string) bool {
	switch sym {
	case "runtime.gcWriteBarrier",
		"runtime.gcWriteBarrierRange",
		"__llgo.inline.gcWriteBarrier",
		"__llgo.inline.gcWriteBarrierRange",
		"runtime.rtAtomicStorePtrWB",
		"runtime.rtAtomicStoreRelaxedPtrWB",
		"runtime.rtMemclrHasPointers":
		return true
	default:
		return false
	}
}

// verifyNoWriteBarrierContracts enforces default-on compile-time verification
// of //go:nowritebarrier, //go:nowritebarrierrec (respecting explicit
// //go:yeswritebarrierrec and audited package runtime stop boundaries), and
// package runtime MemNoWB contracts over the lowered LIR call graph.
func verifyNoWriteBarrierContracts(pkg *goir.Package, cgu *lir.CGU, opts Options) error {
	if pkg == nil || cgu == nil {
		return nil
	}
	isRuntime := pkg.PkgPath() == "runtime"

	goFuncs := make(map[string]goir.Func, pkg.NumFuncs())
	hasAnyNoWB := isRuntime && opts.GCCaps.NeedsWriteBarrier
	for fi := range pkg.NumFuncs() {
		gf := pkg.FuncAt(fi)
		if !gf.IsDefined() {
			continue
		}
		goFuncs[gf.Sym()] = gf
		if gf.IsNoWriteBarrier() || gf.IsNoWriteBarrierRec() {
			hasAnyNoWB = true
		}
	}
	if !hasAnyNoWB {
		return nil
	}

	definedInCGU := make(map[string]bool, len(cgu.Funcs))
	callees := make(map[string][]string, len(cgu.Funcs))
	directWB := make(map[string][]string)

	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() == 0 {
			continue
		}
		sym := fn.Spec.Sym
		if strings.HasPrefix(sym, "__llgo.inline.") || strings.HasPrefix(sym, "__llgo.coro.") {
			continue
		}
		definedInCGU[sym] = true
		seenCallee := make(map[string]bool)
		for bi := range fn.NumBlocks() {
			blk := fn.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op != lir.OpCall || v.AuxSym == "" {
					continue
				}
				if isWriteBarrierSym(v.AuxSym) {
					if !slices.Contains(directWB[sym], v.AuxSym) {
						directWB[sym] = append(directWB[sym], v.AuxSym)
					}
					continue
				}
				if !seenCallee[v.AuxSym] {
					seenCallee[v.AuxSym] = true
					callees[sym] = append(callees[sym], v.AuxSym)
				}
			}
		}
		if len(directWB[sym]) > 1 {
			slices.Sort(directWB[sym])
		}
		if len(callees[sym]) > 1 {
			slices.Sort(callees[sym])
		}
	}

	// 1. Direct //go:nowritebarrier check (and runtime MemNoWB contract check).
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() == 0 {
			continue
		}
		sym := fn.Spec.Sym
		wbs := directWB[sym]
		if len(wbs) == 0 {
			continue
		}
		if isRuntime {
			if c, ok := rtcontract.LookupRuntimeContract(sym); ok && c.MemEffect == rtcontract.MemWBHelper {
				continue
			}
		}
		if gf, ok := goFuncs[sym]; ok && gf.IsNoWriteBarrier() {
			return fmt.Errorf(
				"LLGO0174: //go:nowritebarrier function %s directly emits write barrier (%s)",
				sym, strings.Join(wbs, ", "),
			)
		}
		if isRuntime && opts.GCCaps.NeedsWriteBarrier {
			if c, ok := rtcontract.LookupRuntimeContract(sym); ok && c.MemEffect == rtcontract.MemNoWB {
				return fmt.Errorf(
					"LLGO0174: runtime contract MemNoWB violated by %s (emits %s)",
					sym, strings.Join(wbs, ", "),
				)
			}
		}
	}

	// 2. Transitive //go:nowritebarrierrec call-graph check.
	isStopBoundary := func(sym string) bool {
		if gf, ok := goFuncs[sym]; ok && gf.IsYesWriteBarrierRec() {
			return true
		}
		if isRuntime && rtcontract.IsYesWriteBarrierRecBoundary(sym) {
			return true
		}
		return false
	}

	for fi := range pkg.NumFuncs() {
		gf := pkg.FuncAt(fi)
		if !gf.IsDefined() || !gf.IsNoWriteBarrierRec() {
			continue
		}
		root := gf.Sym()
		if !definedInCGU[root] {
			continue
		}
		parent := map[string]string{root: ""}
		queue := []string{root}
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			for _, nxt := range callees[cur] {
				if isStopBoundary(nxt) {
					continue
				}
				if wbs := directWB[nxt]; len(wbs) > 0 {
					chain := reconstructWBChain(root, cur, nxt, wbs[0], parent)
					return fmt.Errorf(
						"LLGO0175: //go:nowritebarrierrec function %s transitively reaches write barrier via %s",
						root, chain,
					)
				}
				if !definedInCGU[nxt] {
					continue
				}
				if _, seen := parent[nxt]; !seen {
					parent[nxt] = cur
					queue = append(queue, nxt)
				}
			}
		}
	}
	return nil
}

func reconstructWBChain(root, caller, offender, wbSym string, parent map[string]string) string {
	var path []string
	for cur := caller; cur != ""; cur = parent[cur] {
		path = append(path, cur)
		if cur == root {
			break
		}
	}
	slices.Reverse(path)
	path = append(path, offender, wbSym)
	return strings.Join(path, " -> ")
}
