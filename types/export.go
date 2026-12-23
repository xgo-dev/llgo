package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"go/constant"
	"go/token"
	gotypes "go/types"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

const (
	exportMagic   = "LLGOEX01"
	exportVersion = uint64(1)
)

const (
	encTypeBasic uint8 = iota + 1
	encTypePointer
	encTypeSlice
	encTypeArray
	encTypeMap
	encTypeChan
	encTypeStruct
	encTypeSignature
	encTypeInterface
	encTypeNamed
	encTypeAlias
	encTypeTypeParam
	encTypeUnion
)

// ExportConst is one decoded exported constant from L1 ExportData.
type ExportConst struct {
	Name       string
	TypeString string
	ValueKind  constant.Kind
	ValueExact string
}

// ExportVar is one decoded variable entry from L1 ExportData.
type ExportVar struct {
	Name         string
	Exported     bool
	TypeString   string
	StorageClass StorageClass
	Link         *LinkSpec
}

// ExportFunc is one decoded function or method entry from L1 ExportData.
type ExportFunc struct {
	Name        string
	Exported    bool
	Signature   string
	Link        *LinkSpec
	NonBlocking bool
	NoEscape    bool
	NoCallback  bool
}

// ExportType is one decoded type entry from L1 ExportData.
type ExportType struct {
	Name       string
	Exported   bool
	IsAlias    bool
	Underlying string
	CallConv   directive.CallConv
	HostLayout bool
	Layout     LayoutInfo
	Methods    []ExportFunc
}

// ExportSummary is the decoded representation of a canonical L1 ExportData blob.
type ExportSummary struct {
	PkgPath      string
	PkgName      string
	GoVersion    string
	Scope        directive.PackageScope
	TargetGOOS   string
	TargetGOARCH string
	PtrSize      int64
	WordSize     int64
	I64Align     int64
	Hash         [32]byte
	Consts       []ExportConst
	Vars         []ExportVar
	Funcs        []ExportFunc
	Types        []ExportType
}

func (s *ExportSummary) LookupConst(name string) (ExportConst, bool) {
	if s == nil {
		return ExportConst{}, false
	}
	for _, c := range s.Consts {
		if c.Name == name {
			return c, true
		}
	}
	return ExportConst{}, false
}

func (s *ExportSummary) LookupVar(name string) (ExportVar, bool) {
	if s == nil {
		return ExportVar{}, false
	}
	for _, v := range s.Vars {
		if v.Name == name {
			return v, true
		}
	}
	return ExportVar{}, false
}

func (s *ExportSummary) LookupFunc(name string) (ExportFunc, bool) {
	if s == nil {
		return ExportFunc{}, false
	}
	for _, f := range s.Funcs {
		if f.Name == name {
			return f, true
		}
	}
	return ExportFunc{}, false
}

func (s *ExportSummary) LookupType(name string) (ExportType, bool) {
	if s == nil {
		return ExportType{}, false
	}
	for _, t := range s.Types {
		if t.Name == name {
			return t, true
		}
	}
	return ExportType{}, false
}

type exportEncoder struct {
	pkg      *Package
	typeIdx  map[gotypes.Type]uint32
	typeDefs [][]byte
}

func encodeExportData(
	pkg *Package,
	spec *target.Spec,
	goVersion string,
	scope directive.PackageScope,
) ([]byte, [32]byte) {
	if pkg == nil || pkg.raw == nil {
		return nil, [32]byte{}
	}
	enc := &exportEncoder{
		pkg:     pkg,
		typeIdx: make(map[gotypes.Type]uint32),
	}

	raw := pkg.raw
	sc := raw.Scope()

	// Collect exported package-scope declarations AND any unexported declarations
	// carrying LLGo semantic metadata (LinkSpec, StorageClass, call flags, CallConv).
	// Function bodies and source positions are NEVER encoded.
	var consts []*gotypes.Const
	var vars []*gotypes.Var
	var funcs []*gotypes.Func
	var typeNames []*gotypes.TypeName

	if sc != nil {
		for _, name := range sc.Names() {
			obj := sc.Lookup(name)
			exported := token.IsExported(name)
			oh := pkg.objectsMap[obj]
			hasMeta := objectHasLLGoMeta(oh)
			switch o := obj.(type) {
			case *gotypes.Const:
				if exported {
					consts = append(consts, o)
				}
			case *gotypes.Var:
				if exported || hasMeta {
					vars = append(vars, o)
				}
			case *gotypes.Func:
				if exported || hasMeta {
					funcs = append(funcs, o)
				}
			case *gotypes.TypeName:
				if exported || pkg.Type(o.Type()).CallConv().IsNative() || typeHasMethodLLGoMeta(pkg, o) {
					typeNames = append(typeNames, o)
				}
			}
		}
	}

	// Encode declaration sections first so all referenced types populate enc.typeDefs
	// in deterministic canonical order.
	var constBuf bytes.Buffer
	writeUvarint(&constBuf, uint64(len(consts)))
	for _, c := range consts {
		writeString(&constBuf, c.Name())
		writeUvarint(&constBuf, uint64(enc.internType(c.Type())))
		writeString(&constBuf, typeStringCanonical(c.Type()))
		writeConstVal(&constBuf, c.Val())
	}

	var varBuf bytes.Buffer
	writeUvarint(&varBuf, uint64(len(vars)))
	for _, v := range vars {
		oh := pkg.objectsMap[v]
		writeString(&varBuf, v.Name())
		writeBool(&varBuf, token.IsExported(v.Name()))
		writeUvarint(&varBuf, uint64(enc.internType(v.Type())))
		writeString(&varBuf, typeStringCanonical(v.Type()))
		if oh != nil {
			varBuf.WriteByte(byte(oh.storage))
			writeOptLinkSpec(&varBuf, oh.hasLink, oh.link)
		} else {
			varBuf.WriteByte(byte(StorageDefault))
			writeOptLinkSpec(&varBuf, false, LinkSpec{})
		}
	}

	var funcBuf bytes.Buffer
	writeUvarint(&funcBuf, uint64(len(funcs)))
	for _, fn := range funcs {
		oh := pkg.objectsMap[fn]
		writeString(&funcBuf, fn.Name())
		writeBool(&funcBuf, token.IsExported(fn.Name()))
		writeUvarint(&funcBuf, uint64(enc.internType(fn.Type())))
		writeString(&funcBuf, typeStringCanonical(fn.Type()))
		writeFuncMeta(&funcBuf, oh)
	}

	var typeDeclBuf bytes.Buffer
	writeUvarint(&typeDeclBuf, uint64(len(typeNames)))
	for _, tn := range typeNames {
		th := pkg.Type(tn.Type())
		writeString(&typeDeclBuf, tn.Name())
		writeBool(&typeDeclBuf, token.IsExported(tn.Name()))
		writeBool(&typeDeclBuf, tn.IsAlias())
		writeUvarint(&typeDeclBuf, uint64(enc.internType(tn.Type())))
		writeString(&typeDeclBuf, typeStringCanonical(tn.Type().Underlying()))
		typeDeclBuf.WriteByte(byte(th.CallConv()))
		writeBool(&typeDeclBuf, th.HasHostLayout())
		writeLayoutInfo(&typeDeclBuf, th.Layout())
		// Export deterministic method list for defined types.
		var methods []*gotypes.Func
		if !tn.IsAlias() {
			if named, ok := tn.Type().(*gotypes.Named); ok {
				methods = make([]*gotypes.Func, named.NumMethods())
				for i := range named.NumMethods() {
					methods[i] = named.Method(i)
				}
				slices.SortFunc(methods, func(a, b *gotypes.Func) int {
					return strings.Compare(a.Name(), b.Name())
				})
			}
		}
		writeUvarint(&typeDeclBuf, uint64(len(methods)))
		for _, m := range methods {
			writeString(&typeDeclBuf, m.Name())
			writeBool(&typeDeclBuf, token.IsExported(m.Name()))
			writeUvarint(&typeDeclBuf, uint64(enc.internType(m.Type())))
			writeString(&typeDeclBuf, typeStringCanonical(m.Type()))
			writeFuncMeta(&typeDeclBuf, pkg.objectsMap[m])
		}
	}

	// Assemble final binary blob: header + type table + declaration sections.
	var out bytes.Buffer
	out.WriteString(exportMagic)
	writeUvarint(&out, exportVersion)
	info := spec.Info()
	writeString(&out, spec.GOOS)
	writeString(&out, spec.GOARCH)
	writeUvarint(&out, uint64(info.PtrSize))
	writeUvarint(&out, uint64(info.WordSize))
	writeUvarint(&out, uint64(info.I64Align))
	writeString(&out, raw.Path())
	writeString(&out, raw.Name())
	writeString(&out, goVersion)
	out.WriteByte(byte(scope))

	writeUvarint(&out, uint64(len(enc.typeDefs)))
	for _, td := range enc.typeDefs {
		writeUvarint(&out, uint64(len(td)))
		out.Write(td)
	}

	out.Write(constBuf.Bytes())
	out.Write(varBuf.Bytes())
	out.Write(funcBuf.Bytes())
	out.Write(typeDeclBuf.Bytes())

	data := out.Bytes()
	return data, sha256.Sum256(data)
}

