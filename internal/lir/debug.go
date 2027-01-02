package lir

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// SrcLoc is a cache-serializable source location referencing CGU.SrcFiles /
// DebugInfo.Files (1-based FileIdx; 0 means unknown/synthetic). Line and Col
// are 1-based (0 means unknown or compiler-generated glue).
type SrcLoc struct {
	FileIdx uint32
	Line    uint32
	Col     uint32
}

// IsValid reports whether l carries both a file reference and a non-zero line.
func (l SrcLoc) IsValid() bool { return l.FileIdx != 0 && l.Line != 0 }

// DebugTypeID is a 1-based index into CGU.DebugTypes / DebugInfo.Types (0 = unset).
type DebugTypeID uint32

// DebugTypeKind classifies logical DWARF type descriptions lowered from GoIR.
type DebugTypeKind uint8

const (
	DebugTypeInvalid DebugTypeKind = iota
	DebugTypeBasic
	DebugTypePointer
	DebugTypeArray
	DebugTypeStruct
	DebugTypeTypedef
)

// DebugEncoding mirrors standard DWARF DW_ATE_* basic type encodings.
type DebugEncoding uint8

const (
	DWATENone DebugEncoding = iota
	DWATEAddress
	DWATEBoolean
	DWATEComplexFloat
	DWATEFloat
	DWATESigned
	DWATEUnsigned
)

// DebugField describes one field of a DebugTypeStruct.
type DebugField struct {
	Name        string
	Type        DebugTypeID
	OffsetBytes int64
}

// DebugType describes one logical Go/C type for DWARF emission without coupling
// Stage 7 backends to internal/goir.
type DebugType struct {
	Kind       DebugTypeKind
	Name       string
	SizeBytes  int64
	AlignBytes int64
	Encoding   DebugEncoding // Valid for DebugTypeBasic
	Elem       DebugTypeID   // Element/pointee/underlying type (0 allowed for void*)
	Count      int64         // Element count for DebugTypeArray
	Fields     []DebugField  // Member fields for DebugTypeStruct
}

// DebugLocKind classifies how a DWARF variable location expression is encoded
// by Stage 7 backends.
type DebugLocKind uint8

const (
	DebugLocValue     DebugLocKind = iota // Direct SSA ValueID (param or promoted local)
	DebugLocAddr                          // SSA ValueID holding variable storage address (PhysPtr)
	DebugLocCoroFrame                     // Coroutine frame offset (DW_OP_plus_uconst)
)

// DebugLexicalScope records one nested lexical block inside a DebugSubprogram
// for DWARF DW_TAG_lexical_block scoping (Parent == 0 => enclosing subprogram).
type DebugLexicalScope struct {
	Parent int32  // 0 = subprogram body; >0 = 1-based index into Scopes
	Loc    SrcLoc // Opening source location of this lexical block
}

// DebugVarUpdate records a promoted variable reassignment or Phi merge point
// so Stage 7 can update -O0 stack homes or emit -O2 llvm.dbg.value.
type DebugVarUpdate struct {
	ValueID    ssa.ValueID
	AnchorID   ssa.ValueID // Valid when !AtBlockEnd (ssa.NoValue when AtBlockEnd)
	AnchorBlk  ssa.BlockID // Valid when AtBlockEnd (emit right before AnchorBlk terminator)
	Before     bool
	AtBlockEnd bool
	Loc        SrcLoc
	Scope      int32 // 0 = subprogram body; >0 = 1-based index into Scopes
}

// DebugVar describes one parameter, local variable, or coroutine-frame slot
// attached to a DebugSubprogram.
type DebugVar struct {
	Name      string
	TypeID    TypeID      // Physical LIR TypeID
	DebugType DebugTypeID // Optional logical DWARF type (0 => fallback from TypeID)
	ArgIdx    int32       // 0 = local variable, 1-based logical user parameter index
	Loc       SrcLoc      // Optional declaration source location
	Scope     int32       // 0 = subprogram body; >0 = 1-based index into Scopes
	LocKind   DebugLocKind
	ValueID   ssa.ValueID // Valid for DebugLocValue (NoValue allowed for dead param) and DebugLocAddr
	Offset    int64       // Byte offset for DebugLocCoroFrame (DW_OP_plus_uconst)
	Updates   []DebugVarUpdate
}

