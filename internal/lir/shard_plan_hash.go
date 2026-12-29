package lir

import (
	"crypto/sha256"
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// shardHashScratch holds reusable tables across shards inside a single
// PlanShards call so computing canonical per-shard ContentHashes allocates
// near-zero heap memory and clones zero function bodies or global payloads.
type shardHashScratch struct {
	src *CGU

	typeMap   []uint32 // 1-based mapped TypeID (0 = unmapped), indexed by src TypeID
	usedTypes []TypeID
	vtypes    []physTypeRecord

	fileMap      []uint32 // 1-based mapped FileIdx+1 (0 = unmapped; 1 = mapped to 0)
	usedFiles    []uint32
	files        []string
	fileIndex    map[string]uint32
	dbgTypeMap   []DebugTypeID // 1-based mapped DebugTypeID (0 = unmapped)
	usedDbgTypes []DebugTypeID
	dbgTypes     []DebugType

	callSigIDs []ssa.ValueID
	bh         bufferedHasher
}

func newShardHashScratch(src *CGU) *shardHashScratch {
	s := &shardHashScratch{
		src:     src,
		typeMap: make([]uint32, len(src.types)),
		bh:      bufferedHasher{h: sha256.New()},
	}
	if src.Debug != nil {
		maxFiles := max(len(src.Debug.Files), len(src.SrcFiles))
		s.fileMap = make([]uint32, maxFiles+1)
		s.dbgTypeMap = make([]DebugTypeID, len(src.Debug.Types)+1)
	}
	return s
}

func (s *shardHashScratch) reset() {
	for _, old := range s.usedTypes {
		s.typeMap[old] = 0
	}
	s.usedTypes = s.usedTypes[:0]
	s.vtypes = s.vtypes[:0]

	for _, old := range s.usedFiles {
		s.fileMap[old] = 0
	}
	s.usedFiles = s.usedFiles[:0]
	s.files = s.files[:0]
	clear(s.fileIndex)

	for _, old := range s.usedDbgTypes {
		s.dbgTypeMap[old] = 0
	}
	s.usedDbgTypes = s.usedDbgTypes[:0]
	s.dbgTypes = s.dbgTypes[:0]

	s.bh.n = 0
	s.bh.h.Reset()
}

func (s *shardHashScratch) remapType(oldID TypeID) TypeID {
	if enc := s.typeMap[oldID]; enc != 0 {
		return TypeID(enc - 1)
	}
	r := &s.src.types[oldID]
	var rec physTypeRecord
	switch r.kind {
	case PhysArray:
		elem := s.remapType(r.elemID)
		id := TypeID(len(s.vtypes))
		rec = makeArrayTypeRecord(id, elem, &s.vtypes[elem], r.arrayLen)
	case PhysVec:
		elem := s.remapType(r.elemID)
		id := TypeID(len(s.vtypes))
		rec = makeVecTypeRecord(id, elem, &s.vtypes[elem], r.arrayLen)
	case PhysStruct:
		fields := make([]TypeID, len(r.fields))
		for i, fid := range r.fields {
			fields[i] = s.remapType(fid)
		}
		id := TypeID(len(s.vtypes))
		rec = makeStructTypeRecord(id, r.size, r.align, r.packed, fields, r.padFields)
	default:
		id := TypeID(len(s.vtypes))
		rec = physTypeRecord{
			id:    id,
			kind:  r.kind,
			size:  r.size,
			align: r.align,
		}
	}
	newID := rec.id
	s.vtypes = append(s.vtypes, rec)
	s.typeMap[oldID] = uint32(newID) + 1
	s.usedTypes = append(s.usedTypes, oldID)
	return newID
}

func (s *shardHashScratch) lookupType(oldID TypeID) TypeID {
	if uint64(oldID) >= uint64(len(s.typeMap)) {
		panic(fmt.Sprintf("lir: hashPlannedShard lookupType(%d): out of range [0,%d)", oldID, len(s.typeMap)))
	}
	enc := s.typeMap[oldID]
	if enc == 0 {
		panic(fmt.Sprintf("lir: hashPlannedShard lookupType(%d): type was not remapped in pass 1", oldID))
	}
	return TypeID(enc - 1)
}

func (s *shardHashScratch) remapFuncSigTypes(sig FuncSig) {
	for _, p := range sig.Params {
		s.remapType(p.TypeID)
		if p.LogicalType != 0 {
			s.remapType(p.LogicalType)
		}
	}
	for _, r := range sig.Results {
		s.remapType(r)
	}
	for _, rs := range sig.ResultSpecs {
		s.remapType(rs.TypeID)
		if rs.LogicalType != 0 {
			s.remapType(rs.LogicalType)
		}
	}
}

func (s *shardHashScratch) remapFuncBodyTypes(f *Func) {
	s.remapFuncSigTypes(f.Spec.Sig)
	for i := range f.values {
		if f.values[i].Op != OpInvalid {
			s.remapType(f.values[i].TypeID)
		}
	}
	if len(f.callSigs) > 0 {
		s.callSigIDs = s.callSigIDs[:0]
		for vid := range f.callSigs {
			s.callSigIDs = append(s.callSigIDs, vid)
		}
		slices.Sort(s.callSigIDs)
		for _, vid := range s.callSigIDs {
			s.remapFuncSigTypes(f.callSigs[vid])
		}
	}
	if f.DebugMeta != nil {
		for i := range f.DebugMeta.Vars {
			s.remapType(f.DebugMeta.Vars[i].TypeID)
		}
	}
}

func (s *shardHashScratch) mapDebugFile(old uint32) uint32 {
	if old == 0 {
		return 0
	}
	if int(old) < len(s.fileMap) {
		if enc := s.fileMap[old]; enc != 0 {
			return enc - 1
		}
	}
	var path string
	if int(old) <= len(s.src.Debug.Files) {
		path = s.src.Debug.Files[old-1]
	} else {
		path = s.src.SrcFile(old)
	}
	nid := internCleanSrcFile(&s.files, &s.fileIndex, path)
	if int(old) >= len(s.fileMap) {
		grown := make([]uint32, int(old)+1)
		copy(grown, s.fileMap)
		s.fileMap = grown
	}
	s.fileMap[old] = nid + 1
	s.usedFiles = append(s.usedFiles, old)
	return nid
}

func (s *shardHashScratch) lookupDebugFile(old uint32) uint32 {
	if old == 0 || int(old) >= len(s.fileMap) {
		return 0
	}
	enc := s.fileMap[old]
	if enc == 0 {
		return 0
	}
	return enc - 1
}

func (s *shardHashScratch) mapDebugType(old DebugTypeID) DebugTypeID {
	if old == 0 || int(old) > len(s.src.Debug.Types) {
		return 0
	}
	if nid := s.dbgTypeMap[old]; nid != 0 {
		return nid
	}
	orig := s.src.Debug.Types[old-1]
	placeholder := orig
	placeholder.Elem = 0
	placeholder.Fields = nil
	s.dbgTypes = append(s.dbgTypes, placeholder)
	nid := DebugTypeID(len(s.dbgTypes))
	s.dbgTypeMap[old] = nid
	s.usedDbgTypes = append(s.usedDbgTypes, old)

	mapped := orig
	mapped.Elem = s.mapDebugType(orig.Elem)
	if len(orig.Fields) > 0 {
		mapped.Fields = make([]DebugField, len(orig.Fields))
		for fi, fld := range orig.Fields {
			fld.Type = s.mapDebugType(fld.Type)
			mapped.Fields[fi] = fld
		}
	}
	s.dbgTypes[nid-1] = mapped
	return nid
}

func (s *shardHashScratch) lookupDebugType(old DebugTypeID) DebugTypeID {
	if old == 0 || int(old) >= len(s.dbgTypeMap) {
		return 0
	}
	return s.dbgTypeMap[old]
}

func (s *shardHashScratch) writeRemappedFuncSig(sig FuncSig) {
	bh := &s.bh
	bh.writeU64(uint64(sig.CallConv))
	bh.writeBool(sig.Variadic)
	bh.writeU64(uint64(len(sig.Params)))
	for _, p := range sig.Params {
		bh.writeU64(uint64(s.lookupType(p.TypeID)))
		if p.LogicalType != 0 {
			bh.writeU64(uint64(s.lookupType(p.LogicalType)))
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
		bh.writeU64(uint64(s.lookupType(r)))
	}
	bh.writeU64(uint64(len(sig.ResultSpecs)))
	for _, rs := range sig.ResultSpecs {
		bh.writeU64(uint64(s.lookupType(rs.TypeID)))
		if rs.LogicalType != 0 {
			bh.writeU64(uint64(s.lookupType(rs.LogicalType)))
		} else {
			bh.writeU64(0)
		}
		bh.writeU64(uint64(rs.Sign))
	}
}

func (s *shardHashScratch) writeGlobal(sym string, typeID TypeID, link Linkage, vis Visibility, tls TLSModel, extDecl bool, align int32, isConst, unnamed bool, section string, data []byte, relocs []Reloc) {
	bh := &s.bh
	bh.writeStr(sym)
	bh.writeU64(uint64(typeID))
	bh.writeU64(uint64(link))
	bh.writeU64(uint64(vis))
	bh.writeU64(uint64(tls))
	bh.writeBool(extDecl)
	bh.writeU64(uint64(align))
	bh.writeBool(isConst)
	bh.writeBool(unnamed)
	bh.writeStr(section)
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

func (s *shardHashScratch) writeFunc(f *Func, link Linkage, vis Visibility, includeBody, hasShardDebug bool) {
	bh := &s.bh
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
	s.writeRemappedFuncSig(f.Spec.Sig)

	if !includeBody {
		bh.writeU64(0) // NumBlocks
		bh.writeU64(0) // len(callSigs)
		return
	}
	bh.writeU64(uint64(len(f.blocks)))
	for bi := range f.blocks {
		b := &f.blocks[bi]
		bh.writeU64(uint64(b.kind))
		bh.writeU64(uint64(len(b.values)))
		for _, vid := range b.values {
			v := &f.values[vid]
			bh.writeU64(uint64(v.Op))
			bh.writeU64(uint64(s.lookupType(v.TypeID)))
			bh.writeU64(uint64(v.AuxInt))
			bh.writeStr(v.AuxSym)
			bh.writeU64(uint64(v.Flags))
			if hasShardDebug {
				bh.writeU64(uint64(s.lookupDebugFile(v.Loc.FileIdx)))
				bh.writeU64(uint64(v.Loc.Line))
				bh.writeU64(uint64(v.Loc.Col))
				bh.writeU64(uint64(v.InlSite))
			}
			bh.writeU64(uint64(v.argLen))
			args := f.args[v.argOff : v.argOff+uint32(v.argLen)]
			for _, aid := range args {
				bh.writeU64(uint64(aid))
			}
		}
		bh.writeU64(uint64(len(b.controls)))
		for _, cid := range b.controls {
			bh.writeU64(uint64(cid))
		}
		bh.writeU64(uint64(len(b.succs)))
		for _, sid := range b.succs {
			bh.writeU64(uint64(sid))
		}
		bh.writeU64(uint64(len(b.swCases)))
		for _, cv := range b.swCases {
			bh.writeU64(uint64(cv))
		}
		if hasShardDebug {
			bh.writeU64(uint64(s.lookupDebugFile(b.termLoc.FileIdx)))
			bh.writeU64(uint64(b.termLoc.Line))
			bh.writeU64(uint64(b.termLoc.Col))
			bh.writeU64(uint64(b.termInl))
		}
	}
	bh.writeU64(uint64(len(f.callSigs)))
	if len(f.callSigs) > 0 {
		s.callSigIDs = s.callSigIDs[:0]
		for id := range f.callSigs {
			s.callSigIDs = append(s.callSigIDs, id)
		}
		slices.Sort(s.callSigIDs)
		for _, id := range s.callSigIDs {
			bh.writeU64(uint64(id))
			s.writeRemappedFuncSig(f.callSigs[id])
		}
	}
}

// hashPlannedShard computes the exact canonical SHA-256 digest matching
// MaterializeShard(plan, idx).ComputeHash() directly over the read-only source
// CGU without cloning blocks, values, operand arenas, global payloads, or debug info.
//
// IMPORTANT: The wire format streamed in Pass 2 MUST stay bit-for-bit in sync
// with (*CGU).ComputeHash in internal/lir/hash.go. Any field addition,
// reordering, or format change must be mirrored in both functions (and bump
// cguHashDomainTag in internal/lir/hash.go).
func hashPlannedShard(src *CGU, entry *ShardPlanEntry, promotedSym map[string]bool, s *shardHashScratch) [32]byte {
	s.reset()

	// Pass 1: Simulate deterministic type & debug-table remapping in exact
	// MaterializeShard order.
	for _, gi := range entry.globalIndices {
		s.remapType(src.Globals[gi].TypeID)
	}
	for _, gi := range entry.repGlobalIndices {
		s.remapType(src.Globals[gi].TypeID)
	}
	for _, gi := range entry.extGlobalIndices {
		s.remapType(src.Globals[gi].TypeID)
	}
	for _, fi := range entry.funcIndices {
		s.remapFuncBodyTypes(src.Funcs[fi])
	}
	for _, fi := range entry.helperIndices {
		s.remapFuncBodyTypes(src.Funcs[fi])
	}
	for _, fi := range entry.declIndices {
		s.remapFuncSigTypes(src.Funcs[fi].Spec.Sig)
	}

	hasShardDebug := src.Debug != nil && len(entry.debugSubprogIdxs) > 0
	if hasShardDebug {
		for _, spIdx := range entry.debugSubprogIdxs {
			sp := &src.Debug.Subprograms[spIdx]
			s.mapDebugFile(sp.Loc.FileIdx)
			s.mapDebugType(sp.RetDebugType)
			for i := range sp.Vars {
				dv := &sp.Vars[i]
				s.remapType(dv.TypeID)
				s.mapDebugType(dv.DebugType)
				s.mapDebugFile(dv.Loc.FileIdx)
			}
			for i := range sp.InlSites {
				inl := &sp.InlSites[i]
				s.mapDebugFile(inl.CalleeLoc.FileIdx)
				s.mapDebugFile(inl.CallLoc.FileIdx)
			}
		}
		remapFuncDebugLocs := func(f *Func) {
			for vi := range f.values {
				s.mapDebugFile(f.values[vi].Loc.FileIdx)
			}
			for bi := range f.blocks {
				s.mapDebugFile(f.blocks[bi].termLoc.FileIdx)
			}
			if f.DebugMeta != nil {
				s.mapDebugFile(f.DebugMeta.Loc.FileIdx)
				s.mapDebugType(f.DebugMeta.RetDebugType)
				for vi := range f.DebugMeta.Vars {
					s.mapDebugFile(f.DebugMeta.Vars[vi].Loc.FileIdx)
					s.mapDebugType(f.DebugMeta.Vars[vi].DebugType)
				}
				for ii := range f.DebugMeta.InlSites {
					s.mapDebugFile(f.DebugMeta.InlSites[ii].CalleeLoc.FileIdx)
					s.mapDebugFile(f.DebugMeta.InlSites[ii].CallLoc.FileIdx)
				}
			}
		}
		for _, fi := range entry.funcIndices {
			remapFuncDebugLocs(src.Funcs[fi])
		}
		for _, fi := range entry.helperIndices {
			remapFuncDebugLocs(src.Funcs[fi])
		}
	}

	// Pass 2: Stream exact canonical CGU.ComputeHash() byte representation.
	bh := &s.bh
	bh.writeBytes([]byte(cguHashDomainTag))
	bh.writeStr(entry.ID)
	bh.writeU64(uint64(src.AddrSize))
	bh.writeU64(uint64(len(s.vtypes)))
	for ti := range s.vtypes {
		r := &s.vtypes[ti]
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

	totalGlobals := len(entry.globalIndices) + len(entry.repGlobalIndices) + len(entry.extGlobalIndices)
	bh.writeU64(uint64(totalGlobals))
	for _, gi := range entry.globalIndices {
		g := &src.Globals[gi]
		link, vis := promotedDefLinkVis(g.Linkage, g.Vis, promotedSym[g.Sym])
		s.writeGlobal(g.Sym, s.lookupType(g.TypeID), link, vis, g.TLSModel, g.ExternDecl, g.Align, g.Const, g.UnnamedAddr, g.Section, g.Data, g.Relocs)
	}
	for _, gi := range entry.repGlobalIndices {
		g := &src.Globals[gi]
		s.writeGlobal(g.Sym, s.lookupType(g.TypeID), g.Linkage, g.Vis, g.TLSModel, g.ExternDecl, g.Align, g.Const, g.UnnamedAddr, g.Section, g.Data, g.Relocs)
	}
	for k, gi := range entry.extGlobalIndices {
		g := &src.Globals[gi]
		if !entry.extGlobalIsTLSRef[k] {
			s.writeGlobal(g.Sym, s.lookupType(g.TypeID), g.Linkage, g.Vis, g.TLSModel, g.ExternDecl, g.Align, g.Const, g.UnnamedAddr, g.Section, nil, nil)
			continue
		}
		vis := g.Vis
		if g.Linkage == LinkInternal || g.Linkage == LinkPrivate {
			vis = VisHidden
		}
		s.writeGlobal(g.Sym, s.lookupType(g.TypeID), LinkExternal, vis, g.TLSModel, true, g.Align, g.Const, false, g.Section, nil, nil)
	}

	totalFuncs := len(entry.funcIndices) + len(entry.helperIndices) + len(entry.declIndices)
	bh.writeU64(uint64(totalFuncs))
	for _, fi := range entry.funcIndices {
		f := src.Funcs[fi]
		link, vis := promotedDefLinkVis(f.Spec.Linkage, f.Spec.Vis, promotedSym[f.Spec.Sym])
		s.writeFunc(f, link, vis, true, hasShardDebug)
	}
	for _, fi := range entry.helperIndices {
		f := src.Funcs[fi]
		s.writeFunc(f, f.Spec.Linkage, f.Spec.Vis, true, hasShardDebug)
	}
	for _, fi := range entry.declIndices {
		f := src.Funcs[fi]
		link, vis := declLinkVis(f.Spec.Linkage, f.Spec.Vis)
		s.writeFunc(f, link, vis, false, hasShardDebug)
	}

	if !hasShardDebug {
		bh.writeU64(0)
	} else {
		d := src.Debug
		bh.writeU64(1)
		bh.writeStr(d.Producer)
		bh.writeStr(entry.ID) // UnitName rewritten to shard ID
		bh.writeStr(d.Triple)
		bh.writeStr(d.GOOS)
		bh.writeStr(d.GOARCH)
		bh.writeU64(uint64(d.AddrSize))
		bh.writeU64(uint64(d.DWARFVersion))
		bh.writeBool(d.SplitDWARF)
		bh.writeBool(d.UseDWARFEH)
		bh.writeU64(uint64(len(s.files)))
		for _, fpath := range s.files {
			bh.writeStr(fpath)
		}
		bh.writeU64(uint64(len(s.dbgTypes)))
		for ti := range s.dbgTypes {
			dt := &s.dbgTypes[ti]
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
		bh.writeU64(uint64(len(entry.debugSubprogIdxs)))
		for _, spIdx := range entry.debugSubprogIdxs {
			sp := &d.Subprograms[spIdx]
			bh.writeStr(sp.Sym)
			bh.writeStr(sp.Name)
			bh.writeStr(sp.LinkageName)
			bh.writeBool(sp.IsDefined)
			bh.writeBool(sp.IsArtificial)
			bh.writeBool(sp.UsesCoroFrame)
			bh.writeU64(uint64(s.lookupDebugFile(sp.Loc.FileIdx)))
			bh.writeU64(uint64(sp.Loc.Line))
			bh.writeU64(uint64(sp.Loc.Col))
			bh.writeU64(uint64(sp.Line))
			bh.writeU64(uint64(s.lookupDebugType(sp.RetDebugType)))
			bh.writeU64(uint64(len(sp.Vars)))
			for i := range sp.Vars {
				dv := &sp.Vars[i]
				bh.writeStr(dv.Name)
				bh.writeU64(uint64(s.lookupType(dv.TypeID)))
				bh.writeU64(uint64(s.lookupDebugType(dv.DebugType)))
				bh.writeU64(uint64(dv.ArgIdx))
				bh.writeU64(uint64(s.lookupDebugFile(dv.Loc.FileIdx)))
				bh.writeU64(uint64(dv.Loc.Line))
				bh.writeU64(uint64(dv.Loc.Col))
				bh.writeU64(uint64(dv.LocKind))
				bh.writeU64(uint64(dv.ValueID))
				bh.writeU64(uint64(dv.Offset))
			}
			bh.writeU64(uint64(len(sp.InlSites)))
			for i := range sp.InlSites {
				inl := &sp.InlSites[i]
				bh.writeStr(inl.CalleeSym)
				bh.writeU64(uint64(s.lookupDebugFile(inl.CalleeLoc.FileIdx)))
				bh.writeU64(uint64(inl.CalleeLoc.Line))
				bh.writeU64(uint64(inl.CalleeLoc.Col))
				bh.writeU64(uint64(s.lookupDebugFile(inl.CallLoc.FileIdx)))
				bh.writeU64(uint64(inl.CallLoc.Line))
				bh.writeU64(uint64(inl.CallLoc.Col))
				bh.writeU64(uint64(inl.Parent))
				bh.writeU64(uint64(inl.CallVal))
				bh.writeU64(uint64(inl.Line))
			}
		}
	}

	bh.flush()
	var out [32]byte
	bh.h.Sum(out[:0])
	return out
}
