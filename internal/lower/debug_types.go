package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (pl *pkgLowerer) mapLoc(loc goir.SrcLoc) lir.SrcLoc {
	if !pl.opts.DebugInfo || (loc.FileIdx == 0 && loc.Line == 0 && loc.Col == 0) {
		return lir.SrcLoc{}
	}
	var fidx uint32
	if loc.FileIdx != 0 {
		if mapped, ok := pl.srcFileMap[loc.FileIdx]; ok {
			fidx = mapped
		} else {
			path := pl.pkg.SrcFile(loc.FileIdx)
			fidx = pl.cgu.InternSrcFile(path)
			pl.srcFileMap[loc.FileIdx] = fidx
		}
	}
	return lir.SrcLoc{FileIdx: fidx, Line: loc.Line, Col: loc.Col}
}

func shortDebugTypeName(name string) string {
	if name == "" {
		return ""
	}
	// Strip package path prefix (e.g. "example.com/pkg.Pair" -> "Pair") so
	// DW_LANG_C expression evaluation in LLDB/GDB recognizes struct names.
	s := name
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 && idx+1 < len(s) {
		cand := s[idx+1:]
		if !strings.ContainsAny(cand, "[]*(){}, ") {
			return cand
		}
	}
	return s
}

func (pl *pkgLowerer) debugBasicType(name string, size, align int64, enc lir.DebugEncoding) lir.DebugTypeID {
	key := fmt.Sprintf("basic:%s:%d:%d", name, size, enc)
	if id, ok := pl.synthDebugTypes[key]; ok {
		return id
	}
	id := pl.cgu.AddDebugType(lir.DebugType{
		Kind:       lir.DebugTypeBasic,
		Name:       name,
		SizeBytes:  size,
		AlignBytes: align,
		Encoding:   enc,
	})
	pl.synthDebugTypes[key] = id
	return id
}

func (pl *pkgLowerer) debugPtrType(elem lir.DebugTypeID) lir.DebugTypeID {
	key := fmt.Sprintf("ptr:%d", elem)
	if id, ok := pl.synthDebugTypes[key]; ok {
		return id
	}
	ws := pl.tl.wordSize
	id := pl.cgu.AddDebugType(lir.DebugType{
		Kind:       lir.DebugTypePointer,
		SizeBytes:  ws,
		AlignBytes: ws,
		Elem:       elem,
	})
	pl.synthDebugTypes[key] = id
	return id
}

