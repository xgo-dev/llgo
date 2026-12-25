package goir

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

// MethodTypeEdge records the non-receiver parameter and result canonical type
// keys of one defined concrete method so Stage 3 IPA can propagate
// reflect-visibility across method signatures whenever that method's metadata
// is observable.
type MethodTypeEdge struct {
	Receiver  string
	MethodKey string
	Types     []string
}

// CanonicalTypeKey returns an injective, cycle-safe, untruncated canonical
// structural key for t shared by Stage 2 RawSummary, Stage 3 IPA, Stage 4
// devirtualize, and Stage 6 reflectdata.
func CanonicalTypeKey(t Type) string {
	return encodeCanonicalType(t, nil)
}

// EncodeCanonicalFuncParts produces the canonical structural key for a function
// type constructed from explicit parameter and result slices (used by
// reflectdata when synthesizing receiverless method signatures).
func EncodeCanonicalFuncParts(params, results []Type, variadic bool, cc directive.CallConv) string {
	return encodeCanonicalFuncParts(params, results, variadic, cc, nil)
}

func encodeCanonicalFuncParts(params, results []Type, variadic bool, cc directive.CallConv, active map[TypeID]int) string {
	var sb strings.Builder
	sb.WriteString("func(")
	for i, pt := range params {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(encodeCanonicalType(pt, active))
	}
	if variadic {
		sb.WriteString("...")
	}
	sb.WriteString(")->(")
	for i, rt := range results {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(encodeCanonicalType(rt, active))
	}
	sb.WriteByte(')')
	if cc != directive.CallConvGo {
		sb.WriteByte('[')
		sb.WriteString(cc.String())
		sb.WriteByte(']')
	}
	return sb.String()
}

func encodeCanonicalType(t Type, active map[TypeID]int) string {
	if !t.Valid() {
		return "invalid"
	}
	if name := t.Name(); name != "" {
		return "N(" + strconv.Quote(name) + ")"
	}
	if d, ok := active[t.ID()]; ok {
		return "$rec(" + strconv.Itoa(d) + ")"
	}
	if active == nil {
		active = make(map[TypeID]int, 4)
	}
	active[t.ID()] = len(active)
	defer delete(active, t.ID())

	switch t.Kind() {
	case TypePointer:
		return "*" + encodeCanonicalType(t.Elem(), active)
	case TypeSlice:
		return "[]" + encodeCanonicalType(t.Elem(), active)
	case TypeArray:
		return "[" + strconv.FormatInt(t.ArrayLen(), 10) + "]" + encodeCanonicalType(t.Elem(), active)
	case TypeVector:
		return "vec[" + strconv.FormatInt(t.ArrayLen(), 10) + "]" + encodeCanonicalType(t.Elem(), active)
	case TypeMap:
		return "map[" + encodeCanonicalType(t.Key(), active) + "]" + encodeCanonicalType(t.Elem(), active)
	case TypeChan:
		return "chan(" + strconv.Itoa(int(t.ChanDir())) + ")" + encodeCanonicalType(t.Elem(), active)
	case TypeStruct:
		var sb strings.Builder
		if t.HasHostLayout() {
			sb.WriteString("hoststruct{")
		} else {
			sb.WriteString("struct{")
		}
		for i := range t.NumFields() {
			if i > 0 {
				sb.WriteByte(';')
			}
			f := t.Field(i)
			sb.WriteString(strconv.Quote(f.Name))
			sb.WriteByte(':')
			sb.WriteString(strconv.Quote(f.PkgPath))
			sb.WriteByte(':')
			if f.Embedded {
				sb.WriteByte('1')
			} else {
				sb.WriteByte('0')
			}
			sb.WriteByte(':')
			sb.WriteString(strconv.Quote(f.Tag))
			sb.WriteByte(':')
			sb.WriteString(encodeCanonicalType(t.FieldType(i), active))
		}
		sb.WriteByte('}')
		return sb.String()
	case TypeInterface:
		var sb strings.Builder
		sb.WriteString("interface{")
		for i := range t.NumMethods() {
			if i > 0 {
				sb.WriteByte(';')
			}
			m := t.Method(i)
			sb.WriteString(strconv.Quote(m.Name))
			sb.WriteByte(':')
			sb.WriteString(strconv.Quote(m.PkgPath))
			sb.WriteByte(':')
			sb.WriteString(encodeCanonicalType(t.MethodSig(i), active))
		}
		sb.WriteByte('}')
		return sb.String()
	case TypeFunc:
		params := make([]Type, t.NumParams())
		for i := range params {
			params[i] = t.Param(i)
		}
		results := make([]Type, t.NumResults())
		for i := range results {
			results[i] = t.Result(i)
		}
		return encodeCanonicalFuncParts(params, results, t.IsVariadic(), t.CallConv(), active)
	default:
		return t.Kind().String()
	}
}

