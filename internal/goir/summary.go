package goir

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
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
	UsesGoSpawn
	AllRuntimeInit = UsesAlloc | UsesConcurrency | UsesArgs | UsesPanic | UsesGoSpawn
)

// ReachUses is recorded on functions and init statements so the fixed point
// can combine capabilities from reachable code only:
//   - UsesMethodMetadata (Level 1): observes concrete method-table metadata
//     (e.g. reflect.Type.NumMethod, reflect.Value.NumMethod) without requiring
//     uncalled method bodies to remain callable.
//   - UsesReflect (Level 2): dynamically looks up/invokes methods via
//     Method / MethodByName / Methods, requiring callable method bodies.
//   - UsesDynamicIfaceAssert: performs dynamic interface assertions.
//   - UsesTypeLinks: performs dynamic RTTI typelinks lookup (typesByString /
//     PointerTo / SliceOf / StructOf / etc.).
//   - UsesStructOf: dynamically constructs/matches unnamed structs via StructOf.
//   - UsesDirectTypeLinks: directly invokes reflect.typelinks / compiledTypelinks
//     outside standard reflect type-constructor helpers.
//   - UsesReflectTypeSynth: dynamically derives or synthesizes composite types
//     (New / Zero / Addr / PointerTo / SliceOf / MapOf / MakeSlice / etc.).
type ReachUses struct {
	UsesReflect, UsesMethodMetadata, UsesDynamicIfaceAssert                bool
	UsesTypeLinks, UsesStructOf, UsesDirectTypeLinks, UsesReflectTypeSynth bool
	RuntimeInit                                                            RuntimeInitFlags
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
	// GlobalFuncValSigs maps a statically initialized global symbol to the
	// Go function values embedded in its static initializer so Stage 3 IPA
	// activates their indirect-call signatures only when the global is reachable.
	GlobalFuncValSigs map[string][]FuncSigTarget
	InitPure          bool
	InitStmts         []InitStmtSummary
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
	out.GlobalFuncValSigs = maps.Clone(r.GlobalFuncValSigs)
	for sym, fvts := range r.GlobalFuncValSigs {
		out.GlobalFuncValSigs[sym] = slices.Clone(fvts)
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
	h := sha256.New()
	var buf [8]byte
	writeU8 := func(v uint8) {
		buf[0] = v
		h.Write(buf[:1])
	}
	writeBool := func(b bool) {
		if b {
			writeU8(1)
		} else {
			writeU8(0)
		}
	}
	writeU32 := func(v uint32) {
		binary.LittleEndian.PutUint32(buf[:4], v)
		h.Write(buf[:4])
	}
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:8], v)
		h.Write(buf[:8])
	}
	writeStr := func(str string) {
		writeU64(uint64(len(str)))
		h.Write([]byte(str))
	}
	writeReachUses := func(u ReachUses) {
		writeBool(u.UsesReflect)
		writeBool(u.UsesMethodMetadata)
		writeBool(u.UsesDynamicIfaceAssert)
		writeBool(u.UsesTypeLinks)
		writeBool(u.UsesStructOf)
		writeBool(u.UsesDirectTypeLinks)
		writeBool(u.UsesReflectTypeSynth)
		writeU8(uint8(u.RuntimeInit))
	}
	var scratch []string
	writeStrSet := func(names []string) {
		if len(names) == 0 {
			writeU64(0)
			return
		}
		scratch = append(scratch[:0], names...)
		slices.Sort(scratch)
		scratch = slices.Compact(scratch)
		writeU64(uint64(len(scratch)))
		for _, name := range scratch {
			writeStr(name)
		}
	}

	writeBoxedImpls := func(rawImpls []IfaceImpl) {
		if len(rawImpls) == 0 {
			writeU64(0)
			return
		}
		impls := slices.Clone(rawImpls)
		slices.SortFunc(impls, func(a, b IfaceImpl) int {
			return cmp.Or(
				cmp.Compare(a.SlotKey, b.SlotKey),
				cmp.Compare(a.ConcreteMethod, b.ConcreteMethod),
				cmp.Compare(a.Receiver, b.Receiver),
			)
		})
		impls = slices.Compact(impls)
		writeU64(uint64(len(impls)))
		for _, bi := range impls {
			writeStr(bi.SlotKey)
			writeStr(bi.ConcreteMethod)
			writeStr(bi.Receiver)
		}
	}

	h.Write([]byte("llgo-goir-raw-summary-v9\x00"))
	writeStr(s.PkgPath)
	writeBool(s.HasCCallback)
	writeBool(s.HasFuncBoxedImpls)

	if r := s.Reach; r == nil {
		writeU8(0)
	} else {
		writeU8(1)
		writeReachUses(r.ReachUses)
		writeStrSet(r.Imports)
		writeStrSet(r.AsmRefs)
		writeBool(r.InitPure)
		if len(r.SymbolRefs) == 0 {
			writeU64(0)
		} else {
			syms := make([]string, 0, len(r.SymbolRefs))
			for sym := range r.SymbolRefs {
				syms = append(syms, sym)
			}
			slices.Sort(syms)
			writeU64(uint64(len(syms)))
			for _, sym := range syms {
				writeStr(sym)
				writeStrSet(r.SymbolRefs[sym])
			}
		}
		if len(r.GlobalFuncValSigs) == 0 {
			writeU64(0)
		} else {
			syms := make([]string, 0, len(r.GlobalFuncValSigs))
			for sym := range r.GlobalFuncValSigs {
				syms = append(syms, sym)
			}
			slices.Sort(syms)
			writeU64(uint64(len(syms)))
			for _, sym := range syms {
				writeStr(sym)
				fvts := slices.Clone(r.GlobalFuncValSigs[sym])
				slices.SortFunc(fvts, func(a, b FuncSigTarget) int {
					return cmp.Or(cmp.Compare(a.SigKey, b.SigKey), cmp.Compare(a.TargetSym, b.TargetSym))
				})
				fvts = slices.Compact(fvts)
				writeU64(uint64(len(fvts)))
				for _, fvt := range fvts {
					writeStr(fvt.SigKey)
					writeStr(fvt.TargetSym)
				}
			}
		}
		writeU64(uint64(len(r.InitStmts)))
		for i := range r.InitStmts {
			st := &r.InitStmts[i]
			writeReachUses(st.ReachUses)
			writeBool(st.Pure)
			writeStrSet(st.Defines)
			writeStrSet(st.Refs)
		}
	}

	funcOrder := make([]int, len(s.Funcs))
	for i := range funcOrder {
		funcOrder[i] = i
	}
	slices.SortStableFunc(funcOrder, func(a, b int) int {
		return cmp.Compare(s.Funcs[a].Sym, s.Funcs[b].Sym)
	})
	writeU64(uint64(len(funcOrder)))
	for _, idx := range funcOrder {
		f := &s.Funcs[idx]
		writeReachUses(f.ReachUses)
		writeStr(f.Sym)
		writeStr(f.MethodSlotKey)
		writeStrSet(f.DataRefs)
		writeStrSet(f.DirectCalls)
		writeStrSet(f.IfaceCallSlots)
		writeStrSet(f.IfaceMethodNames)
		writeBoxedImpls(f.BoxedImpls)
		writeStrSet(f.BoxedTypes)
		writeStrSet(f.TypeAssertTypes)
		if len(f.FuncValSigs) == 0 {
			writeU64(0)
		} else {
			fvts := slices.Clone(f.FuncValSigs)
			slices.SortFunc(fvts, func(a, b FuncSigTarget) int {
				return cmp.Or(cmp.Compare(a.SigKey, b.SigKey), cmp.Compare(a.TargetSym, b.TargetSym))
			})
			fvts = slices.Compact(fvts)
			writeU64(uint64(len(fvts)))
			for _, fvt := range fvts {
				writeStr(fvt.SigKey)
				writeStr(fvt.TargetSym)
			}
		}
		writeStrSet(f.IndirectCallSigs)
		writeBool(f.HasIndirectCall)
		writeBool(f.LocalSuspend)
		writeBool(f.LocalSafepoint)
		writeBool(f.LocalMayPanic)
		writeBool(f.HasLoop)
		writeBool(f.LoopsNoSuspend)
		writeBool(f.SuppressLoopPreempt)
		writeBool(f.IsRoot)
		writeBool(f.IsDecl)
		writeU64(f.Escape.NoEscapeParamMask)
		writeU64(f.Escape.ReadOnlyParamMask)
		writeU64(f.Escape.RetAliasParamMask)
		end := len(f.Escape.RetSlotParamMasks)
		for end > 0 && f.Escape.RetSlotParamMasks[end-1] == 0 {
			end--
		}
		writeU64(uint64(end))
		for i := range end {
			writeU64(f.Escape.RetSlotParamMasks[i])
		}
		writeU64(f.Escape.EnvFieldNoEscapeMask)
		if len(f.Escape.CallEdges) > 0 {
			writeU64(f.Escape.BaseNoEscapeMask)
			writeU64(f.Escape.BaseReadOnlyMask)
			writeU64(f.Escape.BaseRetAliasMask)
			bEnd := len(f.Escape.BaseRetSlotMasks)
			for bEnd > 0 && f.Escape.BaseRetSlotMasks[bEnd-1] == 0 {
				bEnd--
			}
			writeU64(uint64(bEnd))
			for i := range bEnd {
				writeU64(f.Escape.BaseRetSlotMasks[i])
			}
			writeU64(uint64(len(f.Escape.CallEdges)))
			for _, ce := range f.Escape.CallEdges {
				writeStr(ce.Callee)
				writeU64(uint64(len(ce.ArgParamMasks)))
				for _, m := range ce.ArgParamMasks {
					writeU64(m)
				}
				writeBool(ce.RetEscapes)
				writeBool(ce.RetMutated)
				writeU64(ce.RetSlotMask)
			}
		} else {
			writeU64(0)
		}
		writeStr(f.FactoryReturnType)
		writeU32(uint32(f.InlineCost))
		writeBool(f.InlineCandidate)
		if f.InlineCandidate {
			h.Write(f.InlineBodyHash[:])
		} else {
			var zero [32]byte
			h.Write(zero[:])
		}
	}

	writeBoxedImpls(s.BoxedImpls)

	if len(s.IfaceMethodSets) == 0 {
		writeU64(0)
	} else {
		keys := make([]string, 0, len(s.IfaceMethodSets))
		for k := range s.IfaceMethodSets {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		writeU64(uint64(len(keys)))
		for _, k := range keys {
			writeStr(k)
			writeStrSet(s.IfaceMethodSets[k])
		}
	}

	if len(s.TypeChildren) == 0 {
		writeU64(0)
	} else {
		keys := make([]string, 0, len(s.TypeChildren))
		for k := range s.TypeChildren {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		writeU64(uint64(len(keys)))
		for _, k := range keys {
			writeStr(k)
			writeStrSet(s.TypeChildren[k])
		}
	}

	if len(s.MethodTypeChildren) == 0 {
		writeU64(0)
	} else {
		edges := make([]MethodTypeEdge, len(s.MethodTypeChildren))
		for i, e := range s.MethodTypeChildren {
			ts := slices.Clone(e.Types)
			slices.Sort(ts)
			ts = slices.Compact(ts)
			edges[i] = MethodTypeEdge{Receiver: e.Receiver, MethodKey: e.MethodKey, Types: ts}
		}
		slices.SortFunc(edges, func(a, b MethodTypeEdge) int {
			return cmp.Or(
				cmp.Compare(a.Receiver, b.Receiver),
				cmp.Compare(a.MethodKey, b.MethodKey),
				slices.Compare(a.Types, b.Types),
			)
		})
		edges = slices.CompactFunc(edges, func(a, b MethodTypeEdge) bool {
			return a.Receiver == b.Receiver && a.MethodKey == b.MethodKey && slices.Equal(a.Types, b.Types)
		})
		writeU64(uint64(len(edges)))
		for _, e := range edges {
			writeStr(e.Receiver)
			writeStr(e.MethodKey)
			writeStrSet(e.Types)
		}
	}

	writeStrSet(s.StructTypes)
	writeStrSet(s.TypelinkLeafTypes)
	writeBool(s.HasTypelinks)

	var out [32]byte
	h.Sum(out[:0])
	return out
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
	namedRefMemo := make(map[string][32]byte)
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
			if d, ok := namedRefMemo[r.name]; ok {
				return d, 0
			}
			nh := sha256.New()
			nh.Write([]byte("llgo-goir-named-ref-v1\x00"))
			var nbuf [8]byte
			binary.LittleEndian.PutUint64(nbuf[:], uint64(len(r.name)))
			nh.Write(nbuf[:])
			nh.Write([]byte(r.name))
			var d [32]byte
			nh.Sum(d[:0])
			namedRefMemo[r.name] = d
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
	writeStr(f.rec.wasmImportMod)
	writeStr(f.rec.wasmImportName)
	writeStr(f.rec.wasmExportName)
	writeStr(f.rec.section)
	writeStr(f.rec.interrupt)
	writeU64(uint64(len(f.rec.retSlots)))
	for _, slot := range f.rec.retSlots {
		writeU32(uint32(slot))
	}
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
			if v.op.usesAuxInt() {
				writeU64(uint64(v.auxInt))
			}
			if v.op.usesAuxSym() && pkg != nil && pkg.validSymID(v.auxSym) {
				writeBool(true)
				writeStr(pkg.Symbol(v.auxSym))
			} else {
				writeBool(false)
			}
			if v.op.usesAuxType() && pkg != nil && pkg.validTypeID(v.auxType) {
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
