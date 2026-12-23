package goir

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"maps"
	"slices"
)

// RuntimeInitFlags names optional runtime startup services.
type RuntimeInitFlags uint8

const (
	UsesAlloc RuntimeInitFlags = 1 << iota
	UsesConcurrency
	UsesArgs
	UsesPanic
	AllRuntimeInit = UsesAlloc | UsesConcurrency | UsesArgs | UsesPanic
)

// ReachUses is recorded on functions and init statements so the fixed point
// can combine capabilities from reachable code only.
type ReachUses struct {
	UsesReflect, UsesDynamicIfaceAssert bool
	RuntimeInit                         RuntimeInitFlags
}

// InitStmtSummary describes one initializer in canonical source order.
// Pure means that skipping it preserves observable effects if its outputs
// are unused. Defines and Refs use qualified symbol identities.
type InitStmtSummary struct {
	ReachUses
	Pure          bool
	Defines, Refs []string
}

// ReachSummary records local Stage 2 inputs, before any binary-specific
// pruning. A missing record requires conservative initialization and RTTI.
type ReachSummary struct {
	ReachUses
	Imports, AsmRefs []string
	// SymbolRefs holds outgoing references of static globals and method tables.
	SymbolRefs map[string][]string
	InitPure   bool
	InitStmts  []InitStmtSummary
}

func (r *ReachSummary) clone() *ReachSummary {
	if r == nil {
		return nil
	}
	out := *r
	out.Imports = slices.Clone(r.Imports)
	out.AsmRefs = slices.Clone(r.AsmRefs)
	out.SymbolRefs = maps.Clone(r.SymbolRefs)
	for sym, refs := range r.SymbolRefs {
		out.SymbolRefs[sym] = slices.Clone(refs)
	}
	out.InitStmts = slices.Clone(r.InitStmts)
	for i, stmt := range r.InitStmts {
		out.InitStmts[i].Defines = slices.Clone(stmt.Defines)
		out.InitStmts[i].Refs = slices.Clone(stmt.Refs)
	}
	return &out
}

// Digest identifies the metadata read by IPA. Store it in the L2 index
// beside the encoded summary so looking up a plan never decodes GoIR.
// The zero digest denotes a missing summary. Hash identifies the enclosing
// artifact and is excluded. Initializer order is significant. References
// and interface implementations are sets.
func (s *RawSummary) Digest() [32]byte {
	if s == nil {
		return [32]byte{}
	}
	raw := cloneRawSummary(s)
	raw.Hash = [32]byte{}
	order := func(names []string) []string {
		if len(names) == 0 {
			return nil
		}
		slices.Sort(names)
		return slices.Compact(names)
	}
	for i := range raw.Funcs {
		f := &raw.Funcs[i]
		f.DirectCalls = order(f.DirectCalls)
		f.IfaceCallSlots = order(f.IfaceCallSlots)
		f.DataRefs = order(f.DataRefs)
		if !f.InlineCandidate {
			f.InlineBodyHash = [32]byte{}
		}
	}
	slices.SortFunc(raw.Funcs, func(a, b FuncSummary) int { return cmp.Compare(a.Sym, b.Sym) })
	slices.SortFunc(raw.BoxedImpls, func(a, b IfaceImpl) int {
		return cmp.Or(cmp.Compare(a.SlotKey, b.SlotKey), cmp.Compare(a.ConcreteMethod, b.ConcreteMethod))
	})
	raw.BoxedImpls = slices.Compact(raw.BoxedImpls)
	if len(raw.BoxedImpls) == 0 {
		raw.BoxedImpls = nil
	}
	if r := raw.Reach; r != nil {
		r.Imports, r.AsmRefs = order(r.Imports), order(r.AsmRefs)
		if len(r.SymbolRefs) == 0 {
			r.SymbolRefs = nil
		}
		for sym, refs := range r.SymbolRefs {
			r.SymbolRefs[sym] = order(refs)
		}
		if len(r.InitStmts) == 0 {
			r.InitStmts = nil
		}
		for i := range r.InitStmts {
			r.InitStmts[i].Defines = order(r.InitStmts[i].Defines)
			r.InitStmts[i].Refs = order(r.InitStmts[i].Refs)
		}
	}
	// Fields are scalars, UTF-8 symbol names and slices of such records.
	encoded, err := json.Marshal(raw)
	if err != nil {
		panic(err)
	}
	return sha256.Sum256(encoded)
}

