// Package dwarfgen attaches DWARF variable, coroutine frame (DW_OP_plus_uconst),
// and inlined-call debug metadata to Layer-2 LIR units
// (mirroring cmd/compile/internal/dwarfgen).
package dwarfgen

import (
	"fmt"
	"go/token"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// Options configures DWARF debug generation for native, Wasm, and embedded targets.
type Options struct {
	Target     *target.Spec
	FSet       *token.FileSet // Resolves lir.Value.Pos token.Pos values to 1-based source line numbers
	SplitDWARF bool
}

// Emit annotates cgu with target DWARF metadata prior to Stage 7 backend emission.
//
// Caller contract: Emit intentionally does not run cgu.Verify() itself so
// lower.Run can execute a single whole-CGU verification pass after all Stage 6
// passes complete. Standalone callers invoking Emit outside lower.Run must call
// cgu.Verify() afterwards to validate the attached DebugInfo metadata.
func Emit(cgu *lir.CGU, opts Options) error {
	if cgu == nil {
		return fmt.Errorf("dwarfgen: nil lir.CGU")
	}
	if cgu.AddrSize != 4 && cgu.AddrSize != 8 {
		return fmt.Errorf("dwarfgen: unsupported CGU AddrSize %d", cgu.AddrSize)
	}
	if opts.Target != nil && opts.Target.PtrSize() != 0 && opts.Target.PtrSize() != cgu.AddrSize {
		return fmt.Errorf("dwarfgen: Target.PtrSize %d disagrees with CGU.AddrSize %d", opts.Target.PtrSize(), cgu.AddrSize)
	}

	di := &lir.DebugInfo{
		Producer:     "LLGo NewGen",
		UnitName:     cgu.ID,
		AddrSize:     cgu.AddrSize,
		DWARFVersion: 5,
		SplitDWARF:   opts.SplitDWARF,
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

	for _, fn := range cgu.Funcs {
		if fn == nil {
			return fmt.Errorf("dwarfgen: nil lir.Func in CGU %q", cgu.ID)
		}
		sp := buildSubprogram(cgu, fn, opts.FSet)
		di.Subprograms = append(di.Subprograms, sp)
	}

	cgu.Debug = di
	return nil
}

func resolvePos(fset *token.FileSet, pos token.Pos) (file string, line uint32) {
	if fset == nil || !pos.IsValid() {
		return "", 0
	}
	p := fset.Position(pos)
	if p.Line <= 0 {
		return "", 0
	}
	return p.Filename, uint32(p.Line)
}

func buildSubprogram(cgu *lir.CGU, fn *lir.Func, fset *token.FileSet) lir.DebugSubprogram {
	sym := fn.Spec.Sym
	usesCoroFrame := strings.HasSuffix(sym, "$coro") || strings.HasSuffix(sym, "$resume") || strings.HasSuffix(sym, "$rescoro")
	sp := lir.DebugSubprogram{
		Sym:           sym,
		LinkageName:   sym,
		IsDefined:     fn.NumBlocks() > 0,
		UsesCoroFrame: usesCoroFrame,
	}
	if fn.NumBlocks() == 0 {
		return sp
	}

	// Track the coroutine frame pointer parameter when lowering $coro/$resume/$rescoro
	// bodies so field accesses emit DW_OP_plus_uconst coroutine-frame variable locations.
	var coroFrameVal lir.ValueID
	var stackOff int64
	var spFile string
	seenCoroSlot := make(map[int64]bool)

	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			vid := v.ID
			if file, line := resolvePos(fset, v.Pos); line > 0 {
				if sp.Line == 0 {
					spFile = file
					sp.Line = line
				} else if file == spFile && line < sp.Line {
					sp.Line = line
				}
			}

			switch v.Op {
			case lir.OpParam:
				// Hidden ParamSRet is synthetic return storage and must never
				// occupy a user source parameter index (ArgIdx).
				physIdx := int(v.AuxInt)
				if physIdx >= 0 && physIdx < len(fn.Spec.Sig.Params) && fn.Spec.Sig.Params[physIdx].IsSRet() {
					continue
				}
				logicalIdx := physIdx
				for k := 0; k < physIdx && k < len(fn.Spec.Sig.Params); k++ {
					if fn.Spec.Sig.Params[k].IsSRet() {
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
					LocKind: lir.DebugLocValue,
					ValueID: vid,
				})

			case lir.OpStackAlloc:
				if v.AuxInt <= 0 {
					continue
				}
				align := max(cgu.AddrSize, 1)
				stackOff = (stackOff + align - 1) &^ (align - 1)
				name := v.AuxSym
				if name == "" {
					name = fmt.Sprintf("local_%d", vid)
				}
				sp.Vars = append(sp.Vars, lir.DebugVar{
					Name:    name,
					TypeID:  v.TypeID,
					ArgIdx:  0,
					LocKind: lir.DebugLocStack,
					Offset:  stackOff,
				})
				stackOff += v.AuxInt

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
					_, inlLine := resolvePos(fset, v.Pos)
					sp.InlSites = append(sp.InlSites, lir.DebugInlSite{
						CalleeSym: v.AuxSym,
						CallVal:   vid,
						Line:      inlLine,
					})
				}
			}
		}
	}
	sp.FrameSize = stackOff
	return sp
}
