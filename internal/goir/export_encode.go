package goir

import (
	"errors"
	"slices"

	"github.com/xgo-dev/llgo/internal/bincodec"
	"github.com/xgo-dev/llgo/internal/ssa"
)

var exportIRMagic = [8]byte{'L', 'L', 'G', 'O', 'X', 'I', 'R', 7}

// irTables describes a projection of the package arenas. Cross-package
// exports keep signatures for all definitions, selected bodies, and the
// types, symbols and files they reference. Complete snapshots preserve
// arena IDs, including symbol zero. Both formats leave TypeMem (ID 0) implicit.
type irTables struct {
	types, typeRemap []TypeID
	symbols, files   []string
	funcs            []encodedFunc
	remapLoc         func(SrcLoc) SrcLoc
	symMap           map[string]SymID
}

type encodedFunc struct {
	rec      *funcData
	withBody bool
}

// EncodeExportedBodies encodes a compact, self-contained binary snapshot of
// pkg's cross-package optimization surface: full SSA bodies for symbols in
// inlineSyms (typically RawSummary InlineCandidate functions) plus
// signature-only declarations for all other defined functions in pkg so
// cross-package inlining and devirtualization can resolve callees without
// re-parsing or re-typechecking the dependency package from source.
func EncodeExportedBodies(pkg *Package, inlineSyms map[string]bool) ([]byte, error) {
	if pkg == nil {
		return nil, errors.New("goir: EncodeExportedBodies called on nil package")
	}

	// Compact remapping tables for reachable types (0 = TypeMem) and symbols (0 = "").
	typeRemap := make([]TypeID, len(pkg.types))
	typeQueue := make([]TypeID, 0, 64)
	visitType := func(oldID TypeID) TypeID {
		if oldID == 0 || !pkg.validTypeID(oldID) {
			return 0
		}
		if mapped := typeRemap[oldID]; mapped != 0 {
			return mapped
		}
		newID := TypeID(len(typeQueue) + 1)
		typeRemap[oldID] = newID
		typeQueue = append(typeQueue, oldID)
		return newID
	}

	symList := make([]string, 1, 64) // index 0 reserved for ""
	symMap := make(map[string]SymID, 64)
	internSym := func(s string) SymID {
		if s == "" {
			return 0
		}
		if id, ok := symMap[s]; ok {
			return id
		}
		id := SymID(len(symList))
		symList = append(symList, s)
		symMap[s] = id
		return id
	}

	fileList := make([]string, 0, 16)
	fileMap := make(map[string]uint32, 16)
	internFile := func(oldIdx uint32) uint32 {
		if oldIdx == 0 {
			return 0
		}
		name := pkg.SrcFile(oldIdx)
		if name == "" {
			return 0
		}
		if id, ok := fileMap[name]; ok {
			return id
		}
		id := uint32(len(fileList) + 1)
		fileList = append(fileList, name)
		fileMap[name] = id
		return id
	}
	remapLoc := func(loc SrcLoc) SrcLoc {
		if loc.FileIdx == 0 && loc.Line == 0 && loc.Col == 0 {
			return SrcLoc{}
		}
		return SrcLoc{FileIdx: internFile(loc.FileIdx), Line: loc.Line, Col: loc.Col}
	}

	funcs := make([]encodedFunc, 0, len(pkg.funcs))
	for _, rec := range pkg.funcs {
		if rec == nil || len(rec.blocks) == 0 {
			continue
		}
		withBody := inlineSyms != nil && inlineSyms[rec.sym]
		funcs = append(funcs, encodedFunc{rec: rec, withBody: withBody})
		visitType(rec.sigID)
		internFile(rec.loc.FileIdx)
		if withBody {
			for i := 1; i < len(rec.values); i++ {
				vd := &rec.values[i]
				visitType(vd.typeID)
				if vd.op.usesAuxType() && vd.auxType != 0 {
					visitType(vd.auxType)
				}
				if vd.op.usesAuxSym() && pkg.validSymID(vd.auxSym) {
					internSym(pkg.symbols[vd.auxSym])
				}
				internFile(vd.loc.FileIdx)
			}
			for bi := range rec.blocks {
				internFile(rec.blocks[bi].termLoc.FileIdx)
			}
			for _, vdbg := range rec.vars {
				visitType(vdbg.TypeID)
				internFile(vdbg.Loc.FileIdx)
				for _, u := range vdbg.Updates {
					internFile(u.Loc.FileIdx)
				}
			}
			for _, inl := range rec.inlSites {
				internFile(inl.CalleeLoc.FileIdx)
				internFile(inl.CallLoc.FileIdx)
			}
			for _, sc := range rec.scopes {
				internFile(sc.Loc.FileIdx)
			}
		}
	}

	// Transitive closure over reachable types.
	for qi := 0; qi < len(typeQueue); qi++ {
		tr := &pkg.types[typeQueue[qi]]
		switch tr.kind {
		case TypePointer, TypeArray, TypeSlice, TypeChan, TypeVector:
			visitType(tr.elemID)
		case TypeMap:
			visitType(tr.keyID)
			visitType(tr.elemID)
		case TypeStruct:
			for _, f := range tr.fields {
				visitType(f.TypeID)
			}
		case TypeInterface:
			for _, m := range tr.methods {
				visitType(m.SigID)
			}
		case TypeFunc:
			for _, pid := range tr.params {
				visitType(pid)
			}
			for _, rid := range tr.results {
				visitType(rid)
			}
		case TypeTuple:
			for _, eid := range tr.tupleElems {
				visitType(eid)
			}
		}
	}

	enc := bincodec.NewEncoder(4096)
	enc.WriteRaw(exportIRMagic[:])
	encodeIR(enc, pkg, irTables{
		types: typeQueue, typeRemap: typeRemap,
		symbols: symList[1:], files: fileList, funcs: funcs,
		remapLoc: remapLoc, symMap: symMap,
	})
	return enc.Bytes()
}

