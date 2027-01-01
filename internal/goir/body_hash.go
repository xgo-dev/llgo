package goir

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"slices"
)

var invalidGoIRTypeHash = sha256.Sum256([]byte("llgo-goir-type-invalid\x00"))

type cachedTypeHash struct {
	valid       bool
	hash        [32]byte
	directNamed []TypeID
}

// BodyHasher caches per-TypeID semantic hashes across multiple FuncBodyHash
// calls spanning one or more packages (for example cross-package inline
// verification) without allocating O(pkg.NumTypes()) tables per function.
type BodyHasher struct {
	byPkg map[*Package]*funcBodyHasher
}

// NewBodyHasher creates a reusable semantic function-body hasher.
func NewBodyHasher() *BodyHasher {
	return &BodyHasher{
		byPkg: make(map[*Package]*funcBodyHasher, 8),
	}
}

// Hash computes the canonical FuncBodyHash digest of f, reusing cached type
// hashes for f's owning package.
func (bh *BodyHasher) Hash(f Func) [32]byte {
	if !f.Valid() {
		return [32]byte{}
	}
	pkg := f.rec.pkg
	fbh := bh.byPkg[pkg]
	if fbh == nil {
		fbh = newSparseFuncBodyHasher(pkg)
		bh.byPkg[pkg] = fbh
	}
	return fbh.hashFunc(f)
}

// funcBodyHasher computes canonical FuncBodyHash digests across functions in
// one Package while memoizing per-TypeID unnamed-type hashes, named-ref
// digests, and named-type definition hashes + direct named-type dependencies.
// When dense is true (whole-package summary build), it uses flat O(1) slices;
// when dense is false (single-function / sparse cross-pkg lookup), it uses
// small maps sized only to the types actually visited.
type funcBodyHasher struct {
	pkg          *Package
	dense        bool
	h            hash.Hash
	refH         hash.Hash
	typeHashes   []hash.Hash
	namedRefMemo map[string][32]byte

	// Dense whole-package memo tables.
	nameIDByStr  map[string]int32
	nameIDByType []int32
	unnamedMemo  []cachedTypeHash
	namedDefMemo []cachedTypeHash
	curGen       uint32
	nameSeenGen  []uint32
	refDedupGen  uint32
	refSeenGen   []uint32

	// Sparse on-demand memo tables (zero O(NumTypes) allocation).
	unnamedMap  map[TypeID]cachedTypeHash
	namedDefMap map[TypeID]cachedTypeHash
	seenNames   map[string]struct{}
	refSeenMap  map[string]struct{}

	namedQueue []TypeID
	namedDefs  map[string][32]byte
	namedNames []string
	strBuf     []byte
}

func (fbh *funcBodyHasher) writeStrTo(h hash.Hash, s string) {
	if len(s) == 0 {
		return
	}
	fbh.strBuf = append(fbh.strBuf[:0], s...)
	h.Write(fbh.strBuf)
}

func newFuncBodyHasher(pkg *Package) *funcBodyHasher {
	nTypes := 0
	if pkg != nil {
		nTypes = len(pkg.types)
	}
	fbh := &funcBodyHasher{
		pkg:          pkg,
		dense:        true,
		h:            sha256.New(),
		refH:         sha256.New(),
		namedRefMemo: make(map[string][32]byte, 64),
		nameIDByStr:  make(map[string]int32, 64),
		nameIDByType: make([]int32, nTypes),
		unnamedMemo:  make([]cachedTypeHash, nTypes),
		namedDefMemo: make([]cachedTypeHash, nTypes),
		namedDefs:    make(map[string][32]byte, 64),
	}
	for i := range fbh.nameIDByType {
		fbh.nameIDByType[i] = -1
	}
	if pkg != nil {
		for i := range pkg.types {
			name := pkg.types[i].name
			if name == "" {
				continue
			}
			nid, ok := fbh.nameIDByStr[name]
			if !ok {
				nid = int32(len(fbh.nameIDByStr))
				fbh.nameIDByStr[name] = nid
			}
			fbh.nameIDByType[i] = nid
		}
		nNames := len(fbh.nameIDByStr)
		fbh.nameSeenGen = make([]uint32, nNames)
		fbh.refSeenGen = make([]uint32, nNames)
	}
	return fbh
}

