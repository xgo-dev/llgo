package lir

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
)

type bufferedHasher struct {
	h   hash.Hash
	buf [4096]byte
	n   int
}

func (b *bufferedHasher) reset() {
	b.n = 0
	b.h.Reset()
}

func (b *bufferedHasher) flush() {
	if b.n > 0 {
		_, _ = b.h.Write(b.buf[:b.n])
		b.n = 0
	}
}

func (b *bufferedHasher) writeBytes(p []byte) {
	if len(p) == 0 {
		return
	}
	if b.n+len(p) <= len(b.buf) {
		copy(b.buf[b.n:], p)
		b.n += len(p)
		return
	}
	b.flush()
	if len(p) >= len(b.buf) {
		_, _ = b.h.Write(p)
		return
	}
	copy(b.buf[:], p)
	b.n = len(p)
}

func (b *bufferedHasher) writeU64(v uint64) {
	if b.n+8 > len(b.buf) {
		b.flush()
	}
	binary.LittleEndian.PutUint64(b.buf[b.n:], v)
	b.n += 8
}

func (b *bufferedHasher) writeBool(v bool) {
	if v {
		b.writeU64(1)
	} else {
		b.writeU64(0)
	}
}

func (b *bufferedHasher) writeStr(s string) {
	b.writeU64(uint64(len(s)))
	if len(s) == 0 {
		return
	}
	if b.n+len(s) <= len(b.buf) {
		copy(b.buf[b.n:], s)
		b.n += len(s)
		return
	}
	b.flush()
	for len(s) > 0 {
		n := copy(b.buf[:], s)
		b.n = n
		s = s[n:]
		if b.n == len(b.buf) {
			b.flush()
		}
	}
}

// cguHashDomainTag versions the canonical CGU digest wire format.
// Both (*CGU).ComputeHash and hashPlannedShard stream through cguHasher below,
// guaranteeing bit-for-bit identical digests without duplicated wire encoders.
const cguHashDomainTag = "llgo-lir-cgu-v10\x00"

var cguHashDomainTagBytes = []byte(cguHashDomainTag)

// cguHasher streams the canonical SHA-256 wire format for a full CGU or a
// planned shard. When the optional 1-based remap slices (typeMap, fileMap,
// dbgTypeMap) are nil, IDs are hashed verbatim (identity mapping).
type cguHasher struct {
	bh bufferedHasher

	typeMap    []uint32      // 1-based mapped TypeID+1 (0 = unmapped); nil => identity
	fileMap    []uint32      // 1-based mapped FileIdx+1 (0 = unmapped); nil => identity
	dbgTypeMap []DebugTypeID // 1-based mapped DebugTypeID (0 = unmapped); nil => identity
}

func newCGUHasher() cguHasher {
	return cguHasher{bh: bufferedHasher{h: sha256.New()}}
}

func panicUnmappedType(id TypeID, n int) TypeID {
	if uint64(id) >= uint64(n) {
		panic(fmt.Sprintf("lir: cguHasher mapType(%d): out of range [0,%d)", id, n))
	}
	panic(fmt.Sprintf("lir: cguHasher mapType(%d): type was not remapped", id))
}

func (h *cguHasher) mapType(id TypeID) TypeID {
	if h.typeMap == nil {
		return id
	}
	if uint64(id) < uint64(len(h.typeMap)) {
		if enc := h.typeMap[id]; enc != 0 {
			return TypeID(enc - 1)
		}
	}
	return panicUnmappedType(id, len(h.typeMap))
}

func (h *cguHasher) mapFile(old uint32) uint32 {
	if h.fileMap == nil || old == 0 {
		return old
	}
	if int(old) >= len(h.fileMap) {
		return 0
	}
	if enc := h.fileMap[old]; enc != 0 {
		return enc - 1
	}
	return 0
}

func (h *cguHasher) mapDebugType(old DebugTypeID) DebugTypeID {
	if h.dbgTypeMap == nil || old == 0 {
		return old
	}
	if int(old) >= len(h.dbgTypeMap) {
		return 0
	}
	return h.dbgTypeMap[old]
}

func (h *cguHasher) writeLoc(loc SrcLoc) {
	h.bh.writeU64(uint64(h.mapFile(loc.FileIdx)))
	h.bh.writeU64(uint64(loc.Line))
	h.bh.writeU64(uint64(loc.Col))
}

