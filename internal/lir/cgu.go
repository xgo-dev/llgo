package lir

import (
	"math"
	stdpath "path"
	"slices"
	"strings"
	"sync/atomic"
)

type Reloc struct {
	Offset int64
	Sym    string
	Addend int64
	Kind   uint8 // 1=AbsPtr, 2=Rel32
}

type TLSModel uint8

const (
	TLSNone TLSModel = iota
	TLSGeneralDynamic
	TLSLocalExec
	TLSInitialExec
)

type Global struct {
	Sym         string
	TypeID      TypeID
	Linkage     Linkage
	Vis         Visibility
	TLSModel    TLSModel // Non-zero for //llgointernal:tls globals
	ExternDecl  bool     // External global declaration without initializer (e.g. external thread_local global)
	Const       bool
	UnnamedAddr bool // Emit LLVM unnamed_addr (address identity insignificant; enables ICF/DCE)
	Align       int32
	Section     string
	Data        []byte  // Raw static initializer bytes (nil => zeroinit)
	Relocs      []Reloc // Static pointer/offset relocations inside Data
}

func (g *Global) IsTLS() bool { return g.TLSModel != TLSNone }

// CGU is a deterministic, cache-keyed Codegen Unit handed directly to backends.
// Ownership contract: constructed by a single owner (internal/lower or
// MaterializeShard), validated and sealed with VerifyAndFreeze() before handoff
// (which populates Hash and seals the CGU so subsequent mutating methods panic
// via requireMutable). Downstream consumers validate via VerifyForRead() (O(1)
// structural check on frozen CGUs) and treat the CGU as strictly read-only.
type CGU struct {
	ID           string
	AddrSize     int64 // Target physical address/pointer width in bytes (4 for ILP32/Wasm32, 8 for LP64/Wasm64)
	LLVMI64Align int64 // Optional LLVM DataLayout ABI alignment for i64/f64 (0 => use PhysType.Align)
	Hash         [32]byte
	types        []physTypeRecord
	Globals      []Global
	Funcs        []*Func
	SrcFiles     []string // 1-based interned source file paths (index i => FileIdx i+1)
	srcFileIndex map[string]uint32
	DebugTypes   []DebugType   // 1-based logical DWARF type descriptions (index i => DebugTypeID i+1)
	DebugGlobals []DebugGlobal // Package-level variable DWARF descriptors finalized by dwarfgen
	Debug        *DebugInfo    // Optional target-aware DWARF metadata attached by internal/lower/dwarfgen

	frozen                atomic.Bool
	frozenID              string
	frozenAddrSize        int64
	frozenLLVMI64Align    int64
	frozenHash            [32]byte
	frozenNumTypes        int
	frozenNumGlobals      int
	frozenNumFuncs        int
	frozenNumSrcFiles     int
	frozenNumDebugTypes   int
	frozenNumDebugGlobals int
	frozenDebug           *DebugInfo
}

// NewCGU allocates an empty CGU for a target with physical address width
// addrSize (2 for 16-bit AVR, 4 for ILP32 / Wasm Memory32, 8 for LP64 / Wasm Memory64).
func NewCGU(id string, addrSize int64) *CGU {
	if addrSize != 2 && addrSize != 4 && addrSize != 8 {
		panic("lir: unsupported physical address size (expected 2, 4, or 8)")
	}
	return &CGU{ID: id, AddrSize: addrSize}
}

// LLVMWideAlign returns the LLVM ABI alignment that overrides the recorded
// LIR alignment of i64/f64 scalars on this CGU's target, or 0 when LLVM's
// natural alignment matches the recorded LIR alignment.
func (c *CGU) LLVMWideAlign() int64 {
	if c == nil {
		return 0
	}
	return c.LLVMI64Align
}

// SetLLVMWideAlign records the LLVM ABI alignment for i64/f64 scalars when it
// is wider than their Go/LIR alignment. It must be called before types are
// interned or emitted; a zero value selects the default rule.
func (c *CGU) SetLLVMWideAlign(align int64) {
	c.requireMutable()
	if align < 0 {
		panic("lir: negative LLVM wide alignment")
	}
	if align > 1 && align&(align-1) != 0 {
		panic("lir: LLVM wide alignment must be a power of two")
	}
	c.LLVMI64Align = align
}

func (c *CGU) NumTypes() int              { return len(c.types) }
func (c *CGU) ValidTypeID(id TypeID) bool { return c != nil && uint64(id) < uint64(len(c.types)) }

func (c *CGU) AddType(kind PhysKind, size, align int64) TypeID {
	c.requireMutable()
	id := TypeID(len(c.types))
	c.types = append(c.types, physTypeRecord{
		id:    id,
		kind:  kind,
		size:  size,
		align: align,
	})
	return id
}

