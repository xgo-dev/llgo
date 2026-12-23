// Package devirtualize implements Stage 4.1 closed-world RTA, factory-return,
// guarded bimorphic/monomorphic interface devirtualization, and higher-order
// static-callback specialization over a mutable working GoIR package
// (mirroring cmd/compile/internal/devirtualize).
package devirtualize

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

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
		if !fn.IsDefined() {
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

func receiverFactorySym(recv goir.Value) (string, bool) {
	if !recv.Valid() {
		return "", false
	}
	if recv.Op() == goir.OpSelectN && recv.NumArgs() == 1 {
		src := recv.Arg(0)
		if src.Op() == goir.OpCall {
			return src.SymName(), src.SymName() != ""
		}
	}
	return "", false
}

func staticFuncArgSym(arg goir.Value) (string, bool) {
	if !arg.Valid() {
		return "", false
	}
	switch arg.Op() {
	case goir.OpFuncAddr:
		sym := arg.SymName()
		return sym, sym != ""
	case goir.OpMakeClosure:
		if arg.NumArgs() == 0 {
			sym := arg.SymName()
			return sym, sym != ""
		}
	}
	return "", false
}

// resolveHigherOrderCallee resolves a higher-order callee body for caller-local
// specialization. Cross-package bodies MUST pass the exact same IPA
// InlineCandidate + FuncBodyHash gate as internal/inline so every cloned
// cross-package body is covered by ProgramFacts.SliceHash and integrity-checked.
func resolveHigherOrderCallee(
	pkg *goir.Package,
	sym string,
	facts *ipa.ProgramFacts,
	readBody func(string) (goir.Func, bool),
) (goir.Func, bool, bool) {
	if f := pkg.Func(sym); f.Valid() {
		return f, false, true
	}
	if readBody == nil || facts == nil {
		return goir.Func{}, true, false
	}
	cand, recorded := facts.InlineCandidate(sym)
	if !recorded || cand.InlineBodyHash == ([32]byte{}) {
		return goir.Func{}, true, false
	}
	f, ok := readBody(sym)
	if !ok || !f.Valid() || !f.IsDefined() {
		return goir.Func{}, true, false
	}
	if goir.FuncBodyHash(f) != cand.InlineBodyHash {
		return goir.Func{}, true, false
	}
	return f, true, true
}

func hasCompatibleIndirectCallOnParams(
	pkg *goir.Package,
	fn goir.Func,
	staticParams map[int]string,
	readBody func(string) (goir.Func, bool),
) bool {
	found := false
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCallIndirect && v.NumArgs() > 0 {
				calleeVal := v.Arg(0)
				if calleeVal.Op() == goir.OpParam {
					if cbSym, ok := staticParams[int(calleeVal.AuxInt())]; ok {
						if !isIndirectRewriteSigCompatible(pkg, v, cbSym, readBody) {
							return false
						}
						found = true
					}
				}
			}
		}
	}
	return found
}

func isIndirectRewriteSigCompatible(
	pkg *goir.Package,
	call goir.Value,
	targetSym string,
	readBody func(string) (goir.Func, bool),
) bool {
	callee := pkg.Func(targetSym)
	if !callee.Valid() && readBody != nil {
		if f, ok := readBody(targetSym); ok && f.Valid() {
			callee = f
		}
	}
	if !callee.Valid() {
		return false
	}
	sig := callee.Sig()
	if sig.NumParams() != call.NumArgs()-1 {
		return false
	}
	for i := range sig.NumParams() {
		if !sig.Param(i).Identical(call.Arg(i + 1).Type()) {
			return false
		}
	}
	nRes := 0
	if call.Type().IsTuple() {
		nRes = call.Type().NumTupleElems() - 1
	}
	if sig.NumResults() != nRes {
		return false
	}
	for i := range nRes {
		if !sig.Result(i).Identical(call.Type().TupleElem(i)) {
			return false
		}
	}
	return true
}

func sigMatchesDirectCall(callee goir.Func, call goir.Value) bool {
	sig := callee.Sig()
	if sig.NumParams() != call.NumArgs() {
		return false
	}
	for i := range sig.NumParams() {
		if !sig.Param(i).Identical(call.Arg(i).Type()) {
			return false
		}
	}
	nRes := 0
	if call.Type().IsTuple() {
		nRes = call.Type().NumTupleElems() - 1
	}
	if sig.NumResults() != nRes {
		return false
	}
	for i := range nRes {
		if !sig.Result(i).Identical(call.Type().TupleElem(i)) {
			return false
		}
	}
	return true
}

// resolveMethodTarget resolves targetSym's concrete function signature (from
// pkg or readBody), verifies exact parameter/result compatibility with call,
// and ensures the receiver type can be mapped into pkg without fabricating
// unsafe.Pointer. Returns (recvType, crossPkg, true) on success.
func resolveMethodTarget(
	pkg *goir.Package,
	call goir.Value,
	targetSym string,
	readBody func(string) (goir.Func, bool),
) (recvType goir.Type, crossPkg bool, ok bool) {
	if call.NumArgs() < 1 {
		return goir.Type{}, false, false
	}
	callee := pkg.Func(targetSym)
	if !callee.Valid() {
		if readBody == nil {
			return goir.Type{}, false, false
		}
		f, found := readBody(targetSym)
		if !found || !f.Valid() {
			return goir.Type{}, false, false
		}
		callee = f
		crossPkg = true
	}
	sig := callee.Sig()
	if sig.NumParams() != call.NumArgs() {
		return goir.Type{}, false, false
	}
	// Non-receiver args must match target method signature identically.
	for i := 1; i < sig.NumParams(); i++ {
		if !sig.Param(i).Identical(call.Arg(i).Type()) {
			return goir.Type{}, false, false
		}
	}
	nRes := 0
	if call.Type().IsTuple() {
		nRes = call.Type().NumTupleElems() - 1
	}
	if sig.NumResults() != nRes {
		return goir.Type{}, false, false
	}
	for i := range nRes {
		if !sig.Result(i).Identical(call.Type().TupleElem(i)) {
			return goir.Type{}, false, false
		}
	}
	recvT := sig.Param(0)
	if crossPkg && !canMapType(pkg, recvT) {
		return goir.Type{}, false, false
	}
	return recvT, crossPkg, true
}

