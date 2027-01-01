package goir

import (
	"cmp"
	"fmt"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/types"
)

func canonicalFuncSym(fn *gotypes.Func) string {
	sig, _ := fn.Type().(*gotypes.Signature)
	if sig != nil && sig.Recv() != nil {
		recvName := canonicalTypeName(sig.Recv().Type(), nil)
		return "(" + recvName + ")." + fn.Name()
	}
	pkgPath := ""
	if fn.Pkg() != nil {
		pkgPath = fn.Pkg().Path()
	}
	if pkgPath != "" {
		return pkgPath + "." + fn.Name()
	}
	return fn.Name()
}

func (b *pkgBuilder) instantiatedFuncSym(orig *gotypes.Func, targs []gotypes.Type) string {
	sig, _ := orig.Type().(*gotypes.Signature)
	argStrs := make([]string, len(targs))
	for i, ta := range targs {
		argStrs[i] = canonicalTypeName(ta, b.localNamedScope)
	}
	if sig != nil && sig.Recv() != nil {
		recvT := sig.Recv().Type()
		isPtr := false
		if ptr, ok := gotypes.Unalias(recvT).(*gotypes.Pointer); ok {
			isPtr = true
			recvT = ptr.Elem()
		}
		base := canonicalNamedBase(recvT, b.localNamedScope)
		nRecv := sig.RecvTypeParams().Len()
		if nRecv > len(argStrs) {
			nRecv = len(argStrs)
		}
		instRecv := base
		if nRecv > 0 {
			instRecv += "[" + strings.Join(argStrs[:nRecv], ",") + "]"
		}
		if isPtr {
			instRecv = "*" + instRecv
		}
		sym := "(" + instRecv + ")." + orig.Name()
		if nRecv < len(argStrs) {
			sym += "[" + strings.Join(argStrs[nRecv:], ",") + "]"
		}
		return sym
	}
	base := canonicalFuncSym(orig)
	return base + "[" + strings.Join(argStrs, ",") + "]"
}

func canonicalNamedBase(t gotypes.Type, localNames map[*gotypes.TypeName]string) string {
	u := gotypes.Unalias(t)
	if named, ok := u.(*gotypes.Named); ok {
		obj := named.Obj()
		if obj != nil {
			if ln, ok := localNames[obj]; ok {
				return ln
			}
			if obj.Pkg() != nil && obj.Pkg().Path() != "" {
				return obj.Pkg().Path() + "." + obj.Name()
			}
			return obj.Name()
		}
	}
	return u.String()
}

func canonicalTypeName(t gotypes.Type, localNames map[*gotypes.TypeName]string) string {
	if t == nil {
		return ""
	}
	u := gotypes.Unalias(t)
	switch x := u.(type) {
	case *gotypes.Basic:
		switch x.Kind() {
		case gotypes.Byte:
			return "uint8"
		case gotypes.Rune:
			return "int32"
		default:
			return x.Name()
		}
	case *gotypes.Named:
		base := canonicalNamedBase(x, localNames)
		if targs := x.TypeArgs(); targs != nil && targs.Len() > 0 {
			parts := make([]string, targs.Len())
			for i := range targs.Len() {
				parts[i] = canonicalTypeName(targs.At(i), localNames)
			}
			baseNoGen, genSuffix := splitLocalVargenSuffix(base)
			return baseNoGen + "[" + strings.Join(parts, ",") + "]" + genSuffix
		}
		return base
	case *gotypes.Pointer:
		return "*" + canonicalTypeName(x.Elem(), localNames)
	case *gotypes.Slice:
		return "[]" + canonicalTypeName(x.Elem(), localNames)
	case *gotypes.Array:
		return fmt.Sprintf("[%d]%s", x.Len(), canonicalTypeName(x.Elem(), localNames))
	case *gotypes.Map:
		return fmt.Sprintf("map[%s]%s", canonicalTypeName(x.Key(), localNames), canonicalTypeName(x.Elem(), localNames))
	case *gotypes.Chan:
		switch x.Dir() {
		case gotypes.RecvOnly:
			return "<-chan " + canonicalTypeName(x.Elem(), localNames)
		case gotypes.SendOnly:
			return "chan<- " + canonicalTypeName(x.Elem(), localNames)
		default:
			elem := canonicalTypeName(x.Elem(), localNames)
			if strings.HasPrefix(elem, "<-") {
				return "chan (" + elem + ")"
			}
			return "chan " + elem
		}
	case *gotypes.Signature:
		return canonicalSigString(x, localNames)
	case *gotypes.Interface:
		if x.NumMethods() == 0 {
			return "any"
		}
		parts := make([]string, x.NumMethods())
		for i := range x.NumMethods() {
			m := x.Method(i)
			name := m.Name()
			if !token.IsExported(name) && m.Pkg() != nil && m.Pkg().Path() != "" {
				name = m.Pkg().Path() + "." + name
			}
			parts[i] = name + canonicalSigString(m.Type().(*gotypes.Signature), localNames)
		}
		slices.Sort(parts)
		return "interface{" + strings.Join(parts, ";") + "}"
	case *gotypes.Struct:
		if x.NumFields() == 0 {
			return "struct{}"
		}
		parts := make([]string, x.NumFields())
		for i := range x.NumFields() {
			f := x.Field(i)
			ftStr := canonicalTypeName(f.Type(), localNames)
			name := f.Name()
			if !token.IsExported(name) && f.Pkg() != nil && f.Pkg().Path() != "" {
				name = f.Pkg().Path() + "." + name
			}
			if f.Embedded() {
				if embeddedFieldMatchesTypeName(f) {
					parts[i] = ftStr
				} else {
					parts[i] = name + " = " + ftStr
				}
			} else {
				parts[i] = name + " " + ftStr
			}
			if tag := x.Tag(i); tag != "" {
				parts[i] += fmt.Sprintf(" %q", tag)
			}
		}
		return "struct{" + strings.Join(parts, ";") + "}"
	default:
		return u.String()
	}
}

