package types

import (
	"bytes"
	gotypes "go/types"
	"slices"
	"strings"
)

type exportEncoder struct {
	pkg      *Package
	typeIdx  map[gotypes.Type]uint32
	typeDefs [][]byte
}

func (e *exportEncoder) internType(t gotypes.Type) uint32 {
	if t == nil {
		return 0
	}
	if idx, ok := e.typeIdx[t]; ok {
		return idx
	}
	// Reserve slot first so cyclic types (e.g. `type Node struct { Next *Node }`) terminate.
	idx := uint32(len(e.typeDefs)) + 1
	e.typeIdx[t] = idx
	e.typeDefs = append(e.typeDefs, nil)

	var buf bytes.Buffer
	switch x := t.(type) {
	case *gotypes.Basic:
		if name := x.Name(); name == "byte" || name == "rune" {
			buf.WriteByte(encTypeAlias)
			writeString(&buf, "")
			writeString(&buf, "")
			writeString(&buf, name)
			writeUvarint(&buf, 0)
			writeUvarint(&buf, 0)
			writeUvarint(&buf, 0)
			writeUvarint(&buf, uint64(e.internType(gotypes.Typ[x.Kind()])))
			break
		}
		buf.WriteByte(encTypeBasic)
		buf.WriteByte(byte(x.Kind()))

	case *gotypes.Pointer:
		buf.WriteByte(encTypePointer)
		writeUvarint(&buf, uint64(e.internType(x.Elem())))

	case *gotypes.Slice:
		buf.WriteByte(encTypeSlice)
		writeUvarint(&buf, uint64(e.internType(x.Elem())))

	case *gotypes.Array:
		buf.WriteByte(encTypeArray)
		writeVarint(&buf, x.Len())
		writeUvarint(&buf, uint64(e.internType(x.Elem())))

	case *gotypes.Map:
		buf.WriteByte(encTypeMap)
		writeUvarint(&buf, uint64(e.internType(x.Key())))
		writeUvarint(&buf, uint64(e.internType(x.Elem())))

	case *gotypes.Chan:
		buf.WriteByte(encTypeChan)
		buf.WriteByte(byte(x.Dir()))
		writeUvarint(&buf, uint64(e.internType(x.Elem())))

	case *gotypes.Struct:
		buf.WriteByte(encTypeStruct)
		th := e.pkg.Type(x)
		writeBool(&buf, th.HasHostLayout())
		writeLayoutInfo(&buf, th.Layout())
		writeUvarint(&buf, uint64(x.NumFields()))
		for i := range x.NumFields() {
			f := x.Field(i)
			writeString(&buf, f.Name())
			writeString(&buf, pkgPathOf(f.Pkg()))
			writeString(&buf, x.Tag(i))
			writeBool(&buf, f.Embedded())
			writeUvarint(&buf, uint64(e.internType(f.Type())))
		}

	case *gotypes.Signature:
		buf.WriteByte(encTypeSignature)
		writeBool(&buf, x.Variadic())
		if x.Recv() != nil {
			writeBool(&buf, true)
			writeString(&buf, x.Recv().Name())
			writeString(&buf, pkgPathOf(x.Recv().Pkg()))
			writeUvarint(&buf, uint64(e.internType(x.Recv().Type())))
		} else {
			writeBool(&buf, false)
		}
		e.writeTypeParamList(&buf, x.RecvTypeParams())
		e.writeTypeParamList(&buf, x.TypeParams())
		e.writeTuple(&buf, x.Params())
		e.writeTuple(&buf, x.Results())

	case *gotypes.Interface:
		buf.WriteByte(encTypeInterface)
		nMeth := x.NumExplicitMethods()
		meths := make([]*gotypes.Func, nMeth)
		for i := range nMeth {
			meths[i] = x.ExplicitMethod(i)
		}
		slices.SortFunc(meths, func(a, b *gotypes.Func) int {
			if c := strings.Compare(a.Name(), b.Name()); c != 0 {
				return c
			}
			return strings.Compare(pkgPathOf(a.Pkg()), pkgPathOf(b.Pkg()))
		})
		writeUvarint(&buf, uint64(len(meths)))
		for _, m := range meths {
			writeString(&buf, m.Name())
			writeString(&buf, pkgPathOf(m.Pkg()))
			writeUvarint(&buf, uint64(e.internType(m.Type())))
		}
		writeUvarint(&buf, uint64(x.NumEmbeddeds()))
		for i := range x.NumEmbeddeds() {
			writeUvarint(&buf, uint64(e.internType(x.EmbeddedType(i))))
		}

	case *gotypes.Named:
		buf.WriteByte(encTypeNamed)
		obj := x.Obj()
		writeString(&buf, pkgPathOf(obj.Pkg()))
		writeString(&buf, pkgNameOf(obj.Pkg()))
		writeString(&buf, obj.Name())
		th := e.pkg.Type(x)
		buf.WriteByte(byte(th.CallConv()))
		writeBool(&buf, th.HasHostLayout())
		writeLayoutInfo(&buf, th.Layout())
		isInst := x.TypeArgs().Len() > 0 && x.Origin() != x
		if isInst {
			writeUvarint(&buf, uint64(e.internType(x.Origin())))
		} else {
			writeUvarint(&buf, 0)
		}
		e.writeTypeParamList(&buf, x.TypeParams())
		writeUvarint(&buf, uint64(x.TypeArgs().Len()))
		for i := range x.TypeArgs().Len() {
			writeUvarint(&buf, uint64(e.internType(x.TypeArgs().At(i))))
		}
		// Instantiated generic named types are reconstructed directly via
		// gotypes.Instantiate(origin, targs) without reading underlying/methods;
		// skipping x.Method(i) also avoids infinite lazy method instantiation
		// on self-referential generic methods like `func (l List[E]) apply[P](...) List[P]`.
		if !isInst {
			writeUvarint(&buf, uint64(e.internType(x.Underlying())))
			meths := make([]*gotypes.Func, x.NumMethods())
			for i := range x.NumMethods() {
				meths[i] = x.Method(i)
			}
			slices.SortFunc(meths, func(a, b *gotypes.Func) int {
				return strings.Compare(a.Name(), b.Name())
			})
			writeUvarint(&buf, uint64(len(meths)))
			for _, m := range meths {
				writeString(&buf, m.Name())
				writeString(&buf, pkgPathOf(m.Pkg()))
				writeUvarint(&buf, uint64(e.internType(m.Type())))
				writeFuncMeta(&buf, e.pkg.objectsMap[m])
			}
		}

	case *gotypes.Alias:
		buf.WriteByte(encTypeAlias)
		obj := x.Obj()
		writeString(&buf, pkgPathOf(obj.Pkg()))
		writeString(&buf, pkgNameOf(obj.Pkg()))
		writeString(&buf, obj.Name())
		if x.TypeArgs().Len() > 0 && x.Origin() != x {
			writeUvarint(&buf, uint64(e.internType(x.Origin())))
		} else {
			writeUvarint(&buf, 0)
		}
		e.writeTypeParamList(&buf, x.TypeParams())
		writeUvarint(&buf, uint64(x.TypeArgs().Len()))
		for i := range x.TypeArgs().Len() {
			writeUvarint(&buf, uint64(e.internType(x.TypeArgs().At(i))))
		}
		writeUvarint(&buf, uint64(e.internType(x.Rhs())))

	case *gotypes.TypeParam:
		buf.WriteByte(encTypeTypeParam)
		obj := x.Obj()
		writeString(&buf, pkgPathOf(obj.Pkg()))
		writeString(&buf, obj.Name())
		writeUvarint(&buf, uint64(e.internType(x.Constraint())))

	case *gotypes.Union:
		buf.WriteByte(encTypeUnion)
		writeUvarint(&buf, uint64(x.Len()))
		for i := range x.Len() {
			term := x.Term(i)
			writeBool(&buf, term.Tilde())
			writeUvarint(&buf, uint64(e.internType(term.Type())))
		}

	default:
		buf.WriteByte(encTypeBasic)
		buf.WriteByte(byte(gotypes.Invalid))
	}

	e.typeDefs[idx-1] = buf.Bytes()
	return idx
}

func (e *exportEncoder) writeTypeParamList(buf *bytes.Buffer, list *gotypes.TypeParamList) {
	if list == nil || list.Len() == 0 {
		writeUvarint(buf, 0)
		return
	}
	writeUvarint(buf, uint64(list.Len()))
	for i := range list.Len() {
		writeUvarint(buf, uint64(e.internType(list.At(i))))
	}
}

func (e *exportEncoder) writeTuple(buf *bytes.Buffer, tup *gotypes.Tuple) {
	if tup == nil || tup.Len() == 0 {
		writeUvarint(buf, 0)
		return
	}
	writeUvarint(buf, uint64(tup.Len()))
	for i := range tup.Len() {
		v := tup.At(i)
		writeString(buf, v.Name())
		writeString(buf, pkgPathOf(v.Pkg()))
		writeUvarint(buf, uint64(e.internType(v.Type())))
	}
}