// FuncBodyHash returns a deterministic semantic SHA-256 digest of f's canonical
// GoIR identity, policy (including PolicyNoInline, PolicyUintptrEscapes, and
// PolicySkipCrossInl), target features, signature, and SSA body. It is shared
// by L2 RawSummary.InlineBodyHash, Stage 3 ProgramFacts.ComputeSliceHash, and
// Stage 4 cross-package inline verification, and is intentionally independent
// of human-readable Func.String() debug formatting.
func FuncBodyHash(f Func) [32]byte {
	if !f.Valid() {
		return [32]byte{}
	}
	h := sha256.New()
	h.Write([]byte("llgo-goir-func-body-v1\x00"))
	writeU8 := func(v uint8) { h.Write([]byte{v}) }
	writeBool := func(b bool) {
		if b {
			writeU8(1)
		} else {
			writeU8(0)
		}
	}
	writeU32 := func(v uint32) {
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], v)
		h.Write(buf[:])
	}
	writeU64 := func(v uint64) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		h.Write([]byte(s))
	}

	pkg := f.rec.pkg
	seenTypes := make(map[TypeID]uint32)
	var nextTypeOrd uint32
	var writeType func(id TypeID)
	writeType = func(id TypeID) {
		if pkg == nil || !pkg.validTypeID(id) {
			writeU8(0)
			return
		}
		if ord, ok := seenTypes[id]; ok {
			writeU8(2) // Backreference for recursive types
			writeU32(ord)
			return
		}
		nextTypeOrd++
		seenTypes[id] = nextTypeOrd
		writeU8(1)
		r := &pkg.types[id]
		writeU8(uint8(r.kind))
		writeStr(r.name)
		writeU64(uint64(r.size))
		writeU64(uint64(r.align))
		writeBool(r.hostLayout)
		writeBool(r.incomplete)
		writeU8(uint8(r.callConv))
		writeBool(r.variadic)
		writeBool(r.hasPtrs)
		writeU64(uint64(r.arrayLen))
		writeU8(r.chanDir)
		switch r.kind {
		case TypePointer, TypeArray, TypeSlice, TypeChan, TypeVector:
			writeType(r.elemID)
		case TypeMap:
			writeType(r.keyID)
			writeType(r.elemID)
		case TypeStruct:
			writeU64(uint64(len(r.fields)))
			for _, fld := range r.fields {
				writeStr(fld.Name)
				writeStr(normalizeIdentPkg(fld.Name, fld.PkgPath, pkg.pkgPath))
				writeType(fld.TypeID)
				writeU64(uint64(fld.Offset))
				writeBool(fld.Embedded)
				writeStr(fld.Tag)
			}
		case TypeInterface:
			writeU64(uint64(len(r.methods)))
			for _, m := range r.methods {
				writeStr(m.Name)
				writeStr(normalizeIdentPkg(m.Name, m.PkgPath, pkg.pkgPath))
				writeType(m.SigID)
			}
		case TypeFunc:
			writeU64(uint64(len(r.params)))
			for _, pid := range r.params {
				writeType(pid)
			}
			writeU64(uint64(len(r.results)))
			for _, rid := range r.results {
				writeType(rid)
			}
		case TypeTuple:
			writeU64(uint64(len(r.tupleElems)))
			for _, eid := range r.tupleElems {
				writeType(eid)
			}
		}
	}

	writeStr(f.rec.sym)
	writeBool(f.IsDecl())
	writeU32(uint32(f.rec.policy))
	writeStr(f.rec.targetFeatures)
	writeType(f.rec.sigID)

	writeU64(uint64(len(f.rec.blocks)))
	for bi := range f.rec.blocks {
		b := &f.rec.blocks[bi]
		writeU8(uint8(b.kind))
		writeU64(uint64(len(b.preds)))
		for _, p := range b.preds {
			writeU32(uint32(p.b))
			writeU64(uint64(p.i))
		}
		writeU64(uint64(len(b.succs)))
		for _, s := range b.succs {
			writeU32(uint32(s.b))
			writeU64(uint64(s.i))
		}
		writeU64(uint64(len(b.swCases)))
		for _, c := range b.swCases {
			writeU64(uint64(c))
		}
		writeU64(uint64(len(b.controls)))
		for _, c := range b.controls {
			writeU32(uint32(c))
		}
		writeU64(uint64(len(b.values)))
		for _, vid := range b.values {
			v := &f.rec.values[vid]
			writeU32(uint32(v.id))
			writeU32(uint32(v.op))
			writeType(v.typeID)
			writeU32(uint32(v.mem))
			writeU32(uint32(v.flags))
			writeU64(uint64(v.auxInt))
			if pkg != nil && pkg.validSymID(v.auxSym) {
				writeBool(true)
				writeStr(pkg.Symbol(v.auxSym))
			} else {
				writeBool(false)
			}
			if v.auxType != 0 && pkg != nil && pkg.validTypeID(v.auxType) {
				writeBool(true)
				writeType(v.auxType)
			} else {
				writeBool(false)
			}
			writeU32(uint32(v.argLen))
			for _, arg := range f.rec.args[v.argOff : v.argOff+uint32(v.argLen)] {
				writeU32(uint32(arg))
			}
		}
	}

	var out [32]byte
	h.Sum(out[:0])
	return out
}
