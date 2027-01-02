package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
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
