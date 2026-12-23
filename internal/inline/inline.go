// Package inline implements Stage 4.2 unified intra- and cross-package
// cost-model inlining over a mutable working GoIR package
// (mirroring cmd/compile/internal/inline).
package inline

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// DefaultMaxCost mirrors cmd/compile/internal/inline's default inline budget.
const DefaultMaxCost int32 = 80

// BodyReader resolves a frozen cross-package callee function body by canonical
// symbol name from the L2 canonical GoIR cache (mirroring cmd/compile's
// importBodyReader). Stage 3 IPA stays strictly metadata-only; Stage 4 inline
// fetches callee IR bodies on demand through this callback, and ONLY expands a
// cross-package callee when it is recorded in ProgramFacts.InlineCandidate with
// a matching InlineBodyHash so L3 SliceHash caching remains sound.
type BodyReader func(sym string) (goir.Func, bool)

// Options configures inline budget, cross-package body lookup, cache reuse, and -m diagnostics.
type Options struct {
	MaxCost  int32
	ReadBody BodyReader // Resolves imported frozen callee bodies from L2 cache
	Cache    *ssa.Cache
	Debug    int // -m diagnostic verbosity (0=off)
}

func isBasicScalarKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
		goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
		goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
		return true
	}
	return false
}

func isUnnamedBasicScalar(t goir.Type) bool {
	return t.Name() == "" && isBasicScalarKind(t.Kind())
}

func canMapTypeIntoPkg(pkg *goir.Package, want goir.Type) bool {
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		if pkg.Type(id).Identical(want) {
			return true
		}
	}
	return isUnnamedBasicScalar(want)
}

// canMapCalleeTypes verifies without mutating pkg that every type referenced by
// callee's single-block body can be mapped into pkg; if not, optional inlining
// cleanly skips this call site rather than failing compilation.
func canMapCalleeTypes(pkg *goir.Package, callee goir.Func) bool {
	cb := callee.Block(0)
	for ci := range cb.NumValues() {
		cv := callee.Value(cb.ValueID(ci))
		switch cv.Op() {
		case goir.OpConstInt, goir.OpConstNil, goir.OpConstString, goir.OpUndef:
			if !canMapTypeIntoPkg(pkg, cv.Type()) {
				return false
			}
		case goir.OpCall:
			if cv.Type().IsTuple() {
				nRes := cv.Type().NumTupleElems() - 1
				for ri := range nRes {
					if !canMapTypeIntoPkg(pkg, cv.Type().TupleElem(ri)) {
						return false
					}
				}
			}
		}
	}
	return true
}

