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

func cleanDebugTypeName(name string) string {
	if name == "" {
		return ""
	}
	// Preserve "pkg.Type" (e.g. "main.E", "dep.Pair") while stripping full
	// import path prefixes (e.g. "example.com/pkg.Pair" -> "pkg.Pair").
	if strings.ContainsAny(name, "[]*(){}, ") {
		var b strings.Builder
		start := 0
		for i := 0; i < len(name); i++ {
			switch name[i] {
			case '[', ']', '*', '(', ')', '{', '}', ',', ' ':
				if start < i {
					b.WriteString(cleanDebugTypeName(name[start:i]))
				}
				b.WriteByte(name[i])
				start = i + 1
			}
		}
		if start < len(name) {
			b.WriteString(cleanDebugTypeName(name[start:]))
		}
		return b.String()
	}
	if idx := strings.LastIndexByte(name, '/'); idx >= 0 {
		return name[idx+1:]
	}
	return name
}

func debugFuncTypeName(gt goir.Type, depth int) string {
	var b strings.Builder
	b.WriteString("func(")
	nParams := gt.NumParams()
	for i := range nParams {
		if i > 0 {
			b.WriteString(", ")
		}
		pt := gt.Param(i)
		if gt.IsVariadic() && i == nParams-1 && pt.Valid() && pt.Kind() == goir.TypeSlice {
			b.WriteString("...")
			b.WriteString(debugTypeExprName(pt.Elem(), depth+1))
		} else {
			b.WriteString(debugTypeExprName(pt, depth+1))
		}
	}
	b.WriteByte(')')
	nRes := gt.NumResults()
	if nRes == 1 {
		b.WriteByte(' ')
		b.WriteString(debugTypeExprName(gt.Result(0), depth+1))
	} else if nRes > 1 {
		b.WriteString(" (")
		for i := range nRes {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(debugTypeExprName(gt.Result(i), depth+1))
		}
		b.WriteByte(')')
	}
	return b.String()
}

func debugInterfaceBaseName(gt goir.Type) string {
	if gt.IsEmptyInterface() {
		return "any"
	}
	n := gt.NumMethods()
	if n == 0 {
		return "interface"
	}
	var b strings.Builder
	b.WriteString("interface{")
	for i := range n {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(gt.Method(i).Name)
	}
	b.WriteByte('}')
	return b.String()
}

