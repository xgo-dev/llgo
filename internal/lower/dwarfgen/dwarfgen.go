// Package dwarfgen attaches DWARF variable, coroutine frame (DW_OP_plus_uconst),
// and inlined-call debug metadata to Layer-2 LIR units
// (mirroring cmd/compile/internal/dwarfgen) using cache-serializable source
// locations with zero token.FileSet dependence.
package dwarfgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// Options configures DWARF debug generation for native, Wasm, and embedded targets.
type Options struct {
	Target         *target.Spec
	SplitDWARF     bool
	LineTablesOnly bool
}

// Emit annotates cgu with target DWARF metadata prior to backend emission.
//
// Caller contract: Emit intentionally does not run cgu.Verify() itself so
// lower.Run can execute a single whole-CGU verification pass after all lowering
// passes complete. Standalone callers invoking Emit outside lower.Run must call
// cgu.Verify() afterwards to validate the attached DebugInfo metadata.
func Emit(cgu *lir.CGU, opts Options) error {
	if cgu == nil {
		return fmt.Errorf("dwarfgen: nil lir.CGU")
	}
	if cgu.AddrSize != 2 && cgu.AddrSize != 4 && cgu.AddrSize != 8 {
		return fmt.Errorf("dwarfgen: unsupported CGU AddrSize %d", cgu.AddrSize)
	}
	if opts.Target != nil && opts.Target.PtrSize() != 0 && opts.Target.PtrSize() != cgu.AddrSize {
		return fmt.Errorf("dwarfgen: Target.PtrSize %d disagrees with CGU.AddrSize %d", opts.Target.PtrSize(), cgu.AddrSize)
	}

	di := &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     cgu.ID,
		AddrSize:     cgu.AddrSize,
		DWARFVersion: 5,
		SplitDWARF:   opts.SplitDWARF,
		Files:        slices.Clone(cgu.SrcFiles),
		Types:        slices.Clone(cgu.DebugTypes),
		Subprograms:  make([]lir.DebugSubprogram, 0, len(cgu.Funcs)),
	}
	if opts.Target != nil {
		di.Triple = opts.Target.Triple
		di.GOOS = opts.Target.GOOS
		di.GOARCH = opts.Target.GOARCH
		if opts.Target.Caps() != 0 {
			di.UseDWARFEH = opts.Target.UsesDwarfEH()
		} else {
			di.UseDWARFEH = opts.Target.GOOS == "linux" || opts.Target.GOOS == "darwin"
		}
	} else {
		di.UseDWARFEH = true
	}

	if !opts.LineTablesOnly && len(cgu.DebugGlobals) > 0 {
		di.Globals = slices.Clone(cgu.DebugGlobals)
	}
	for _, fn := range cgu.Funcs {
		if fn == nil {
			return fmt.Errorf("dwarfgen: nil lir.Func in CGU %q", cgu.ID)
		}
		sp := buildSubprogram(cgu, fn, opts.LineTablesOnly)
		di.Subprograms = append(di.Subprograms, sp)
		fn.DebugMeta = nil
	}

	cgu.Debug = di
	return nil
}

