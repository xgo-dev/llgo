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
		// Normalize trailing zero return-slot masks and empty slices to nil.
		end := len(f.Escape.RetSlotParamMasks)
		for end > 0 && f.Escape.RetSlotParamMasks[end-1] == 0 {
			end--
		}
		if end == 0 {
			f.Escape.RetSlotParamMasks = nil
		} else {
			f.Escape.RetSlotParamMasks = f.Escape.RetSlotParamMasks[:end]
		}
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
	// Canonical structural type hash:
	// - Named types (r.name != "") are referenced by canonical name ("named-ref")
	//   inside enclosing types and their definitions are hashed once in sorted
	//   name order at the end of FuncBodyHash. This makes recursive types like
	//   `type Node struct { Next *Node }` with `func Wrap(*Node)` completely
	//   invariant to whether `*Node` shares or duplicates TypeID records.
	// - Unnamed types hash purely by structure (with closed-subtree memoization
	//   and an ancestor de Bruijn guard for any synthetic unnamed cycle).
	unnamedMemo := make(map[TypeID][32]byte)
	namedQueued := make(map[string]bool)
	namedDefs := make(map[string][32]byte)
	var namedQueue []TypeID

	var hashTypeBody func(id TypeID, active []TypeID, expandNamed bool) ([32]byte, int)
	hashTypeBody = func(id TypeID, active []TypeID, expandNamed bool) ([32]byte, int) {
		if pkg == nil || !pkg.validTypeID(id) {
			return sha256.Sum256([]byte("llgo-goir-type-invalid\x00")), 0
		}
		r := &pkg.types[id]
		if r.name != "" && !expandNamed {
			if !namedQueued[r.name] {
				namedQueued[r.name] = true
				namedQueue = append(namedQueue, id)
			}
			nh := sha256.New()
			nh.Write([]byte("llgo-goir-named-ref-v1\x00"))
			var nbuf [8]byte
			binary.LittleEndian.PutUint64(nbuf[:], uint64(len(r.name)))
			nh.Write(nbuf[:])
			nh.Write([]byte(r.name))
			var d [32]byte
			nh.Sum(d[:0])
			return d, 0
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
		if !expandNamed {
			if d, ok := unnamedMemo[id]; ok {
				return d, 0
			}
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
			cd, esc := hashTypeBody(cid, nextActive, false)
			th.Write(cd[:])
			if esc-1 > maxEsc {
				maxEsc = esc - 1
			}
		}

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
		if !expandNamed && maxEsc == 0 {
			unnamedMemo[id] = d
		}
		return d, maxEsc
	}
	writeType := func(id TypeID) {
		d, _ := hashTypeBody(id, nil, false)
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

	// Transitively hash every referenced named type definition once, in canonical
	// sorted name order, independent of first-use order or arena TypeID layout.
	for i := 0; i < len(namedQueue); i++ {
		id := namedQueue[i]
		name := pkg.types[id].name
		d, _ := hashTypeBody(id, nil, true)
		namedDefs[name] = d
	}
	namedNames := make([]string, 0, len(namedDefs))
	for name := range namedDefs {
		namedNames = append(namedNames, name)
	}
	slices.Sort(namedNames)
	writeU64(uint64(len(namedNames)))
	for _, name := range namedNames {
		writeStr(name)
		d := namedDefs[name]
		h.Write(d[:])
	}

	var out [32]byte
	h.Sum(out[:0])
	return out
}