// Run performs single-pass intra- and cross-package inlining inside the mutable
// working package pkg, cloning only caller functions that actually expand a
// callee (via fn.CloneInto(pkg) + pkg.ReplaceFunc). Ownership of Derive/Freeze
// belongs to opt.Run.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("inline: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("inline: expected mutable working package from opt.Run")
	}
	maxCost := opts.MaxCost
	if maxCost <= 0 {
		maxCost = DefaultMaxCost
	}

	resolveCallee := func(sym string) (callee goir.Func, crossPkg bool, ok bool) {
		if local := pkg.Func(sym); local.Valid() {
			return local, false, true
		}
		if opts.ReadBody == nil {
			return goir.Func{}, true, false
		}
		// Cross-package inlining MUST consult the exact IPA InlineCandidate table
		// hashed into ProgramFacts.SliceHash and verify the body digest matches.
		cand, recorded := facts.InlineCandidate(sym)
		if !recorded || cand.InlineBodyHash == ([32]byte{}) {
			return goir.Func{}, true, false
		}
		f, found := opts.ReadBody(sym)
		if !found || !f.Valid() {
			return goir.Func{}, true, false
		}
		if goir.FuncBodyHash(f) != cand.InlineBodyHash {
			return goir.Func{}, true, false
		}
		return f, true, true
	}

	canInlineSingleBlock := func(caller goir.Func, callVal goir.Value, callee goir.Func, crossPkg bool) bool {
		if !callee.Valid() || !callee.IsDefined() || callee.Sym() == caller.Sym() {
			return false
		}
		// Never inline //go:noinline or //go:uintptrescapes (preserving call sites
		// required by Stage 4 escape / Stage 6 KeepAlive lowering, matching cmd/compile).
		if callee.IsNoInline() || callee.HasUintptrEscapes() {
			return false
		}
		if crossPkg && callee.SkipCrossPkgInline() {
			return false
		}
		if callee.NumBlocks() != 1 || callee.Block(0).Kind() != goir.BlockRet {
			return false
		}
		if int32(callee.NumValues()) > maxCost {
			return false
		}
		sig := callee.Sig()
		if sig.NumParams() != callVal.NumArgs() {
			return false
		}
		for i := range sig.NumParams() {
			if !sig.Param(i).Identical(caller.Value(callVal.ArgID(i)).Type()) {
				return false
			}
		}
		callResults := 0
		if callVal.Type().IsTuple() {
			callResults = callVal.Type().NumTupleElems() - 1
		}
		if sig.NumResults() != callResults {
			return false
		}
		for i := range callResults {
			if !sig.Result(i).Identical(callVal.Type().TupleElem(i)) {
				return false
			}
		}
		b := callee.Block(0)
		for i := range b.NumValues() {
			op := callee.Value(b.ValueID(i)).Op()
			switch op {
			case goir.OpInitMem, goir.OpParam, goir.OpConstInt, goir.OpConstNil,
				goir.OpConstString, goir.OpUndef, goir.OpCall, goir.OpSelectN:
			default:
				return false
			}
		}
		if crossPkg && !canMapCalleeTypes(pkg, callee) {
			return false
		}
		return true
	}

	nFuncs := pkg.NumFuncs()
	for fi := range nFuncs {
		caller := pkg.FuncAt(fi)
		if !caller.IsDefined() || caller.NumBlocks() != 1 || caller.Block(0).Kind() != goir.BlockRet {
			continue
		}
		b0 := caller.Block(0)

		hasCandidate := false
		for i := range b0.NumValues() {
			v := caller.Value(b0.ValueID(i))
			if v.Op() != goir.OpCall {
				continue
			}
			callee, crossPkg, ok := resolveCallee(v.SymName())
			if ok && canInlineSingleBlock(caller, v, callee, crossPkg) {
				hasCandidate = true
				break
			}
		}
		if !hasCandidate {
			continue
		}

		supported := true
		for i := range b0.NumValues() {
			switch caller.Value(b0.ValueID(i)).Op() {
			case goir.OpInitMem, goir.OpParam, goir.OpConstInt, goir.OpConstNil,
				goir.OpConstString, goir.OpUndef, goir.OpCall, goir.OpSelectN:
			default:
				supported = false
			}
		}
		if !supported {
			continue
		}

		if err := inlineSingleBlockCaller(pkg, caller, resolveCallee, canInlineSingleBlock); err != nil {
			return err
		}
	}
	return nil
}