func buildSubprogram(cgu *lir.CGU, fn *lir.Func, lineTablesOnly bool) lir.DebugSubprogram {
	sym := fn.Spec.Sym
	usesCoroFrame := strings.HasSuffix(sym, "$coro") || strings.HasSuffix(sym, "$resume") || strings.HasSuffix(sym, "$rescoro")
	dispName := sym
	if fn.Spec.OwnerSym != "" {
		dispName = fn.Spec.OwnerSym
	}
	sp := lir.DebugSubprogram{
		Sym:           sym,
		Name:          dispName,
		LinkageName:   sym,
		IsDefined:     fn.NumBlocks() > 0,
		UsesCoroFrame: usesCoroFrame,
	}
	if fn.NumBlocks() == 0 {
		if dm := fn.DebugMeta; dm != nil {
			if dm.Name != "" {
				sp.Name = dm.Name
			}
			sp.IsArtificial = dm.IsGlue
			sp.Loc = dm.Loc
			sp.Line = dm.Loc.Line
			sp.RetDebugType = dm.RetDebugType
		}
		return sp
	}

	if dm := fn.DebugMeta; dm != nil {
		if dm.Name != "" {
			sp.Name = dm.Name
		}
		sp.IsArtificial = dm.IsGlue
		sp.Loc = dm.Loc
		sp.Line = dm.Loc.Line
		sp.RetDebugType = dm.RetDebugType
		if len(dm.InlSites) > 0 {
			sites := make([]lir.DebugInlSite, len(dm.InlSites))
			for i, inl := range dm.InlSites {
				if inl.Line == 0 && inl.CallLoc.Line != 0 {
					inl.Line = inl.CallLoc.Line
				}
				if lineTablesOnly || inl.Parent >= 0 || inl.CallScope < 0 || int(inl.CallScope) > len(dm.Scopes) {
					inl.CallScope = 0
				}
				sites[i] = inl
			}
			sp.InlSites = sites
		}
		if lineTablesOnly {
			return sp
		}
		if len(dm.Scopes) > 0 {
			sp.Scopes = slices.Clone(dm.Scopes)
		}
		for _, vm := range dm.Vars {
			if vm.Name == "" || !cgu.ValidTypeID(vm.TypeID) {
				continue
			}
			switch vm.LocKind {
			case lir.DebugLocValue:
				if vm.ValueID == lir.NoValue && vm.ArgIdx == 0 {
					continue
				}
				if vm.ValueID != lir.NoValue && uint64(vm.ValueID) >= uint64(fn.NumValues()) {
					continue
				}
			case lir.DebugLocAddr:
				if vm.ValueID == lir.NoValue || uint64(vm.ValueID) >= uint64(fn.NumValues()) ||
					fn.ValType(vm.ValueID).Kind() != lir.PhysPtr {
					continue
				}
			case lir.DebugLocCoroFrame:
				if vm.Offset < 0 {
					continue
				}
			default:
				continue
			}
			scope := vm.Scope
			if scope < 0 || int(scope) > len(sp.Scopes) {
				scope = 0
			}
			var updates []lir.DebugVarUpdate
			if len(vm.Updates) > 0 && vm.LocKind == lir.DebugLocValue {
				updates = make([]lir.DebugVarUpdate, 0, len(vm.Updates))
				for _, u := range vm.Updates {
					if u.ValueID == lir.NoValue || uint64(u.ValueID) >= uint64(fn.NumValues()) {
						continue
					}
					if u.AtBlockEnd {
						if u.AnchorID != lir.NoValue || uint64(u.AnchorBlk) >= uint64(fn.NumBlocks()) {
							continue
						}
					} else if u.AnchorID == lir.NoValue || uint64(u.AnchorID) >= uint64(fn.NumValues()) {
						continue
					}
					if u.Scope < 0 || int(u.Scope) > len(sp.Scopes) {
						u.Scope = 0
					}
					updates = append(updates, u)
				}
			}
			sp.Vars = append(sp.Vars, lir.DebugVar{
				Name:      vm.Name,
				TypeID:    vm.TypeID,
				DebugType: vm.DebugType,
				ArgIdx:    vm.ArgIdx,
				Loc:       vm.Loc,
				Scope:     scope,
				LocKind:   vm.LocKind,
				ValueID:   vm.ValueID,
				Offset:    vm.Offset,
				Updates:   updates,
			})
		}
		if usesCoroFrame {
			appendCoroFrameVars(fn, &sp)
		}
		return sp
	}

	if lineTablesOnly {
		return sp
	}
	// Fallback path for hand-crafted LIR (unit tests or synthetic helpers
	// without lowering FuncDebugMeta): never guesses native stack offsets and
	// excludes hidden ParamSRet from logical user ArgIdx numbering.
	var coroFrameVal lir.ValueID
	seenCoroSlot := make(map[int64]bool)

	var vVal lir.Value
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			fn.FillValue(vid, &vVal)
			v := &vVal
			if v.Loc.IsValid() {
				if !sp.Loc.IsValid() {
					sp.Loc = v.Loc
					sp.Line = v.Loc.Line
				} else if v.Loc.FileIdx == sp.Loc.FileIdx && v.Loc.Line < sp.Loc.Line {
					sp.Loc = v.Loc
					sp.Line = v.Loc.Line
				}
			}

			switch v.Op {
			case lir.OpParam:
				physIdx := int(v.AuxInt)
				if physIdx >= 0 && physIdx < len(fn.Spec.Sig.Params) {
					ps := fn.Spec.Sig.Params[physIdx]
					if ps.IsSRet() || ps.IsSwiftSelf() {
						continue
					}
				}
				logicalIdx := physIdx
				for k := 0; k < physIdx && k < len(fn.Spec.Sig.Params); k++ {
					ps := fn.Spec.Sig.Params[k]
					if ps.IsSRet() || ps.IsSwiftSelf() {
						logicalIdx--
					}
				}
				name := v.AuxSym
				if name == "" {
					name = fmt.Sprintf("arg%d", logicalIdx)
				}
				if usesCoroFrame && (name == "frame" || v.AuxInt == 1) {
					coroFrameVal = vid
				}
				varTypeID := v.TypeID
				if physIdx >= 0 && physIdx < len(fn.Spec.Sig.Params) {
					if lt := fn.Spec.Sig.Params[physIdx].LogicalType; lt != 0 {
						varTypeID = lt
					}
				}
				sp.Vars = append(sp.Vars, lir.DebugVar{
					Name:    name,
					TypeID:  varTypeID,
					ArgIdx:  int32(logicalIdx + 1),
					Loc:     v.Loc,
					LocKind: lir.DebugLocValue,
					ValueID: vid,
				})

			case lir.OpStackAlloc:
				if v.AuxInt <= 0 || v.AuxSym == "" {
					continue
				}
				sp.Vars = append(sp.Vars, lir.DebugVar{
					Name:    v.AuxSym,
					TypeID:  v.TypeID,
					ArgIdx:  0,
					Loc:     v.Loc,
					LocKind: lir.DebugLocAddr,
					ValueID: vid,
				})

			case lir.OpFieldPtr:
				if usesCoroFrame && coroFrameVal != lir.NoValue && v.NumArgs() == 1 && v.ArgID(0) == coroFrameVal && v.AuxInt >= 0 {
					if !seenCoroSlot[v.AuxInt] {
						seenCoroSlot[v.AuxInt] = true
						name := v.AuxSym
						if name == "" {
							name = fmt.Sprintf("coro_slot_%d", v.AuxInt)
						}
						sp.Vars = append(sp.Vars, lir.DebugVar{
							Name:    name,
							TypeID:  v.TypeID,
							ArgIdx:  0,
							LocKind: lir.DebugLocCoroFrame,
							Offset:  v.AuxInt,
						})
					}
				}

			case lir.OpCall, lir.OpCallIndirect:
				if v.HasFlag(lir.FlagInlined) && v.AuxSym != "" {
					sp.InlSites = append(sp.InlSites, lir.DebugInlSite{
						CalleeSym: v.AuxSym,
						CallLoc:   v.Loc,
						Parent:    -1,
						CallVal:   vid,
						Line:      v.Loc.Line,
					})
				}
			}
		}
	}
	return sp
}