func (h *cguHasher) writeHeader(id string, addrSize, llvmI64Align int64, types []physTypeRecord) {
	bh := &h.bh
	bh.writeBytes(cguHashDomainTagBytes)
	bh.writeStr(id)
	bh.writeU64(uint64(addrSize))
	bh.writeU64(uint64(llvmI64Align))
	bh.writeU64(uint64(len(types)))
	for ti := range types {
		r := &types[ti]
		bh.writeU64(uint64(r.kind))
		bh.writeU64(uint64(r.size))
		bh.writeU64(uint64(r.align))
		bh.writeU64(uint64(r.elemID))
		bh.writeU64(uint64(r.arrayLen))
		bh.writeBool(r.packed)
		bh.writeU64(uint64(len(r.fields)))
		for _, fid := range r.fields {
			bh.writeU64(uint64(fid))
		}
		bh.writeU64(uint64(len(r.padFields)))
		for _, isPad := range r.padFields {
			bh.writeBool(isPad)
		}
	}
}

func (h *cguHasher) writeFuncSig(sig FuncSig) {
	bh := &h.bh
	bh.writeU64(uint64(sig.CallConv))
	bh.writeBool(sig.Variadic)
	bh.writeU64(uint64(len(sig.Params)))
	for _, p := range sig.Params {
		bh.writeU64(uint64(h.mapType(p.TypeID)))
		if p.LogicalType != 0 {
			bh.writeU64(uint64(h.mapType(p.LogicalType)))
		} else {
			bh.writeU64(0)
		}
		bh.writeU64(uint64(p.Attr))
		bh.writeU64(uint64(p.Sign))
		bh.writeU64(uint64(p.ByValSize))
		bh.writeU64(uint64(p.DerefBytes))
	}
	bh.writeU64(uint64(len(sig.Results)))
	for _, r := range sig.Results {
		bh.writeU64(uint64(h.mapType(r)))
	}
	bh.writeU64(uint64(len(sig.ResultSpecs)))
	for _, rs := range sig.ResultSpecs {
		bh.writeU64(uint64(h.mapType(rs.TypeID)))
		if rs.LogicalType != 0 {
			bh.writeU64(uint64(h.mapType(rs.LogicalType)))
		} else {
			bh.writeU64(0)
		}
		bh.writeU64(uint64(rs.Sign))
	}
}

func (h *cguHasher) writeGlobal(g *Global, link Linkage, vis Visibility, extDecl, unnamed bool, data []byte, relocs []Reloc) {
	bh := &h.bh
	bh.writeStr(g.Sym)
	bh.writeU64(uint64(h.mapType(g.TypeID)))
	bh.writeU64(uint64(link))
	bh.writeU64(uint64(vis))
	bh.writeU64(uint64(g.TLSModel))
	bh.writeBool(extDecl)
	bh.writeU64(uint64(g.Align))
	bh.writeBool(g.Const)
	bh.writeBool(unnamed)
	bh.writeStr(g.Section)
	bh.writeU64(uint64(len(data)))
	bh.writeBytes(data)
	bh.writeU64(uint64(len(relocs)))
	for _, rel := range relocs {
		bh.writeU64(uint64(rel.Offset))
		bh.writeStr(rel.Sym)
		bh.writeU64(uint64(rel.Addend))
		bh.writeU64(uint64(rel.Kind))
	}
}