func debugTypeExprName(gt goir.Type, depth int) string {
	if !gt.Valid() {
		return ""
	}
	if name := cleanDebugTypeName(gt.Name()); name != "" {
		return name
	}
	if depth > 6 {
		return gt.Kind().String()
	}
	switch gt.Kind() {
	case goir.TypePointer:
		return "*" + debugTypeExprName(gt.Elem(), depth+1)
	case goir.TypeSlice:
		return "[]" + debugTypeExprName(gt.Elem(), depth+1)
	case goir.TypeArray:
		return fmt.Sprintf("[%d]%s", gt.ArrayLen(), debugTypeExprName(gt.Elem(), depth+1))
	case goir.TypeMap:
		return fmt.Sprintf("map[%s]%s", debugTypeExprName(gt.Key(), depth+1), debugTypeExprName(gt.Elem(), depth+1))
	case goir.TypeChan:
		elem := debugTypeExprName(gt.Elem(), depth+1)
		switch gt.ChanDir() {
		case 1:
			return "<-chan " + elem
		case 2:
			return "chan<- " + elem
		default:
			return "chan " + elem
		}
	case goir.TypeFunc:
		if gt.IsNativeFunc() {
			return "unsafe.Pointer"
		}
		return debugFuncTypeName(gt, depth)
	case goir.TypeInterface:
		return debugInterfaceBaseName(gt)
	case goir.TypeStruct:
		nFields := gt.NumFields()
		if nFields == 0 {
			return "struct{}"
		}
		var b strings.Builder
		b.WriteString("struct{ ")
		limit := min(nFields, 4)
		for i := range limit {
			if i > 0 {
				b.WriteString("; ")
			}
			f := gt.Field(i)
			if f.Name != "" {
				b.WriteString(f.Name)
				b.WriteByte(' ')
			}
			b.WriteString(debugTypeExprName(gt.FieldType(i), depth+1))
		}
		if nFields > limit {
			b.WriteString("; ...")
		}
		b.WriteString(" }")
		return b.String()
	default:
		return gt.Kind().String()
	}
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

func (pl *pkgLowerer) debugTypedefType(name string, elem lir.DebugTypeID, size, align int64) lir.DebugTypeID {
	key := fmt.Sprintf("td:%s:%d", name, elem)
	if id, ok := pl.synthDebugTypes[key]; ok {
		return id
	}
	id := pl.cgu.AddDebugType(lir.DebugType{
		Kind:       lir.DebugTypeTypedef,
		Name:       name,
		SizeBytes:  size,
		AlignBytes: max(align, 1),
		Elem:       elem,
	})
	pl.synthDebugTypes[key] = id
	return id
}

func (pl *pkgLowerer) wrapNamedDebugType(gt goir.Type, base lir.DebugTypeID, baseName string) lir.DebugTypeID {
	named := cleanDebugTypeName(gt.Name())
	if named == "" || named == baseName {
		return base
	}
	return pl.debugTypedefType(named, base, gt.Size(), max(gt.Align(), 1))
}

func (pl *pkgLowerer) debugStringStructType() lir.DebugTypeID {
	const key = "struct:string"
	if id, ok := pl.synthDebugTypes[key]; ok {
		return id
	}
	ws := pl.tl.wordSize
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
	finishBasic := func(name string, size, align int64, enc lir.DebugEncoding) lir.DebugTypeID {
		id := pl.wrapNamedDebugType(gt, pl.debugBasicType(name, size, align, enc), name)
		pl.debugTypeMap[gt.ID()] = id
		return id
	}
	switch k {
	case goir.TypeVoid, goir.TypeMem, goir.TypeTuple:
		return 0
	case goir.TypeBool:
		return finishBasic("bool", 1, 1, lir.DWATEBoolean)
	case goir.TypeInt8:
		return finishBasic("int8", 1, 1, lir.DWATESigned)
	case goir.TypeInt16:
		return finishBasic("int16", 2, 2, lir.DWATESigned)
	case goir.TypeInt32:
		return finishBasic("int32", 4, 4, lir.DWATESigned)
	case goir.TypeInt64:
		return finishBasic("int64", 8, 8, lir.DWATESigned)
	case goir.TypeInt:
		return finishBasic("int", ws, ws, lir.DWATESigned)
	case goir.TypeUint8:
		return finishBasic("uint8", 1, 1, lir.DWATEUnsigned)
	case goir.TypeUint16:
		return finishBasic("uint16", 2, 2, lir.DWATEUnsigned)
	case goir.TypeUint32:
		return finishBasic("uint32", 4, 4, lir.DWATEUnsigned)
	case goir.TypeUint64:
		return finishBasic("uint64", 8, 8, lir.DWATEUnsigned)
	case goir.TypeUint:
		return finishBasic("uint", ws, ws, lir.DWATEUnsigned)
	case goir.TypeUintptr:
		return finishBasic("uintptr", ws, ws, lir.DWATEUnsigned)
	case goir.TypeFloat32:
		return finishBasic("float32", 4, 4, lir.DWATEFloat)
	case goir.TypeFloat64:
		return finishBasic("float64", 8, 8, lir.DWATEFloat)
	case goir.TypeComplex64:
		return finishBasic("complex64", 8, 4, lir.DWATEComplexFloat)
	case goir.TypeComplex128:
		return finishBasic("complex128", 16, 8, lir.DWATEComplexFloat)
	case goir.TypeUnsafePtr:
		id := pl.wrapNamedDebugType(gt, pl.debugTypedefType("unsafe.Pointer", pl.debugPtrType(0), ws, ws), "unsafe.Pointer")
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeMap:
		mapName := fmt.Sprintf("map[%s]%s", debugTypeExprName(gt.Key(), 0), debugTypeExprName(gt.Elem(), 0))
		// Point the map typedef's pointer to a synthetic descriptor struct
		// holding *key and *elem pointers so LLDB resolves exact key/value
		// DIEs directly without name collisions or anonymous-aggregate failures.
		descID := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			SizeBytes:  2 * ws,
			AlignBytes: ws,
		})
		baseID := pl.debugTypedefType(mapName, pl.debugPtrType(descID), ws, ws)
		id := pl.wrapNamedDebugType(gt, baseID, mapName)
		pl.debugTypeMap[gt.ID()] = id
		keyDT := pl.debugTypeOf(gt.Key())
		elemDT := pl.debugTypeOf(gt.Elem())
		pl.cgu.SetDebugType(descID, lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			SizeBytes:  2 * ws,
			AlignBytes: ws,
			Fields: []lir.DebugField{
				{Name: "key", Type: pl.debugPtrType(keyDT), OffsetBytes: 0},
				{Name: "elem", Type: pl.debugPtrType(elemDT), OffsetBytes: ws},
			},
		})
		return id
	case goir.TypeChan:
		elemName := debugTypeExprName(gt.Elem(), 0)
		chanName := "chan " + elemName
		switch gt.ChanDir() {
		case 1:
			chanName = "<-chan " + elemName
		case 2:
			chanName = "chan<- " + elemName
		}
		descID := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			SizeBytes:  ws,
			AlignBytes: ws,
		})
		baseID := pl.debugTypedefType(chanName, pl.debugPtrType(descID), ws, ws)
		id := pl.wrapNamedDebugType(gt, baseID, chanName)
		pl.debugTypeMap[gt.ID()] = id
		elemDT := pl.debugTypeOf(gt.Elem())
		pl.cgu.SetDebugType(descID, lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			SizeBytes:  ws,
			AlignBytes: ws,
			Fields: []lir.DebugField{
				{Name: "elem", Type: pl.debugPtrType(elemDT), OffsetBytes: 0},
			},
		})
		return id
	case goir.TypeFunc:
		if gt.IsNativeFunc() {
			// Native C/stdcall function pointers hold raw code addresses rather
			// than Go *runtime.rtFuncVal headers; keep them out of Go closure
			// typedef formatting.
			id := pl.wrapNamedDebugType(gt, pl.debugPtrType(0), "")
			pl.debugTypeMap[gt.ID()] = id
			return id
		}
		funcName := debugFuncTypeName(gt, 0)
		baseID := pl.debugTypedefType(funcName, pl.debugPtrType(0), ws, ws)
		id := pl.wrapNamedDebugType(gt, baseID, funcName)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypePointer:
		ptrName := "*" + debugTypeExprName(gt.Elem(), 0)
		// Reserve slot before recursing to handle self-referential struct pointers.
		ptrID := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypePointer,
			Name:       ptrName,
			SizeBytes:  ws,
			AlignBytes: ws,
		})
		resID := pl.wrapNamedDebugType(gt, ptrID, ptrName)
		pl.debugTypeMap[gt.ID()] = resID
		elem := pl.debugTypeOf(gt.Elem())
		pl.cgu.SetDebugType(ptrID, lir.DebugType{
			Kind:       lir.DebugTypePointer,
			Name:       ptrName,
			SizeBytes:  ws,
			AlignBytes: ws,
			Elem:       elem,
		})
		return resID
	case goir.TypeArray, goir.TypeVector:
		arrID := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeArray,
			SizeBytes:  gt.Size(),
			AlignBytes: max(gt.Align(), 1),
			Count:      gt.ArrayLen(),
		})
		resID := pl.wrapNamedDebugType(gt, arrID, "")
		pl.debugTypeMap[gt.ID()] = resID
		elem := pl.debugTypeOf(gt.Elem())
		pl.cgu.SetDebugType(arrID, lir.DebugType{
			Kind:       lir.DebugTypeArray,
			SizeBytes:  gt.Size(),
			AlignBytes: max(gt.Align(), 1),
			Elem:       elem,
			Count:      gt.ArrayLen(),
		})
		return resID
	case goir.TypeString:
		id := pl.wrapNamedDebugType(gt, pl.debugStringStructType(), "string")
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeSlice:
		sliceName := "[]" + debugTypeExprName(gt.Elem(), 0)
		structID := pl.cgu.AddDebugType(lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       sliceName,
			SizeBytes:  3 * ws,
			AlignBytes: ws,
		})
		resID := pl.wrapNamedDebugType(gt, structID, sliceName)
		pl.debugTypeMap[gt.ID()] = resID
		elemPtr := pl.debugPtrType(pl.debugTypeOf(gt.Elem()))
		intT := pl.debugBasicType("int", ws, ws, lir.DWATESigned)
		pl.cgu.SetDebugType(structID, lir.DebugType{
			Kind:       lir.DebugTypeStruct,
			Name:       sliceName,
			SizeBytes:  3 * ws,
			AlignBytes: ws,
			Fields: []lir.DebugField{
				{Name: "data", Type: elemPtr, OffsetBytes: 0},
				{Name: "len", Type: intT, OffsetBytes: ws},
				{Name: "cap", Type: intT, OffsetBytes: 2 * ws},
			},
		})
		return resID
	case goir.TypeInterface:
		baseName := debugInterfaceBaseName(gt)
		key := "iface:" + baseName
		baseID, ok := pl.synthDebugTypes[key]
		if !ok {
			voidPtr := pl.debugPtrType(0)
			baseID = pl.cgu.AddDebugType(lir.DebugType{
				Kind:       lir.DebugTypeStruct,
				Name:       baseName,
				SizeBytes:  2 * ws,
				AlignBytes: ws,
				Fields: []lir.DebugField{
					{Name: "tab", Type: voidPtr, OffsetBytes: 0},
					{Name: "data", Type: voidPtr, OffsetBytes: ws},
				},
			})
			pl.synthDebugTypes[key] = baseID
		}
		id := pl.wrapNamedDebugType(gt, baseID, baseName)
		pl.debugTypeMap[gt.ID()] = id
		return id
	case goir.TypeStruct:
		name := cleanDebugTypeName(gt.Name())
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