func objectHasLLGoMeta(o *Object) bool {
	if o == nil {
		return false
	}
	return o.hasLink || o.storage != StorageDefault || o.nonBlocking || o.noEscape || o.noCallback
}

func typeHasMethodLLGoMeta(pkg *Package, tn *gotypes.TypeName) bool {
	if tn.IsAlias() {
		return false
	}
	named, ok := tn.Type().(*gotypes.Named)
	if !ok {
		return false
	}
	for i := range named.NumMethods() {
		if objectHasLLGoMeta(pkg.objectsMap[named.Method(i)]) {
			return true
		}
	}
	return false
}

func typeStringCanonical(t gotypes.Type) string {
	if t == nil {
		return ""
	}
	return gotypes.TypeString(t, func(p *gotypes.Package) string {
		if p == nil {
			return ""
		}
		return p.Path()
	})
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

	case *gotypes.Alias:
		buf.WriteByte(encTypeAlias)
		obj := x.Obj()
		writeString(&buf, pkgPathOf(obj.Pkg()))
		writeString(&buf, pkgNameOf(obj.Pkg()))
		writeString(&buf, obj.Name())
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

func pkgPathOf(p *gotypes.Package) string {
	if p == nil {
		return ""
	}
	return p.Path()
}

func pkgNameOf(p *gotypes.Package) string {
	if p == nil {
		return ""
	}
	return p.Name()
}

func writeUvarint(buf *bytes.Buffer, v uint64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	buf.Write(tmp[:n])
}

func writeVarint(buf *bytes.Buffer, v int64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutVarint(tmp[:], v)
	buf.Write(tmp[:n])
}

func writeBool(buf *bytes.Buffer, b bool) {
	if b {
		buf.WriteByte(1)
	} else {
		buf.WriteByte(0)
	}
}

func writeString(buf *bytes.Buffer, s string) {
	writeUvarint(buf, uint64(len(s)))
	buf.WriteString(s)
}

func writeLayoutInfo(buf *bytes.Buffer, li LayoutInfo) {
	writeVarint(buf, li.Size)
	writeVarint(buf, li.Align)
	writeBool(buf, li.HostLayout)
	writeUvarint(buf, uint64(len(li.FieldOffsets)))
	for _, off := range li.FieldOffsets {
		writeVarint(buf, off)
	}
}

func writeFuncMeta(buf *bytes.Buffer, oh *Object) {
	if oh == nil {
		writeOptLinkSpec(buf, false, LinkSpec{})
		writeBool(buf, false)
		writeBool(buf, false)
		writeBool(buf, false)
		return
	}
	writeOptLinkSpec(buf, oh.hasLink, oh.link)
	writeBool(buf, oh.nonBlocking)
	writeBool(buf, oh.noEscape)
	writeBool(buf, oh.noCallback)
}

func writeOptLinkSpec(buf *bytes.Buffer, has bool, ls LinkSpec) {
	writeBool(buf, has)
	if !has {
		return
	}
	buf.WriteByte(byte(ls.Origin))
	writeString(buf, ls.TargetSym)
	writeUvarint(buf, uint64(ls.Builtin))
	writeBool(buf, ls.IsPullOnly)
	writeBool(buf, ls.IsExport)
	writeBool(buf, ls.Variadic)
	writeString(buf, ls.WasmModule)
	writeString(buf, ls.WasmName)
	if ls.LLVMIntrinsic != nil {
		writeBool(buf, true)
		writeString(buf, ls.LLVMIntrinsic.FullName)
		writeString(buf, ls.LLVMIntrinsic.BaseName)
		writeUvarint(buf, uint64(len(ls.LLVMIntrinsic.ImmArgIdx)))
		for _, idx := range ls.LLVMIntrinsic.ImmArgIdx {
			writeVarint(buf, int64(idx))
		}
	} else {
		writeBool(buf, false)
	}
}

func writeConstVal(buf *bytes.Buffer, v constant.Value) {
	if v == nil {
		buf.WriteByte(byte(constant.Unknown))
		return
	}
	buf.WriteByte(byte(v.Kind()))
	switch v.Kind() {
	case constant.Bool:
		writeBool(buf, constant.BoolVal(v))
	case constant.String:
		writeString(buf, constant.StringVal(v))
	case constant.Int:
		writeString(buf, v.ExactString())
	case constant.Float:
		num := constant.Num(v)
		den := constant.Denom(v)
		if num.Kind() == constant.Int && den.Kind() == constant.Int {
			buf.WriteByte(0)
			writeString(buf, num.ExactString())
			writeString(buf, den.ExactString())
		} else {
			buf.WriteByte(1)
			writeString(buf, v.ExactString())
		}
	case constant.Complex:
		writeConstVal(buf, constant.Real(v))
		writeConstVal(buf, constant.Imag(v))
	}
}

type binReader struct {
	data []byte
	pos  int
}

func (r *binReader) remaining() int { return len(r.data) - r.pos }

func (r *binReader) readByte() (byte, error) {
	if r.pos >= len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

func (r *binReader) readBool() (bool, error) {
	b, err := r.readByte()
	if err != nil {
		return false, err
	}
	if b > 1 {
		return false, fmt.Errorf("types: invalid bool byte %d in export data", b)
	}
	return b == 1, nil
}

func (r *binReader) readUvarint() (uint64, error) {
	v, n := binary.Uvarint(r.data[r.pos:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, errors.New("types: uvarint overflow in export data")
	}
	r.pos += n
	return v, nil
}

func (r *binReader) readVarint() (int64, error) {
	v, n := binary.Varint(r.data[r.pos:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, errors.New("types: varint overflow in export data")
	}
	r.pos += n
	return v, nil
}

func (r *binReader) readBytes(n uint64) ([]byte, error) {
	if n > uint64(r.remaining()) {
		return nil, io.ErrUnexpectedEOF
	}
	out := r.data[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return out, nil
}

func (r *binReader) readString() (string, error) {
	n, err := r.readUvarint()
	if err != nil {
		return "", err
	}
	b, err := r.readBytes(n)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (r *binReader) checkCount(n uint64) error {
	if n > uint64(r.remaining()) || n > math.MaxInt {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (r *binReader) readLayoutInfo() (LayoutInfo, error) {
	sz, err := r.readVarint()
	if err != nil {
		return LayoutInfo{}, err
	}
	al, err := r.readVarint()
	if err != nil {
		return LayoutInfo{}, err
	}
	hl, err := r.readBool()
	if err != nil {
		return LayoutInfo{}, err
	}
	nOff, err := r.readUvarint()
	if err != nil {
		return LayoutInfo{}, err
	}
	if err := r.checkCount(nOff); err != nil {
		return LayoutInfo{}, err
	}
	var offs []int64
	if nOff > 0 {
		offs = make([]int64, nOff)
		for i := range offs {
			v, err := r.readVarint()
			if err != nil {
				return LayoutInfo{}, err
			}
			offs[i] = v
		}
	}
	return LayoutInfo{
		Size:         sz,
		Align:        al,
		HostLayout:   hl,
		FieldOffsets: offs,
	}, nil
}

func (r *binReader) readOptLinkSpec() (*LinkSpec, error) {
	has, err := r.readBool()
	if err != nil || !has {
		return nil, err
	}
	origin, err := r.readByte()
	if err != nil {
		return nil, err
	}
	sym, err := r.readString()
	if err != nil {
		return nil, err
	}
	builtin, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	pullOnly, err := r.readBool()
	if err != nil {
		return nil, err
	}
	isExport, err := r.readBool()
	if err != nil {
		return nil, err
	}
	variadic, err := r.readBool()
	if err != nil {
		return nil, err
	}
	wMod, err := r.readString()
	if err != nil {
		return nil, err
	}
	wName, err := r.readString()
	if err != nil {
		return nil, err
	}
	hasLLVM, err := r.readBool()
	if err != nil {
		return nil, err
	}
	var llvmSpec *directive.LLVMIntrinsicSpec
	if hasLLVM {
		full, err := r.readString()
		if err != nil {
			return nil, err
		}
		base, err := r.readString()
		if err != nil {
			return nil, err
		}
		nImm, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nImm); err != nil {
			return nil, err
		}
		var imm []int
		if nImm > 0 {
			imm = make([]int, nImm)
			for i := range imm {
				v, err := r.readVarint()
				if err != nil {
					return nil, err
				}
				imm[i] = int(v)
			}
		}
		llvmSpec = &directive.LLVMIntrinsicSpec{
			FullName:  full,
			BaseName:  base,
			ImmArgIdx: imm,
		}
	}
	return &LinkSpec{
		Origin:        directive.LinkOrigin(origin),
		TargetSym:     sym,
		Builtin:       directive.BuiltinOp(builtin),
		LLVMIntrinsic: llvmSpec,
		IsPullOnly:    pullOnly,
		IsExport:      isExport,
		Variadic:      variadic,
		WasmModule:    wMod,
		WasmName:      wName,
	}, nil
}

func (r *binReader) readFuncMeta() (*LinkSpec, bool, bool, bool, error) {
	ls, err := r.readOptLinkSpec()
	if err != nil {
		return nil, false, false, false, err
	}
	nb, err := r.readBool()
	if err != nil {
		return nil, false, false, false, err
	}
	ne, err := r.readBool()
	if err != nil {
		return nil, false, false, false, err
	}
	nc, err := r.readBool()
	if err != nil {
		return nil, false, false, false, err
	}
	return ls, nb, ne, nc, nil
}

func (r *binReader) readConstVal() (constant.Value, error) {
	kb, err := r.readByte()
	if err != nil {
		return nil, err
	}
	kind := constant.Kind(kb)
	switch kind {
	case constant.Unknown:
		return constant.MakeUnknown(), nil
	case constant.Bool:
		b, err := r.readBool()
		if err != nil {
			return nil, err
		}
		return constant.MakeBool(b), nil
	case constant.String:
		s, err := r.readString()
		if err != nil {
			return nil, err
		}
		return constant.MakeString(s), nil
	case constant.Int:
		s, err := r.readString()
		if err != nil {
			return nil, err
		}
		return parseExactIntConst(s)
	case constant.Float:
		mode, err := r.readByte()
		if err != nil {
			return nil, err
		}
		switch mode {
		case 0:
			numS, err := r.readString()
			if err != nil {
				return nil, err
			}
			denS, err := r.readString()
			if err != nil {
				return nil, err
			}
			num, err := parseExactIntConst(numS)
			if err != nil {
				return nil, err
			}
			den, err := parseExactIntConst(denS)
			if err != nil {
				return nil, err
			}
			if constant.Sign(den) == 0 {
				return nil, errors.New("types: zero denominator in float constant in export data")
			}
			return constant.BinaryOp(num, token.QUO, den), nil
		case 1:
			lit, err := r.readString()
			if err != nil {
				return nil, err
			}
			return parseExactFloatConst(lit)
		default:
			return nil, fmt.Errorf("types: invalid float encoding mode %d in export data", mode)
		}
	case constant.Complex:
		re, err := r.readConstVal()
		if err != nil {
			return nil, err
		}
		im, err := r.readConstVal()
		if err != nil {
			return nil, err
		}
		if (re.Kind() != constant.Int && re.Kind() != constant.Float) ||
			(im.Kind() != constant.Int && im.Kind() != constant.Float) {
			return nil, errors.New("types: invalid complex constant components in export data")
		}
		return constant.BinaryOp(re, token.ADD, constant.MakeImag(im)), nil
	default:
		return nil, fmt.Errorf("types: invalid constant kind %d in export data", kb)
	}
}

func parseExactIntConst(s string) (constant.Value, error) {
	if s == "" {
		return nil, errors.New("types: empty integer constant in export data")
	}
	neg := false
	raw := s
	if raw[0] == '-' {
		neg = true
		raw = raw[1:]
	}
	v := constant.MakeFromLiteral(raw, token.INT, 0)
	if v.Kind() == constant.Unknown {
		return nil, fmt.Errorf("types: invalid integer constant %q in export data", s)
	}
	if neg {
		v = constant.UnaryOp(token.SUB, v, 0)
	}
	return v, nil
}

func parseExactFloatConst(s string) (constant.Value, error) {
	if s == "" {
		return nil, errors.New("types: empty float constant in export data")
	}
	neg := false
	raw := s
	if raw[0] == '-' {
		neg = true
		raw = raw[1:]
	}
	v := constant.MakeFromLiteral(raw, token.FLOAT, 0)
	if v.Kind() != constant.Float {
		return nil, fmt.Errorf("types: invalid float constant %q in export data", s)
	}
	if neg {
		v = constant.UnaryOp(token.SUB, v, 0)
	}
	return v, nil
}

type decodedExport struct {
	summary  ExportSummary
	typeDefs [][]byte
	consts   []decodedConst
	vars     []decodedVar
	funcs    []decodedFunc
	types    []decodedType
}

type decodedConst struct {
	name    string
	typeIdx uint32
	val     constant.Value
}

type decodedVar struct {
	name    string
	typeIdx uint32
}

type decodedFunc struct {
	name    string
	typeIdx uint32
}

type decodedType struct {
	name     string
	isAlias  bool
	typeIdx  uint32
	callConv directive.CallConv
}

func decodeExportRaw(data []byte) (*decodedExport, error) {
	if len(data) < len(exportMagic) {
		return nil, errors.New("types: export data too short")
	}
	if string(data[:len(exportMagic)]) != exportMagic {
		return nil, errors.New("types: invalid export data magic")
	}
	r := &binReader{data: data, pos: len(exportMagic)}
	ver, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if ver != exportVersion {
		return nil, fmt.Errorf("types: unsupported export data version %d", ver)
	}

	out := &decodedExport{}
	out.summary.Hash = sha256.Sum256(data)

	if out.summary.TargetGOOS, err = r.readString(); err != nil {
		return nil, err
	}
	if out.summary.TargetGOARCH, err = r.readString(); err != nil {
		return nil, err
	}
	ptrSz, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	wordSz, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	i64Al, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	out.summary.PtrSize = int64(ptrSz)
	out.summary.WordSize = int64(wordSz)
	out.summary.I64Align = int64(i64Al)

	if out.summary.PkgPath, err = r.readString(); err != nil {
		return nil, err
	}
	if out.summary.PkgName, err = r.readString(); err != nil {
		return nil, err
	}
	if out.summary.GoVersion, err = r.readString(); err != nil {
		return nil, err
	}
	scByte, err := r.readByte()
	if err != nil {
		return nil, err
	}
	out.summary.Scope = directive.PackageScope(scByte)

	nTypes, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if err := r.checkCount(nTypes); err != nil {
		return nil, err
	}
	out.typeDefs = make([][]byte, nTypes)
	for i := range out.typeDefs {
		n, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		b, err := r.readBytes(n)
		if err != nil {
			return nil, err
		}
		out.typeDefs[i] = b
	}

	// Consts
	nConsts, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if err := r.checkCount(nConsts); err != nil {
		return nil, err
	}
	if nConsts > 0 {
		out.summary.Consts = make([]ExportConst, nConsts)
		out.consts = make([]decodedConst, nConsts)
	}
	for i := range nConsts {
		name, err := r.readString()
		if err != nil {
			return nil, err
		}
		tIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if tIdx == 0 || tIdx > nTypes {
			return nil, fmt.Errorf("types: invalid const type index %d in export data", tIdx)
		}
		tStr, err := r.readString()
		if err != nil {
			return nil, err
		}
		val, err := r.readConstVal()
		if err != nil {
			return nil, err
		}
		out.summary.Consts[i] = ExportConst{
			Name:       name,
			TypeString: tStr,
			ValueKind:  val.Kind(),
			ValueExact: val.ExactString(),
		}
		out.consts[i] = decodedConst{name: name, typeIdx: uint32(tIdx), val: val}
	}

	// Vars
	nVars, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if err := r.checkCount(nVars); err != nil {
		return nil, err
	}
	if nVars > 0 {
		out.summary.Vars = make([]ExportVar, nVars)
		out.vars = make([]decodedVar, nVars)
	}
	for i := range nVars {
		name, err := r.readString()
		if err != nil {
			return nil, err
		}
		exported, err := r.readBool()
		if err != nil {
			return nil, err
		}
		tIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if tIdx == 0 || tIdx > nTypes {
			return nil, fmt.Errorf("types: invalid var type index %d in export data", tIdx)
		}
		tStr, err := r.readString()
		if err != nil {
			return nil, err
		}
		stByte, err := r.readByte()
		if err != nil {
			return nil, err
		}
		ls, err := r.readOptLinkSpec()
		if err != nil {
			return nil, err
		}
		out.summary.Vars[i] = ExportVar{
			Name:         name,
			Exported:     exported,
			TypeString:   tStr,
			StorageClass: StorageClass(stByte),
			Link:         ls,
		}
		out.vars[i] = decodedVar{name: name, typeIdx: uint32(tIdx)}
	}

	// Funcs
	nFuncs, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if err := r.checkCount(nFuncs); err != nil {
		return nil, err
	}
	if nFuncs > 0 {
		out.summary.Funcs = make([]ExportFunc, nFuncs)
		out.funcs = make([]decodedFunc, nFuncs)
	}
	for i := range nFuncs {
		name, err := r.readString()
		if err != nil {
			return nil, err
		}
		exported, err := r.readBool()
		if err != nil {
			return nil, err
		}
		tIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if tIdx == 0 || tIdx > nTypes {
			return nil, fmt.Errorf("types: invalid func type index %d in export data", tIdx)
		}
		sigStr, err := r.readString()
		if err != nil {
			return nil, err
		}
		ls, nb, ne, nc, err := r.readFuncMeta()
		if err != nil {
			return nil, err
		}
		out.summary.Funcs[i] = ExportFunc{
			Name:        name,
			Exported:    exported,
			Signature:   sigStr,
			Link:        ls,
			NonBlocking: nb,
			NoEscape:    ne,
			NoCallback:  nc,
		}
		out.funcs[i] = decodedFunc{name: name, typeIdx: uint32(tIdx)}
	}

	// Types
	nTypeDecls, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if err := r.checkCount(nTypeDecls); err != nil {
		return nil, err
	}
	if nTypeDecls > 0 {
		out.summary.Types = make([]ExportType, nTypeDecls)
		out.types = make([]decodedType, nTypeDecls)
	}
	for i := range nTypeDecls {
		name, err := r.readString()
		if err != nil {
			return nil, err
		}
		exported, err := r.readBool()
		if err != nil {
			return nil, err
		}
		isAlias, err := r.readBool()
		if err != nil {
			return nil, err
		}
		tIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if tIdx == 0 || tIdx > nTypes {
			return nil, fmt.Errorf("types: invalid type decl index %d in export data", tIdx)
		}
		uStr, err := r.readString()
		if err != nil {
			return nil, err
		}
		ccByte, err := r.readByte()
		if err != nil {
			return nil, err
		}
		hl, err := r.readBool()
		if err != nil {
			return nil, err
		}
		li, err := r.readLayoutInfo()
		if err != nil {
			return nil, err
		}
		nMeth, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nMeth); err != nil {
			return nil, err
		}
		var methods []ExportFunc
		if nMeth > 0 {
			methods = make([]ExportFunc, nMeth)
		}
		for mi := range nMeth {
			mName, err := r.readString()
			if err != nil {
				return nil, err
			}
			mExp, err := r.readBool()
			if err != nil {
				return nil, err
			}
			mTypeIdx, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			if mTypeIdx == 0 || mTypeIdx > nTypes {
				return nil, fmt.Errorf("types: invalid method type index %d in export data", mTypeIdx)
			}
			mSig, err := r.readString()
			if err != nil {
				return nil, err
			}
			ls, nb, ne, nc, err := r.readFuncMeta()
			if err != nil {
				return nil, err
			}
			methods[mi] = ExportFunc{
				Name:        mName,
				Exported:    mExp,
				Signature:   mSig,
				Link:        ls,
				NonBlocking: nb,
				NoEscape:    ne,
				NoCallback:  nc,
			}
		}
		out.summary.Types[i] = ExportType{
			Name:       name,
			Exported:   exported,
			IsAlias:    isAlias,
			Underlying: uStr,
			CallConv:   directive.CallConv(ccByte),
			HostLayout: hl,
			Layout:     li,
			Methods:    methods,
		}
		out.types[i] = decodedType{
			name:     name,
			isAlias:  isAlias,
			typeIdx:  uint32(tIdx),
			callConv: directive.CallConv(ccByte),
		}
	}

	if r.remaining() != 0 {
		return nil, fmt.Errorf("types: %d trailing bytes in export data", r.remaining())
	}
	return out, nil
}

// DecodeExportData decodes a canonical L1 ExportData blob produced by Package.ExportData.
func DecodeExportData(data []byte) (*ExportSummary, error) {
	dec, err := decodeExportRaw(data)
	if err != nil {
		return nil, err
	}
	cp := dec.summary
	return &cp, nil
}

type exportImporter struct {
	mu             sync.RWMutex
	blobs          map[string][]byte
	fallback       gotypes.Importer
	pkgs           map[string]*gotypes.Package
	visiting       map[string]bool
	callConvs      map[typeKey]directive.CallConv
	callConvsByPkg map[string]map[string]directive.CallConv
}

// ImporterFromExportData returns a concurrency-safe go/types.Importer that imports
// upstream packages directly from canonical L1 ExportData blobs (preserving LLGo
// calling-convention and HostLayout metadata across packages) with an optional
// fallback importer.
func ImporterFromExportData(blobs map[string][]byte, fallback gotypes.Importer) gotypes.Importer {
	cp := make(map[string][]byte, len(blobs))
	for k, v := range blobs {
		cp[k] = slices.Clone(v)
	}
	return &exportImporter{
		blobs:          cp,
		fallback:       fallback,
		pkgs:           make(map[string]*gotypes.Package),
		visiting:       make(map[string]bool),
		callConvs:      make(map[typeKey]directive.CallConv),
		callConvsByPkg: make(map[string]map[string]directive.CallConv),
	}
}

func (imp *exportImporter) recordCallConvLocked(pkgPath, name string, cc directive.CallConv) {
	if !cc.IsNative() {
		return
	}
	imp.callConvs[typeKey{pkgPath: pkgPath, name: name}] = cc
	byName := imp.callConvsByPkg[pkgPath]
	if byName == nil {
		byName = make(map[string]directive.CallConv)
		imp.callConvsByPkg[pkgPath] = byName
	}
	byName[name] = cc
}

func (imp *exportImporter) lookupCallConv(pkgPath, name string) (directive.CallConv, bool) {
	imp.mu.RLock()
	cc, ok := imp.callConvs[typeKey{pkgPath: pkgPath, name: name}]
	imp.mu.RUnlock()
	return cc, ok
}

func (imp *exportImporter) pkgCallConvs(pkgPath string) map[string]directive.CallConv {
	imp.mu.RLock()
	m := imp.callConvsByPkg[pkgPath]
	if len(m) == 0 {
		imp.mu.RUnlock()
		return nil
	}
	cp := maps.Clone(m)
	imp.mu.RUnlock()
	return cp
}

// peekExportPkgName reads the declared PkgName from a valid export blob header without
// decoding the full type table, so forward-created placeholder packages use the true
// package name even when it differs from the last import-path segment (e.g. foo/v2 -> foo).
func peekExportPkgName(data []byte) string {
	if len(data) < len(exportMagic) || string(data[:len(exportMagic)]) != exportMagic {
		return ""
	}
	r := &binReader{data: data, pos: len(exportMagic)}
	ver, err := r.readUvarint()
	if err != nil || ver != exportVersion {
		return ""
	}
	if _, err := r.readString(); err != nil { // GOOS
		return ""
	}
	if _, err := r.readString(); err != nil { // GOARCH
		return ""
	}
	for range 3 {
		if _, err := r.readUvarint(); err != nil { // PtrSize, WordSize, I64Align
			return ""
		}
	}
	if _, err := r.readString(); err != nil { // PkgPath
		return ""
	}
	pkgName, err := r.readString()
	if err != nil {
		return ""
	}
	return pkgName
}

func (imp *exportImporter) getOrCreatePkg(path, name string) *gotypes.Package {
	if path == "" {
		return nil
	}
	if p, ok := imp.pkgs[path]; ok {
		if name != "" && !p.Complete() && p.Name() != name {
			p.SetName(name)
		}
		return p
	}
	if name == "" {
		if blob, ok := imp.blobs[path]; ok {
			name = peekExportPkgName(blob)
		}
	}
	if name == "" {
		if i := strings.LastIndexByte(path, '/'); i >= 0 {
			name = path[i+1:]
		} else {
			name = path
		}
	}
	p := gotypes.NewPackage(path, name)
	imp.pkgs[path] = p
	return p
}

func (imp *exportImporter) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	return imp.importLocked(path)
}

func (imp *exportImporter) importLocked(path string) (retPkg *gotypes.Package, retErr error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if p, ok := imp.pkgs[path]; ok && p.Complete() {
		return p, nil
	}
	if imp.visiting[path] {
		return nil, fmt.Errorf("types: cyclic package import %q in export data", path)
	}
	blob, ok := imp.blobs[path]
	if !ok {
		if imp.fallback != nil {
			imp.visiting[path] = true
			p, err := imp.fallback.Import(path)
			delete(imp.visiting, path)
			if err == nil && p != nil {
				imp.pkgs[path] = p
			}
			return p, err
		}
		return nil, fmt.Errorf("types: export data not found for package %q", path)
	}

	imp.visiting[path] = true
	defer delete(imp.visiting, path)

	dec, err := decodeExportRaw(blob)
	if err != nil {
		return nil, fmt.Errorf("types: decode export data for %q: %w", path, err)
	}
	if dec.summary.PkgPath == "" {
		return nil, fmt.Errorf("types: export data for %q declares an empty package path", path)
	}
	if dec.summary.PkgPath != path {
		return nil, fmt.Errorf("types: export data package path mismatch: requested %q, blob declares %q", path, dec.summary.PkgPath)
	}

	_, existedBefore := imp.pkgs[path]
	cleanupOnErr := func(err error) (*gotypes.Package, error) {
		if !existedBefore {
			delete(imp.pkgs, path)
		}
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			retPkg, retErr = cleanupOnErr(fmt.Errorf("types: malformed export data for %q: %v", path, r))
		}
	}()

	pkg := imp.getOrCreatePkg(dec.summary.PkgPath, dec.summary.PkgName)
	re := &typeReconstructor{
		imp:          imp,
		curPkg:       pkg,
		ctxt:         gotypes.NewContext(),
		typeDefs:     dec.typeDefs,
		resolved:     make([]gotypes.Type, len(dec.typeDefs)+1),
		visiting:     make([]bool, len(dec.typeDefs)+1),
		boundTParams: make(map[*gotypes.TypeParam]bool),
	}

	// Reconstruct exported declarations in package scope.
	for _, dt := range dec.types {
		if dt.callConv.IsNative() {
			imp.recordCallConvLocked(pkg.Path(), dt.name, dt.callConv)
		}
		t, err := re.resolve(dt.typeIdx)
		if err != nil {
			return cleanupOnErr(err)
		}
		if pkg.Scope().Lookup(dt.name) == nil {
			switch x := t.(type) {
			case *gotypes.Named:
				pkg.Scope().Insert(x.Obj())
			case *gotypes.Alias:
				pkg.Scope().Insert(x.Obj())
			default:
				tn := gotypes.NewTypeName(token.NoPos, pkg, dt.name, t)
				pkg.Scope().Insert(tn)
			}
		}
	}

	for _, dc := range dec.consts {
		t, err := re.resolve(dc.typeIdx)
		if err != nil {
			return cleanupOnErr(err)
		}
		if pkg.Scope().Lookup(dc.name) == nil {
			pkg.Scope().Insert(gotypes.NewConst(token.NoPos, pkg, dc.name, t, dc.val))
		}
	}

	for _, dv := range dec.vars {
		t, err := re.resolve(dv.typeIdx)
		if err != nil {
			return cleanupOnErr(err)
		}
		if pkg.Scope().Lookup(dv.name) == nil {
			pkg.Scope().Insert(gotypes.NewVar(token.NoPos, pkg, dv.name, t))
		}
	}

	for _, df := range dec.funcs {
		t, err := re.resolve(df.typeIdx)
		if err != nil {
			return cleanupOnErr(err)
		}
		sig, ok := t.(*gotypes.Signature)
		if !ok {
			return cleanupOnErr(fmt.Errorf("types: exported func %q has non-signature type %T", df.name, t))
		}
		if pkg.Scope().Lookup(df.name) == nil {
			pkg.Scope().Insert(gotypes.NewFunc(token.NoPos, pkg, df.name, sig))
		}
	}

	for _, iface := range re.interfaces {
		iface.Complete()
	}

	pkg.MarkComplete()
	return pkg, nil
}

type typeReconstructor struct {
	imp          *exportImporter
	curPkg       *gotypes.Package
	ctxt         *gotypes.Context
	typeDefs     [][]byte
	resolved     []gotypes.Type
	visiting     []bool
	boundTParams map[*gotypes.TypeParam]bool
	interfaces   []*gotypes.Interface
}

func (re *typeReconstructor) resolveExternalPkg(pPath, pName string) (*gotypes.Package, error) {
	if pPath == "" {
		return nil, nil
	}
	if re.curPkg != nil && pPath == re.curPkg.Path() {
		return re.curPkg, nil
	}
	if p, ok := re.imp.pkgs[pPath]; ok && p.Complete() {
		return p, nil
	}
	if re.imp.visiting[pPath] {
		return nil, fmt.Errorf("types: cyclic package import %q in export data", pPath)
	}
	if _, hasBlob := re.imp.blobs[pPath]; hasBlob || re.imp.fallback != nil {
		imported, err := re.imp.importLocked(pPath)
		if err == nil && imported != nil {
			return imported, nil
		}
		if hasBlob {
			return nil, err
		}
	}
	return re.imp.getOrCreatePkg(pPath, pName), nil
}

func isValidVariadicLastParam(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if tp, ok := u.(*gotypes.TypeParam); ok {
		iface, ok := tp.Constraint().Underlying().(*gotypes.Interface)
		if !ok || iface.NumEmbeddeds() == 0 {
			return false
		}
		for i := range iface.NumEmbeddeds() {
			emb := iface.EmbeddedType(i)
			if union, ok := emb.(*gotypes.Union); ok {
				for ti := range union.Len() {
					if !isValidVariadicLastParam(union.Term(ti).Type()) {
						return false
					}
				}
				continue
			}
			if !isValidVariadicLastParam(emb) {
				return false
			}
		}
		return true
	}
	switch x := u.Underlying().(type) {
	case *gotypes.Slice:
		return true
	case *gotypes.Basic:
		return x.Kind() == gotypes.String
	default:
		return false
	}
}

func (re *typeReconstructor) resolve(idx uint32) (gotypes.Type, error) {
	if idx == 0 || int(idx) > len(re.typeDefs) {
		return nil, fmt.Errorf("types: invalid type index %d in export data", idx)
	}
	if t := re.resolved[idx]; t != nil {
		return t, nil
	}
	if re.visiting[idx] {
		return nil, fmt.Errorf("types: cyclic unnamed or unresolvable type reference at index %d in export data", idx)
	}
	re.visiting[idx] = true
	defer func() { re.visiting[idx] = false }()

	r := &binReader{data: re.typeDefs[idx-1]}
	tag, err := r.readByte()
	if err != nil {
		return nil, err
	}

	switch tag {
	case encTypeBasic:
		kb, err := r.readByte()
		if err != nil {
			return nil, err
		}
		k := gotypes.BasicKind(kb)
		if int(k) >= len(gotypes.Typ) || gotypes.Typ[k] == nil {
			return nil, fmt.Errorf("types: invalid basic kind %d", kb)
		}
		t := gotypes.Typ[k]
		re.resolved[idx] = t
		return t, nil

	case encTypePointer:
		eIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		elem, err := re.resolve(uint32(eIdx))
		if err != nil {
			return nil, err
		}
		t := gotypes.NewPointer(elem)
		re.resolved[idx] = t
		return t, nil

	case encTypeSlice:
		eIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		elem, err := re.resolve(uint32(eIdx))
		if err != nil {
			return nil, err
		}
		t := gotypes.NewSlice(elem)
		re.resolved[idx] = t
		return t, nil

	case encTypeArray:
		n, err := r.readVarint()
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, fmt.Errorf("types: negative array length %d in export data", n)
		}
		eIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		elem, err := re.resolve(uint32(eIdx))
		if err != nil {
			return nil, err
		}
		t := gotypes.NewArray(elem, n)
		re.resolved[idx] = t
		return t, nil

	case encTypeMap:
		kIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		vIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		kt, err := re.resolve(uint32(kIdx))
		if err != nil {
			return nil, err
		}
		vt, err := re.resolve(uint32(vIdx))
		if err != nil {
			return nil, err
		}
		t := gotypes.NewMap(kt, vt)
		re.resolved[idx] = t
		return t, nil

	case encTypeChan:
		dirByte, err := r.readByte()
		if err != nil {
			return nil, err
		}
		dir := gotypes.ChanDir(dirByte)
		if dir != gotypes.SendRecv && dir != gotypes.SendOnly && dir != gotypes.RecvOnly {
			return nil, fmt.Errorf("types: invalid chan direction %d in export data", dirByte)
		}
		eIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		elem, err := re.resolve(uint32(eIdx))
		if err != nil {
			return nil, err
		}
		t := gotypes.NewChan(dir, elem)
		re.resolved[idx] = t
		return t, nil

	case encTypeStruct:
		if _, err := r.readBool(); err != nil {
			return nil, err
		}
		if _, err := r.readLayoutInfo(); err != nil {
			return nil, err
		}
		nFields, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nFields); err != nil {
			return nil, err
		}
		fields := make([]*gotypes.Var, nFields)
		tags := make([]string, nFields)
		for i := range nFields {
			fName, err := r.readString()
			if err != nil {
				return nil, err
			}
			fPkgPath, err := r.readString()
			if err != nil {
				return nil, err
			}
			fTag, err := r.readString()
			if err != nil {
				return nil, err
			}
			fEmb, err := r.readBool()
			if err != nil {
				return nil, err
			}
			fTypeIdx, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			ft, err := re.resolve(uint32(fTypeIdx))
			if err != nil {
				return nil, err
			}
			fields[i] = gotypes.NewField(token.NoPos, re.imp.getOrCreatePkg(fPkgPath, ""), fName, ft, fEmb)
			tags[i] = fTag
		}
		t := gotypes.NewStruct(fields, tags)
		re.resolved[idx] = t
		return t, nil

	case encTypeSignature:
		variadic, err := r.readBool()
		if err != nil {
			return nil, err
		}
		hasRecv, err := r.readBool()
		if err != nil {
			return nil, err
		}
		var recv *gotypes.Var
		if hasRecv {
			rName, err := r.readString()
			if err != nil {
				return nil, err
			}
			rPkg, err := r.readString()
			if err != nil {
				return nil, err
			}
			rIdx, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			rt, err := re.resolve(uint32(rIdx))
			if err != nil {
				return nil, err
			}
			recv = gotypes.NewParam(token.NoPos, re.imp.getOrCreatePkg(rPkg, ""), rName, rt)
		}
		recvTParams, err := re.readTypeParams(r)
		if err != nil {
			return nil, err
		}
		if len(recvTParams) > 0 && recv == nil {
			return nil, errors.New("types: signature with receiver type params missing receiver in export data")
		}
		for _, tp := range recvTParams {
			if re.boundTParams[tp] {
				return nil, errors.New("types: duplicate receiver type parameter binding in export data")
			}
			re.boundTParams[tp] = true
		}
		tparams, err := re.readTypeParams(r)
		if err != nil {
			return nil, err
		}
		for _, tp := range tparams {
			if re.boundTParams[tp] {
				return nil, errors.New("types: duplicate signature type parameter binding in export data")
			}
			re.boundTParams[tp] = true
		}
		params, err := re.readTuple(r)
		if err != nil {
			return nil, err
		}
		if variadic {
			if params == nil || params.Len() == 0 || !isValidVariadicLastParam(params.At(params.Len()-1).Type()) {
				return nil, errors.New("types: invalid variadic signature in export data")
			}
		}
		results, err := re.readTuple(r)
		if err != nil {
			return nil, err
		}
		t := gotypes.NewSignatureType(recv, recvTParams, tparams, params, results, variadic)
		re.resolved[idx] = t
		return t, nil

	case encTypeInterface:
		nMeth, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nMeth); err != nil {
			return nil, err
		}
		meths := make([]*gotypes.Func, nMeth)
		for i := range nMeth {
			mName, err := r.readString()
			if err != nil {
				return nil, err
			}
			mPkg, err := r.readString()
			if err != nil {
				return nil, err
			}
			mIdx, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			mt, err := re.resolve(uint32(mIdx))
			if err != nil {
				return nil, err
			}
			sig, ok := mt.(*gotypes.Signature)
			if !ok {
				return nil, fmt.Errorf("types: interface method %q has non-signature type", mName)
			}
			meths[i] = gotypes.NewFunc(token.NoPos, re.imp.getOrCreatePkg(mPkg, ""), mName, sig)
		}
		nEmb, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nEmb); err != nil {
			return nil, err
		}
		embs := make([]gotypes.Type, nEmb)
		for i := range nEmb {
			eIdx, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			et, err := re.resolve(uint32(eIdx))
			if err != nil {
				return nil, err
			}
			embs[i] = et
		}
		iface := gotypes.NewInterfaceType(meths, embs)
		re.interfaces = append(re.interfaces, iface)
		re.resolved[idx] = iface
		return iface, nil

	case encTypeNamed:
		pPath, err := r.readString()
		if err != nil {
			return nil, err
		}
		pName, err := r.readString()
		if err != nil {
			return nil, err
		}
		tName, err := r.readString()
		if err != nil {
			return nil, err
		}
		ccByte, err := r.readByte()
		if err != nil {
			return nil, err
		}
		if _, err := r.readBool(); err != nil {
			return nil, err
		}
		if _, err := r.readLayoutInfo(); err != nil {
			return nil, err
		}
		originIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		cc := directive.CallConv(ccByte)
		if cc.IsNative() {
			re.imp.recordCallConvLocked(pPath, tName, cc)
		}

		// Handle universe predeclared named types (e.g. error, comparable).
		if pPath == "" {
			if uObj := gotypes.Universe.Lookup(tName); uObj != nil {
				re.resolved[idx] = uObj.Type()
				return uObj.Type(), nil
			}
		}

		ownerPkg, err := re.resolveExternalPkg(pPath, pName)
		if err != nil {
			return nil, err
		}

		// Instantiated generic named type: instantiate from its generic origin so
		// cross-package type identity matches `Origin[TArgs...]`.
		if originIdx != 0 {
			orig, err := re.resolve(uint32(originIdx))
			if err != nil {
				return nil, err
			}
			origNamed, ok := orig.(*gotypes.Named)
			if !ok || origNamed.TypeParams().Len() == 0 {
				return nil, fmt.Errorf("types: invalid generic origin at index %d in export data", originIdx)
			}
			if _, err := re.readTypeParams(r); err != nil {
				return nil, err
			}
			nTArgs, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			if err := r.checkCount(nTArgs); err != nil {
				return nil, err
			}
			if int(nTArgs) != origNamed.TypeParams().Len() {
				return nil, fmt.Errorf("types: generic type arg count mismatch for %q: got %d, want %d", tName, nTArgs, origNamed.TypeParams().Len())
			}
			targs := make([]gotypes.Type, nTArgs)
			for i := range nTArgs {
				aIdx, err := r.readUvarint()
				if err != nil {
					return nil, err
				}
				at, err := re.resolve(uint32(aIdx))
				if err != nil {
					return nil, err
				}
				targs[i] = at
			}
			inst, err := gotypes.Instantiate(re.ctxt, origNamed, targs, false)
			if err != nil {
				return nil, err
			}
			re.resolved[idx] = inst
			return inst, nil
		}

		// Reuse existing non-instantiated named type from ownerPkg if already present.
		if ownerPkg != nil {
			if existing, ok := ownerPkg.Scope().Lookup(tName).(*gotypes.TypeName); ok {
				if named, ok := existing.Type().(*gotypes.Named); ok {
					re.resolved[idx] = named
					return named, nil
				}
			}
		}

		// Allocate placeholder Named BEFORE resolving type params and underlying type
		// so cyclic definitions and F-bounded generic constraints terminate cleanly.
		tn := gotypes.NewTypeName(token.NoPos, ownerPkg, tName, nil)
		named := gotypes.NewNamed(tn, nil, nil)
		re.resolved[idx] = named
		if ownerPkg != nil && ownerPkg.Scope().Lookup(tName) == nil {
			ownerPkg.Scope().Insert(tn)
		}

		tparams, err := re.readTypeParams(r)
		if err != nil {
			return nil, err
		}
		if len(tparams) > 0 {
			for _, tp := range tparams {
				if re.boundTParams[tp] {
					return nil, fmt.Errorf("types: duplicate type parameter binding on %q in export data", tName)
				}
				re.boundTParams[tp] = true
			}
			named.SetTypeParams(tparams)
		}
		nTArgs, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nTArgs); err != nil {
			return nil, err
		}
		for range nTArgs {
			if _, err := r.readUvarint(); err != nil {
				return nil, err
			}
		}
		uIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}

		under, err := re.resolve(uint32(uIdx))
		if err != nil {
			return nil, err
		}
		if _, isNamed := gotypes.Unalias(under).(*gotypes.Named); isNamed {
			return nil, fmt.Errorf("types: named type %q cannot have named underlying type in export data", tName)
		}
		named.SetUnderlying(under)

		nMeth, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nMeth); err != nil {
			return nil, err
		}
		for range nMeth {
			mName, err := r.readString()
			if err != nil {
				return nil, err
			}
			mPkg, err := r.readString()
			if err != nil {
				return nil, err
			}
			mIdx, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			if _, _, _, _, err := r.readFuncMeta(); err != nil {
				return nil, err
			}
			mt, err := re.resolve(uint32(mIdx))
			if err != nil {
				return nil, err
			}
			if sig, ok := mt.(*gotypes.Signature); ok {
				named.AddMethod(gotypes.NewFunc(token.NoPos, re.imp.getOrCreatePkg(mPkg, ""), mName, sig))
			}
		}
		return named, nil

	case encTypeAlias:
		pPath, err := r.readString()
		if err != nil {
			return nil, err
		}
		pName, err := r.readString()
		if err != nil {
			return nil, err
		}
		tName, err := r.readString()
		if err != nil {
			return nil, err
		}
		if pPath == "" {
			if uObj := gotypes.Universe.Lookup(tName); uObj != nil {
				re.resolved[idx] = uObj.Type()
				return uObj.Type(), nil
			}
		}
		tparams, err := re.readTypeParams(r)
		if err != nil {
			return nil, err
		}
		nTArgs, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nTArgs); err != nil {
			return nil, err
		}
		for range nTArgs {
			if _, err := r.readUvarint(); err != nil {
				return nil, err
			}
		}
		rhsIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		ownerPkg, err := re.resolveExternalPkg(pPath, pName)
		if err != nil {
			return nil, err
		}
		if ownerPkg != nil && nTArgs == 0 {
			if existing, ok := ownerPkg.Scope().Lookup(tName).(*gotypes.TypeName); ok {
				if al, ok := existing.Type().(*gotypes.Alias); ok {
					re.resolved[idx] = al
					return al, nil
				}
			}
		}
		tn := gotypes.NewTypeName(token.NoPos, ownerPkg, tName, nil)
		rhs, err := re.resolve(uint32(rhsIdx))
		if err != nil {
			return nil, err
		}
		al := gotypes.NewAlias(tn, rhs)
		if len(tparams) > 0 && nTArgs == 0 {
			for _, tp := range tparams {
				if re.boundTParams[tp] {
					return nil, fmt.Errorf("types: duplicate type parameter binding on alias %q in export data", tName)
				}
				re.boundTParams[tp] = true
			}
			al.SetTypeParams(tparams)
		}
		re.resolved[idx] = al
		if ownerPkg != nil && nTArgs == 0 && ownerPkg.Scope().Lookup(tName) == nil {
			ownerPkg.Scope().Insert(tn)
		}
		return al, nil

	case encTypeTypeParam:
		pPath, err := r.readString()
		if err != nil {
			return nil, err
		}
		tpName, err := r.readString()
		if err != nil {
			return nil, err
		}
		cIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		tn := gotypes.NewTypeName(token.NoPos, re.imp.getOrCreatePkg(pPath, ""), tpName, nil)
		tp := gotypes.NewTypeParam(tn, nil)
		re.resolved[idx] = tp
		ct, err := re.resolve(uint32(cIdx))
		if err != nil {
			return nil, err
		}
		tp.SetConstraint(ct)
		return tp, nil

	case encTypeUnion:
		n, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, errors.New("types: empty union type in export data")
		}
		if err := r.checkCount(n); err != nil {
			return nil, err
		}
		terms := make([]*gotypes.Term, n)
		for i := range n {
			tilde, err := r.readBool()
			if err != nil {
				return nil, err
			}
			tIdx, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			tt, err := re.resolve(uint32(tIdx))
			if err != nil {
				return nil, err
			}
			terms[i] = gotypes.NewTerm(tilde, tt)
		}
		u := gotypes.NewUnion(terms)
		re.resolved[idx] = u
		return u, nil

	default:
		return nil, fmt.Errorf("types: unknown encoded type tag %d", tag)
	}
}

