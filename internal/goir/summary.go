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

func opUsesAuxSym(op Op) bool {
	switch op {
	case OpConstString, OpGlobalAddr, OpFuncAddr,
		OpCall, OpForeignCall, OpPyCall, OpIfaceCall,
		OpMakeClosure, OpDeferPush, OpGoSpawn,
		OpIntrinsic, OpLLVMIntrinsic:
		return true
	}
	return false
}

func opUsesAuxInt(op Op) bool {
	switch op {
	case OpParam, OpConstInt, OpConstFloat, OpFieldAddr, OpSelectN,
		OpAtomic, OpSIMD, OpIntrinsic, OpCoroAllocFrame, OpCoroSuspend:
		return true
	}
	return false
}

func opUsesAuxType(op Op) bool {
	switch op {
	case OpAlloc, OpHeapAlloc, OpConvert, OpMakeIface, OpTypeAssert,
		OpMapMake, OpChanMake, OpSliceMake:
		return true
	}
	return false
}

// FuncBodyHash returns a deterministic semantic SHA-256 digest of f's canonical
// GoIR identity, policy (including PolicyNoInline, PolicyUintptrEscapes, and
// PolicySkipCrossInl), target features, signature, and SSA body. It is shared
// by L2 RawSummary.InlineBodyHash, Stage 3 ProgramFacts.ComputeSliceHash, and
// Stage 4 cross-package inline verification, and is intentionally independent
// of human-readable Func.String() debug formatting, arena TypeID sharing, and
// unrelated package symbols.
func FuncBodyHash(f Func) [32]byte {
	if !f.Valid() {
		return [32]byte{}
	}
	h := sha256.New()
	h.Write([]byte("llgo-goir-func-body-v2\x00"))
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
	// Canonical structural type hash using ancestor-only de Bruijn back-edge depth:
	// - Equivalent non-recursive TypeID records (shared or duplicated in the arena)
	//   always hash identically;
	// - Recursive types terminate via relative ancestor depth and also hash identically
	//   across distinct TypeIDs;
	// - Closed subtrees (maxEsc == 0) are memoized in O(1) to keep DAGs linear.
	typeMemo := make(map[TypeID][32]byte)
	var typeHash func(id TypeID, active []TypeID) ([32]byte, int)
	typeHash = func(id TypeID, active []TypeID) ([32]byte, int) {
		if pkg == nil || !pkg.validTypeID(id) {
			return sha256.Sum256([]byte("llgo-goir-type-invalid\x00")), 0
		}
		for i := len(active) - 1; i >= 0; i-- {
			if active[i] == id {
				relDepth := len(active) - i
				var buf [12]byte
				copy(buf[:8], "backref\x00")
				binary.LittleEndian.PutUint32(buf[8:12], uint32(relDepth))
				return sha256.Sum256(buf[:]), relDepth
			}
		}
		if d, ok := typeMemo[id]; ok {
			return d, 0
		}

		nextActive := append(active, id)
		th := sha256.New()
		th.Write([]byte("llgo-goir-type-v1\x00"))
		tu8 := func(v uint8) { th.Write([]byte{v}) }
		tbool := func(b bool) {
			if b {
				tu8(1)
			} else {
				tu8(0)
			}
		}
		tu64 := func(v uint64) {
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], v)
			th.Write(b[:])
		}
		tstr := func(s string) {
			tu64(uint64(len(s)))
			th.Write([]byte(s))
		}
		maxEsc := 0
		tchild := func(cid TypeID) {
			cd, esc := typeHash(cid, nextActive)
			th.Write(cd[:])
			if esc-1 > maxEsc {
				maxEsc = esc - 1
			}
		}

		r := &pkg.types[id]
		tu8(uint8(r.kind))
		tstr(r.name)
		tu64(uint64(r.size))
		tu64(uint64(r.align))
		tbool(r.hostLayout)
		tbool(r.incomplete)
		tu8(uint8(r.callConv))
		tbool(r.variadic)
		tbool(r.hasPtrs)
		tu64(uint64(r.arrayLen))
		tu8(r.chanDir)
		switch r.kind {
		case TypePointer, TypeArray, TypeSlice, TypeChan, TypeVector:
			tchild(r.elemID)
		case TypeMap:
			tchild(r.keyID)
			tchild(r.elemID)
		case TypeStruct:
			tu64(uint64(len(r.fields)))
			for _, fld := range r.fields {
				tstr(fld.Name)
				tstr(normalizeIdentPkg(fld.Name, fld.PkgPath, pkg.pkgPath))
				tchild(fld.TypeID)
				tu64(uint64(fld.Offset))
				tbool(fld.Embedded)
				tstr(fld.Tag)
			}
		case TypeInterface:
			tu64(uint64(len(r.methods)))
			for _, m := range r.methods {
				tstr(m.Name)
				tstr(normalizeIdentPkg(m.Name, m.PkgPath, pkg.pkgPath))
				tchild(m.SigID)
			}
		case TypeFunc:
			tu64(uint64(len(r.params)))
			for _, pid := range r.params {
				tchild(pid)
			}
			tu64(uint64(len(r.results)))
			for _, rid := range r.results {
				tchild(rid)
			}
		case TypeTuple:
			tu64(uint64(len(r.tupleElems)))
			for _, eid := range r.tupleElems {
				tchild(eid)
			}
		}

		var d [32]byte
		th.Sum(d[:0])
		if maxEsc == 0 {
			typeMemo[id] = d
		}
		return d, maxEsc
	}
	writeType := func(id TypeID) {
		d, _ := typeHash(id, nil)
		h.Write(d[:])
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
			if opUsesAuxInt(v.op) {
				writeU64(uint64(v.auxInt))
			}
			if opUsesAuxSym(v.op) && pkg != nil && pkg.validSymID(v.auxSym) {
				writeBool(true)
				writeStr(pkg.Symbol(v.auxSym))
			} else {
				writeBool(false)
			}
			if opUsesAuxType(v.op) && pkg != nil && pkg.validTypeID(v.auxType) {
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