func mapReceiverTypeID(pkg *goir.Package, recvType goir.Type, crossPkg bool) goir.TypeID {
	tid, ok := mapTypeForSpec(pkg, recvType, crossPkg)
	if !ok {
		panic("devirtualize: pre-verified receiver type failed to map into package")
	}
	return tid
}

func findOrAddBasicType(pkg *goir.Package, kind goir.TypeKind) goir.TypeID {
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		t := pkg.Type(id)
		if t.Kind() == kind && t.Name() == "" {
			return id
		}
	}
	return pkg.AddBasicType(kind)
}

func typeDescSym(methodSym string) string {
	if strings.HasPrefix(methodSym, "(") {
		if idx := strings.LastIndex(methodSym, ")."); idx > 1 {
			return "$type." + methodSym[1:idx]
		}
	}
	return "$type." + methodSym
}

func applyInPlaceRewrites(
	pkg *goir.Package,
	fn goir.Func,
	monoSites map[uint32]monoRewrite,
	specTargets map[uint32]specCallRewrite,
	opts Options,
) error {
	fb := fn.CloneInto(pkg)
	noMem := fb.Value(fb.InitMem()).MemoryArg()

	for bi := range fb.NumBlocks() {
		b := fb.BlockAt(bi)
		// Snapshot original value count; InsertBefore grows the block.
		nOrig := b.NumValues()
		valIDs := makeSlice(noMem, nOrig)
		for vi := range nOrig {
			valIDs[vi] = b.ValueID(vi)
		}
		for _, vid := range valIDs {
			v := fb.Value(vid)
			key := uint32(vid)
			if mw, ok := monoSites[key]; ok {
				symID := pkg.AddSymbol(mw.targetSym)
				recvTID := mapReceiverTypeID(pkg, mw.recvType, mw.crossPkg)
				ifc := v.Arg(0)
				recv := v.InsertBefore(goir.OpIfaceData, recvTID, 0, 0, 0, ifc.ID())
				v.Rewrite(goir.OpCall, symID, false)
				v.SetArg(0, recv.ID())
				if opts.Debug > 0 && opts.DiagWriter != nil {
					kind := "monomorphic"
					if mw.isFactory {
						kind = "factory"
					}
					fmt.Fprintf(opts.DiagWriter, "%s: devirtualized %s call -> %s\n", fn.Sym(), kind, mw.targetSym)
				}
				continue
			}
			if sw, ok := specTargets[key]; ok {
				symID := pkg.AddSymbol(sw.specSym)
				remArgs := makeSlice(noMem, 0)
				for ai := range v.NumArgs() {
					if _, bound := sw.staticParams[ai]; bound {
						continue
					}
					remArgs = append(remArgs, v.ArgID(ai))
				}
				v.Rewrite(goir.OpCall, symID, true, remArgs...)
			}
		}
	}

	pkg.ReplaceFunc(fb)
	return nil
}