func canonicalSigString(sig *gotypes.Signature, localNames map[*gotypes.TypeName]string) string {
	var sb strings.Builder
	sb.WriteByte('(')
	if params := sig.Params(); params != nil {
		for i := range params.Len() {
			if i > 0 {
				sb.WriteByte(',')
			}
			pt := params.At(i).Type()
			if sig.Variadic() && i == params.Len()-1 {
				if sl, ok := gotypes.Unalias(pt).Underlying().(*gotypes.Slice); ok {
					sb.WriteString("...")
					sb.WriteString(canonicalTypeName(sl.Elem(), localNames))
					continue
				}
			}
			sb.WriteString(canonicalTypeName(pt, localNames))
		}
	}
	sb.WriteString(")(")
	if results := sig.Results(); results != nil {
		for i := range results.Len() {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(canonicalTypeName(results.At(i).Type(), localNames))
		}
	}
	sb.WriteByte(')')
	return sb.String()
}

// canonicalIfaceSlotKey returns the structural interface method slot key shared
// by OpIfaceCall, FuncSummary.IfaceCallSlots, and RawSummary.BoxedImpls.
func canonicalIfaceSlotKey(m *gotypes.Func, localNames map[*gotypes.TypeName]string) string {
	sig, _ := m.Type().(*gotypes.Signature)
	return canonicalIfaceSlotKeyWithSig(m, sig, localNames)
}

func canonicalIfaceSlotKeyWithSig(m *gotypes.Func, sig *gotypes.Signature, localNames map[*gotypes.TypeName]string) string {
	name := m.Name()
	if !token.IsExported(name) && m.Pkg() != nil && m.Pkg().Path() != "" {
		name = m.Pkg().Path() + "." + name
	}
	return name + canonicalSigString(sig, localNames)
}

// ---------------------------------------------------------------------------
// Canonical Target-Exact Type Lowerer (cycle-safe, zero duplicate TypeIDs)
// ---------------------------------------------------------------------------

type arrayTypeKey struct {
	elem   TypeID
	length int64
}

type mapTypeKey struct {
	key  TypeID
	elem TypeID
}

type chanTypeKey struct {
	elem TypeID
	dir  uint8
}

type pendingAnon struct {
	id  TypeID
	typ gotypes.Type
}

type typeLowerer struct {
	b *pkgBuilder

	basicCache  map[TypeKind]TypeID
	ptrCache    map[TypeID]TypeID
	sliceCache  map[TypeID]TypeID
	arrayCache  map[arrayTypeKey]TypeID
	mapCache    map[mapTypeKey]TypeID
	chanCache   map[chanTypeKey]TypeID
	funcCache   map[string]TypeID
	structCache map[string]TypeID
	ifaceCache  map[string]TypeID

	namedByKey   map[string]TypeID
	loweredNamed []*gotypes.Named
	pendingNamed []*gotypes.Named
	pendingAnons []pendingAnon
	anonInFlight map[gotypes.Type]TypeID
}

