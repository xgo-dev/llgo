// Package devirtualize implements Stage 4.1 closed-world RTA, factory-return,
// guarded bimorphic/monomorphic interface devirtualization, and higher-order
// static-callback specialization over a mutable working GoIR package
// (mirroring cmd/compile/internal/devirtualize).
package devirtualize

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// Options configures devirtualization diagnostics, guarded WPD tagging, and
// optional cross-package body lookup for caller-local higher-order specialization.
type Options struct {
	GuardedWPD bool                               // Tag 1-2 target interface fallback sites with goir.FlagGuardedWPD
	Debug      int                                // -m diagnostic verbosity (0=off)
	ReadBody   func(sym string) (goir.Func, bool) // Optional frozen cross-package body reader for caller-local specialization
	DiagWriter io.Writer                          // Optional destination for -m diagnostics
}

// MaySuspendWithStaticParams reports whether fn may suspend when the parameter
// positions in staticParams are bound to the given static function symbols.
// Unbound indirect calls, unresolved interface calls, suspending direct calls,
// and direct suspension ops conservatively return true.
func MaySuspendWithStaticParams(fn goir.Func, staticParams map[int]string, facts *ipa.ProgramFacts) bool {
	if !fn.Valid() || !fn.IsDefined() || facts == nil {
		return true
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect, goir.OpPreemptCheck:
				return true
			case goir.OpCall:
				calleeSym := v.SymName()
				if calleeSym == fn.Sym() {
					if selfCallPreservesParams(v, staticParams) {
						continue
					}
					return true
				}
				if facts.Func(calleeSym).MaySuspend() {
					return true
				}
			case goir.OpIfaceCall:
				// Interface call inside helper: conservative unless closed-world mono target is non-suspending.
				sf := facts.IfaceSlot(v.SymName())
				mono, ok := sf.MonomorphicTarget()
				if !ok || facts.ProgramCaps().PluginHostOpenWorld || facts.Func(mono).MaySuspend() {
					return true
				}
			case goir.OpCallIndirect:
				if v.NumArgs() == 0 {
					return true
				}
				target := v.Arg(0)
				if target.Op() == goir.OpParam {
					cbSym, bound := staticParams[int(target.AuxInt())]
					if !bound || facts.Func(cbSym).MaySuspend() {
						return true
					}
					continue
				}
				if target.Op() == goir.OpFuncAddr {
					if facts.Func(target.SymName()).MaySuspend() {
						return true
					}
					continue
				}
				return true
			}
		}
	}
	return false
}

func selfCallPreservesParams(v goir.Value, staticParams map[int]string) bool {
	for idx, cbSym := range staticParams {
		if idx >= v.NumArgs() {
			return false
		}
		arg := v.Arg(idx)
		if arg.Op() == goir.OpParam && int(arg.AuxInt()) == idx {
			continue
		}
		if arg.Op() == goir.OpFuncAddr && arg.SymName() == cbSym {
			continue
		}
		return false
	}
	return true
}

// Run rewrites provably monomorphic, factory-return, and guarded bimorphic
// interface calls, and specializes higher-order calls with static non-suspending
// callbacks into caller-local variants inside the mutable working package pkg
// (cloning only modified functions via fn.CloneInto(pkg) and pkg.ReplaceFunc).
// Ownership of Derive/Freeze belongs to opt.Run.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("devirtualize: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("devirtualize: expected mutable working package from opt.Run")
	}
	if facts == nil {
		return nil
	}

	// Shared stdlib packages intentionally opt out of entry-specific closed-world
	// specialization so their L3 cache artifacts stay reusable across entries.
	sharedStd := facts.IsSharedStdPkg(pkg.PkgPath())
	origNumFuncs := pkg.NumFuncs()

	for fi := range origNumFuncs {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() || !fn.HasFeature(goir.FeatHasIfaceCall|goir.FeatHasDirectCall) {
			continue
		}

		plan := analyzeFunc(pkg, fn, facts, opts, sharedStd)
		if plan.empty() {
			continue
		}

		// Pre-create caller-local specialized variants for higher-order calls.
		specTargets := make(map[uint32]specCallRewrite, len(plan.specSites))
		for _, site := range plan.specSites {
			specSym, ok := ensureSpecializedClone(pkg, site.callee, site.staticParams, site.crossPkg)
			if !ok {
				continue
			}
			specTargets[site.callValKey] = specCallRewrite{
				specSym:      specSym,
				staticParams: site.staticParams,
			}
			if opts.Debug > 0 && opts.DiagWriter != nil {
				fmt.Fprintf(opts.DiagWriter, "%s: specialized higher-order call %s -> %s\n",
					fn.Sym(), site.callee.Sym(), specSym)
			}
		}

		if len(plan.monoSites) == 0 && len(plan.biSites) == 0 && len(specTargets) == 0 {
			continue
		}

		if len(plan.biSites) == 0 {
			if err := applyInPlaceRewrites(pkg, fn, plan.monoSites, specTargets, opts); err != nil {
				return err
			}
		} else {
			if err := rebuildWithBimorphicDiamonds(pkg, fn, plan.monoSites, plan.biSites, specTargets, opts); err != nil {
				return err
			}
		}
	}
	return nil
}