// DebugInlSite records one inlined call site inside a DebugSubprogram for
// DWARF DW_TAG_inlined_subroutine and inlinedAt chains.
type DebugInlSite struct {
	CalleeSym string
	CalleeLoc SrcLoc      // Declaration location of the inlined callee
	CallLoc   SrcLoc      // Call-site location in caller (or parent inlined frame)
	Parent    int32       // -1 for direct call in enclosing func, else 0-based index into InlSites
	CallVal   ssa.ValueID // Optional call instruction ValueID if present
	Line      uint32      // Convenience 1-based call-site line (mirrors CallLoc.Line)
	CallScope int32       // 0 = subprogram body (or non-root); >0 = 1-based lexical scope when Parent < 0
}

// DebugSubprogram holds DWARF subprogram metadata for one lir.Func.
type DebugSubprogram struct {
	Sym           string
	Name          string // Human-readable source name (defaults to Sym when empty)
	LinkageName   string
	IsDefined     bool
	IsArtificial  bool // True for compiler-generated glue/trampolines/inline hooks
	UsesCoroFrame bool // True for coroutine entry/resume bodies ($coro, $resume, $rescoro)
	Loc           SrcLoc
	Line          uint32      // Convenience mirror of Loc.Line
	RetDebugType  DebugTypeID // Optional logical return DWARF type (0 => void / fallback)
	Vars          []DebugVar
	InlSites      []DebugInlSite
	Scopes        []DebugLexicalScope
}

// FuncVarMeta carries logical Go parameter/local identity attached to a lir.Func
// during Stage 6 lowering before dwarfgen finalizes CGU.Debug.
// Field layout matches DebugVar identically for zero-copy codec encoding.
type FuncVarMeta struct {
	Name      string
	TypeID    TypeID
	DebugType DebugTypeID
	ArgIdx    int32 // 1-based logical user source parameter index (0 for locals)
	Loc       SrcLoc
	Scope     int32 // 0 = subprogram body; >0 = 1-based index into Scopes
	LocKind   DebugLocKind
	ValueID   ssa.ValueID
	Offset    int64
	Updates   []DebugVarUpdate
}

// FuncDebugMeta carries logical function debug metadata attached to a lir.Func
// during Stage 6 lowering so dwarfgen never guesses file/line or arg numbers.
type FuncDebugMeta struct {
	Name         string
	Loc          SrcLoc
	IsGlue       bool
	RetDebugType DebugTypeID
	Vars         []FuncVarMeta
	InlSites     []DebugInlSite
	Scopes       []DebugLexicalScope
}

// Clone returns a deep copy of m (or nil if m is nil).
func (m *FuncDebugMeta) Clone() *FuncDebugMeta {
	if m == nil {
		return nil
	}
	cp := *m
	if len(m.Vars) > 0 {
		cp.Vars = make([]FuncVarMeta, len(m.Vars))
		for i, vm := range m.Vars {
			vm.Updates = slices.Clone(vm.Updates)
			cp.Vars[i] = vm
		}
	}
	cp.InlSites = slices.Clone(m.InlSites)
	cp.Scopes = slices.Clone(m.Scopes)
	return &cp
}

// DebugGlobal describes one package-level variable attached to DebugInfo.
type DebugGlobal struct {
	Sym       string
	Name      string
	TypeID    TypeID
	DebugType DebugTypeID
	Loc       SrcLoc
	IsLocal   bool
}