func newSparseFuncBodyHasher(pkg *Package) *funcBodyHasher {
	return &funcBodyHasher{
		pkg:          pkg,
		dense:        false,
		h:            sha256.New(),
		refH:         sha256.New(),
		namedRefMemo: make(map[string][32]byte, 16),
		unnamedMap:   make(map[TypeID]cachedTypeHash, 32),
		namedDefMap:  make(map[TypeID]cachedTypeHash, 16),
		seenNames:    make(map[string]struct{}, 16),
		refSeenMap:   make(map[string]struct{}, 8),
		namedDefs:    make(map[string][32]byte, 16),
	}
}

func (fbh *funcBodyHasher) hashAtDepth(depth int) hash.Hash {
	for len(fbh.typeHashes) <= depth {
		fbh.typeHashes = append(fbh.typeHashes, sha256.New())
	}
	th := fbh.typeHashes[depth]
	th.Reset()
	return th
}

func (fbh *funcBodyHasher) namedRefDigest(name string) [32]byte {
	if d, ok := fbh.namedRefMemo[name]; ok {
		return d
	}
	fbh.refH.Reset()
	fbh.writeStrTo(fbh.refH, "llgo-goir-named-ref-v1\x00")
	var nbuf [8]byte
	binary.LittleEndian.PutUint64(nbuf[:], uint64(len(name)))
	fbh.refH.Write(nbuf[:])
	fbh.writeStrTo(fbh.refH, name)
	var d [32]byte
	fbh.refH.Sum(d[:0])
	fbh.namedRefMemo[name] = d
	return d
}

func (fbh *funcBodyHasher) enqueueNamed(id TypeID) {
	if fbh.dense {
		nid := fbh.nameIDByType[id]
		if nid < 0 || fbh.nameSeenGen[nid] == fbh.curGen {
			return
		}
		fbh.nameSeenGen[nid] = fbh.curGen
		fbh.namedQueue = append(fbh.namedQueue, id)
		return
	}
	if fbh.pkg == nil || !fbh.pkg.validTypeID(id) {
		return
	}
	name := fbh.pkg.types[id].name
	if name == "" {
		return
	}
	if _, seen := fbh.seenNames[name]; seen {
		return
	}
	fbh.seenNames[name] = struct{}{}
	fbh.namedQueue = append(fbh.namedQueue, id)
}