func (h *cguHasher) writeFunc(f *Func, link Linkage, vis Visibility, includeBody, hasDebug bool) {
	bh := &h.bh
	bh.writeStr(f.Spec.Sym)
	bh.writeStr(f.Spec.OwnerSym)
	bh.writeU64(uint64(link))
	bh.writeU64(uint64(vis))
	bh.writeU64(uint64(f.Spec.Attr))
	bh.writeU64(uint64(f.Spec.Section.Kind))
	bh.writeU64(uint64(f.Spec.Section.Priority))
	bh.writeStr(f.Spec.Section.Name)
	bh.writeStr(f.Spec.Platform.WasmImportMod)
	bh.writeStr(f.Spec.Platform.WasmImportName)
	bh.writeStr(f.Spec.Platform.WasmExportName)
	bh.writeStr(f.Spec.Platform.TargetFeatures)
	h.writeFuncSig(f.Spec.Sig)

	if !includeBody {
		bh.writeU64(0)
		bh.writeU64(0)
		return
	}
	bh.writeU64(uint64(len(f.blocks)))
	for bi := range f.blocks {
		b := &f.blocks[bi]
		bh.writeU64(uint64(b.kind))
		bvals := f.blockValues(b)
		bh.writeU64(uint64(len(bvals)))
		for _, vid := range bvals {
			v := &f.values[vid]
			bh.writeU64(uint64(v.op))
			bh.writeU64(uint64(h.mapType(v.typeID)))
			bh.writeU64(uint64(v.auxInt))
			bh.writeStr(f.symName(v.auxSymID))
			bh.writeU64(uint64(v.flags))
			if hasDebug {
				h.writeLoc(v.loc)
				bh.writeU64(uint64(v.inlSite))
				bh.writeU64(uint64(v.scope))
			}
			bh.writeU64(uint64(v.argLen))
			for _, aid := range f.args[v.argOff : v.argOff+uint32(v.argLen)] {
				bh.writeU64(uint64(aid))
			}
		}
		ctrls := f.blockControlsSlice(b)
		bh.writeU64(uint64(len(ctrls)))
		for _, cid := range ctrls {
			bh.writeU64(uint64(cid))
		}
		succs := f.blockSuccsSlice(b)
		bh.writeU64(uint64(len(succs)))
		for _, sid := range succs {
			bh.writeU64(uint64(sid))
		}
		cases := f.blockSwCasesSlice(b)
		bh.writeU64(uint64(len(cases)))
		for _, cv := range cases {
			bh.writeU64(uint64(cv))
		}
		if hasDebug {
			h.writeLoc(b.termLoc)
			bh.writeU64(uint64(b.termInl))
			bh.writeU64(uint64(b.termScope))
		}
	}
	bh.writeU64(uint64(len(f.callSigRefs)))
	for _, ref := range f.callSigRefs {
		bh.writeU64(uint64(ref.valID))
		h.writeFuncSig(f.callSigPool[ref.sigID])
	}
}

func (h *cguHasher) writeDebug(d *DebugInfo, unitName string, files []string, types []DebugType, subprogIdxs, globalIdxs []int) {
	bh := &h.bh
	if d == nil {
		bh.writeU64(0)
		return
	}
	bh.writeU64(1)
	bh.writeStr(d.Producer)
	bh.writeStr(unitName)
	bh.writeStr(d.Triple)
	bh.writeStr(d.GOOS)
	bh.writeStr(d.GOARCH)
	bh.writeU64(uint64(d.AddrSize))
	bh.writeU64(uint64(d.DWARFVersion))
	bh.writeBool(d.SplitDWARF)
	bh.writeBool(d.UseDWARFEH)
	bh.writeU64(uint64(len(files)))
	for _, fpath := range files {
		bh.writeStr(fpath)
	}
	bh.writeU64(uint64(len(types)))
	for ti := range types {
		dt := &types[ti]
		bh.writeU64(uint64(dt.Kind))
		bh.writeStr(dt.Name)
		bh.writeU64(uint64(dt.SizeBytes))
		bh.writeU64(uint64(dt.AlignBytes))
		bh.writeU64(uint64(dt.Encoding))
		bh.writeU64(uint64(dt.Elem))
		bh.writeU64(uint64(dt.Count))
		bh.writeU64(uint64(len(dt.Fields)))
		for _, fld := range dt.Fields {
			bh.writeStr(fld.Name)
			bh.writeU64(uint64(fld.Type))
			bh.writeU64(uint64(fld.OffsetBytes))
		}
	}
	if subprogIdxs == nil && globalIdxs == nil {
		bh.writeU64(uint64(len(d.Globals)))
		for i := range d.Globals {
			h.writeDebugGlobal(&d.Globals[i])
		}
		bh.writeU64(uint64(len(d.Subprograms)))
		for i := range d.Subprograms {
			h.writeDebugSubprogram(&d.Subprograms[i])
		}
		return
	}
	bh.writeU64(uint64(len(globalIdxs)))
	for _, gi := range globalIdxs {
		h.writeDebugGlobal(&d.Globals[gi])
	}
	bh.writeU64(uint64(len(subprogIdxs)))
	for _, spIdx := range subprogIdxs {
		h.writeDebugSubprogram(&d.Subprograms[spIdx])
	}
}

