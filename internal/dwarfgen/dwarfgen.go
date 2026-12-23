// Package dwarfgen attaches DWARF variable, coroutine frame (DW_OP_plus_uconst),
// and inlined-call debug metadata to Layer-2 LIR units
// (mirroring cmd/compile/internal/dwarfgen).
package dwarfgen

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// Options configures DWARF debug generation for native, Wasm, and embedded targets.
type Options struct {
	Target     *target.Spec
	SplitDWARF bool
}

// Emit annotates cgu with target DWARF metadata prior to Stage 7 backend emission.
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
		sp := buildSubprogram(cgu, fn)
		di.Subprograms = append(di.Subprograms, sp)
	}

	cgu.Debug = di
	if err := cgu.Verify(); err != nil {
		cgu.Debug = nil
		return fmt.Errorf("dwarfgen: emitted invalid debug metadata: %w", err)
	}
	return nil
}

func buildSubprogram(cgu *lir.CGU, fn *lir.Func) lir.DebugSubprogram {
	sym := fn.Spec.Sym
	isCoro := strings.HasSuffix(sym, "$coro") || strings.HasSuffix(sym, "$resume")
	sp := lir.DebugSubprogram{
		Sym:          sym,
		LinkageName:  sym,
		IsDefined:    fn.NumBlocks() > 0,
		IsCoroResume: isCoro,
	}
	if fn.NumBlocks() == 0 {
		return sp
	}

	// Track the coroutine frame pointer parameter when lowering $coro/$resume bodies
	// so field accesses emit DW_OP_plus_uconst coroutine-frame variable locations.
	var coroFrameVal lir.ValueID
	var stackOff int64
	seenCoroSlot := make(map[int64]bool)

	for bi := range fn.NumBlocks() {
		blk := fn.Block(lir.BlockID(bi))
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := fn.Value(vid)
			if v.Pos != 0 && (sp.Line == 0 || uint32(v.Pos) < sp.Line) {
				sp.Line = uint32(v.Pos)
			}

			switch v.Op {
			case lir.OpParam:
				name := v.AuxSym
				if name == "" {
					name = fmt.Sprintf("arg%d", v.AuxInt)
				}
				if isCoro && (name == "frame" || v.AuxInt == 1) {
					coroFrameVal = vid
				}
				sp.Vars = append(sp.Vars, lir.DebugVar{
					Name:    name,
					TypeID:  v.TypeID,
					ArgIdx:  int32(v.AuxInt + 1),
					LocKind: lir.DebugLocValue,
					ValueID: vid,
				})

			case lir.OpStackAlloc:
				sz := max(v.AuxInt, 0)
				align := cgu.AddrSize
				if align < 1 {
					align = 8
				}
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
				stackOff += sz

			case lir.OpFieldPtr:
				if isCoro && coroFrameVal != lir.NoValue && v.NumArgs() == 1 && v.ArgID(0) == coroFrameVal && v.AuxInt >= 0 {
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
				if v.Flags&lir.FlagInlined != 0 && v.AuxSym != "" {
					sp.InlSites = append(sp.InlSites, lir.DebugInlSite{
						CalleeSym: v.AuxSym,
						CallVal:   vid,
						Line:      uint32(v.Pos),
					})
				}
			}
		}
	}
	sp.FrameSize = stackOff
	return sp
}
