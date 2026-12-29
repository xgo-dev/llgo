package goir

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir/summary"
)

// Re-export the pure-data summary schema, constants, codec, and symbol
// classifiers from internal/goir/summary so existing callers keep using goir.*
// seamlessly while IPA and cache consumers can depend on the leaf package.
type (
	RuntimeInitFlags       = summary.RuntimeInitFlags
	ReachUses              = summary.ReachUses
	InitStmtSummary        = summary.InitStmtSummary
	ReachSummary           = summary.ReachSummary
	EscapeCallEdge         = summary.EscapeCallEdge
	LocalEscape            = summary.LocalEscape
	FuncSigTarget          = summary.FuncSigTarget
	ParamSig               = summary.ParamSig
	ParamStaticArg         = summary.ParamStaticArg
	ParamForward           = summary.ParamForward
	ParamIfaceCall         = summary.ParamIfaceCall
	ParamIfaceArg          = summary.ParamIfaceArg
	ParamCallEdge          = summary.ParamCallEdge
	FactoryCallSite        = summary.FactoryCallSite
	ScopedFuncSigTarget    = summary.ScopedFuncSigTarget
	ImmutableGlobalKind    = summary.ImmutableGlobalKind
	ImmutableGlobalBinding = summary.ImmutableGlobalBinding
	GlobalFuncCall         = summary.GlobalFuncCall
	GlobalIfaceCall        = summary.GlobalIfaceCall
	FuncSummary            = summary.FuncSummary
	FuncTypeMeta           = summary.FuncTypeMeta
	MethodFuncSig          = summary.MethodFuncSig
	IfaceImpl              = summary.IfaceImpl
	MethodTypeEdge         = summary.MethodTypeEdge
	RawSummary             = summary.RawSummary
)

const (
	UsesAlloc              = summary.UsesAlloc
	UsesConcurrency        = summary.UsesConcurrency
	UsesArgs               = summary.UsesArgs
	UsesPanic              = summary.UsesPanic
	UsesGoSpawn            = summary.UsesGoSpawn
	AllRuntimeInit         = summary.AllRuntimeInit
	ImmutableGlobalNil     = summary.ImmutableGlobalNil
	ImmutableGlobalFunc    = summary.ImmutableGlobalFunc
	ImmutableGlobalFactory = summary.ImmutableGlobalFactory
	MakeFuncGeneralBit     = summary.MakeFuncGeneralBit
)

// BasicTypeKeys lists the sorted canonical type keys of all 18 predeclared Go
// basic types (re-exported from internal/goir/summary).
var BasicTypeKeys = summary.BasicTypeKeys

// EncodeRawSummary deterministically encodes a frozen RawSummary into its
// compact versioned binary representation.
func EncodeRawSummary(s *RawSummary) ([]byte, error) { return summary.Encode(s) }

// DecodeRawSummary decodes a binary RawSummary produced by EncodeRawSummary.
func DecodeRawSummary(data []byte) (*RawSummary, error) { return summary.Decode(data) }

// IfaceMethodKey returns the canonical method-table key matching reflectdata.
func IfaceMethodKey(name, pkgPath, fallbackPkg string) string {
	return summary.IfaceMethodKey(name, pkgPath, fallbackPkg)
}

// IsBasicTypeKey reports whether key is the CanonicalTypeKey of an unnamed basic type.
func IsBasicTypeKey(key string) bool { return summary.IsBasicTypeKey(key) }

// IsNamedTypeKey reports whether key is the CanonicalTypeKey of a named type.
func IsNamedTypeKey(key string) bool { return summary.IsNamedTypeKey(key) }

// IsReflectTypeLinksSym reports whether sym performs dynamic RTTI typelinks lookup.
func IsReflectTypeLinksSym(sym string) bool { return summary.IsReflectTypeLinksSym(sym) }

// IsReflectStructOfSym reports whether sym dynamically synthesizes unnamed structs.
func IsReflectStructOfSym(sym string) bool { return summary.IsReflectStructOfSym(sym) }

// IsReflectTypeSynthSym reports whether sym can dynamically synthesize composite types.
func IsReflectTypeSynthSym(sym string) bool { return summary.IsReflectTypeSynthSym(sym) }

// IsDynamicIfaceMethodSym reports whether sym registers a dynamic interface method closure.
func IsDynamicIfaceMethodSym(sym string) bool { return summary.IsDynamicIfaceMethodSym(sym) }

// FuncBodyHash returns a deterministic semantic SHA-256 digest of f's canonical
// GoIR identity, policy (including PolicyNoInline, PolicyUintptrEscapes, and
// PolicySkipCrossInl), target features, signature, and SSA body. It is shared
// by L2 RawSummary.InlineBodyHash, IPA ProgramFacts.ComputeSliceHash, and
// cross-package inline verification, and is intentionally independent of
// human-readable Func.String() debug formatting, arena TypeID sharing, and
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