// IsBasicTypeKey reports whether key is the CanonicalTypeKey of an unnamed
// predeclared Go basic type (which reflect.*Of / New / Addr cannot synthesize).
func IsBasicTypeKey(key string) bool {
	switch key {
	case "bool",
		"int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
		"float32", "float64",
		"complex64", "complex128",
		"string", "unsafe.Pointer":
		return true
	}
	return false
}

// IsNamedTypeKey reports whether key is the CanonicalTypeKey of a named type.
func IsNamedTypeKey(key string) bool {
	return strings.HasPrefix(key, "N(\"") && strings.HasSuffix(key, "\")")
}

// IsReflectTypeLinksSym reports whether sym performs dynamic RTTI typelinks
// lookup (directly or via reflect type constructors that query typesByString).
func IsReflectTypeLinksSym(sym string) bool {
	switch sym {
	case "reflect.compiledTypelinks",
		"reflect.typelinks",
		"reflect.typesByString",
		"runtime.reflectCompiledTypelinks",
		"runtime.reflectTypelinks",
		"reflect.StructOf",
		"reflect.SliceOf",
		"reflect.ArrayOf",
		"reflect.MapOf",
		"reflect.ChanOf",
		"reflect.FuncOf",
		"reflect.PointerTo",
		"reflect.PtrTo",
		"(*reflect.rtype).ptrTo",
		"reflect.ptrTo",
		"reflect.New",
		"reflect.NewAt",
		"(reflect.Value).Addr",
		"(*reflect.Value).Addr":
		return true
	}
	return false
}

// IsReflectStructOfSym reports whether sym dynamically synthesizes/matches
// unnamed struct types via reflect.StructOf.
func IsReflectStructOfSym(sym string) bool {
	return sym == "reflect.StructOf"
}

// IsReflectTypeSynthSym reports whether sym can dynamically synthesize or
// derive composite Go types (pointers, slices, arrays, maps, chans, funcs, or
// unnamed structs) at runtime from existing reflect.Type values.
func IsReflectTypeSynthSym(sym string) bool {
	if IsReflectTypeLinksSym(sym) {
		return true
	}
	switch sym {
	case "reflect.Zero",
		"reflect.MakeSlice",
		"reflect.MakeMap",
		"reflect.MakeChan",
		"reflect.MakeFunc",
		"(reflect.Value).Slice",
		"(*reflect.Value).Slice",
		"(reflect.Value).Slice3",
		"(*reflect.Value).Slice3":
		return true
	}
	return false
}

func isDirectTypeLinksTarget(sym string) bool {
	switch sym {
	case "reflect.compiledTypelinks",
		"reflect.typelinks",
		"reflect.typesByString",
		"runtime.reflectCompiledTypelinks",
		"runtime.reflectTypelinks":
		return true
	}
	return false
}

func isReflectInternalTypeLinksCaller(callerSym string) bool {
	switch callerSym {
	case "reflect.typesByString",
		"(*reflect.rtype).ptrTo",
		"reflect.ptrTo",
		"reflect.StructOf",
		"reflect.SliceOf",
		"reflect.ArrayOf",
		"reflect.MapOf",
		"reflect.ChanOf",
		"reflect.FuncOf",
		"runtime.reflectCompiledTypelinks",
		"runtime.reflectTypelinks":
		return true
	}
	return false
}

func recordReflectTypeCapRef(callerSym, targetSym string, fs *FuncSummary) {
	if IsReflectTypeLinksSym(targetSym) {
		fs.UsesTypeLinks = true
	}
	if IsReflectStructOfSym(targetSym) {
		fs.UsesStructOf = true
	}
	if IsReflectTypeSynthSym(targetSym) {
		fs.UsesReflectTypeSynth = true
	}
	if isDirectTypeLinksTarget(targetSym) && !isReflectInternalTypeLinksCaller(callerSym) {
		fs.UsesDirectTypeLinks = true
	}
}