func (fbh *funcBodyHasher) dedupNamedRefs(raw []TypeID) []TypeID {
	if len(raw) <= 1 {
		return raw
	}
	if fbh.dense {
		fbh.refDedupGen++
		if fbh.refDedupGen == 0 {
			clear(fbh.refSeenGen)
			fbh.refDedupGen = 1
		}
		gen := fbh.refDedupGen
		out := make([]TypeID, 0, len(raw))
		for _, id := range raw {
			nid := fbh.nameIDByType[id]
			if nid < 0 || fbh.refSeenGen[nid] == gen {
				continue
			}
			fbh.refSeenGen[nid] = gen
			out = append(out, id)
		}
		return out
	}
	clear(fbh.refSeenMap)
	out := make([]TypeID, 0, len(raw))
	for _, id := range raw {
		if fbh.pkg == nil || !fbh.pkg.validTypeID(id) {
			continue
		}
		name := fbh.pkg.types[id].name
		if name == "" {
			continue
		}
		if _, dup := fbh.refSeenMap[name]; dup {
			continue
		}
		fbh.refSeenMap[name] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (fbh *funcBodyHasher) lookupUnnamed(id TypeID) (cachedTypeHash, bool) {
	if fbh.dense {
		ent := fbh.unnamedMemo[id]
		return ent, ent.valid
	}
	ent, ok := fbh.unnamedMap[id]
	return ent, ok
}

func (fbh *funcBodyHasher) storeUnnamed(id TypeID, ent cachedTypeHash) {
	if fbh.dense {
		fbh.unnamedMemo[id] = ent
		return
	}
	fbh.unnamedMap[id] = ent
}

func (fbh *funcBodyHasher) lookupNamedDef(id TypeID) (cachedTypeHash, bool) {
	if fbh.dense {
		ent := fbh.namedDefMemo[id]
		return ent, ent.valid
	}
	ent, ok := fbh.namedDefMap[id]
	return ent, ok
}

func (fbh *funcBodyHasher) storeNamedDef(id TypeID, ent cachedTypeHash) {
	if fbh.dense {
		fbh.namedDefMemo[id] = ent
		return
	}
	fbh.namedDefMap[id] = ent
}

func (fbh *funcBodyHasher) hashTypeBody(id TypeID, active []TypeID, expandNamed bool, collectRefs *[]TypeID) ([32]byte, int) {
	pkg := fbh.pkg
	if pkg == nil || !pkg.validTypeID(id) {
		return invalidGoIRTypeHash, 0
	}
	r := &pkg.types[id]
	if r.name != "" && !expandNamed {
		if collectRefs != nil {
			*collectRefs = append(*collectRefs, id)
		} else {
			fbh.enqueueNamed(id)
		}
		return fbh.namedRefDigest(r.name), 0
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
		if ent, ok := fbh.lookupUnnamed(id); ok {
			if collectRefs != nil {
				*collectRefs = append(*collectRefs, ent.directNamed...)
			} else {
				for _, nid := range ent.directNamed {
					fbh.enqueueNamed(nid)
				}
			}
			return ent.hash, 0
		}
	} else if len(active) == 0 {
		if ent, ok := fbh.lookupNamedDef(id); ok {
			for _, nid := range ent.directNamed {
				fbh.enqueueNamed(nid)
			}
			return ent.hash, 0
		}
	}

	var localRefs []TypeID
	childCollector := &localRefs
	nextActive := append(active, id)
	th := fbh.hashAtDepth(len(active))
	var b8 [8]byte
	fbh.writeStrTo(th, "llgo-goir-type-v1\x00")
	tu8 := func(v uint8) {
		b8[0] = v
		th.Write(b8[:1])
	}
	tbool := func(b bool) {
		if b {
			tu8(1)
		} else {
			tu8(0)
		}
	}
	tu64 := func(v uint64) {
		binary.LittleEndian.PutUint64(b8[:], v)
		th.Write(b8[:])
	}
	tstr := func(s string) {
		tu64(uint64(len(s)))
		fbh.writeStrTo(th, s)
	}
	maxEsc := 0
	tchild := func(cid TypeID) {
		cd, esc := fbh.hashTypeBody(cid, nextActive, false, childCollector)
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
	tbool(r.hasAnyPtr)
	tbool(r.notInHeap)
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
		deduped := fbh.dedupNamedRefs(localRefs)
		fbh.storeUnnamed(id, cachedTypeHash{
			valid:       true,
			hash:        d,
			directNamed: deduped,
		})
		if collectRefs != nil {
			*collectRefs = append(*collectRefs, deduped...)
		} else {
			for _, nid := range deduped {
				fbh.enqueueNamed(nid)
			}
		}
	} else if expandNamed && len(active) == 0 && maxEsc == 0 {
		deduped := fbh.dedupNamedRefs(localRefs)
		fbh.storeNamedDef(id, cachedTypeHash{
			valid:       true,
			hash:        d,
			directNamed: deduped,
		})
		for _, nid := range deduped {
			fbh.enqueueNamed(nid)
		}
	} else {
		if collectRefs != nil {
			*collectRefs = append(*collectRefs, localRefs...)
		} else {
			for _, nid := range localRefs {
				fbh.enqueueNamed(nid)
			}
		}
	}
	return d, maxEsc
}

func (fbh *funcBodyHasher) hashFunc(f Func) [32]byte {
	if !f.Valid() {
		return [32]byte{}
	}
	pkg := f.rec.pkg
	if pkg != fbh.pkg {
		return newSparseFuncBodyHasher(pkg).hashFunc(f)
	}

	if fbh.dense {
		fbh.curGen++
		if fbh.curGen == 0 {
			clear(fbh.nameSeenGen)
			fbh.curGen = 1
		}
	} else {
		clear(fbh.seenNames)
	}
	fbh.namedQueue = fbh.namedQueue[:0]
	clear(fbh.namedDefs)
	fbh.namedNames = fbh.namedNames[:0]

	h := fbh.h
	h.Reset()
	fbh.writeStrTo(h, "llgo-goir-func-body-v2\x00")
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
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		fbh.writeStrTo(h, s)
	}
	writeType := func(id TypeID) {
		d, _ := fbh.hashTypeBody(id, nil, false, nil)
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

	for i := 0; i < len(fbh.namedQueue); i++ {
		id := fbh.namedQueue[i]
		name := pkg.types[id].name
		d, _ := fbh.hashTypeBody(id, nil, true, nil)
		fbh.namedDefs[name] = d
	}
	for name := range fbh.namedDefs {
		fbh.namedNames = append(fbh.namedNames, name)
	}
	slices.Sort(fbh.namedNames)
	writeU64(uint64(len(fbh.namedNames)))
	for _, name := range fbh.namedNames {
		writeStr(name)
		d := fbh.namedDefs[name]
		h.Write(d[:])
	}

	var out [32]byte
	h.Sum(out[:0])
	return out
}
