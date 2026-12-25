package types

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/constant"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

const (
	exportMagic   = "LLGOEX01"
	exportVersion = uint64(4)
)

// ExportVersion returns the canonical L1 ExportData binary format version.
func ExportVersion() uint64 { return exportVersion }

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
	ValueKind  constant.Kind
	ValueExact string
}

// ExportVar is one decoded variable entry from L1 ExportData.
type ExportVar struct {
	Name         string
	Exported     bool
	StorageClass StorageClass
	Section      string
	Align        int32
	Weak         bool
	Volatile     bool
	Link         *LinkSpec
}

// ExportFunc is one decoded function or method entry from L1 ExportData.
type ExportFunc struct {
	Name           string
	Link           *LinkSpec
	Exported       bool
	NonBlocking    bool
	NoEscape       bool
	NoCallback     bool
	UintptrEscapes bool
	Section        string
	Interrupt      string
	Weak           bool
	Volatile       bool
}

// ExportType is one decoded type entry from L1 ExportData.
type ExportType struct {
	Name       string
	Exported   bool
	IsAlias    bool
	CallConv   directive.CallConv
	HostLayout bool
	Layout     LayoutInfo
	Methods    []ExportFunc
}

// ExportSummary is the decoded representation of a canonical L1 ExportData blob.
type ExportSummary struct {
	PkgPath        string
	PkgName        string
	GoVersion      string
	Scope          directive.PackageScope
	TargetGOOS     string
	TargetGOARCH   string
	PtrSize        int64
	WordSize       int64
	I64Align       int64
	Hash           [32]byte
	Consts         []ExportConst
	Vars           []ExportVar
	Funcs          []ExportFunc
	Types          []ExportType
	GenericImports []string
	GenericFiles   []GenericFile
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
		writeConstVal(&constBuf, c.Val())
	}

	var varBuf bytes.Buffer
	writeUvarint(&varBuf, uint64(len(vars)))
	for _, v := range vars {
		oh := pkg.objectsMap[v]
		writeString(&varBuf, v.Name())
		writeBool(&varBuf, token.IsExported(v.Name()))
		writeUvarint(&varBuf, uint64(enc.internType(v.Type())))
		if oh != nil {
			varBuf.WriteByte(byte(oh.storage))
			writeString(&varBuf, oh.section)
			writeVarint(&varBuf, int64(oh.align))
			writeBool(&varBuf, oh.weak)
			writeBool(&varBuf, oh.volatile)
			writeOptLinkSpec(&varBuf, oh.hasLink, oh.link)
		} else {
			varBuf.WriteByte(byte(StorageDefault))
			writeString(&varBuf, "")
			writeVarint(&varBuf, 0)
			writeBool(&varBuf, false)
			writeBool(&varBuf, false)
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
	writeGenericPackage(&out, pkg.genericPkgs[raw.Path()])

	data := out.Bytes()
	return data, sha256.Sum256(data)
}

func objectHasLLGoMeta(o *Object) bool {
	if o == nil {
		return false
	}
	return o.hasLink || o.storage != StorageDefault || o.nonBlocking || o.noEscape || o.noCallback || o.uintptrEscapes ||
		o.section != "" || o.align != 0 || o.interrupt != "" || o.weak || o.volatile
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

type decodedExport struct {
	summary    ExportSummary
	typeDefs   [][]byte
	consts     []decodedConst
	vars       []decodedVar
	funcs      []decodedFunc
	types      []decodedType
	genericPkg *GenericPackage
}

type decodedConst struct {
	name    string
	typeIdx uint32
	val     constant.Value
}

type decodedVar struct {
	name    string
	typeIdx uint32
	meta    objectMeta
}

type decodedFunc struct {
	name    string
	typeIdx uint32
	meta    objectMeta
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
		val, err := r.readConstVal()
		if err != nil {
			return nil, err
		}
		out.summary.Consts[i] = ExportConst{
			Name:       name,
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
		stByte, err := r.readByte()
		if err != nil {
			return nil, err
		}
		sec, err := r.readString()
		if err != nil {
			return nil, err
		}
		al, err := r.readVarint()
		if err != nil {
			return nil, err
		}
		weak, err := r.readBool()
		if err != nil {
			return nil, err
		}
		volatile, err := r.readBool()
		if err != nil {
			return nil, err
		}
		ls, err := r.readOptLinkSpec()
		if err != nil {
			return nil, err
		}
		vm := makeVarMeta(StorageClass(stByte), ls)
		vm.section = sec
		vm.align = int32(al)
		vm.weak = weak
		vm.volatile = volatile
		out.summary.Vars[i] = ExportVar{
			Name:         name,
			Exported:     exported,
			StorageClass: StorageClass(stByte),
			Section:      sec,
			Align:        int32(al),
			Weak:         weak,
			Volatile:     volatile,
			Link:         ls,
		}
		out.vars[i] = decodedVar{name: name, typeIdx: uint32(tIdx), meta: vm}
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
		fm, err := r.readFuncMeta()
		if err != nil {
			return nil, err
		}
		out.summary.Funcs[i] = ExportFunc{
			Name:           name,
			Exported:       exported,
			Link:           fm.linkPtr(),
			NonBlocking:    fm.nonBlocking,
			NoEscape:       fm.noEscape,
			NoCallback:     fm.noCallback,
			UintptrEscapes: fm.uintptrEscapes,
			Section:        fm.section,
			Interrupt:      fm.interrupt,
			Weak:           fm.weak,
			Volatile:       fm.volatile,
		}
		out.funcs[i] = decodedFunc{name: name, typeIdx: uint32(tIdx), meta: fm}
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
			fm, err := r.readFuncMeta()
			if err != nil {
				return nil, err
			}
			methods[mi] = ExportFunc{
				Name:           mName,
				Exported:       mExp,
				Link:           fm.linkPtr(),
				NonBlocking:    fm.nonBlocking,
				NoEscape:       fm.noEscape,
				NoCallback:     fm.noCallback,
				UintptrEscapes: fm.uintptrEscapes,
			}
		}
		out.summary.Types[i] = ExportType{
			Name:       name,
			Exported:   exported,
			IsAlias:    isAlias,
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

	gp, err := readGenericPackage(r, out.summary.PkgPath, out.summary.PkgName)
	if err != nil {
		return nil, err
	}
	if gp != nil {
		out.genericPkg = gp
		out.summary.GenericImports = slices.Clone(gp.Imports)
		out.summary.GenericFiles = slices.Clone(gp.Files)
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