func makeArrayTypeRecord(id TypeID, elem TypeID, et *physTypeRecord, n int64) physTypeRecord {
	var size int64
	if n > 0 && et.size > 0 {
		if n > math.MaxInt64/et.size {
			size = -1 // Sentinel caught with a clear overflow error by CGU.Verify / VerifyAggregateLimit.
		} else {
			size = et.size * n
		}
	}
	return physTypeRecord{
		id:       id,
		kind:     PhysArray,
		size:     size,
		align:    et.align,
		elemID:   elem,
		arrayLen: n,
	}
}

func (c *CGU) AddArrayType(elem TypeID, n int64) TypeID {
	c.requireMutable()
	if !c.ValidTypeID(elem) || c.types[elem].kind == PhysVoid || n < 0 {
		panic("lir: AddArrayType invalid elem or negative length")
	}
	id := TypeID(len(c.types))
	c.types = append(c.types, makeArrayTypeRecord(id, elem, &c.types[elem], n))
	return id
}

func makeVecTypeRecord(id TypeID, elem TypeID, et *physTypeRecord, n int64) physTypeRecord {
	var size int64
	if et.size > 0 {
		if n > math.MaxInt64/et.size {
			size = -1
		} else {
			size = et.size * n
		}
	}
	align := et.align
	if size > align && size&(size-1) == 0 {
		align = size
	}
	return physTypeRecord{
		id:       id,
		kind:     PhysVec,
		size:     size,
		align:    align,
		elemID:   elem,
		arrayLen: n,
	}
}

func (c *CGU) AddVecType(elem TypeID, n int64) TypeID {
	c.requireMutable()
	if !c.ValidTypeID(elem) || c.types[elem].kind < PhysI1 || c.types[elem].kind > PhysPtr || n <= 0 {
		panic("lir: AddVecType invalid scalar elem or non-positive lane count")
	}
	id := TypeID(len(c.types))
	c.types = append(c.types, makeVecTypeRecord(id, elem, &c.types[elem], n))
	return id
}

func (c *CGU) AddStructType(size, align int64, packed bool, fields ...TypeID) TypeID {
	return c.AddStructTypeWithPadding(size, align, packed, fields, nil)
}

func makeStructTypeRecord(id TypeID, size, align int64, packed bool, fields []TypeID, padFields []bool) physTypeRecord {
	cp := make([]TypeID, len(fields))
	copy(cp, fields)
	var padCopy []bool
	for _, isPad := range padFields {
		if isPad {
			padCopy = make([]bool, len(padFields))
			copy(padCopy, padFields)
			break
		}
	}
	return physTypeRecord{
		id:        id,
		kind:      PhysStruct,
		size:      size,
		align:     align,
		packed:    packed,
		fields:    cp,
		padFields: padCopy,
	}
}

// AddStructTypeWithPadding registers a PhysStruct type whose padFields slice
// (optional; nil or len == len(fields)) distinguishes artificial alignment
// padding fields inserted during layout lowering from real user fields such as
// `[N]byte`.
func (c *CGU) AddStructTypeWithPadding(size, align int64, packed bool, fields []TypeID, padFields []bool) TypeID {
	c.requireMutable()
	if len(padFields) != 0 && len(padFields) != len(fields) {
		panic("lir: AddStructTypeWithPadding padFields length mismatch")
	}
	for _, fid := range fields {
		if !c.ValidTypeID(fid) || c.types[fid].kind == PhysVoid {
			panic("lir: AddStructType invalid field TypeID")
		}
	}
	id := TypeID(len(c.types))
	c.types = append(c.types, makeStructTypeRecord(id, size, align, packed, fields, padFields))
	return id
}

func (c *CGU) AddFunc(spec FuncSpec) *Func {
	c.requireMutable()
	f := &Func{Spec: spec, cgu: c}
	c.Funcs = append(c.Funcs, f)
	return f
}

// NewDetachedFunc allocates a Func bound to c without appending to c.Funcs.
// Callers may populate detached funcs concurrently and assign them into
// pre-allocated c.Funcs slots in deterministic order.
func (c *CGU) NewDetachedFunc(spec FuncSpec) *Func {
	c.requireMutable()
	return &Func{Spec: spec, cgu: c}
}

// ReplaceFunc replaces c.Funcs[idx] with fn on a mutable CGU.
func (c *CGU) ReplaceFunc(idx int, fn *Func) {
	c.requireMutable()
	if idx < 0 || idx >= len(c.Funcs) {
		panic("lir: ReplaceFunc index out of range")
	}
	if fn == nil || fn.cgu != c {
		panic("lir: ReplaceFunc requires non-nil Func bound to this CGU")
	}
	c.Funcs[idx] = fn
}