func appendCoroFrameVars(fn *lir.Func, sp *lir.DebugSubprogram) {
	var coroFrameVal lir.ValueID
	b0 := fn.BlockAt(0)
	for vi := range b0.NumValues() {
		vid := b0.ValueID(vi)
		if fn.ValOp(vid) == lir.OpParam && (fn.ValAuxSym(vid) == "frame" || fn.ValAuxInt(vid) == 1) {
			coroFrameVal = vid
			break
		}
	}
	if coroFrameVal == lir.NoValue {
		return
	}
	seenCoroSlot := make(map[int64]bool)
	for _, dv := range sp.Vars {
		if dv.LocKind == lir.DebugLocCoroFrame {
			seenCoroSlot[dv.Offset] = true
		}
	}
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			if fn.ValOp(vid) == lir.OpFieldPtr && fn.NumValueArgs(vid) == 1 && fn.ValueArg(vid, 0) == coroFrameVal {
				auxInt := fn.ValAuxInt(vid)
				if auxInt < 0 || seenCoroSlot[auxInt] {
					continue
				}
				seenCoroSlot[auxInt] = true
				name := fn.ValAuxSym(vid)
				if name == "" {
					name = fmt.Sprintf("coro_slot_%d", auxInt)
				}
				sp.Vars = append(sp.Vars, lir.DebugVar{
					Name:    name,
					TypeID:  fn.ValTypeID(vid),
					ArgIdx:  0,
					LocKind: lir.DebugLocCoroFrame,
					Offset:  auxInt,
				})
			}
		}
	}
}