func (h *cguHasher) writeDebugGlobal(dg *DebugGlobal) {
	bh := &h.bh
	bh.writeStr(dg.Sym)
	bh.writeStr(dg.Name)
	bh.writeU64(uint64(h.mapType(dg.TypeID)))
	bh.writeU64(uint64(h.mapDebugType(dg.DebugType)))
	h.writeLoc(dg.Loc)
	bh.writeBool(dg.IsLocal)
}

func (h *cguHasher) writeDebugSubprogram(sp *DebugSubprogram) {
	bh := &h.bh
	bh.writeStr(sp.Sym)
	bh.writeStr(sp.Name)
	bh.writeStr(sp.LinkageName)
	bh.writeBool(sp.IsDefined)
	bh.writeBool(sp.IsArtificial)
	bh.writeBool(sp.UsesCoroFrame)
	h.writeLoc(sp.Loc)
	bh.writeU64(uint64(sp.Line))
	bh.writeU64(uint64(h.mapDebugType(sp.RetDebugType)))
	bh.writeU64(uint64(len(sp.Vars)))
	for i := range sp.Vars {
		dv := &sp.Vars[i]
		bh.writeStr(dv.Name)
		bh.writeU64(uint64(h.mapType(dv.TypeID)))
		bh.writeU64(uint64(h.mapDebugType(dv.DebugType)))
		bh.writeU64(uint64(dv.ArgIdx))
		h.writeLoc(dv.Loc)
		bh.writeU64(uint64(dv.Scope))
		bh.writeU64(uint64(dv.LocKind))
		bh.writeU64(uint64(dv.ValueID))
		bh.writeU64(uint64(dv.Offset))
		bh.writeU64(uint64(len(dv.Updates)))
		for ui := range dv.Updates {
			u := &dv.Updates[ui]
			bh.writeU64(uint64(u.ValueID))
			bh.writeU64(uint64(u.AnchorID))
			bh.writeU64(uint64(u.AnchorBlk))
			bh.writeBool(u.Before)
			bh.writeBool(u.AtBlockEnd)
			h.writeLoc(u.Loc)
			bh.writeU64(uint64(u.Scope))
		}
	}
	bh.writeU64(uint64(len(sp.InlSites)))
	for i := range sp.InlSites {
		inl := &sp.InlSites[i]
		bh.writeStr(inl.CalleeSym)
		h.writeLoc(inl.CalleeLoc)
		h.writeLoc(inl.CallLoc)
		bh.writeU64(uint64(inl.Parent))
		bh.writeU64(uint64(inl.CallVal))
		bh.writeU64(uint64(inl.Line))
		bh.writeU64(uint64(inl.CallScope))
	}
	bh.writeU64(uint64(len(sp.Scopes)))
	for i := range sp.Scopes {
		sc := &sp.Scopes[i]
		bh.writeU64(uint64(sc.Parent))
		h.writeLoc(sc.Loc)
	}
}

func (h *cguHasher) sum() [32]byte {
	h.bh.flush()
	var out [32]byte
	h.bh.h.Sum(out[:0])
	return out
}

// ComputeHash computes the canonical SHA-256 content digest of c (covering ID,
// AddrSize, physical types, globals, relocs, function signatures/bodies, and
// optional DWARF DebugInfo).
func (c *CGU) ComputeHash() [32]byte {
	h := newCGUHasher()
	h.writeHeader(c.ID, c.AddrSize, c.LLVMI64Align, c.types)
	h.bh.writeU64(uint64(len(c.Globals)))
	for i := range c.Globals {
		g := &c.Globals[i]
		h.writeGlobal(g, g.Linkage, g.Vis, g.ExternDecl, g.UnnamedAddr, g.Data, g.Relocs)
	}
	h.bh.writeU64(uint64(len(c.Funcs)))
	hasDebug := c.Debug != nil
	for _, f := range c.Funcs {
		h.writeFunc(f, f.Spec.Linkage, f.Spec.Vis, true, hasDebug)
	}
	if c.Debug == nil {
		h.writeDebug(nil, "", nil, nil, nil, nil)
	} else {
		h.writeDebug(c.Debug, c.Debug.UnitName, c.Debug.Files, c.Debug.Types, nil, nil)
	}
	return h.sum()
}