// encodeIR shares the type and SSA format between the two codecs. Only
// compact exports renumber symbols, types and source locations.
func encodeIR(enc *bincodec.Encoder, pkg *Package, t irTables) {
	full := t.symMap == nil
	typeRemap := t.typeRemap
	enc.WriteString(pkg.pkgPath)
	ws, as := pkg.layoutWidths()
	enc.WriteUint8(byte(ws))
	enc.WriteUint8(byte(as))

	// Types table. ID zero is always the implicit TypeMem.
	enc.WriteUvarint(uint64(len(t.types)))
	for _, oldID := range t.types {
		tr := &pkg.types[oldID]
		enc.WriteUint8(byte(tr.kind))
		enc.WriteString(tr.name)
		enc.WriteVarint(tr.size)
		enc.WriteVarint(tr.align)
		enc.WriteUint8(bincodec.PackBits8(tr.hostLayout, tr.incomplete, tr.variadic, tr.hasPtrs, tr.notInHeap, tr.hasAnyPtr))
		enc.WriteUint8(byte(tr.callConv))
		enc.WriteUint8(tr.chanDir)
		switch tr.kind {
		case TypePointer, TypeSlice, TypeChan:
			enc.WriteUvarint(uint64(typeRemap[tr.elemID]))
		case TypeArray, TypeVector:
			enc.WriteUvarint(uint64(typeRemap[tr.elemID]))
			enc.WriteVarint(tr.arrayLen)
		case TypeMap:
			enc.WriteUvarint(uint64(typeRemap[tr.keyID]))
			enc.WriteUvarint(uint64(typeRemap[tr.elemID]))
		case TypeStruct:
			enc.WriteUvarint(uint64(len(tr.fields)))
			for _, f := range tr.fields {
				enc.WriteString(f.Name)
				enc.WriteString(f.PkgPath)
				enc.WriteUvarint(uint64(typeRemap[f.TypeID]))
				enc.WriteVarint(f.Offset)
				enc.WriteBool(f.Embedded)
				enc.WriteString(f.Tag)
			}
		case TypeInterface:
			enc.WriteUvarint(uint64(len(tr.methods)))
			for _, m := range tr.methods {
				enc.WriteString(m.Name)
				enc.WriteString(m.PkgPath)
				enc.WriteUvarint(uint64(typeRemap[m.SigID]))
			}
		case TypeFunc:
			enc.WriteUvarint(uint64(len(tr.params)))
			for _, pid := range tr.params {
				enc.WriteUvarint(uint64(typeRemap[pid]))
			}
			enc.WriteUvarint(uint64(len(tr.results)))
			for _, rid := range tr.results {
				enc.WriteUvarint(uint64(typeRemap[rid]))
			}
		case TypeTuple:
			enc.WriteUvarint(uint64(len(tr.tupleElems)))
			for _, eid := range tr.tupleElems {
				enc.WriteUvarint(uint64(typeRemap[eid]))
			}
		}
	}

	// Only compact exports have an implicit empty string at index zero.
	enc.WriteUvarint(uint64(len(t.symbols)))
	for _, s := range t.symbols {
		enc.WriteString(s)
	}

	// Source files table (1-based FileIdx).
	enc.WriteUvarint(uint64(len(t.files)))
	for _, f := range t.files {
		enc.WriteString(f)
	}

	// Declared Go package names table (sorted pkgPath -> pkg.Name()).
	if len(pkg.pkgNames) == 0 {
		enc.WriteUvarint(0)
	} else {
		paths := make([]string, 0, len(pkg.pkgNames))
		for path := range pkg.pkgNames {
			paths = append(paths, path)
		}
		slices.Sort(paths)
		enc.WriteUvarint(uint64(len(paths)))
		for _, path := range paths {
			enc.WriteString(path)
			enc.WriteString(pkg.pkgNames[path])
		}
	}

	writeLoc := func(loc SrcLoc) {
		r := t.remapLoc(loc)
		enc.WriteUvarint(uint64(r.FileIdx))
		enc.WriteUvarint(uint64(r.Line))
		enc.WriteUvarint(uint64(r.Col))
	}

	// Functions table.
	enc.WriteUvarint(uint64(len(t.funcs)))
	for _, ef := range t.funcs {
		rec := ef.rec
		enc.WriteString(rec.sym)
		enc.WriteUvarint(uint64(typeRemap[rec.sigID]))
		enc.WriteUvarint(uint64(rec.policy))
		enc.WriteString(rec.targetFeatures)
		writeLoc(rec.loc)
		enc.WriteBool(ef.withBody)
		if !ef.withBody {
			continue
		}

		// Lexical block scopes (written before values/blocks so functions
		// without nested lexical scopes carry zero per-value/block overhead).
		hasScopes := len(rec.scopes) > 0
		enc.WriteUvarint(uint64(len(rec.scopes)))
		for _, sc := range rec.scopes {
			enc.WriteVarint(int64(sc.Parent))
			writeLoc(sc.Loc)
		}

		// Args arena.
		enc.WriteUvarint(uint64(len(rec.args)))
		for _, a := range rec.args {
			enc.WriteUvarint(uint64(a))
		}

		// Values arena (indices 1..len-1; index 0 is NoValue sentinel).
		nVals := max(len(rec.values)-1, 0)
		enc.WriteUvarint(uint64(nVals))
		for i := 1; i < len(rec.values); i++ {
			vd := &rec.values[i]
			enc.WriteUvarint(uint64(vd.blockID))
			enc.WriteUvarint(uint64(vd.op))
			enc.WriteUvarint(uint64(typeRemap[vd.typeID]))

			var auxSym SymID
			var auxType TypeID
			if full {
				auxSym, auxType = vd.auxSym, vd.auxType
			} else {
				if vd.op.usesAuxSym() && pkg.validSymID(vd.auxSym) {
					auxSym = t.symMap[pkg.symbols[vd.auxSym]]
				}
				if vd.op.usesAuxType() && vd.auxType != 0 && pkg.validTypeID(vd.auxType) {
					auxType = typeRemap[vd.auxType]
				}
			}

			mask := bincodec.PackBits8(
				vd.mem != ssa.NoValue,
				vd.argLen != 0 || (full && vd.argOff != 0),
				vd.flags != 0,
				vd.auxInt != 0,
				auxSym != 0,
				auxType != 0,
				vd.loc.FileIdx != 0 || vd.loc.Line != 0 || vd.loc.Col != 0,
				vd.inlSite != 0,
			)
			enc.WriteUint8(mask)
			if mask&(1<<0) != 0 {
				enc.WriteUvarint(uint64(vd.mem))
			}
			if mask&(1<<1) != 0 {
				enc.WriteUvarint(uint64(vd.argOff))
				enc.WriteUvarint(uint64(vd.argLen))
			}
			if mask&(1<<2) != 0 {
				enc.WriteUvarint(uint64(vd.flags))
			}
			if mask&(1<<3) != 0 {
				enc.WriteVarint(vd.auxInt)
			}
			if mask&(1<<4) != 0 {
				enc.WriteUvarint(uint64(auxSym))
			}
			if mask&(1<<5) != 0 {
				enc.WriteUvarint(uint64(auxType))
			}
			if mask&(1<<6) != 0 {
				writeLoc(vd.loc)
			}
			if mask&(1<<7) != 0 {
				enc.WriteUvarint(uint64(vd.inlSite))
			}
			if hasScopes {
				enc.WriteUvarint(uint64(vd.scope))
			}
		}

		// Blocks arena.
		enc.WriteUvarint(uint64(len(rec.blocks)))
		for bi := range rec.blocks {
			b := &rec.blocks[bi]
			enc.WriteUint8(byte(b.kind))
			enc.WriteUvarint(uint64(len(b.preds)))
			for _, e := range b.preds {
				enc.WriteUvarint(uint64(e.b))
				enc.WriteUvarint(uint64(e.i))
			}
			enc.WriteUvarint(uint64(len(b.succs)))
			for _, e := range b.succs {
				enc.WriteUvarint(uint64(e.b))
				enc.WriteUvarint(uint64(e.i))
			}
			enc.WriteUvarint(uint64(len(b.values)))
			for _, vid := range b.values {
				enc.WriteUvarint(uint64(vid))
			}
			enc.WriteUvarint(uint64(len(b.controls)))
			for _, cid := range b.controls {
				enc.WriteUvarint(uint64(cid))
			}
			enc.WriteUvarint(uint64(len(b.swCases)))
			for _, sc := range b.swCases {
				enc.WriteVarint(sc)
			}
			writeLoc(b.termLoc)
			enc.WriteUvarint(uint64(b.termInl))
			if hasScopes {
				enc.WriteUvarint(uint64(b.termScope))
			}
		}

		// Logical variable debug descriptors and inlined call-site chains.
		enc.WriteUvarint(uint64(len(rec.vars)))
		for _, vdbg := range rec.vars {
			enc.WriteString(vdbg.Name)
			enc.WriteUvarint(uint64(typeRemap[vdbg.TypeID]))
			enc.WriteVarint(int64(vdbg.ArgIdx))
			writeLoc(vdbg.Loc)
			enc.WriteUvarint(uint64(vdbg.Scope))
			enc.WriteUvarint(uint64(vdbg.ValueID))
			enc.WriteBool(vdbg.IsAddr)
			enc.WriteUvarint(uint64(len(vdbg.Updates)))
			for _, u := range vdbg.Updates {
				enc.WriteUvarint(uint64(u.ValueID))
				var uflags uint8
				if u.Before {
					uflags |= 1 << 0
				}
				if u.AtBlockEnd {
					uflags |= 1 << 1
				}
				enc.WriteUint8(uflags)
				if u.AtBlockEnd {
					enc.WriteUvarint(uint64(u.AnchorBlk))
				} else {
					enc.WriteUvarint(uint64(u.AnchorID))
				}
				writeLoc(u.Loc)
				enc.WriteUvarint(uint64(u.Scope))
			}
		}
		enc.WriteUvarint(uint64(len(rec.inlSites)))
		for _, inl := range rec.inlSites {
			enc.WriteString(inl.CalleeSym)
			writeLoc(inl.CalleeLoc)
			writeLoc(inl.CallLoc)
			enc.WriteVarint(int64(inl.Parent))
			enc.WriteUvarint(uint64(inl.CallScope))
		}
	}
}
