package lir

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// DebugLocKind classifies how a DWARF variable location expression is encoded
// by Stage 7 backends.
type DebugLocKind uint8

const (
	DebugLocValue     DebugLocKind = iota // Direct SSA ValueID
	DebugLocStack                         // Stack frame offset (DW_OP_fbreg)
	DebugLocCoroFrame                     // Coroutine frame offset (DW_OP_plus_uconst)
)

// DebugVar describes one parameter, local variable, or coroutine-frame slot
// attached to a DebugSubprogram.
type DebugVar struct {
	Name    string
	TypeID  TypeID
	ArgIdx  int32 // 0 = local variable, 1-based parameter index for parameters
	LocKind DebugLocKind
	ValueID ssa.ValueID // Valid for DebugLocValue
	Offset  int64       // Byte offset: DW_OP_fbreg for DebugLocStack, DW_OP_plus_uconst for DebugLocCoroFrame
}

// DebugInlSite records one inlined call site inside a DebugSubprogram for
// DWARF InlTree and .pcln reconstruction.
type DebugInlSite struct {
	CalleeSym string
	CallVal   ssa.ValueID
	Line      uint32
}

// DebugSubprogram holds DWARF subprogram metadata for one lir.Func.
type DebugSubprogram struct {
	Sym           string
	LinkageName   string
	IsDefined     bool
	UsesCoroFrame bool // True for coroutine entry/resume bodies ($coro, $resume, $rescoro)
	FrameSize     int64
	Line          uint32
	Vars          []DebugVar
	InlSites      []DebugInlSite
}

// DebugInfo holds target-aware DWARF compile-unit metadata attached to a CGU
// by internal/dwarfgen with zero dependence on LLVM or CGo.
type DebugInfo struct {
	Producer     string
	UnitName     string
	Triple       string
	GOOS         string
	GOARCH       string
	AddrSize     int64
	DWARFVersion uint8 // Default 5
	SplitDWARF   bool
	UseDWARFEH   bool
	Subprograms  []DebugSubprogram
}

func (c *CGU) verifyDebug(funcBySym map[string]*Func) error {
	d := c.Debug
	if d == nil {
		return nil
	}
	if d.AddrSize != c.AddrSize {
		return fmt.Errorf("lir: debug info AddrSize %d != CGU AddrSize %d", d.AddrSize, c.AddrSize)
	}
	if d.DWARFVersion < 2 || d.DWARFVersion > 5 {
		return fmt.Errorf("lir: debug info invalid DWARFVersion %d (expected 2..5)", d.DWARFVersion)
	}
	seen := make(map[string]bool, len(d.Subprograms))
	for i := range d.Subprograms {
		sp := &d.Subprograms[i]
		if sp.Sym == "" {
			return fmt.Errorf("lir: debug subprogram[%d] has empty symbol", i)
		}
		if seen[sp.Sym] {
			return fmt.Errorf("lir: duplicate debug subprogram %q", sp.Sym)
		}
		seen[sp.Sym] = true
		fn, ok := funcBySym[sp.Sym]
		if !ok {
			return fmt.Errorf("lir: debug subprogram %q references unknown function", sp.Sym)
		}
		if fnHasBody := fn.NumBlocks() > 0; sp.IsDefined != fnHasBody {
			return fmt.Errorf("lir: debug subprogram %q IsDefined=%v disagrees with function body presence=%v", sp.Sym, sp.IsDefined, fnHasBody)
		}
		if sp.FrameSize < 0 {
			return fmt.Errorf("lir: debug subprogram %q has negative FrameSize %d", sp.Sym, sp.FrameSize)
		}
		for vi, dv := range sp.Vars {
			if dv.Name == "" {
				return fmt.Errorf("lir: debug subprogram %q var[%d] has empty name", sp.Sym, vi)
			}
			if !c.ValidTypeID(dv.TypeID) {
				return fmt.Errorf("lir: debug subprogram %q var %q references invalid TypeID %d", sp.Sym, dv.Name, dv.TypeID)
			}
			switch dv.LocKind {
			case DebugLocValue:
				if fn.NumBlocks() == 0 || dv.ValueID == ssa.NoValue || uint64(dv.ValueID) >= uint64(fn.NumValues()) {
					return fmt.Errorf("lir: debug subprogram %q var %q references invalid ValueID %s", sp.Sym, dv.Name, dv.ValueID)
				}
			case DebugLocStack:
				if dv.Offset < 0 || dv.Offset >= sp.FrameSize {
					return fmt.Errorf("lir: debug subprogram %q stack var %q offset %d out of frame bounds [0, %d)", sp.Sym, dv.Name, dv.Offset, sp.FrameSize)
				}
			case DebugLocCoroFrame:
				if dv.Offset < 0 {
					return fmt.Errorf("lir: debug subprogram %q coro var %q has negative DW_OP_plus_uconst offset %d", sp.Sym, dv.Name, dv.Offset)
				}
			default:
				return fmt.Errorf("lir: debug subprogram %q var %q has unknown LocKind %d", sp.Sym, dv.Name, dv.LocKind)
			}
		}
		for ii, inl := range sp.InlSites {
			if inl.CalleeSym == "" {
				return fmt.Errorf("lir: debug subprogram %q inlSite[%d] has empty CalleeSym", sp.Sym, ii)
			}
			if inl.CallVal != ssa.NoValue && (fn.NumBlocks() == 0 || uint64(inl.CallVal) >= uint64(fn.NumValues())) {
				return fmt.Errorf("lir: debug subprogram %q inlSite[%d] references invalid CallVal %s", sp.Sym, ii, inl.CallVal)
			}
		}
	}
	return nil
}