// rebuildWithBimorphicDiamonds rebuilds fn in RPO order, lowering each bimorphic
// OpIfaceCall into a guarded type-dispatch diamond while applying any monomorphic
// and higher-order call rewrites in the same pass.
func rebuildWithBimorphicDiamonds(
	pkg *goir.Package,
	fn goir.Func,
	monoSites map[uint32]monoRewrite,
	biSites map[uint32]biRewrite,
	specTargets map[uint32]specCallRewrite,
	opts Options,
) error {
	uptrT := findOrAddBasicType(pkg, goir.TypeUnsafePtr)
	boolT := findOrAddBasicType(pkg, goir.TypeBool)

	rpo := computeRPO(fn)
	nOldBlocks := fn.NumBlocks()

	fb := fn.CloneInto(pkg)
	fb.ResetCFG()

	// Allocate entry block (b0) and one starting block per reachable original block.
	oldToEntry := make([]goir.Block, nOldBlocks)
	for _, oldBi := range rpo {
		oldToEntry[oldBi] = fb.NewBlock()
	}

	noMem := fb.Value(fb.InitMem()).MemoryArg()
	valMap := make(map[uint32]goir.Value, fn.NumValues())
	tupleMap := make(map[uint32][]goir.Value)

	// Track which original predecessor index corresponds to each wired edge into oldTarget.
	type wiredEdge struct {
		oldPredIdx int
	}
	wiredPreds := make([][]wiredEdge, nOldBlocks)
	emittedPhis := make([][]goir.Value, nOldBlocks)
	oldPhis := make([][]goir.Value, nOldBlocks)

	findOldPredIdx := func(oldSrcBi, oldSuccSlot, oldTgtBi int) int {
		tb := fn.BlockAt(oldTgtBi)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if int(pe.Block()) == oldSrcBi && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	// wireTerminator connects curExit to original block oldBi's successors,
	// supplying PhiIncoming entries for any target block whose Phis were already emitted.
	wireTerminator := func(oldBi int, curExit goir.Block) {
		ob := fn.BlockAt(oldBi)
		nSuccs := ob.NumSuccs()
		targets := makeSlice(curExit.BlockID(), nSuccs)
		for si := range nSuccs {
			targets[si] = oldToEntry[int(ob.Succ(si))].BlockID()
		}
		controls := makeSlice(noMem, ob.NumControls())
		for ci := range ob.NumControls() {
			controls[ci] = valMap[uint32(ob.Control(ci))].ID()
		}
		var cases []int64
		if ob.NumSwitchCases() > 0 {
			cases = make([]int64, ob.NumSwitchCases())
			for ci := range ob.NumSwitchCases() {
				cases[ci] = ob.SwitchCase(ci)
			}
		}

		spec := goir.BlockSpec{
			Kind:     ob.Kind(),
			Controls: controls,
			Targets:  targets,
			Cases:    cases,
		}
		for si := range nSuccs {
			tgtOld := int(ob.Succ(si))
			oldPredIdx := findOldPredIdx(oldBi, si, tgtOld)
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: oldPredIdx})
			if len(emittedPhis[tgtOld]) > 0 {
				var incomings []goir.PhiIncoming
				for pi, newPhi := range emittedPhis[tgtOld] {
					oldPhi := oldPhis[tgtOld][pi]
					argVal := valMap[uint32(oldPhi.ArgID(oldPredIdx))]
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   newPhi.ID(),
						Value: argVal.ID(),
					})
				}
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		curExit.Set(spec)
	}

	for _, oldBi := range rpo {
		ob := fn.BlockAt(oldBi)
		curBlk := oldToEntry[oldBi]

		// 1. Emit OpPhi nodes for oldBi using all already-wired forward predecessor edges.
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			preds := wiredPreds[oldBi]
			phiArgs := makeSlice(noMem, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[uint32(v.ArgID(wp.oldPredIdx))].ID()
			}
			newPhi := curBlk.AddPhi(v.TypeID(), phiArgs...)
			newPhi.SetFlags(v.Flags())
			valMap[uint32(v.ID())] = newPhi
			emittedPhis[oldBi] = append(emittedPhis[oldBi], newPhi)
			oldPhis[oldBi] = append(oldPhis[oldBi], v)
		}

		// 2. Emit non-Phi instructions, splitting curBlk at bimorphic OpIfaceCall sites.
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			key := uint32(v.ID())

			// Handle OpSelectN referencing a split/expanded tuple.
			if v.Op() == goir.OpSelectN {
				if elems, ok := tupleMap[uint32(v.ArgID(0))]; ok {
					valMap[key] = elems[int(v.AuxInt())]
					continue
				}
			}

			// Handle bimorphic OpIfaceCall -> guarded type-dispatch diamond.
			if bw, ok := biSites[key]; ok {
				ifc := valMap[uint32(v.ArgID(0))]
				curMem := valMap[uint32(v.MemoryArg())]
				methodArgs := makeSlice(noMem, v.NumArgs()-1)
				for ai := 1; ai < v.NumArgs(); ai++ {
					methodArgs[ai-1] = valMap[uint32(v.ArgID(ai))].ID()
				}
				var resTypes []goir.TypeID
				if v.Type().IsTuple() {
					nRes := v.Type().NumTupleElems() - 1
					resTypes = make([]goir.TypeID, nRes)
					for ri := range nRes {
						resTypes[ri] = v.Type().TupleElemID(ri)
					}
				}

				sym1 := bw.targets[0]
				sym2 := bw.targets[1]
				typeSym1 := pkg.AddSymbol(typeDescSym(sym1))
				typeSym2 := pkg.AddSymbol(typeDescSym(sym2))

				dynType := curBlk.AddOp(goir.OpIfaceType, uptrT, noMem, 0, 0, 0, ifc.ID())
				want1 := curBlk.AddOp(goir.OpGlobalAddr, uptrT, noMem, 0, typeSym1, 0)
				cmp1 := curBlk.AddOp(goir.OpCmpEQ, boolT, noMem, 0, 0, 0, dynType.ID(), want1.ID())

				bFast1 := fb.NewBlock()
				bCheck2 := fb.NewBlock()
				bFast2 := fb.NewBlock()
				bFallback := fb.NewBlock()
				bMerge := fb.NewBlock()

				curBlk.Set(goir.If(cmp1.ID(), bFast1.BlockID(), bCheck2.BlockID()))

				// Fast path 1: direct OpCall sym1
				recv1 := bFast1.AddOp(goir.OpIfaceData, mapReceiverTypeID(pkg, bw.recvTypes[0], bw.crossPkgs[0]), noMem, 0, 0, 0, ifc.ID())
				callArgs1 := makeSlice(noMem, 1+len(methodArgs))
				callArgs1[0] = recv1.ID()
				copy(callArgs1[1:], methodArgs)
				res1, mem1 := bFast1.AddCall(curMem.ID(), pkg.AddSymbol(sym1), resTypes, callArgs1...)
				bFast1.Set(goir.Plain(bMerge.BlockID()))

				// Guard 2: compare dynamic type against sym2
				want2 := bCheck2.AddOp(goir.OpGlobalAddr, uptrT, noMem, 0, typeSym2, 0)
				cmp2 := bCheck2.AddOp(goir.OpCmpEQ, boolT, noMem, 0, 0, 0, dynType.ID(), want2.ID())
				bCheck2.Set(goir.If(cmp2.ID(), bFast2.BlockID(), bFallback.BlockID()))

				// Fast path 2: direct OpCall sym2
				recv2 := bFast2.AddOp(goir.OpIfaceData, mapReceiverTypeID(pkg, bw.recvTypes[1], bw.crossPkgs[1]), noMem, 0, 0, 0, ifc.ID())
				callArgs2 := makeSlice(noMem, 1+len(methodArgs))
				callArgs2[0] = recv2.ID()
				copy(callArgs2[1:], methodArgs)
				res2, mem2 := bFast2.AddCall(curMem.ID(), pkg.AddSymbol(sym2), resTypes, callArgs2...)
				bFast2.Set(goir.Plain(bMerge.BlockID()))

				// Fallback path: original OpIfaceCall (tagged FlagGuardedWPD when enabled)
				fbArgs := makeSlice(noMem, 1+len(methodArgs))
				fbArgs[0] = ifc.ID()
				copy(fbArgs[1:], methodArgs)
				resFB, memFB := bFallback.AddMemOp(goir.OpIfaceCall, curMem.ID(), 0, v.AuxSym(), 0, resTypes, fbArgs...)
				if opts.GuardedWPD {
					if len(resTypes) == 0 {
						memFB.AddFlags(goir.FlagGuardedWPD)
					} else {
						resFB[0].Arg(0).AddFlags(goir.FlagGuardedWPD)
					}
				}
				bFallback.Set(goir.Plain(bMerge.BlockID()))

				// Merge block: Phi for post-call memory and each result value.
				mergedMem := bMerge.AddPhi(pkg.MemType(), mem1.ID(), mem2.ID(), memFB.ID())
				if len(resTypes) == 0 {
					valMap[key] = mergedMem
				} else {
					elems := make([]goir.Value, len(resTypes)+1)
					for ri, rt := range resTypes {
						elems[ri] = bMerge.AddPhi(rt, res1[ri].ID(), res2[ri].ID(), resFB[ri].ID())
					}
					elems[len(resTypes)] = mergedMem
					tupleMap[key] = elems
				}
				if opts.Debug > 0 && opts.DiagWriter != nil {
					fmt.Fprintf(opts.DiagWriter, "%s: devirtualized bimorphic call %s -> (%s, %s)\n",
						fn.Sym(), v.SymName(), sym1, sym2)
				}
				curBlk = bMerge
				continue
			}

			// Handle monomorphic OpIfaceCall -> direct OpCall.
			if mw, ok := monoSites[key]; ok {
				ifc := valMap[uint32(v.ArgID(0))]
				curMem := valMap[uint32(v.MemoryArg())]
				recv := curBlk.AddOp(goir.OpIfaceData, mapReceiverTypeID(pkg, mw.recvType, mw.crossPkg), noMem, 0, 0, 0, ifc.ID())
				callArgs := makeSlice(noMem, v.NumArgs())
				callArgs[0] = recv.ID()
				for ai := 1; ai < v.NumArgs(); ai++ {
					callArgs[ai] = valMap[uint32(v.ArgID(ai))].ID()
				}
				var resTypes []goir.TypeID
				if v.Type().IsTuple() {
					nRes := v.Type().NumTupleElems() - 1
					resTypes = make([]goir.TypeID, nRes)
					for ri := range nRes {
						resTypes[ri] = v.Type().TupleElemID(ri)
					}
				}
				res, nextMem := curBlk.AddCall(curMem.ID(), pkg.AddSymbol(mw.targetSym), resTypes, callArgs...)
				if len(resTypes) == 0 {
					valMap[key] = nextMem
				} else {
					tupleMap[key] = append(res, nextMem)
				}
				continue
			}

			// Handle specialized higher-order OpCall.
			if sw, ok := specTargets[key]; ok {
				curMem := valMap[uint32(v.MemoryArg())]
				remArgs := makeSlice(noMem, 0)
				for ai := range v.NumArgs() {
					if _, bound := sw.staticParams[ai]; bound {
						continue
					}
					remArgs = append(remArgs, valMap[uint32(v.ArgID(ai))].ID())
				}
				var resTypes []goir.TypeID
				if v.Type().IsTuple() {
					nRes := v.Type().NumTupleElems() - 1
					resTypes = make([]goir.TypeID, nRes)
					for ri := range nRes {
						resTypes[ri] = v.Type().TupleElemID(ri)
					}
				}
				res, nextMem := curBlk.AddCall(curMem.ID(), pkg.AddSymbol(sw.specSym), resTypes, remArgs...)
				if len(resTypes) == 0 {
					valMap[key] = nextMem
				} else {
					tupleMap[key] = append(res, nextMem)
				}
				continue
			}

			// Default: clone instruction verbatim into curBlk.
			nv := cloneSamePkgValue(fb, curBlk, v, valMap)
			valMap[key] = nv
		}

		wireTerminator(oldBi, curBlk)
	}

	pkg.ReplaceFunc(fb)
	return nil
}