func (pl *pkgLowerer) debugTypeOf(gt goir.Type) lir.DebugTypeID {
	if !pl.opts.DebugInfo || pl.opts.LineTablesOnly || !gt.Valid() {
		return 0
	}
	if id, ok := pl.debugTypeMap[gt.ID()]; ok {
		return id
	}
	ws := pl.tl.wordSize
	k := gt.Kind()
	switch k {
	case goir.TypeVoid, goir.TypeMem, goir.TypeTuple:
		return 0
	case goir.TypeBool:
		id := pl.debugBasicType("bool", 1, 1, lir.DWATEBoolean)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeInt8:
		id := pl.debugBasicType("int8", 1, 1, lir.DWATESigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeInt16:
		id := pl.debugBasicType("int16", 2, 2, lir.DWATESigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeInt32:
		id := pl.debugBasicType("int32", 4, 4, lir.DWATESigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeInt64:
		id := pl.debugBasicType("int64", 8, 8, lir.DWATESigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeInt:
		id := pl.debugBasicType("int", ws, ws, lir.DWATESigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeUint8:
		id := pl.debugBasicType("uint8", 1, 1, lir.DWATEUnsigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeUint16:
		id := pl.debugBasicType("uint16", 2, 2, lir.DWATEUnsigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeUint32:
		id := pl.debugBasicType("uint32", 4, 4, lir.DWATEUnsigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeUint64:
		id := pl.debugBasicType("uint64", 8, 8, lir.DWATEUnsigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeUint:
		id := pl.debugBasicType("uint", ws, ws, lir.DWATEUnsigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeUintptr:
		id := pl.debugBasicType("uintptr", ws, ws, lir.DWATEUnsigned)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeFloat32:
		id := pl.debugBasicType("float32", 4, 4, lir.DWATEFloat)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeFloat64:
		id := pl.debugBasicType("float64", 8, 8, lir.DWATEFloat)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeComplex64:
		f32 := pl.debugBasicType("float32", 4, 4, lir.DWATEFloat)
		id := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       "complex64",
			SizeBytes:  8,
			AlignBytes: 4,
			Fields: []lir.DebugField{
				{Name: "real", Type: f32, OffsetBytes: 0},
				{Name: "imag", Type: f32, OffsetBytes: 4},
			},
		})
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeComplex128:
		f64 := pl.debugBasicType("float64", 8, 8, lir.DWATEFloat)
		id := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       "complex128",
			SizeBytes:  16,
			AlignBytes: 8,
			Fields: []lir.DebugField{
				{Name: "real", Type: f64, OffsetBytes: 0},
				{Name: "imag", Type: f64, OffsetBytes: 8},
			},
		})
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeUnsafePtr, goir.TypeChan, goir.TypeMap, goir.TypeFunc:
		id := pl.debugPtrType(0)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypePointer:
		// Reserve slot before recursing to handle self-referential struct pointers.
		id := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypePointer,
			SizeBytes:  ws,
			AlignBytes: ws,
		})
		pl.debugTypeMap[gt.ID()] = id
		elem := pl.debugTypeOf(gt.Elem())
		pl.cgu.SetDebugType(id, lir.DebugType{
			Kind:       lir.DebugTypePointer,
			SizeBytes:  ws,
			AlignBytes: ws,
			Elem:       elem,
		})
		return id
	case goir.TypeArray, goir.TypeVector:
		id := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeArray,
			Name:       shortDebugTypeName(gt.Name()),
			SizeBytes:  gt.Size(),
			AlignBytes: max(gt.Align(), 1),
			Count:      gt.ArrayLen(),
		})
		pl.debugTypeMap[gt.ID()] = id
		elem := pl.debugTypeOf(gt.Elem())
		pl.cgu.SetDebugType(id, lir.DebugType{
			Kind:       lir.DebugTypeArray,
			Name:       shortDebugTypeName(gt.Name()),
			SizeBytes:  gt.Size(),
			AlignBytes: max(gt.Align(), 1),
			Elem:       elem,
			Count:      gt.ArrayLen(),
		})
		return id
	case goir.TypeString:
		u8 := pl.debugBasicType("uint8", 1, 1, lir.DWATEUnsigned)
		u8Ptr := pl.debugPtrType(u8)
		intT := pl.debugBasicType("int", ws, ws, lir.DWATESigned)
		id := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       "string",
			SizeBytes:  2 * ws,
			AlignBytes: ws,
			Fields: []lir.DebugField{
				{Name: "data", Type: u8Ptr, OffsetBytes: 0},
				{Name: "len", Type: intT, OffsetBytes: ws},
			},
		})
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeSlice:
		id := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       shortDebugTypeName(gt.Name()),
			SizeBytes:  3 * ws,
			AlignBytes: ws,
		})
		pl.debugTypeMap[gt.ID()] = id
		elemPtr := pl.debugPtrType(pl.debugTypeOf(gt.Elem()))
		intT := pl.debugBasicType("int", ws, ws, lir.DWATESigned)
		pl.cgu.SetDebugType(id, lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       shortDebugTypeName(gt.Name()),
			SizeBytes:  3 * ws,
			AlignBytes: ws,
			Fields: []lir.DebugField{
				{Name: "data", Type: elemPtr, OffsetBytes: 0},
				{Name: "len", Type: intT, OffsetBytes: ws},
				{Name: "cap", Type: intT, OffsetBytes: 2 * ws},
			},
		})
		return id
	case goir.TypeInterface:
		voidPtr := pl.debugPtrType(0)
		name := shortDebugTypeName(gt.Name())
		if name == "" {
			name = "interface"
		}
		id := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       name,
			SizeBytes:  2 * ws,
			AlignBytes: ws,
			Fields: []lir.DebugField{
				{Name: "tab", Type: voidPtr, OffsetBytes: 0},
				{Name: "data", Type: voidPtr, OffsetBytes: ws},
			},
		})
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeStruct:
		name := shortDebugTypeName(gt.Name())
		id := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       name,
			SizeBytes:  gt.Size(),
			AlignBytes: max(gt.Align(), 1),
		})
		pl.debugTypeMap[gt.ID()] = id
		nFields := gt.NumFields()
		fields := make([]lir.DebugField, 0, nFields)
		for i := range nFields {
			f := gt.Field(i)
			fname := f.Name
			if fname == "" || fname == "_" {
				fname = fmt.Sprintf("f%d", i)
			}
			fields = append(fields, lir.DebugField{
				Name:        fname,
				Type:        pl.debugTypeOf(gt.FieldType(i)),
				OffsetBytes: f.Offset,
			})
		}
		pl.cgu.SetDebugType(id, lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       name,
			SizeBytes:  gt.Size(),
			AlignBytes: max(gt.Align(), 1),
			Fields:     fields,
		})
		return id
	default:
		return 0
	}
}

