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
// fetches callee IR bodies on demand through this callback.
type BodyReader func(sym string) (goir.Func, bool)

// Options configures inline budget, cross-package body lookup, cache reuse, and -m diagnostics.
type Options struct {
	MaxCost  int32
	ReadBody BodyReader // Resolves imported frozen callee bodies from L2 cache
	Cache    *ssa.Cache
	Debug    int // -m diagnostic verbosity (0=off)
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

	resolveCallee := func(sym string) (goir.Func, bool) {
		if local := pkg.Func(sym); local.Valid() {
			return local, true
		}
		if opts.ReadBody != nil {
			return opts.ReadBody(sym)
		}
		return goir.Func{}, false
	}

	canInlineSingleBlock := func(callerSym string, callee goir.Func) bool {
		if !callee.Valid() || !callee.IsDefined() || callee.Sym() == callerSym {
			return false
		}
		if callee.IsNoInline() || callee.SkipCrossPkgInline() {
			return false
		}
		if callee.NumBlocks() != 1 || callee.Block(0).Kind() != goir.BlockRet {
			return false
		}
		if int32(callee.NumValues()) > maxCost {
			return false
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
		return true
	}

	// Snapshot function count; only replace callers that actually inline at least one call.
	nFuncs := pkg.NumFuncs()
	for fi := range nFuncs {
		caller := pkg.FuncAt(fi)
		if !caller.IsDefined() || caller.NumBlocks() != 1 || caller.Block(0).Kind() != goir.BlockRet {
			continue
		}
		b0 := caller.Block(0)

		// Check whether this caller has any eligible call sites.
		hasCandidate := false
		for i := range b0.NumValues() {
			v := caller.Value(b0.ValueID(i))
			if v.Op() != goir.OpCall {
				continue
			}
			callee, ok := resolveCallee(v.SymName())
			if ok && canInlineSingleBlock(caller.Sym(), callee) {
				hasCandidate = true
				break
			}
		}
		if !hasCandidate {
			continue
		}

		// Verify all caller ops are supported by the straight-line expander.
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
	resolveCallee func(string) (goir.Func, bool),
	canInline func(string, goir.Func) bool,
) error {
	oldB := caller.Block(0)
	fb := caller.CloneInto(pkg)
	fb.ResetCFG()
	newB := fb.AddBlock()

	valMap := make(map[ssa.ValueID]ssa.ValueID, caller.NumValues())
	// For inlined multi-result calls, record expanded (result[0..N-1], nextMem) so
	// subsequent caller OpSelectN instructions rebind directly without emitting SelectN.
	inlinedTuple := make(map[ssa.ValueID][]ssa.ValueID)

	findTypeInPkg := func(want goir.Type) (goir.TypeID, error) {
		for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
			if pkg.Type(id).Identical(want) {
				return id, nil
			}
		}
		// Materialize basic scalar types on demand when crossing package boundaries.
		switch want.Kind() {
		case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
			goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
			goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
			goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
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

			callee, ok := resolveCallee(calleeSym)
			if ok && canInline(caller.Sym(), callee) {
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
					// Void call: bind caller's call ValueID directly to post-inline live mem.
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

			// Keep non-inlined call intact.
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
