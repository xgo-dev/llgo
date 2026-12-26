package goir

import (
	"encoding/binary"
	"errors"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

var exportIRMagic = [8]byte{'L', 'L', 'G', 'O', 'X', 'I', 'R', 4}

// EncodeExportedBodies encodes a compact, self-contained binary snapshot of
// pkg's cross-package Stage 4 surface: full SSA bodies for symbols in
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

	type encFunc struct {
		rec      *funcData
		withBody bool
	}
	funcs := make([]encFunc, 0, len(pkg.funcs))
	for _, rec := range pkg.funcs {
		if rec == nil || len(rec.blocks) == 0 {
			continue
		}
		withBody := inlineSyms != nil && inlineSyms[rec.sym]
		funcs = append(funcs, encFunc{rec: rec, withBody: withBody})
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
			}
			for _, inl := range rec.inlSites {
				internFile(inl.CalleeLoc.FileIdx)
				internFile(inl.CallLoc.FileIdx)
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

	buf := make([]byte, 0, 4096)
	putUvar := func(v uint64) { buf = binary.AppendUvarint(buf, v) }
	putVar := func(v int64) { buf = binary.AppendVarint(buf, v) }
	putStr := func(s string) {
		putUvar(uint64(len(s)))
		buf = append(buf, s...)
	}

	buf = append(buf, exportIRMagic[:]...)
	putStr(pkg.pkgPath)
	ws, as := pkg.layoutWidths()
	buf = append(buf, byte(ws), byte(as))

	// Types table (1..len(typeQueue)).
	putUvar(uint64(len(typeQueue)))
	for _, oldID := range typeQueue {
		tr := &pkg.types[oldID]
		buf = append(buf, byte(tr.kind))
		putStr(tr.name)
		putVar(tr.size)
		putVar(tr.align)
		var flags byte
		if tr.hostLayout {
			flags |= 1 << 0
		}
		if tr.incomplete {
			flags |= 1 << 1
		}
		if tr.variadic {
			flags |= 1 << 2
		}
		if tr.hasPtrs {
			flags |= 1 << 3
		}
		buf = append(buf, flags, byte(tr.callConv), tr.chanDir)
		switch tr.kind {
		case TypePointer, TypeSlice, TypeChan:
			putUvar(uint64(typeRemap[tr.elemID]))
		case TypeArray, TypeVector:
			putUvar(uint64(typeRemap[tr.elemID]))
			putVar(tr.arrayLen)
		case TypeMap:
			putUvar(uint64(typeRemap[tr.keyID]))
			putUvar(uint64(typeRemap[tr.elemID]))
		case TypeStruct:
			putUvar(uint64(len(tr.fields)))
			for _, f := range tr.fields {
				putStr(f.Name)
				putStr(f.PkgPath)
				putUvar(uint64(typeRemap[f.TypeID]))
				putVar(f.Offset)
				if f.Embedded {
					buf = append(buf, 1)
				} else {
					buf = append(buf, 0)
				}
				putStr(f.Tag)
			}
		case TypeInterface:
			putUvar(uint64(len(tr.methods)))
			for _, m := range tr.methods {
				putStr(m.Name)
				putStr(m.PkgPath)
				putUvar(uint64(typeRemap[m.SigID]))
			}
		case TypeFunc:
			putUvar(uint64(len(tr.params)))
			for _, pid := range tr.params {
				putUvar(uint64(typeRemap[pid]))
			}
			putUvar(uint64(len(tr.results)))
			for _, rid := range tr.results {
				putUvar(uint64(typeRemap[rid]))
			}
		case TypeTuple:
			putUvar(uint64(len(tr.tupleElems)))
			for _, eid := range tr.tupleElems {
				putUvar(uint64(typeRemap[eid]))
			}
		}
	}

	// Symbols table (1..len(symList)-1; index 0 is "").
	putUvar(uint64(len(symList) - 1))
	for _, s := range symList[1:] {
		putStr(s)
	}

	// Source files table (1-based FileIdx).
	putUvar(uint64(len(fileList)))
	for _, f := range fileList {
		putStr(f)
	}

	// Declared Go package names table (sorted pkgPath -> pkg.Name()).
	if len(pkg.pkgNames) == 0 {
		putUvar(0)
	} else {
		paths := make([]string, 0, len(pkg.pkgNames))
		for path := range pkg.pkgNames {
			paths = append(paths, path)
		}
		slices.Sort(paths)
		putUvar(uint64(len(paths)))
		for _, path := range paths {
			putStr(path)
			putStr(pkg.pkgNames[path])
		}
	}

	putLoc := func(loc SrcLoc) {
		r := remapLoc(loc)
		putUvar(uint64(r.FileIdx))
		putUvar(uint64(r.Line))
		putUvar(uint64(r.Col))
	}

	// Functions table.
	putUvar(uint64(len(funcs)))
	for _, ef := range funcs {
		rec := ef.rec
		putStr(rec.sym)
		putUvar(uint64(typeRemap[rec.sigID]))
		putUvar(uint64(rec.policy))
		putStr(rec.targetFeatures)
		putLoc(rec.loc)
		if !ef.withBody {
			buf = append(buf, 0)
			continue
		}
		buf = append(buf, 1)

		// Args arena.
		putUvar(uint64(len(rec.args)))
		for _, a := range rec.args {
			putUvar(uint64(a))
		}

		// Values arena (indices 1..len-1; index 0 is NoValue sentinel).
		nVals := max(len(rec.values)-1, 0)
		putUvar(uint64(nVals))
		for i := 1; i < len(rec.values); i++ {
			vd := &rec.values[i]
			putUvar(uint64(vd.blockID))
			putUvar(uint64(vd.op))
			putUvar(uint64(typeRemap[vd.typeID]))

			var auxSym SymID
			if vd.op.usesAuxSym() && pkg.validSymID(vd.auxSym) {
				auxSym = symMap[pkg.symbols[vd.auxSym]]
			}
			var auxType TypeID
			if vd.op.usesAuxType() && vd.auxType != 0 && pkg.validTypeID(vd.auxType) {
				auxType = typeRemap[vd.auxType]
			}

			var mask byte
			if vd.mem != ssa.NoValue {
				mask |= 1 << 0
			}
			if vd.argLen != 0 {
				mask |= 1 << 1
			}
			if vd.flags != 0 {
				mask |= 1 << 2
			}
			if vd.auxInt != 0 {
				mask |= 1 << 3
			}
			if auxSym != 0 {
				mask |= 1 << 4
			}
			if auxType != 0 {
				mask |= 1 << 5
			}
			if vd.loc.FileIdx != 0 || vd.loc.Line != 0 || vd.loc.Col != 0 {
				mask |= 1 << 6
			}
			if vd.inlSite != 0 {
				mask |= 1 << 7
			}
			buf = append(buf, mask)
			if mask&(1<<0) != 0 {
				putUvar(uint64(vd.mem))
			}
			if mask&(1<<1) != 0 {
				putUvar(uint64(vd.argOff))
				putUvar(uint64(vd.argLen))
			}
			if mask&(1<<2) != 0 {
				putUvar(uint64(vd.flags))
			}
			if mask&(1<<3) != 0 {
				putVar(vd.auxInt)
			}
			if mask&(1<<4) != 0 {
				putUvar(uint64(auxSym))
			}
			if mask&(1<<5) != 0 {
				putUvar(uint64(auxType))
			}
			if mask&(1<<6) != 0 {
				putLoc(vd.loc)
			}
			if mask&(1<<7) != 0 {
				putUvar(uint64(vd.inlSite))
			}
		}

		// Blocks arena.
		putUvar(uint64(len(rec.blocks)))
		for bi := range rec.blocks {
			b := &rec.blocks[bi]
			buf = append(buf, byte(b.kind))
			putUvar(uint64(len(b.preds)))
			for _, e := range b.preds {
				putUvar(uint64(e.b))
				putUvar(uint64(e.i))
			}
			putUvar(uint64(len(b.succs)))
			for _, e := range b.succs {
				putUvar(uint64(e.b))
				putUvar(uint64(e.i))
			}
			putUvar(uint64(len(b.values)))
			for _, vid := range b.values {
				putUvar(uint64(vid))
			}
			putUvar(uint64(len(b.controls)))
			for _, cid := range b.controls {
				putUvar(uint64(cid))
			}
			putUvar(uint64(len(b.swCases)))
			for _, sc := range b.swCases {
				putVar(sc)
			}
			putLoc(b.termLoc)
			putUvar(uint64(b.termInl))
		}

		// Logical variable debug descriptors and inlined call-site chains.
		putUvar(uint64(len(rec.vars)))
		for _, vdbg := range rec.vars {
			putStr(vdbg.Name)
			putUvar(uint64(typeRemap[vdbg.TypeID]))
			putVar(int64(vdbg.ArgIdx))
			putLoc(vdbg.Loc)
			putUvar(uint64(vdbg.ValueID))
			if vdbg.IsAddr {
				buf = append(buf, 1)
			} else {
				buf = append(buf, 0)
			}
		}
		putUvar(uint64(len(rec.inlSites)))
		for _, inl := range rec.inlSites {
			putStr(inl.CalleeSym)
			putLoc(inl.CalleeLoc)
			putLoc(inl.CallLoc)
			putVar(int64(inl.Parent))
		}
	}
	return buf, nil
}