func isNonLocOp(op lir.Op) bool {
	switch op {
	case lir.OpParam, lir.OpStackAlloc, lir.OpPhi,
		lir.OpConstInt, lir.OpConstFloat, lir.OpConstNull, lir.OpConstZero, lir.OpUndef:
		return true
	}
	return false
}

func (fl *funcLowerer) stampLoweredLoc(beforeVals int, v goir.Value) {
	if !fl.pl.opts.DebugInfo {
		return
	}
	loc := fl.pl.mapLoc(v.Loc())
	inl := v.InlSite()
	if !loc.IsValid() && loc.FileIdx == 0 && loc.Line == 0 && inl == 0 {
		return
	}
	for lid := ssa.ValueID(beforeVals); int(lid) < fl.lirFn.NumValues(); lid++ {
		lv := fl.lirFn.Value(lid)
		if isNonLocOp(lv.Op) {
			continue
		}
		if lv.Loc.FileIdx == 0 && lv.Loc.Line == 0 {
			lv.SetLoc(loc)
		}
		if lv.InlSite == 0 && inl != 0 {
			lv.SetInlSite(inl)
		}
	}
}

func (fl *funcLowerer) setValDebug(id ssa.ValueID, v goir.Value) {
	if !fl.pl.opts.DebugInfo || id == ssa.NoValue {
		return
	}
	lv := fl.lirFn.Value(id)
	if loc := fl.pl.mapLoc(v.Loc()); loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 {
		lv.SetLoc(loc)
	}
	if inl := v.InlSite(); inl != 0 {
		lv.SetInlSite(inl)
	}
}

func (fl *funcLowerer) populateFuncDebugMeta() {
	if !fl.pl.opts.DebugInfo {
		return
	}
	goFn := fl.goFn
	dbgName := fl.lirFn.Spec.Sym
	if fl.lirFn.Spec.OwnerSym != "" {
		dbgName = fl.lirFn.Spec.OwnerSym
	}
	dm := &lir.FuncDebugMeta{
		Name: dbgName,
		Loc:  fl.pl.mapLoc(goFn.Loc()),
	}
	if nInl := goFn.NumInlSites(); nInl > 0 {
		dm.InlSites = make([]lir.DebugInlSite, nInl)
		for i := range nInl {
			s := goFn.InlSite(i)
			callLoc := fl.pl.mapLoc(s.CallLoc)
			dm.InlSites[i] = lir.DebugInlSite{
				CalleeSym: s.CalleeSym,
				CalleeLoc: fl.pl.mapLoc(s.CalleeLoc),
				CallLoc:   callLoc,
				Parent:    s.Parent,
				Line:      callLoc.Line,
			}
		}
	}
	if fl.pl.opts.LineTablesOnly {
		fl.lirFn.DebugMeta = dm
		return
	}
	if sig := goFn.Sig(); sig.Valid() && sig.NumResults() == 1 {
		dm.RetDebugType = fl.pl.debugTypeOf(sig.Result(0))
	}
	if nVars := goFn.NumVars(); nVars > 0 {
		dm.Vars = make([]lir.FuncVarMeta, 0, nVars)
		for i := range nVars {
			vd := goFn.Var(i)
			if vd.Name == "" || vd.Name == "_" {
				continue
			}
			gt := fl.pl.pkg.Type(vd.TypeID)
			if !gt.Valid() || gt.Kind() == goir.TypeVoid || gt.Kind() == goir.TypeMem {
				continue
			}
			physT, err := fl.tl.lowerMemType(gt.ID())
			if err != nil {
				continue
			}
			dt := fl.pl.debugTypeOf(gt)
			mapped, hasMapped := fl.valMap[vd.ValueID]
			if !hasMapped {
				if vd.ArgIdx > 0 {
					dm.Vars = append(dm.Vars, lir.FuncVarMeta{
						Name:      vd.Name,
						TypeID:    physT,
						DebugType: dt,
						ArgIdx:    vd.ArgIdx,
						Loc:       fl.pl.mapLoc(vd.Loc),
						LocKind:   lir.DebugLocValue,
						ValueID:   ssa.NoValue,
					})
				}
				continue
			}
			locKind := lir.DebugLocValue
			if vd.IsAddr {
				if fl.lirFn.Value(mapped).Type().Kind() == lir.PhysPtr {
					locKind = lir.DebugLocAddr
				}
			} else if isLargeAggregate(gt) && fl.lirFn.Value(mapped).Type().Kind() == lir.PhysPtr {
				// Large (>64B) Go-ABI aggregates are held by address in LIR.
				if vd.ArgIdx == 0 {
					locKind = lir.DebugLocAddr
				}
			}
			dm.Vars = append(dm.Vars, lir.FuncVarMeta{
				Name:      vd.Name,
				TypeID:    physT,
				DebugType: dt,
				ArgIdx:    vd.ArgIdx,
				Loc:       fl.pl.mapLoc(vd.Loc),
				LocKind:   locKind,
				ValueID:   mapped,
			})
		}
	}
	fl.lirFn.DebugMeta = dm
}