func newTypeLowerer(b *pkgBuilder) *typeLowerer {
	return &typeLowerer{
		b:            b,
		basicCache:   make(map[TypeKind]TypeID),
		ptrCache:     make(map[TypeID]TypeID),
		sliceCache:   make(map[TypeID]TypeID),
		arrayCache:   make(map[arrayTypeKey]TypeID),
		mapCache:     make(map[mapTypeKey]TypeID),
		chanCache:    make(map[chanTypeKey]TypeID),
		funcCache:    make(map[string]TypeID),
		structCache:  make(map[string]TypeID),
		ifaceCache:   make(map[string]TypeID),
		namedByKey:   make(map[string]TypeID),
		anonInFlight: make(map[gotypes.Type]TypeID),
	}
}

func (tl *typeLowerer) basic(kind TypeKind) TypeID {
	if id, ok := tl.basicCache[kind]; ok {
		return id
	}
	id := tl.b.pkg.AddBasicType(kind)
	tl.basicCache[kind] = id
	return id
}

func (tl *typeLowerer) ptrTo(elem TypeID) TypeID {
	if id, ok := tl.ptrCache[elem]; ok {
		return id
	}
	id := tl.b.pkg.AddPointerType(elem)
	tl.ptrCache[elem] = id
	return id
}

func (tl *typeLowerer) sliceOf(elem TypeID) TypeID {
	if id, ok := tl.sliceCache[elem]; ok {
		return id
	}
	id := tl.b.pkg.AddSliceType(elem)
	tl.sliceCache[elem] = id
	return id
}

func (tl *typeLowerer) lower(t gotypes.Type) TypeID {
	id := tl.lowerInner(t, false)
	tl.drainPending()
	return id
}

func (tl *typeLowerer) drainPending() {
	for len(tl.pendingNamed) > 0 || len(tl.pendingAnons) > 0 {
		for len(tl.pendingNamed) > 0 {
			named := tl.pendingNamed[0]
			tl.pendingNamed = tl.pendingNamed[1:]
			name := canonicalTypeName(named, tl.b.localNamedScope)
			id := tl.namedByKey[name]
			if tl.b.pkg.types[id].incomplete {
				tl.completeNamed(id, named)
			}
		}
		for len(tl.pendingAnons) > 0 {
			pa := tl.pendingAnons[0]
			tl.pendingAnons = tl.pendingAnons[1:]
			if tl.b.pkg.types[pa.id].incomplete {
				tl.completeAnon(pa.id, pa.typ)
			}
		}
	}
}