// ensureSpecializedClone builds (or reuses) a caller-local non-suspending
// specialized variant of callee inside pkg with staticParams bound directly to
// their static function symbols. Never mutates callee's owning package.
func ensureSpecializedClone(
	pkg *goir.Package,
	callee goir.Func,
	staticParams map[int]string,
	crossPkg bool,
) (string, bool) {
	specSym := specializedSymName(pkg.PkgPath(), callee.Sym(), staticParams)
	if existing := pkg.Func(specSym); existing.Valid() {
		return specSym, true
	}

	origSig := callee.Sig()
	paramRemap := make(map[int]int, origSig.NumParams())
	var newParamTypes []goir.TypeID
	for pi := range origSig.NumParams() {
		if _, bound := staticParams[pi]; bound {
			continue
		}
		tid, ok := mapTypeForSpec(pkg, origSig.Param(pi), crossPkg)
		if !ok {
			return "", false
		}
		paramRemap[pi] = len(newParamTypes)
		newParamTypes = append(newParamTypes, tid)
	}
	var newResultTypes []goir.TypeID
	for ri := range origSig.NumResults() {
		tid, ok := mapTypeForSpec(pkg, origSig.Result(ri), crossPkg)
		if !ok {
			return "", false
		}
		newResultTypes = append(newResultTypes, tid)
	}
	specSig := pkg.AddFuncType(newParamTypes, newResultTypes, origSig.CallConv(), origSig.IsVariadic())

	fb := pkg.NewFuncBuilder(specSym, specSig)
	fb.SetPolicy(callee.Policy() &^ goir.PolicyExported)
	fb.SetTargetFeatures(callee.TargetFeatures())

	rpo := computeRPO(callee)
	nOldBlocks := callee.NumBlocks()
	oldToNew := make([]goir.Block, nOldBlocks)
	for _, oldBi := range rpo {
		oldToNew[oldBi] = fb.NewBlock()
	}

	noMem := fb.Value(fb.InitMem()).MemoryArg()
	valMap := make(map[uint32]goir.Value, callee.NumValues())
	tupleMap := make(map[uint32][]goir.Value)

	type wiredEdge struct{ oldPredIdx int }
	wiredPreds := make([][]wiredEdge, nOldBlocks)
	emittedPhis := make([][]goir.Value, nOldBlocks)
	oldPhis := make([][]goir.Value, nOldBlocks)

	findOldPredIdx := func(oldSrcBi, oldSuccSlot, oldTgtBi int) int {
		tb := callee.BlockAt(oldTgtBi)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if int(pe.Block()) == oldSrcBi && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	for _, oldBi := range rpo {
		ob := callee.BlockAt(oldBi)
		nb := oldToNew[oldBi]

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			tid, ok := mapTypeForSpec(pkg, v.Type(), crossPkg)
			if !ok {
				return "", false
			}
			preds := wiredPreds[oldBi]
			phiArgs := makeSlice(noMem, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[uint32(v.ArgID(wp.oldPredIdx))].ID()
			}
			newPhi := nb.AddPhi(tid, phiArgs...)
			newPhi.SetFlags(v.Flags())
			valMap[uint32(v.ID())] = newPhi
			emittedPhis[oldBi] = append(emittedPhis[oldBi], newPhi)
			oldPhis[oldBi] = append(oldPhis[oldBi], v)
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vkey := uint32(v.ID())
			switch v.Op() {
			case goir.OpInitMem:
				valMap[vkey] = fb.Value(fb.InitMem())
			case goir.OpParam:
				origIdx := int(v.AuxInt())
				if cbSym, bound := staticParams[origIdx]; bound {
					tid, ok := mapTypeForSpec(pkg, v.Type(), crossPkg)
					if !ok {
						return "", false
					}
					valMap[vkey] = nb.AddOp(goir.OpFuncAddr, tid, noMem, 0, pkg.AddSymbol(cbSym), 0)
				} else {
					valMap[vkey] = fb.Value(fb.Param(paramRemap[origIdx]))
				}
			case goir.OpSelectN:
				if elems, ok := tupleMap[uint32(v.ArgID(0))]; ok {
					valMap[vkey] = elems[int(v.AuxInt())]
					continue
				}
				tid, ok := mapTypeForSpec(pkg, v.Type(), crossPkg)
				if !ok {
					return "", false
				}
				nv := nb.AddOp(goir.OpSelectN, tid, noMem, v.AuxInt(), 0, 0, valMap[uint32(v.ArgID(0))].ID())
				nv.SetFlags(v.Flags())
				valMap[vkey] = nv
			case goir.OpCallIndirect:
				// If invoking a bound static callback parameter, devirtualize directly to OpCall!
				if v.NumArgs() > 0 && v.Arg(0).Op() == goir.OpParam {
					if cbSym, bound := staticParams[int(v.Arg(0).AuxInt())]; bound {
						curMem := valMap[uint32(v.MemoryArg())]
						callArgs := makeSlice(noMem, v.NumArgs()-1)
						for ai := 1; ai < v.NumArgs(); ai++ {
							callArgs[ai-1] = valMap[uint32(v.ArgID(ai))].ID()
						}
						var resTypes []goir.TypeID
						if v.Type().IsTuple() {
							nRes := v.Type().NumTupleElems() - 1
							resTypes = make([]goir.TypeID, nRes)
							for ri := range nRes {
								rt, ok := mapTypeForSpec(pkg, v.Type().TupleElem(ri), crossPkg)
								if !ok {
									return "", false
								}
								resTypes[ri] = rt
							}
						}
						res, nextMem := nb.AddCall(curMem.ID(), pkg.AddSymbol(cbSym), resTypes, callArgs...)
						if len(resTypes) == 0 {
							valMap[vkey] = nextMem
						} else {
							tupleMap[vkey] = append(res, nextMem)
						}
						continue
					}
				}
				nv, elems, ok := cloneValueGeneral(pkg, fb, nb, callee, v, valMap, crossPkg)
				if !ok {
					return "", false
				}
				if elems != nil {
					tupleMap[vkey] = elems
				} else {
					valMap[vkey] = nv
				}
			case goir.OpCall:
				// Rewrite self-recursive calls forwarding the same bound static params
				// to recurse into specSym (dropping bound params).
				if v.SymName() == callee.Sym() && selfCallPreservesParams(v, staticParams) {
					curMem := valMap[uint32(v.MemoryArg())]
					remArgs := makeSlice(noMem, 0)
					for ai := range v.NumArgs() {
						if _, bound := staticParams[ai]; bound {
							continue
						}
						remArgs = append(remArgs, valMap[uint32(v.ArgID(ai))].ID())
					}
					var resTypes []goir.TypeID
					if v.Type().IsTuple() {
						nRes := v.Type().NumTupleElems() - 1
						resTypes = make([]goir.TypeID, nRes)
						for ri := range nRes {
							rt, ok := mapTypeForSpec(pkg, v.Type().TupleElem(ri), crossPkg)
							if !ok {
								return "", false
							}
							resTypes[ri] = rt
						}
					}
					res, nextMem := nb.AddCall(curMem.ID(), pkg.AddSymbol(specSym), resTypes, remArgs...)
					if len(resTypes) == 0 {
						valMap[vkey] = nextMem
					} else {
						tupleMap[vkey] = append(res, nextMem)
					}
					continue
				}
				nv, elems, ok := cloneValueGeneral(pkg, fb, nb, callee, v, valMap, crossPkg)
				if !ok {
					return "", false
				}
				if elems != nil {
					tupleMap[vkey] = elems
				} else {
					valMap[vkey] = nv
				}
			default:
				nv, elems, ok := cloneValueGeneral(pkg, fb, nb, callee, v, valMap, crossPkg)
				if !ok {
					return "", false
				}
				if elems != nil {
					tupleMap[vkey] = elems
				} else {
					valMap[vkey] = nv
				}
			}
		}

		// Wire block terminator.
		nSuccs := ob.NumSuccs()
		targets := makeSlice(nb.BlockID(), nSuccs)
		for si := range nSuccs {
			targets[si] = oldToNew[int(ob.Succ(si))].BlockID()
		}
		controls := makeSlice(noMem, ob.NumControls())
		for ci := range ob.NumControls() {
			controls[ci] = valMap[uint32(ob.Control(ci))].ID()
		}
		var cases []int64
		if ob.NumSwitchCases() > 0 {
			cases = make([]int64, ob.NumSwitchCases())
			for ci := range ob.NumSwitchCases() {
				cases[ci] = ob.SwitchCase(ci)
			}
		}
		spec := goir.BlockSpec{
			Kind:     ob.Kind(),
			Controls: controls,
			Targets:  targets,
			Cases:    cases,
		}
		for si := range nSuccs {
			tgtOld := int(ob.Succ(si))
			oldPredIdx := findOldPredIdx(oldBi, si, tgtOld)
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: oldPredIdx})
			if len(emittedPhis[tgtOld]) > 0 {
				var incomings []goir.PhiIncoming
				for pi, newPhi := range emittedPhis[tgtOld] {
					oldPhi := oldPhis[tgtOld][pi]
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   newPhi.ID(),
						Value: valMap[uint32(oldPhi.ArgID(oldPredIdx))].ID(),
					})
				}
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		nb.Set(spec)
	}

	pkg.AddFunc(fb)
	return specSym, true
}