func (re *typeReconstructor) readTypeParams(r *binReader) ([]*gotypes.TypeParam, error) {
	n, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	if err := r.checkCount(n); err != nil {
		return nil, err
	}
	out := make([]*gotypes.TypeParam, n)
	for i := range n {
		idx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		t, err := re.resolve(uint32(idx))
		if err != nil {
			return nil, err
		}
		tp, ok := t.(*gotypes.TypeParam)
		if !ok {
			return nil, fmt.Errorf("types: expected TypeParam at index %d, got %T", idx, t)
		}
		out[i] = tp
	}
	return out, nil
}

func (re *typeReconstructor) readTuple(r *binReader) (*gotypes.Tuple, error) {
	n, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	if err := r.checkCount(n); err != nil {
		return nil, err
	}
	vars := make([]*gotypes.Var, n)
	for i := range n {
		name, err := r.readString()
		if err != nil {
			return nil, err
		}
		pPath, err := r.readString()
		if err != nil {
			return nil, err
		}
		tIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		t, err := re.resolve(uint32(tIdx))
		if err != nil {
			return nil, err
		}
		vars[i] = gotypes.NewParam(token.NoPos, re.imp.getOrCreatePkg(pPath, ""), name, t)
	}
	return gotypes.NewTuple(vars...), nil
}