func (tl *typeLowerer) lowerInner(t gotypes.Type, allowIncomplete bool) TypeID {
	if t == nil {
		return tl.basic(TypeVoid)
	}
	u := gotypes.Unalias(t)
	switch x := u.(type) {
	case *gotypes.Basic:
		return tl.basic(basicKindFromGo(x.Kind()))

	case *gotypes.Named:
		name := canonicalTypeName(x, tl.b.localNamedScope)
		id, exists := tl.namedByKey[name]
		if !exists {
			if obj := x.Obj(); obj != nil {
				tl.b.recordGoPkgName(obj.Pkg())
			}
			if targs := x.TypeArgs(); targs != nil && targs.Len() > 0 {
				for i := range targs.Len() {
					tl.b.recordTypePkgNames(targs.At(i), nil)
				}
			}
			id = tl.b.pkg.DeclareNamedType(name)
			tl.namedByKey[name] = id
			tl.loweredNamed = append(tl.loweredNamed, x)
			tl.pendingNamed = append(tl.pendingNamed, x)
		}
		if !allowIncomplete && tl.b.pkg.types[id].incomplete {
			tl.completeNamed(id, x)
		}
		return id

	case *gotypes.Pointer:
		elem := tl.lowerInner(x.Elem(), true)
		return tl.ptrTo(elem)

	case *gotypes.Slice:
		elem := tl.lowerInner(x.Elem(), true)
		return tl.sliceOf(elem)

	case *gotypes.Array:
		if allowIncomplete {
			if id, ok := tl.anonInFlight[x]; ok {
				return id
			}
			// If element contains a cycle back to an incomplete named type, defer completion.
			id := tl.b.pkg.declareAnonType()
			tl.anonInFlight[x] = id
			tl.pendingAnons = append(tl.pendingAnons, pendingAnon{id: id, typ: x})
			return id
		}
		elem := tl.lowerInner(x.Elem(), false)
		key := arrayTypeKey{elem: elem, length: x.Len()}
		if id, ok := tl.arrayCache[key]; ok {
			return id
		}
		id := tl.b.pkg.AddArrayType(elem, x.Len())
		tl.arrayCache[key] = id
		return id

	case *gotypes.Map:
		key := tl.lowerInner(x.Key(), true)
		elem := tl.lowerInner(x.Elem(), true)
		mk := mapTypeKey{key: key, elem: elem}
		if id, ok := tl.mapCache[mk]; ok {
			return id
		}
		id := tl.b.pkg.AddMapType(key, elem)
		tl.mapCache[mk] = id
		return id

	case *gotypes.Chan:
		elem := tl.lowerInner(x.Elem(), true)
		dir := chanDirFromGo(x.Dir())
		ck := chanTypeKey{elem: elem, dir: dir}
		if id, ok := tl.chanCache[ck]; ok {
			return id
		}
		id := tl.b.pkg.AddChanType(elem, dir)
		tl.chanCache[ck] = id
		return id

	case *gotypes.Signature:
		return tl.lowerFuncSig(x, directive.CallConvGo, false, false)

	case *gotypes.Struct:
		if allowIncomplete {
			if id, ok := tl.anonInFlight[x]; ok {
				return id
			}
			id := tl.b.pkg.declareAnonType()
			tl.anonInFlight[x] = id
			tl.pendingAnons = append(tl.pendingAnons, pendingAnon{id: id, typ: x})
			return id
		}
		return tl.lowerAnonStruct(x)

	case *gotypes.Interface:
		return tl.lowerAnonInterface(x)

	default:
		return tl.basic(TypeUnsafePtr)
	}
}

func (tl *typeLowerer) completeNamed(id TypeID, named *gotypes.Named) {
	lt := tl.b.tpkg.Type(named)
	cc := lt.CallConv()
	layout := lt.Layout()

	switch u := named.Underlying().(type) {
	case *gotypes.Basic:
		tl.b.pkg.CompleteBasicType(id, basicKindFromGo(u.Kind()))
	case *gotypes.Pointer:
		elem := tl.lowerInner(u.Elem(), true)
		tl.b.pkg.CompletePointerType(id, elem)
	case *gotypes.Slice:
		elem := tl.lowerInner(u.Elem(), true)
		tl.b.pkg.CompleteSliceType(id, elem)
	case *gotypes.Array:
		elem := tl.lowerInner(u.Elem(), false)
		tl.b.pkg.CompleteArrayType(id, elem, u.Len())
	case *gotypes.Map:
		key := tl.lowerInner(u.Key(), true)
		elem := tl.lowerInner(u.Elem(), true)
		tl.b.pkg.CompleteMapType(id, key, elem)
	case *gotypes.Chan:
		elem := tl.lowerInner(u.Elem(), true)
		tl.b.pkg.CompleteChanType(id, elem, chanDirFromGo(u.Dir()))
	case *gotypes.Signature:
		cVariadic := cc.SupportsNativeVariadic() && u.Variadic() && hasVaListParam(u)
		params, results, variadic := tl.lowerSigParts(u, cc, false, cVariadic)
		tl.b.pkg.CompleteFuncType(id, params, results, cc, variadic)
	case *gotypes.Struct:
		if elemKind, length, ok := archsimdVectorShape(named); ok {
			tl.b.pkg.CompleteVectorType(id, tl.basic(elemKind), length, max(layout.Align, 1))
			return
		}
		fields := tl.lowerStructFields(u, layout)
		if layout.HostLayout {
			tl.b.pkg.CompleteHostStructType(id, layout.Size, max(layout.Align, 1), fields)
		} else if layout.Align > 1 {
			tl.b.pkg.CompleteAlignedStructType(id, layout.Align, fields)
		} else {
			tl.b.pkg.CompleteStructType(id, fields)
		}
	case *gotypes.Interface:
		methods := tl.lowerInterfaceMethods(u)
		tl.b.pkg.CompleteInterfaceType(id, methods)
	default:
		tl.b.pkg.CompleteBasicType(id, TypeUnsafePtr)
	}
}