func specializedSymName(callerPkgPath, calleeSym string, staticParams map[int]string) string {
	keys := make([]int, 0, len(staticParams))
	for k := range staticParams {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, cmp.Compare)
	var sb strings.Builder
	sb.WriteString(callerPkgPath)
	sb.WriteString(".$spec.")
	sb.WriteString(calleeSym)
	for _, k := range keys {
		fmt.Fprintf(&sb, "$p%d=%s", k, staticParams[k])
	}
	return sb.String()
}

func cloneSamePkgValue(
	fb *goir.FuncBuilder,
	blk goir.Block,
	v goir.Value,
	valMap map[uint32]goir.Value,
) goir.Value {
	switch v.Op() {
	case goir.OpInitMem:
		return fb.Value(fb.InitMem())
	case goir.OpParam:
		return fb.Value(fb.Param(int(v.AuxInt())))
	case goir.OpConstInt:
		nv := blk.AddConstInt(v.TypeID(), v.AuxInt())
		nv.SetFlags(v.Flags())
		return nv
	case goir.OpConstNil:
		nv := blk.AddConstNil(v.TypeID())
		nv.SetFlags(v.Flags())
		return nv
	case goir.OpConstString:
		nv := blk.AddConstString(v.TypeID(), v.SymName())
		nv.SetFlags(v.Flags())
		return nv
	case goir.OpUndef:
		nv := blk.AddUndef(v.TypeID())
		nv.SetFlags(v.Flags())
		return nv
	}

	memID := fb.Value(fb.InitMem()).MemoryArg()
	if !v.IsPure() {
		memID = valMap[uint32(v.MemoryArg())].ID()
	}
	args := makeSlice(v.ID(), v.NumArgs())
	for ai := range v.NumArgs() {
		args[ai] = valMap[uint32(v.ArgID(ai))].ID()
	}
	auxSym := goir.SymID(0)
	if opUsesAuxSym(v.Op()) {
		auxSym = v.AuxSym()
	}
	auxType := goir.TypeID(0)
	if opUsesAuxType(v.Op()) {
		auxType = v.AuxType()
	}
	nv := blk.AddOp(v.Op(), v.TypeID(), memID, v.AuxInt(), auxSym, auxType, args...)
	nv.SetFlags(v.Flags())
	return nv
}