type monoRewrite struct {
	targetSym string
	recvType  goir.Type
	crossPkg  bool
	isFactory bool
}

type biRewrite struct {
	targets   [2]string
	recvTypes [2]goir.Type
	crossPkgs [2]bool
}

type specCandidate struct {
	callValKey   uint32
	callee       goir.Func
	crossPkg     bool
	staticParams map[int]string
}

type specCallRewrite struct {
	specSym      string
	staticParams map[int]string
}

type funcDevirtPlan struct {
	monoSites map[uint32]monoRewrite
	biSites   map[uint32]biRewrite
	specSites []specCandidate
}

func (p *funcDevirtPlan) empty() bool {
	return len(p.monoSites) == 0 && len(p.biSites) == 0 && len(p.specSites) == 0
}

func analyzeFunc(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, opts Options, sharedStd bool) funcDevirtPlan {
	var plan funcDevirtPlan
	pkgPath := pkg.PkgPath()

	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpIfaceCall:
				if sharedStd || v.NumArgs() == 0 {
					continue
				}
				slotKey := v.SymName()
				if slotKey == "" {
					continue
				}

				// 1. Check factory-return devirtualization first (receiver came from a factory OpCall).
				if factorySym, ok := receiverFactorySym(v.Arg(0)); ok {
					if targetSym, found := facts.FactoryMethodForPkg(pkgPath, factorySym, slotKey); found {
						if recvT, crossPkg, ok := resolveMethodTarget(pkg, v, targetSym, opts.ReadBody); ok {
							if plan.monoSites == nil {
								plan.monoSites = make(map[uint32]monoRewrite)
							}
							plan.monoSites[uint32(v.ID())] = monoRewrite{
								targetSym: targetSym,
								recvType:  recvT,
								crossPkg:  crossPkg,
								isFactory: true,
							}
							continue
						}
					}
				}

				// 2. Check closed-world RTA monomorphic / bimorphic slot facts.
				sf := facts.IfaceSlotForPkg(pkgPath, slotKey)
				if monoSym, ok := sf.MonomorphicTarget(); ok {
					if recvT, crossPkg, ok := resolveMethodTarget(pkg, v, monoSym, opts.ReadBody); ok {
						if plan.monoSites == nil {
							plan.monoSites = make(map[uint32]monoRewrite)
						}
						plan.monoSites[uint32(v.ID())] = monoRewrite{
							targetSym: monoSym,
							recvType:  recvT,
							crossPkg:  crossPkg,
						}
					}
					continue
				}
				if biSyms, ok := sf.BimorphicTargets(); ok {
					recv0, cp0, ok0 := resolveMethodTarget(pkg, v, biSyms[0], opts.ReadBody)
					recv1, cp1, ok1 := resolveMethodTarget(pkg, v, biSyms[1], opts.ReadBody)
					if ok0 && ok1 {
						if plan.biSites == nil {
							plan.biSites = make(map[uint32]biRewrite)
						}
						plan.biSites[uint32(v.ID())] = biRewrite{
							targets:   biSyms,
							recvTypes: [2]goir.Type{recv0, recv1},
							crossPkgs: [2]bool{cp0, cp1},
						}
					}
				}

			case goir.OpCall:
				if sharedStd || v.NumArgs() == 0 {
					continue
				}
				calleeSym := v.SymName()
				if calleeSym == "" || calleeSym == fn.Sym() {
					continue
				}
				var staticParams map[int]string
				for ai := range v.NumArgs() {
					arg := v.Arg(ai)
					if cbSym, ok := staticFuncArgSym(arg); ok {
						if !facts.Func(cbSym).MaySuspend() {
							if staticParams == nil {
								staticParams = make(map[int]string)
							}
							staticParams[ai] = cbSym
						}
					}
				}
				if len(staticParams) == 0 {
					continue
				}
				callee, crossPkg, found := resolveHigherOrderCallee(pkg, calleeSym, facts, opts.ReadBody)
				if !found || !callee.IsDefined() || callee.IsNoInline() || callee.HasUintptrEscapes() {
					continue
				}
				if crossPkg && callee.SkipCrossPkgInline() {
					continue
				}
				if !hasCompatibleIndirectCallOnParams(pkg, callee, staticParams, opts.ReadBody) {
					continue
				}
				if MaySuspendWithStaticParams(callee, staticParams, facts) {
					continue
				}
				if !sigMatchesDirectCall(callee, v) {
					continue
				}
				if crossPkg && !canMapFuncTypesIntoPkg(pkg, callee) {
					continue
				}
				plan.specSites = append(plan.specSites, specCandidate{
					callValKey:   uint32(v.ID()),
					callee:       callee,
					crossPkg:     crossPkg,
					staticParams: staticParams,
				})
			}
		}
	}
	return plan
}