// DebugInfo holds target-aware DWARF compile-unit metadata attached to a CGU
// by internal/lower/dwarfgen with zero dependence on LLVM, CGo, or token.FileSet.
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
	Files        []string      // 1-based FileIdx table (index i => FileIdx i+1)
	Types        []DebugType   // 1-based DebugTypeID table (index i => DebugTypeID i+1)
	Globals      []DebugGlobal // Defined package-level variables with DWARF descriptors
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
	maxFile := uint32(len(d.Files))
	maxType := DebugTypeID(len(d.Types))
	for i := range d.Types {
		dt := &d.Types[i]
		if dt.Kind == DebugTypeInvalid || dt.Kind > DebugTypeTypedef {
			return fmt.Errorf("lir: debug type[%d] has invalid Kind %d", i+1, dt.Kind)
		}
		if dt.SizeBytes < 0 || dt.AlignBytes < 0 {
			return fmt.Errorf("lir: debug type[%d] %q has negative size/align (%d, %d)", i+1, dt.Name, dt.SizeBytes, dt.AlignBytes)
		}
		if dt.Elem > maxType {
			return fmt.Errorf("lir: debug type[%d] %q Elem %d out of range [0,%d]", i+1, dt.Name, dt.Elem, maxType)
		}
		for fi, fld := range dt.Fields {
			if fld.Type > maxType {
				return fmt.Errorf("lir: debug type[%d] %q field[%d] %q Type %d out of range [0,%d]", i+1, dt.Name, fi, fld.Name, fld.Type, maxType)
			}
			if fld.OffsetBytes < 0 {
				return fmt.Errorf("lir: debug type[%d] %q field[%d] %q has negative offset %d", i+1, dt.Name, fi, fld.Name, fld.OffsetBytes)
			}
		}
	}
	if len(d.Globals) > 0 {
		defGlobals := make(map[string]bool, len(c.Globals))
		for i := range c.Globals {
			g := &c.Globals[i]
			if !g.ExternDecl && g.Linkage != LinkExternWeak {
				defGlobals[g.Sym] = true
			}
		}
		seenG := make(map[string]bool, len(d.Globals))
		for i := range d.Globals {
			dg := &d.Globals[i]
			if dg.Sym == "" || dg.Name == "" {
				return fmt.Errorf("lir: debug global[%d] has empty sym or name", i)
			}
			if seenG[dg.Sym] {
				return fmt.Errorf("lir: duplicate debug global %q", dg.Sym)
			}
			seenG[dg.Sym] = true
			if !defGlobals[dg.Sym] {
				return fmt.Errorf("lir: debug global %q does not match a defined global", dg.Sym)
			}
			if !c.ValidTypeID(dg.TypeID) {
				return fmt.Errorf("lir: debug global %q references invalid TypeID %d", dg.Sym, dg.TypeID)
			}
			if dg.DebugType > maxType {
				return fmt.Errorf("lir: debug global %q DebugType %d out of range [0,%d]", dg.Sym, dg.DebugType, maxType)
			}
			if dg.Loc.FileIdx > maxFile {
				return fmt.Errorf("lir: debug global %q Loc.FileIdx %d out of range [0,%d]", dg.Sym, dg.Loc.FileIdx, maxFile)
			}
		}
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
		if sp.Loc.FileIdx > maxFile {
			return fmt.Errorf("lir: debug subprogram %q Loc.FileIdx %d out of range [0,%d]", sp.Sym, sp.Loc.FileIdx, maxFile)
		}
		if sp.RetDebugType > maxType {
			return fmt.Errorf("lir: debug subprogram %q RetDebugType %d out of range [0,%d]", sp.Sym, sp.RetDebugType, maxType)
		}
		for si, sc := range sp.Scopes {
			if sc.Loc.FileIdx > maxFile {
				return fmt.Errorf("lir: debug subprogram %q scope[%d] Loc.FileIdx %d out of range [0,%d]", sp.Sym, si+1, sc.Loc.FileIdx, maxFile)
			}
			if sc.Parent < 0 || int(sc.Parent) > len(sp.Scopes) || int(sc.Parent) == si+1 {
				return fmt.Errorf("lir: debug subprogram %q scope[%d] Parent %d out of range", sp.Sym, si+1, sc.Parent)
			}
		}
		for vi, dv := range sp.Vars {
			if dv.Name == "" {
				return fmt.Errorf("lir: debug subprogram %q var[%d] has empty name", sp.Sym, vi)
			}
			if !c.ValidTypeID(dv.TypeID) {
				return fmt.Errorf("lir: debug subprogram %q var %q references invalid TypeID %d", sp.Sym, dv.Name, dv.TypeID)
			}
			if dv.DebugType > maxType {
				return fmt.Errorf("lir: debug subprogram %q var %q DebugType %d out of range [0,%d]", sp.Sym, dv.Name, dv.DebugType, maxType)
			}
			if dv.Loc.FileIdx > maxFile {
				return fmt.Errorf("lir: debug subprogram %q var %q Loc.FileIdx %d out of range [0,%d]", sp.Sym, dv.Name, dv.Loc.FileIdx, maxFile)
			}
			if dv.Scope < 0 || int(dv.Scope) > len(sp.Scopes) {
				return fmt.Errorf("lir: debug subprogram %q var %q Scope %d out of range [0,%d]", sp.Sym, dv.Name, dv.Scope, len(sp.Scopes))
			}
			if dv.ArgIdx < 0 {
				return fmt.Errorf("lir: debug subprogram %q var %q has negative ArgIdx %d", sp.Sym, dv.Name, dv.ArgIdx)
			}
			for ui, u := range dv.Updates {
				if fn.NumBlocks() == 0 {
					return fmt.Errorf("lir: debug subprogram %q var %q update[%d] attached to declaration", sp.Sym, dv.Name, ui)
				}
				if u.ValueID == ssa.NoValue || uint64(u.ValueID) >= uint64(fn.NumValues()) {
					return fmt.Errorf("lir: debug subprogram %q var %q update[%d] invalid ValueID %s", sp.Sym, dv.Name, ui, u.ValueID)
				}
				if u.AtBlockEnd {
					if u.AnchorID != ssa.NoValue || uint64(u.AnchorBlk) >= uint64(fn.NumBlocks()) {
						return fmt.Errorf("lir: debug subprogram %q var %q update[%d] invalid block-end anchor (%s,%s)", sp.Sym, dv.Name, ui, u.AnchorID, u.AnchorBlk)
					}
				} else if u.AnchorID == ssa.NoValue || uint64(u.AnchorID) >= uint64(fn.NumValues()) {
					return fmt.Errorf("lir: debug subprogram %q var %q update[%d] invalid AnchorID %s", sp.Sym, dv.Name, ui, u.AnchorID)
				}
				if u.Loc.FileIdx > maxFile {
					return fmt.Errorf("lir: debug subprogram %q var %q update[%d] Loc.FileIdx %d out of range [0,%d]", sp.Sym, dv.Name, ui, u.Loc.FileIdx, maxFile)
				}
				if u.Scope < 0 || int(u.Scope) > len(sp.Scopes) {
					return fmt.Errorf("lir: debug subprogram %q var %q update[%d] Scope %d out of range [0,%d]", sp.Sym, dv.Name, ui, u.Scope, len(sp.Scopes))
				}
			}
			switch dv.LocKind {
			case DebugLocValue:
				if fn.NumBlocks() == 0 {
					return fmt.Errorf("lir: debug subprogram %q var %q attached to declaration", sp.Sym, dv.Name)
				}
				if dv.ValueID == ssa.NoValue {
					if dv.ArgIdx == 0 {
						return fmt.Errorf("lir: debug subprogram %q local var %q has NoValue", sp.Sym, dv.Name)
					}
				} else if uint64(dv.ValueID) >= uint64(fn.NumValues()) {
					return fmt.Errorf("lir: debug subprogram %q var %q references invalid ValueID %s", sp.Sym, dv.Name, dv.ValueID)
				}
			case DebugLocAddr:
				if fn.NumBlocks() == 0 || dv.ValueID == ssa.NoValue || uint64(dv.ValueID) >= uint64(fn.NumValues()) {
					return fmt.Errorf("lir: debug subprogram %q addr var %q references invalid ValueID %s", sp.Sym, dv.Name, dv.ValueID)
				}
				if fn.Value(dv.ValueID).Type().Kind() != PhysPtr {
					return fmt.Errorf("lir: debug subprogram %q addr var %q ValueID %s has kind %s, want PhysPtr",
						sp.Sym, dv.Name, dv.ValueID, fn.Value(dv.ValueID).Type().Kind())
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
			if inl.CalleeLoc.FileIdx > maxFile {
				return fmt.Errorf("lir: debug subprogram %q inlSite[%d] CalleeLoc.FileIdx %d out of range [0,%d]", sp.Sym, ii, inl.CalleeLoc.FileIdx, maxFile)
			}
			if inl.CallLoc.FileIdx > maxFile {
				return fmt.Errorf("lir: debug subprogram %q inlSite[%d] CallLoc.FileIdx %d out of range [0,%d]", sp.Sym, ii, inl.CallLoc.FileIdx, maxFile)
			}
			if inl.Parent < -1 || inl.Parent >= int32(len(sp.InlSites)) || inl.Parent == int32(ii) {
				return fmt.Errorf("lir: debug subprogram %q inlSite[%d] Parent %d out of range", sp.Sym, ii, inl.Parent)
			}
			if inl.CallVal != ssa.NoValue && (fn.NumBlocks() == 0 || uint64(inl.CallVal) >= uint64(fn.NumValues())) {
				return fmt.Errorf("lir: debug subprogram %q inlSite[%d] references invalid CallVal %s", sp.Sym, ii, inl.CallVal)
			}
			if inl.CallScope < 0 || int(inl.CallScope) > len(sp.Scopes) {
				return fmt.Errorf("lir: debug subprogram %q inlSite[%d] CallScope %d out of range [0,%d]", sp.Sym, ii, inl.CallScope, len(sp.Scopes))
			}
			if inl.Parent >= 0 && inl.CallScope != 0 {
				return fmt.Errorf("lir: debug subprogram %q non-root inlSite[%d] has non-zero CallScope %d", sp.Sym, ii, inl.CallScope)
			}
		}
		for bi := range fn.NumBlocks() {
			blk := fn.Block(ssa.BlockID(bi))
			if blk.TermLoc().FileIdx > maxFile {
				return fmt.Errorf("lir: debug subprogram %q block b%d TermLoc.FileIdx %d out of range [0,%d]", sp.Sym, bi, blk.TermLoc().FileIdx, maxFile)
			}
			if s := blk.TermInlSite(); s < 0 || int(s) > len(sp.InlSites) {
				return fmt.Errorf("lir: debug subprogram %q block b%d TermInlSite %d out of range [0,%d]", sp.Sym, bi, s, len(sp.InlSites))
			}
			if sc := blk.TermScope(); sc < 0 || int(sc) > len(sp.Scopes) {
				return fmt.Errorf("lir: debug subprogram %q block b%d TermScope %d out of range [0,%d]", sp.Sym, bi, sc, len(sp.Scopes))
			}
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Loc.FileIdx > maxFile {
					return fmt.Errorf("lir: debug subprogram %q value %s Loc.FileIdx %d out of range [0,%d]", sp.Sym, v.ID, v.Loc.FileIdx, maxFile)
				}
				if s := v.InlSite; s < 0 || int(s) > len(sp.InlSites) {
					return fmt.Errorf("lir: debug subprogram %q value %s InlSite %d out of range [0,%d]", sp.Sym, v.ID, s, len(sp.InlSites))
				}
				if sc := v.Scope; sc < 0 || int(sc) > len(sp.Scopes) {
					return fmt.Errorf("lir: debug subprogram %q value %s Scope %d out of range [0,%d]", sp.Sym, v.ID, sc, len(sp.Scopes))
				}
			}
		}
	}
	return nil
}