func cloneValueGeneral(
	pkg *goir.Package,
	fb *goir.FuncBuilder,
	blk goir.Block,
	srcFn goir.Func,
	v goir.Value,
	valMap map[uint32]goir.Value,
	crossPkg bool,
) (goir.Value, []goir.Value, bool) {
	switch v.Op() {
	case goir.OpConstInt:
		tid, ok := mapTypeForSpec(pkg, v.Type(), crossPkg)
		if !ok {
			return goir.Value{}, nil, false
		}
		nv := blk.AddConstInt(tid, v.AuxInt())
		nv.SetFlags(v.Flags())
		return nv, nil, true
	case goir.OpConstNil:
		tid, ok := mapTypeForSpec(pkg, v.Type(), crossPkg)
		if !ok {
			return goir.Value{}, nil, false
		}
		nv := blk.AddConstNil(tid)
		nv.SetFlags(v.Flags())
		return nv, nil, true
	case goir.OpConstString:
		tid, ok := mapTypeForSpec(pkg, v.Type(), crossPkg)
		if !ok {
			return goir.Value{}, nil, false
		}
		nv := blk.AddConstString(tid, v.SymName())
		nv.SetFlags(v.Flags())
		return nv, nil, true
	case goir.OpUndef:
		tid, ok := mapTypeForSpec(pkg, v.Type(), crossPkg)
		if !ok {
			return goir.Value{}, nil, false
		}
		nv := blk.AddUndef(tid)
		nv.SetFlags(v.Flags())
		return nv, nil, true
	}

	args := makeSlice(v.ID(), v.NumArgs())
	for ai := range v.NumArgs() {
		args[ai] = valMap[uint32(v.ArgID(ai))].ID()
	}
	auxSym := goir.SymID(0)
	if opUsesAuxSym(v.Op()) {
		if crossPkg {
			auxSym = pkg.AddSymbol(v.SymName())
		} else {
			auxSym = v.AuxSym()
		}
	}
	auxType := goir.TypeID(0)
	if opUsesAuxType(v.Op()) && v.AuxType() != 0 {
		if crossPkg {
			t, ok := resolveAuxTypeHandle(srcFn, v)
			if !ok {
				return goir.Value{}, nil, false
			}
			tid, ok := mapTypeForSpec(pkg, t, true)
			if !ok {
				return goir.Value{}, nil, false
			}
			auxType = tid
		} else {
			auxType = v.AuxType()
		}
	}

	// Memory-returning tuple op -> emit via AddMemOp so tuple TypeID is interned in pkg.
	if v.Type().IsTuple() && v.Type().NumTupleElems() >= 2 && v.Type().TupleElem(v.Type().NumTupleElems()-1).IsMemory() {
		nRes := v.Type().NumTupleElems() - 1
		resTypes := make([]goir.TypeID, nRes)
		for ri := range nRes {
			rt, ok := mapTypeForSpec(pkg, v.Type().TupleElem(ri), crossPkg)
			if !ok {
				return goir.Value{}, nil, false
			}
			resTypes[ri] = rt
		}
		curMem := valMap[uint32(v.MemoryArg())]
		res, nextMem := blk.AddMemOp(v.Op(), curMem.ID(), v.AuxInt(), auxSym, auxType, resTypes, args...)
		res[0].Arg(0).SetFlags(v.Flags())
		return goir.Value{}, append(res, nextMem), true
	}

	tid, ok := mapTypeForSpec(pkg, v.Type(), crossPkg)
	if !ok {
		return goir.Value{}, nil, false
	}
	memArg := fb.Value(fb.InitMem()).MemoryArg()
	if !v.IsPure() {
		memArg = valMap[uint32(v.MemoryArg())].ID()
	}
	nv := blk.AddOp(v.Op(), tid, memArg, v.AuxInt(), auxSym, auxType, args...)
	nv.SetFlags(v.Flags())
	return nv, nil, true
}