func inlineSingleBlockCaller(
	pkg *goir.Package,
	caller goir.Func,
	resolveCallee func(string) (goir.Func, bool, bool),
	canInline func(goir.Func, goir.Value, goir.Func, bool) bool,
) error {
	oldB := caller.Block(0)
	fb := caller.CloneInto(pkg)
	fb.ResetCFG()
	newB := fb.AddBlock()

	valMap := make(map[ssa.ValueID]ssa.ValueID, caller.NumValues())
	inlinedTuple := make(map[ssa.ValueID][]ssa.ValueID)

	findTypeInPkg := func(want goir.Type) (goir.TypeID, error) {
		for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
			if pkg.Type(id).Identical(want) {
				return id, nil
			}
		}
		if isUnnamedBasicScalar(want) {
			return pkg.AddBasicType(want.Kind()), nil
		}
		return 0, fmt.Errorf("inline: cannot map cross-package type %s into %s", want, pkg.PkgPath())
	}

	for i := range oldB.NumValues() {
		oldID := oldB.ValueID(i)
		v := caller.Value(oldID)
		switch v.Op() {
		case goir.OpInitMem:
			valMap[oldID] = fb.InitMem()
		case goir.OpParam:
			valMap[oldID] = fb.Param(int(v.AuxInt()))
		case goir.OpConstInt:
			valMap[oldID] = fb.AddConstInt(newB, v.TypeID(), v.AuxInt())
		case goir.OpConstNil:
			valMap[oldID] = fb.AddConstNil(newB, v.TypeID())
		case goir.OpConstString:
			valMap[oldID] = fb.AddConstString(newB, v.TypeID(), v.SymName())
		case goir.OpUndef:
			valMap[oldID] = fb.AddUndef(newB, v.TypeID())
		case goir.OpSelectN:
			srcOld := v.ArgID(0)
			if elems, ok := inlinedTuple[srcOld]; ok {
				valMap[oldID] = elems[int(v.AuxInt())]
			}
		case goir.OpCall:
			calleeSym := v.SymName()
			mappedMem := valMap[v.MemoryArg()]
			mappedArgs := make([]ssa.ValueID, v.NumArgs())
			for ai := range v.NumArgs() {
				mappedArgs[ai] = valMap[v.ArgID(ai)]
			}

			callee, crossPkg, ok := resolveCallee(calleeSym)
			if ok && canInline(caller, v, callee, crossPkg) {
				cb := callee.Block(0)
				cMap := make(map[ssa.ValueID]ssa.ValueID, callee.NumValues())
				cTuples := make(map[ssa.ValueID][]ssa.ValueID)
				curMem := mappedMem

				for ci := range cb.NumValues() {
					cid := cb.ValueID(ci)
					cv := callee.Value(cid)
					switch cv.Op() {
					case goir.OpInitMem:
						cMap[cid] = mappedMem
					case goir.OpParam:
						cMap[cid] = mappedArgs[int(cv.AuxInt())]
					case goir.OpConstInt:
						tid, err := findTypeInPkg(cv.Type())
						if err != nil {
							return err
						}
						cMap[cid] = fb.AddConstInt(newB, tid, cv.AuxInt())
					case goir.OpConstNil:
						tid, err := findTypeInPkg(cv.Type())
						if err != nil {
							return err
						}
						cMap[cid] = fb.AddConstNil(newB, tid)
					case goir.OpConstString:
						tid, err := findTypeInPkg(cv.Type())
						if err != nil {
							return err
						}
						cMap[cid] = fb.AddConstString(newB, tid, cv.SymName())
					case goir.OpUndef:
						tid, err := findTypeInPkg(cv.Type())
						if err != nil {
							return err
						}
						cMap[cid] = fb.AddUndef(newB, tid)
					case goir.OpSelectN:
						cMap[cid] = cTuples[cv.ArgID(0)][int(cv.AuxInt())]
					case goir.OpCall:
						subSym := pkg.AddSymbol(cv.SymName())
						subArgs := make([]ssa.ValueID, cv.NumArgs())
						for sai := range cv.NumArgs() {
							subArgs[sai] = cMap[cv.ArgID(sai)]
						}
						var resTypes []goir.TypeID
						if cv.Type().IsTuple() {
							nRes := cv.Type().NumTupleElems() - 1
							resTypes = make([]goir.TypeID, nRes)
							for ri := range nRes {
								tid, err := findTypeInPkg(cv.Type().TupleElem(ri))
								if err != nil {
									return err
								}
								resTypes[ri] = tid
							}
						}
						subRes, nextMem := fb.AddCall(newB, cMap[cv.MemoryArg()], subSym, resTypes, subArgs...)
						curMem = nextMem
						if len(resTypes) == 0 {
							cMap[cid] = nextMem
						} else {
							cTuples[cid] = append(subRes, nextMem)
						}
					}
				}

				if v.IsMemory() {
					valMap[oldID] = curMem
				} else {
					nRes := cb.NumControls()
					elems := make([]ssa.ValueID, nRes+1)
					for ri := range nRes {
						elems[ri] = cMap[cb.Control(ri)]
					}
					elems[nRes] = curMem
					inlinedTuple[oldID] = elems
				}
				continue
			}

			var resTypes []goir.TypeID
			if v.Type().IsTuple() {
				nRes := v.Type().NumTupleElems() - 1
				resTypes = make([]goir.TypeID, nRes)
				for ri := range nRes {
					resTypes[ri] = v.Type().TupleElemID(ri)
				}
			}
			callRes, nextMem := fb.AddCall(newB, mappedMem, v.AuxSym(), resTypes, mappedArgs...)
			if len(resTypes) == 0 {
				valMap[oldID] = nextMem
			} else {
				inlinedTuple[oldID] = append(callRes, nextMem)
			}
		}
	}

	retVals := make([]ssa.ValueID, oldB.NumControls())
	for ci := range oldB.NumControls() {
		retVals[ci] = valMap[oldB.Control(ci)]
	}
	fb.SetBlock(newB, goir.Ret(retVals...))
	pkg.ReplaceFunc(fb)
	return nil
}
