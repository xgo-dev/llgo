package lir

import (
	"math"
	stdpath "path"
	"strings"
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

// CGU is a deterministic, cache-keyed Codegen Unit handed directly to Stage 7 backends.
// Ownership contract: constructed by a single owner (Stage 6 internal/lower or
// Stage 7 CGU sharder), validated with Verify() before handoff, and treated as
// strictly read-only after handoff (no mutation by downstream consumers).
type CGU struct {
	ID           string
	AddrSize     int64 // Target physical address/pointer width in bytes (4 for ILP32/Wasm32, 8 for LP64/Wasm64)
	Hash         [32]byte
	types        []physTypeRecord
	Globals      []Global
	Funcs        []*Func
	SrcFiles     []string // 1-based interned source file paths (index i => FileIdx i+1)
	srcFileIndex map[string]uint32
	DebugTypes   []DebugType // 1-based logical DWARF type descriptions (index i => DebugTypeID i+1)
	Debug        *DebugInfo  // Optional target-aware DWARF metadata attached by internal/lower/dwarfgen
}

// NewCGU allocates an empty CGU for a target with physical address width
// addrSize (4 for ILP32 / Wasm Memory32, 8 for LP64 / Wasm Memory64).
func NewCGU(id string, addrSize int64) *CGU {
	if addrSize != 4 && addrSize != 8 {
		panic("lir: unsupported physical address size (expected 4 or 8)")
	}
	return &CGU{ID: id, AddrSize: addrSize}
}

func (c *CGU) NumTypes() int              { return len(c.types) }
func (c *CGU) ValidTypeID(id TypeID) bool { return c != nil && uint64(id) < uint64(len(c.types)) }

func (c *CGU) AddType(kind PhysKind, size, align int64) TypeID {
	id := TypeID(len(c.types))
	c.types = append(c.types, physTypeRecord{
		id:    id,
		kind:  kind,
		size:  size,
		align: align,
	})
	return id
}

func (c *CGU) AddArrayType(elem TypeID, n int64) TypeID {
	if !c.ValidTypeID(elem) || c.types[elem].kind == PhysVoid || n < 0 {
		panic("lir: AddArrayType invalid elem or negative length")
	}
	et := &c.types[elem]
	var size int64
	if n > 0 && et.size > 0 {
		if n > math.MaxInt64/et.size {
			size = -1 // Sentinel caught with a clear overflow error by CGU.Verify / VerifyAggregateLimit.
		} else {
			size = et.size * n
		}
	}
	id := TypeID(len(c.types))
	c.types = append(c.types, physTypeRecord{
		id:       id,
		kind:     PhysArray,
		size:     size,
		align:    et.align,
		elemID:   elem,
		arrayLen: n,
	})
	return id
}

func (c *CGU) AddVecType(elem TypeID, n int64) TypeID {
	if !c.ValidTypeID(elem) || c.types[elem].kind < PhysI1 || c.types[elem].kind > PhysPtr || n <= 0 {
		panic("lir: AddVecType invalid scalar elem or non-positive lane count")
	}
	et := &c.types[elem]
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
	id := TypeID(len(c.types))
	c.types = append(c.types, physTypeRecord{
		id:       id,
		kind:     PhysVec,
		size:     size,
		align:    align,
		elemID:   elem,
		arrayLen: n,
	})
	return id
}

func (c *CGU) AddStructType(size, align int64, packed bool, fields ...TypeID) TypeID {
	return c.AddStructTypeWithPadding(size, align, packed, fields, nil)
}

// AddStructTypeWithPadding registers a PhysStruct type whose padFields slice
// (optional; nil or len == len(fields)) distinguishes artificial alignment
// padding fields inserted during layout lowering from real user fields such as
// `[N]byte`.
func (c *CGU) AddStructTypeWithPadding(size, align int64, packed bool, fields []TypeID, padFields []bool) TypeID {
	if len(padFields) != 0 && len(padFields) != len(fields) {
		panic("lir: AddStructTypeWithPadding padFields length mismatch")
	}
	for _, fid := range fields {
		if !c.ValidTypeID(fid) || c.types[fid].kind == PhysVoid {
			panic("lir: AddStructType invalid field TypeID")
		}
	}
	id := TypeID(len(c.types))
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
	c.types = append(c.types, physTypeRecord{
		id:        id,
		kind:      PhysStruct,
		size:      size,
		align:     align,
		packed:    packed,
		fields:    cp,
		padFields: padCopy,
	})
	return id
}

func (c *CGU) AddFunc(spec FuncSpec) *Func {
	f := &Func{Spec: spec, cgu: c}
	c.Funcs = append(c.Funcs, f)
	return f
}

// NewDetachedFunc allocates a Func bound to c without appending to c.Funcs.
// Callers may populate detached funcs concurrently and assign them into
// pre-allocated c.Funcs slots in deterministic order.
func (c *CGU) NewDetachedFunc(spec FuncSpec) *Func {
	return &Func{Spec: spec, cgu: c}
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

// InternSrcFile deduplicates path into c.SrcFiles and returns its 1-based
// FileIdx (or 0 for an empty path).
func (c *CGU) InternSrcFile(path string) uint32 {
	if path == "" {
		return 0
	}
	clean := stdpath.Clean(strings.ReplaceAll(path, "\\", "/"))
	if c.srcFileIndex == nil {
		c.srcFileIndex = make(map[string]uint32, len(c.SrcFiles)+8)
		for i, existing := range c.SrcFiles {
			if _, ok := c.srcFileIndex[existing]; !ok {
				c.srcFileIndex[existing] = uint32(i + 1)
			}
		}
	}
	if id, ok := c.srcFileIndex[clean]; ok {
		return id
	}
	id := uint32(len(c.SrcFiles) + 1)
	c.SrcFiles = append(c.SrcFiles, clean)
	c.srcFileIndex[clean] = id
	return id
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
	c.DebugTypes = append(c.DebugTypes, dt)
	return DebugTypeID(len(c.DebugTypes))
}

// SetDebugType updates an already-allocated DebugType slot (used to break
// cycles when lowering recursive struct types).
func (c *CGU) SetDebugType(id DebugTypeID, dt DebugType) {
	if id == 0 || uint64(id) > uint64(len(c.DebugTypes)) {
		panic("lir: CGU.SetDebugType DebugTypeID out of range")
	}
	c.DebugTypes[id-1] = dt
}