func collectPkgTypeGraph(p *Package) (map[string][]string, []MethodTypeEdge, []string) {
	if p == nil {
		return nil, nil, nil
	}
	keyMemo := make(map[TypeID]string, p.NumTypes())
	typeKey := func(t Type) string {
		if !t.Valid() || !t.IsComplete() || isNonDataKind(t.Kind()) {
			return ""
		}
		if k, ok := keyMemo[t.ID()]; ok {
			return k
		}
		k := CanonicalTypeKey(t)
		keyMemo[t.ID()] = k
		return k
	}

	childSets := make(map[string]map[string]struct{})
	addChild := func(parent, child string) {
		if parent == "" || child == "" || parent == child {
			return
		}
		s := childSets[parent]
		if s == nil {
			s = make(map[string]struct{}, 4)
			childSets[parent] = s
		}
		s[child] = struct{}{}
	}

	structSet := make(map[string]struct{})
	for i := range p.NumTypes() {
		t := p.Type(TypeID(i))
		pk := typeKey(t)
		if pk == "" {
			continue
		}
		switch t.Kind() {
		case TypePointer, TypeSlice, TypeArray, TypeChan, TypeVector:
			addChild(pk, typeKey(t.Elem()))
		case TypeMap:
			addChild(pk, typeKey(t.Key()))
			addChild(pk, typeKey(t.Elem()))
		case TypeStruct:
			if t.NumFields() > 0 {
				structSet[pk] = struct{}{}
				for fi := range t.NumFields() {
					addChild(pk, typeKey(t.FieldType(fi)))
				}
			}
		case TypeInterface:
			for mi := range t.NumMethods() {
				addChild(pk, typeKey(t.MethodSig(mi)))
			}
		case TypeFunc:
			for pi := range t.NumParams() {
				addChild(pk, typeKey(t.Param(pi)))
			}
			for ri := range t.NumResults() {
				addChild(pk, typeKey(t.Result(ri)))
			}
		}
	}

	var typeChildren map[string][]string
	if len(childSets) > 0 {
		typeChildren = make(map[string][]string, len(childSets))
		for pk, cset := range childSets {
			typeChildren[pk] = sortedKeys(cset)
		}
	}

	var methodEdges []MethodTypeEdge
	for fi := range p.NumFuncs() {
		f := p.FuncAt(fi)
		if !f.Valid() || f.IsDecl() {
			continue
		}
		mk := methodSlotKeyForFunc(p, f)
		if mk == "" {
			continue
		}
		sig := f.Sig()
		if !sig.Valid() || sig.Kind() != TypeFunc || sig.NumParams() < 1 {
			continue
		}
		recvKey := typeKey(sig.Param(0))
		if recvKey == "" {
			continue
		}
		tset := make(map[string]struct{})
		for pi := 1; pi < sig.NumParams(); pi++ {
			if tk := typeKey(sig.Param(pi)); tk != "" && tk != recvKey {
				tset[tk] = struct{}{}
			}
		}
		for ri := range sig.NumResults() {
			if tk := typeKey(sig.Result(ri)); tk != "" && tk != recvKey {
				tset[tk] = struct{}{}
			}
		}
		if len(tset) == 0 {
			continue
		}
		methodEdges = append(methodEdges, MethodTypeEdge{
			Receiver:  recvKey,
			MethodKey: mk,
			Types:     sortedKeys(tset),
		})
	}
	if len(methodEdges) > 0 {
		slices.SortFunc(methodEdges, func(a, b MethodTypeEdge) int {
			return cmp.Or(
				cmp.Compare(a.Receiver, b.Receiver),
				cmp.Compare(a.MethodKey, b.MethodKey),
				slices.Compare(a.Types, b.Types),
			)
		})
		methodEdges = slices.CompactFunc(methodEdges, func(a, b MethodTypeEdge) bool {
			return a.Receiver == b.Receiver && a.MethodKey == b.MethodKey && slices.Equal(a.Types, b.Types)
		})
	}

	return typeChildren, methodEdges, sortedKeys(structSet)
}