func resolveAuxTypeHandle(fn goir.Func, v goir.Value) (goir.Type, bool) {
	wantID := v.AuxType()
	check := func(t goir.Type) (goir.Type, bool) {
		if !t.Valid() {
			return goir.Type{}, false
		}
		if t.ID() == wantID {
			return t, true
		}
		switch t.Kind() {
		case goir.TypePointer, goir.TypeSlice, goir.TypeArray, goir.TypeChan, goir.TypeVector:
			if t.Elem().ID() == wantID {
				return t.Elem(), true
			}
		case goir.TypeMap:
			if t.Key().ID() == wantID {
				return t.Key(), true
			}
			if t.Elem().ID() == wantID {
				return t.Elem(), true
			}
		case goir.TypeTuple:
			for i := range t.NumTupleElems() {
				et := t.TupleElem(i)
				if et.ID() == wantID {
					return et, true
				}
				if et.Kind() == goir.TypePointer || et.Kind() == goir.TypeSlice {
					if et.Elem().ID() == wantID {
						return et.Elem(), true
					}
				}
			}
		}
		return goir.Type{}, false
	}
	if t, ok := check(v.Type()); ok {
		return t, true
	}
	for ai := range v.NumArgs() {
		if t, ok := check(v.Arg(ai).Type()); ok {
			return t, true
		}
	}
	sig := fn.Sig()
	for pi := range sig.NumParams() {
		if t, ok := check(sig.Param(pi)); ok {
			return t, true
		}
	}
	for ri := range sig.NumResults() {
		if t, ok := check(sig.Result(ri)); ok {
			return t, true
		}
	}
	return goir.Type{}, false
}