// CloneMutable returns an unfrozen deep copy of c (including types, globals,
// functions, source files, and optional DWARF debug metadata) suitable for
// post-lowering LIR passes such as pure-Go Function Multi-Versioning.
func (c *CGU) CloneMutable() *CGU {
	dst := NewCGU(c.ID, c.AddrSize)
	dst.LLVMI64Align = c.LLVMI64Align
	tr := newTypeRemapper(c.types, &dst.types, false)
	for i := range c.types {
		tr.remap(TypeID(i))
	}
	if len(c.Globals) > 0 {
		dst.Globals = make([]Global, len(c.Globals))
		for i, g := range c.Globals {
			g.TypeID = tr.remap(g.TypeID)
			g.Data = slices.Clone(g.Data)
			g.Relocs = slices.Clone(g.Relocs)
			dst.Globals[i] = g
		}
	}
	if len(c.Funcs) > 0 {
		dst.Funcs = make([]*Func, 0, len(c.Funcs))
		for _, fn := range c.Funcs {
			spec := remapFuncSpec(fn.Spec, &tr)
			cloneFuncBody(dst, fn, spec, &tr)
		}
	}
	if len(c.SrcFiles) > 0 {
		dst.SrcFiles = slices.Clone(c.SrcFiles)
	}
	if len(c.DebugTypes) > 0 {
		dst.DebugTypes = make([]DebugType, len(c.DebugTypes))
		for i, dt := range c.DebugTypes {
			dt.Fields = slices.Clone(dt.Fields)
			dst.DebugTypes[i] = dt
		}
	}
	if len(c.DebugGlobals) > 0 {
		dst.DebugGlobals = slices.Clone(c.DebugGlobals)
		for i := range dst.DebugGlobals {
			dst.DebugGlobals[i].TypeID = tr.remap(dst.DebugGlobals[i].TypeID)
		}
	}
	if c.Debug != nil {
		d := *c.Debug
		d.Files = slices.Clone(c.Debug.Files)
		d.Types = make([]DebugType, len(c.Debug.Types))
		for i, dt := range c.Debug.Types {
			dt.Fields = slices.Clone(dt.Fields)
			d.Types[i] = dt
		}
		if len(c.Debug.Globals) > 0 {
			d.Globals = slices.Clone(c.Debug.Globals)
			for i := range d.Globals {
				d.Globals[i].TypeID = tr.remap(d.Globals[i].TypeID)
			}
		}
		d.Subprograms = make([]DebugSubprogram, len(c.Debug.Subprograms))
		for i, sp := range c.Debug.Subprograms {
			sp.Vars = slices.Clone(sp.Vars)
			for vi := range sp.Vars {
				sp.Vars[vi].TypeID = tr.remap(sp.Vars[vi].TypeID)
				sp.Vars[vi].Updates = slices.Clone(sp.Vars[vi].Updates)
			}
			sp.InlSites = slices.Clone(sp.InlSites)
			sp.Scopes = slices.Clone(sp.Scopes)
			d.Subprograms[i] = sp
		}
		dst.Debug = &d
	}
	return dst
}

func (c *CGU) Type(id TypeID) PhysType {
	if !c.ValidTypeID(id) {
		panic("lir: CGU.Type TypeID out of range")
	}
	return PhysType{cgu: c, id: id}
}

func (c *CGU) Func(sym string) *Func {
	for _, f := range c.Funcs {
		if f.Spec.Sym == sym {
			return f
		}
	}
	return nil
}

func internCleanSrcFile(files *[]string, index *map[string]uint32, path string) uint32 {
	if path == "" {
		return 0
	}
	clean := stdpath.Clean(strings.ReplaceAll(path, "\\", "/"))
	if *index == nil {
		m := make(map[string]uint32, len(*files)+8)
		for i, existing := range *files {
			if _, ok := m[existing]; !ok {
				m[existing] = uint32(i + 1)
			}
		}
		*index = m
	}
	if id, ok := (*index)[clean]; ok {
		return id
	}
	id := uint32(len(*files) + 1)
	*files = append(*files, clean)
	(*index)[clean] = id
	return id
}

// InternSrcFile deduplicates path into c.SrcFiles and returns its 1-based
// FileIdx (or 0 for an empty path).
func (c *CGU) InternSrcFile(path string) uint32 {
	c.requireMutable()
	return internCleanSrcFile(&c.SrcFiles, &c.srcFileIndex, path)
}

// SrcFile returns the interned source path for 1-based idx, or "".
func (c *CGU) SrcFile(idx uint32) string {
	if c == nil || idx == 0 || uint64(idx) > uint64(len(c.SrcFiles)) {
		return ""
	}
	return c.SrcFiles[idx-1]
}

// AddDebugType appends dt to c.DebugTypes and returns its 1-based DebugTypeID.
func (c *CGU) AddDebugType(dt DebugType) DebugTypeID {
	c.requireMutable()
	c.DebugTypes = append(c.DebugTypes, dt)
	return DebugTypeID(len(c.DebugTypes))
}

// SetDebugType updates an already-allocated DebugType slot (used to break
// cycles when lowering recursive struct types).
func (c *CGU) SetDebugType(id DebugTypeID, dt DebugType) {
	c.requireMutable()
	if id == 0 || uint64(id) > uint64(len(c.DebugTypes)) {
		panic("lir: CGU.SetDebugType DebugTypeID out of range")
	}
	c.DebugTypes[id-1] = dt
}