func (tl *typeLowerer) completeAnon(id TypeID, typ gotypes.Type) {
	switch u := typ.(type) {
	case *gotypes.Array:
		elem := tl.lowerInner(u.Elem(), false)
		tl.b.pkg.CompleteArrayType(id, elem, u.Len())
	case *gotypes.Struct:
		layout := tl.b.tpkg.Type(u).Layout()
		fields := tl.lowerStructFields(u, layout)
		if layout.HostLayout {
			tl.b.pkg.CompleteHostStructType(id, layout.Size, max(layout.Align, 1), fields)
		} else if layout.Align > 1 {
			tl.b.pkg.CompleteAlignedStructType(id, layout.Align, fields)
		} else {
			tl.b.pkg.CompleteStructType(id, fields)
		}
	}
}

func (tl *typeLowerer) lowerStructFields(st *gotypes.Struct, layout types.LayoutInfo) []FieldDesc {
	n := st.NumFields()
	if n == 0 {
		return nil
	}
	fields := make([]FieldDesc, n)
	for i := range n {
		f := st.Field(i)
		ft := tl.lowerInner(f.Type(), false)
		pkgPath := ""
		if f.Pkg() != nil {
			pkgPath = f.Pkg().Path()
			tl.b.recordGoPkgName(f.Pkg())
		}
		var off int64
		if i < len(layout.FieldOffsets) {
			off = layout.FieldOffsets[i]
		}
		fields[i] = FieldDesc{
			Name:     f.Name(),
			PkgPath:  pkgPath,
			TypeID:   ft,
			Offset:   off,
			Embedded: f.Embedded(),
			Tag:      st.Tag(i),
		}
	}
	return fields
}

func (tl *typeLowerer) lowerAnonStruct(st *gotypes.Struct) TypeID {
	layout := tl.b.tpkg.Type(st).Layout()
	fields := tl.lowerStructFields(st, layout)
	key := canonicalStructCacheKey(layout.HostLayout, layout.Size, max(layout.Align, 1), fields, tl.b.pkg.PkgPath())
	if id, ok := tl.structCache[key]; ok {
		return id
	}
	var id TypeID
	if layout.HostLayout {
		id = tl.b.pkg.AddHostStructType("", layout.Size, max(layout.Align, 1), fields)
	} else if layout.Align > 1 {
		id = tl.b.pkg.AddAlignedStructType("", layout.Align, fields)
	} else {
		id = tl.b.pkg.AddStructType("", fields)
	}
	tl.structCache[key] = id
	return id
}

func (tl *typeLowerer) lowerInterfaceMethods(iface *gotypes.Interface) []MethodDesc {
	n := iface.NumMethods()
	if n == 0 {
		return nil
	}
	methods := make([]MethodDesc, n)
	for i := range n {
		m := iface.Method(i)
		sig := m.Type().(*gotypes.Signature)
		sigID := tl.lowerFuncSig(sig, directive.CallConvGo, false, false)
		pkgPath := ""
		if m.Pkg() != nil {
			pkgPath = m.Pkg().Path()
			tl.b.recordGoPkgName(m.Pkg())
		}
		methods[i] = MethodDesc{
			Name:    m.Name(),
			SigID:   sigID,
			PkgPath: pkgPath,
		}
	}
	return methods
}

func (tl *typeLowerer) lowerAnonInterface(iface *gotypes.Interface) TypeID {
	methods := tl.lowerInterfaceMethods(iface)
	key := canonicalIfaceCacheKey(methods, tl.b.pkg.PkgPath())
	if id, ok := tl.ifaceCache[key]; ok {
		return id
	}
	id := tl.b.pkg.AddInterfaceType("", methods)
	tl.ifaceCache[key] = id
	return id
}

func (tl *typeLowerer) lowerFuncSig(sig *gotypes.Signature, cc directive.CallConv, includeRecv, cVariadic bool) TypeID {
	params, results, variadic := tl.lowerSigParts(sig, cc, includeRecv, cVariadic)
	key := canonicalFuncCacheKey(cc, variadic, params, results)
	if id, ok := tl.funcCache[key]; ok {
		return id
	}
	id := tl.b.pkg.AddFuncType(params, results, cc, variadic)
	tl.funcCache[key] = id
	return id
}