func canMapFuncTypesIntoPkg(pkg *goir.Package, fn goir.Func) bool {
	sig := fn.Sig()
	for pi := range sig.NumParams() {
		if !canMapType(pkg, sig.Param(pi)) {
			return false
		}
	}
	for ri := range sig.NumResults() {
		if !canMapType(pkg, sig.Result(ri)) {
			return false
		}
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Type().IsTuple() {
				for ei := range v.Type().NumTupleElems() {
					if !canMapType(pkg, v.Type().TupleElem(ei)) {
						return false
					}
				}
			} else if !canMapType(pkg, v.Type()) {
				return false
			}
			if opUsesAuxType(v.Op()) && v.AuxType() != 0 {
				t, ok := resolveAuxTypeHandle(fn, v)
				if !ok || !canMapType(pkg, t) {
					return false
				}
			}
		}
	}
	return true
}

func canMapType(pkg *goir.Package, want goir.Type) bool {
	if !want.Valid() {
		return false
	}
	if want.IsMemory() {
		return true
	}
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		if pkg.Type(id).Identical(want) {
			return true
		}
	}
	if want.Name() != "" {
		return false
	}
	switch want.Kind() {
	case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
		goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
		goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
		return true
	case goir.TypePointer, goir.TypeSlice, goir.TypeArray:
		return canMapType(pkg, want.Elem())
	case goir.TypeMap:
		return canMapType(pkg, want.Key()) && canMapType(pkg, want.Elem())
	case goir.TypeFunc:
		for i := range want.NumParams() {
			if !canMapType(pkg, want.Param(i)) {
				return false
			}
		}
		for i := range want.NumResults() {
			if !canMapType(pkg, want.Result(i)) {
				return false
			}
		}
		return true
	}
	return false
}

func mapTypeForSpec(pkg *goir.Package, want goir.Type, crossPkg bool) (goir.TypeID, bool) {
	if !crossPkg {
		return want.ID(), true
	}
	if want.IsMemory() {
		return pkg.MemType(), true
	}
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		if pkg.Type(id).Identical(want) {
			return id, true
		}
	}
	if want.Name() != "" {
		return 0, false
	}
	switch want.Kind() {
	case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
		goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
		goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
		return pkg.AddBasicType(want.Kind()), true
	case goir.TypePointer:
		et, ok := mapTypeForSpec(pkg, want.Elem(), true)
		if !ok {
			return 0, false
		}
		return pkg.AddPointerType(et), true
	case goir.TypeSlice:
		et, ok := mapTypeForSpec(pkg, want.Elem(), true)
		if !ok {
			return 0, false
		}
		return pkg.AddSliceType(et), true
	case goir.TypeArray:
		et, ok := mapTypeForSpec(pkg, want.Elem(), true)
		if !ok {
			return 0, false
		}
		return pkg.AddArrayType(et, want.ArrayLen()), true
	case goir.TypeMap:
		kt, ok := mapTypeForSpec(pkg, want.Key(), true)
		if !ok {
			return 0, false
		}
		et, ok := mapTypeForSpec(pkg, want.Elem(), true)
		if !ok {
			return 0, false
		}
		return pkg.AddMapType(kt, et), true
	case goir.TypeFunc:
		params := make([]goir.TypeID, want.NumParams())
		for i := range want.NumParams() {
			pt, ok := mapTypeForSpec(pkg, want.Param(i), true)
			if !ok {
				return 0, false
			}
			params[i] = pt
		}
		results := make([]goir.TypeID, want.NumResults())
		for i := range want.NumResults() {
			rt, ok := mapTypeForSpec(pkg, want.Result(i), true)
			if !ok {
				return 0, false
			}
			results[i] = rt
		}
		return pkg.AddFuncType(params, results, want.CallConv(), want.IsVariadic()), true
	}
	return 0, false
}

func opUsesAuxSym(op goir.Op) bool {
	switch op {
	case goir.OpConstString, goir.OpGlobalAddr, goir.OpFuncAddr, goir.OpGoSpawn,
		goir.OpIfaceCall, goir.OpMakeClosure, goir.OpDeferPush, goir.OpCall,
		goir.OpForeignCall, goir.OpPyCall, goir.OpIntrinsic, goir.OpLLVMIntrinsic:
		return true
	}
	return false
}

func opUsesAuxType(op goir.Op) bool {
	switch op {
	case goir.OpAlloc, goir.OpHeapAlloc, goir.OpConvert, goir.OpSliceMake,
		goir.OpMapMake, goir.OpChanMake, goir.OpMakeIface, goir.OpTypeAssert:
		return true
	}
	return false
}

func computeRPO(fn goir.Func) []int {
	n := fn.NumBlocks()
	if n == 0 {
		return nil
	}
	type frame struct {
		bi  int
		idx int
	}
	seen := make([]bool, n)
	postorder := make([]int, 0, n)
	stack := []frame{{bi: 0}}
	seen[0] = true
	for len(stack) > 0 {
		tos := len(stack) - 1
		b := fn.BlockAt(stack[tos].bi)
		if stack[tos].idx < b.NumSuccs() {
			si := stack[tos].idx
			stack[tos].idx++
			succ := int(b.Succ(si))
			if succ >= 0 && succ < n && !seen[succ] {
				seen[succ] = true
				stack = append(stack, frame{bi: succ})
			}
			continue
		}
		postorder = append(postorder, stack[tos].bi)
		stack = stack[:tos]
	}
	rpo := make([]int, len(postorder))
	for i, bi := range postorder {
		rpo[len(postorder)-1-i] = bi
	}
	return rpo
}

func makeSlice[T any](_ T, n int) []T {
	return make([]T, n)
}