func (pl *pkgLowerer) populateCWrapperDebugMeta(
	fn *lir.Func,
	srcFn *goir.Func,
	sigType goir.Type,
	cSig loweredSig,
	cParams []ssa.ValueID,
) {
	if !pl.opts.DebugInfo || pl.opts.LineTablesOnly {
		return
	}
	if srcFn == nil {
		fn.DebugMeta = &lir.FuncDebugMeta{
			Name:   fn.Spec.Sym,
			IsGlue: true,
		}
		return
	}
	dm := &lir.FuncDebugMeta{
		Name: fn.Spec.Sym,
		Loc:  pl.mapLoc(srcFn.Loc()),
	}
	if sigType.NumResults() == 1 {
		dm.RetDebugType = pl.debugTypeOf(sigType.Result(0))
	}
	// Map 1-based user parameter names and decl locations from GoIR VarDebug.
	paramVar := make(map[int32]goir.VarDebug, sigType.NumParams())
	for vi := range srcFn.NumVars() {
		vd := srcFn.Var(vi)
		if vd.ArgIdx > 0 {
			paramVar[vd.ArgIdx] = vd
		}
	}
	for i := range sigType.NumParams() {
		argIdx := int32(i + 1)
		pt := sigType.Param(i)
		physT, err := pl.tl.lowerMemType(pt.ID())
		if err != nil {
			continue
		}
		name := fmt.Sprintf("p%d", i)
		var loc lir.SrcLoc
		if vd, ok := paramVar[argIdx]; ok {
			if vd.Name != "" && vd.Name != "_" {
				name = vd.Name
			}
			loc = pl.mapLoc(vd.Loc)
		}
		dm.Vars = append(dm.Vars, lir.FuncVarMeta{
			Name:      name,
			TypeID:    physT,
			DebugType: pl.debugTypeOf(pt),
			ArgIdx:    argIdx,
			Loc:       loc,
			LocKind:   lir.DebugLocValue,
			ValueID:   cParams[cSig.paramOffset+i],
		})
	}
	fn.DebugMeta = dm
}

func (pl *pkgLowerer) collectDebugGlobals(prunedGlobals map[string]bool) {
	if !pl.opts.DebugInfo || pl.opts.LineTablesOnly {
		return
	}
	defIdx := make(map[string]int, len(pl.cgu.Globals))
	for i := range pl.cgu.Globals {
		lg := &pl.cgu.Globals[i]
		if !lg.ExternDecl && lg.Linkage != lir.LinkExternWeak {
			defIdx[lg.Sym] = i
		}
	}
	prefix := pl.pkg.PkgPath() + "."
	seen := make(map[string]bool, pl.pkg.NumGlobals())
	for i := range pl.pkg.NumGlobals() {
		g := pl.pkg.Global(i)
		if prunedGlobals[g.Sym] || g.External || g.Internal || g.ElemCount > 0 || seen[g.Sym] {
			continue
		}
		gi, ok := defIdx[g.Sym]
		if !ok {
			continue
		}
		name, hasPrefix := strings.CutPrefix(g.Sym, prefix)
		if !hasPrefix || name == "" || name == "_" || name[0] == '.' || strings.ContainsRune(name, '$') {
			continue
		}
		seen[g.Sym] = true
		lg := &pl.cgu.Globals[gi]
		isLocal := lg.Linkage == lir.LinkInternal || lg.Linkage == lir.LinkPrivate
		pl.cgu.DebugGlobals = append(pl.cgu.DebugGlobals, lir.DebugGlobal{
			Sym:       g.Sym,
			Name:      name,
			TypeID:    lg.TypeID,
			DebugType: pl.debugTypeOf(pl.pkg.Type(g.TypeID)),
			IsLocal:   isLocal,
		})
	}
}