func (tl *typeLowerer) lowerSigParts(sig *gotypes.Signature, cc directive.CallConv, includeRecv, cVariadic bool) (params, results []TypeID, variadic bool) {
	if includeRecv && sig.Recv() != nil {
		params = append(params, tl.lowerInner(sig.Recv().Type(), true))
	}
	variadic = sig.Variadic()
	if sigParams := sig.Params(); sigParams != nil {
		n := sigParams.Len()
		if cc.SupportsNativeVariadic() && (cVariadic || (variadic && hasVaListParam(sig))) {
			// Native C variadic functions drop the synthetic `__llgo_va_list ...any`
			// placeholder from fixed parameter slots while retaining variadic=true.
			n--
			variadic = true
		}
		for i := range n {
			params = append(params, tl.lowerInner(sigParams.At(i).Type(), true))
		}
	}
	if sigResults := sig.Results(); sigResults != nil {
		results = make([]TypeID, sigResults.Len())
		for i := range sigResults.Len() {
			results[i] = tl.lowerInner(sigResults.At(i).Type(), true)
		}
	}
	return params, results, variadic
}

func hasVaListParam(sig *gotypes.Signature) bool {
	if sig == nil || !sig.Variadic() || sig.Params() == nil || sig.Params().Len() == 0 {
		return false
	}
	return sig.Params().At(sig.Params().Len()-1).Name() == "__llgo_va_list"
}

func basicKindFromGo(k gotypes.BasicKind) TypeKind {
	switch k {
	case gotypes.Bool, gotypes.UntypedBool:
		return TypeBool
	case gotypes.Int8:
		return TypeInt8
	case gotypes.Int16:
		return TypeInt16
	case gotypes.Int32, gotypes.UntypedRune:
		return TypeInt32
	case gotypes.Int64:
		return TypeInt64
	case gotypes.Int, gotypes.UntypedInt:
		return TypeInt
	case gotypes.Uint8:
		return TypeUint8
	case gotypes.Uint16:
		return TypeUint16
	case gotypes.Uint32:
		return TypeUint32
	case gotypes.Uint64:
		return TypeUint64
	case gotypes.Uint:
		return TypeUint
	case gotypes.Uintptr:
		return TypeUintptr
	case gotypes.Float32:
		return TypeFloat32
	case gotypes.Float64, gotypes.UntypedFloat:
		return TypeFloat64
	case gotypes.Complex64:
		return TypeComplex64
	case gotypes.Complex128, gotypes.UntypedComplex:
		return TypeComplex128
	case gotypes.String, gotypes.UntypedString:
		return TypeString
	case gotypes.UnsafePointer:
		return TypeUnsafePtr
	default:
		return TypeVoid
	}
}

func chanDirFromGo(d gotypes.ChanDir) uint8 {
	switch d {
	case gotypes.RecvOnly:
		return 1
	case gotypes.SendOnly:
		return 2
	default:
		return 3
	}
}

func canonicalFuncCacheKey(cc directive.CallConv, variadic bool, params, results []TypeID) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d:%v:", cc, variadic)
	for i, p := range params {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d", p)
	}
	sb.WriteByte(';')
	for i, r := range results {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d", r)
	}
	return sb.String()
}

func canonicalStructCacheKey(host bool, size, align int64, fields []FieldDesc, defaultPkg string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%v:%d:%d:", host, size, align)
	for i, f := range fields {
		if i > 0 {
			sb.WriteByte(';')
		}
		pkg := normalizeIdentPkg(f.Name, f.PkgPath, defaultPkg)
		fmt.Fprintf(&sb, "%s|%s|%d|%d|%v|%q", f.Name, pkg, f.TypeID, f.Offset, f.Embedded, f.Tag)
	}
	return sb.String()
}

func canonicalIfaceCacheKey(methods []MethodDesc, defaultPkg string) string {
	if len(methods) == 0 {
		return "empty"
	}
	cp := slices.Clone(methods)
	for i := range cp {
		cp[i].PkgPath = normalizeIdentPkg(cp[i].Name, cp[i].PkgPath, defaultPkg)
	}
	slices.SortFunc(cp, func(a, b MethodDesc) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.PkgPath, b.PkgPath)
	})
	var sb strings.Builder
	for i, m := range cp {
		if i > 0 {
			sb.WriteByte(';')
		}
		fmt.Fprintf(&sb, "%s|%s|%d", m.Name, m.PkgPath, m.SigID)
	}
	return sb.String()
}
