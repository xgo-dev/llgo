package goir

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

// CanonicalTypeKey returns an injective, cycle-safe, untruncated canonical
// structural key for t shared by RawSummary, IPA, devirtualize, and reflectdata.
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

func isImportedNonGenericNamed(p *Package, t Type, importedPkgs map[string]bool) bool {
	if len(importedPkgs) == 0 || !t.Valid() {
		return false
	}
	name := t.Name()
	if name == "" || strings.ContainsAny(name, "[#(") {
		return false
	}
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return false
	}
	declPkg := name[:dot]
	return declPkg != p.PkgPath() && importedPkgs[declPkg]
}

// collectPkgTypeGraph builds the pruned per-package type graph required by
// IPA closed-world visibility analysis and SliceHash soundness:
//   - TypeChildren is seeded ONLY from types that can enter or propagate inside
//     the reflect-visible closure: (1) boxed concrete types (OpMakeIface /
//     OpPanic), (2) locally declared/instantiated/non-imported named types, and
//     (3) defined concrete method receivers/params/results. Structural expansion
//     stops at non-generic imported named types (whose declaring package summary
//     already contributes their internal children), keeping purely body-local
//     unboxed unnamed composites out of RawSummary.Digest() and PlanKey.
//   - StructTypes records only named field-bearing structs (matching reflectdata's
//     shouldDropStructFields eligibility).
//   - TypelinkLeafTypes records non-basic leaf types (named types and rare
//     unnamed non-constructible types such as non-empty unnamed interfaces) whose
//     visibility governs reflectdata isReflectConstructible typelinks filtering.
func collectPkgTypeGraph(p *Package, imports []string) (map[string][]string, []MethodTypeEdge, []string, []string, bool) {
	if p == nil {
		return nil, nil, nil, nil, false
	}
	importedPkgs := make(map[string]bool, len(imports))
	for _, imp := range imports {
		if imp != "" {
			importedPkgs[imp] = true
		}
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

	var worklist []TypeID
	seen := make(map[TypeID]bool)
	enqueue := func(tid TypeID) {
		if tid == 0 || !p.validTypeID(tid) || seen[tid] {
			return
		}
		t := p.Type(tid)
		if !t.Valid() || !t.IsComplete() || isNonDataKind(t.Kind()) {
			return
		}
		seen[tid] = true
		worklist = append(worklist, tid)
	}

	structSet := make(map[string]struct{})
	leafSet := make(map[string]struct{})
	hasTypelinks := false
	for i := range p.NumTypes() {
		t := p.Type(TypeID(i))
		pk := typeKey(t)
		if pk == "" {
			continue
		}
		hasTypelinks = true
		if t.Name() != "" {
			leafSet[pk] = struct{}{}
			if t.Kind() == TypeStruct && t.NumFields() > 0 {
				structSet[pk] = struct{}{}
			}
			if !isImportedNonGenericNamed(p, t, importedPkgs) {
				enqueue(t.ID())
			}
			continue
		}
		if (t.Kind() == TypeInterface && t.NumMethods() > 0) ||
			t.Kind() == TypeVector ||
			t.HasHostLayout() ||
			(t.Kind() == TypeFunc && t.IsNativeFunc()) {
			leafSet[pk] = struct{}{}
		}
	}

	var methodEdges []MethodTypeEdge
	for fi := range p.NumFuncs() {
		f := p.FuncAt(fi)
		if !f.Valid() || f.IsDecl() {
			continue
		}
		for bi := range f.NumBlocks() {
			b := f.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op() {
				case OpMakeIface:
					var srcT Type
					if v.AuxType() != 0 && p.validTypeID(v.AuxType()) {
						srcT = p.Type(v.AuxType())
					} else if v.NumArgs() >= 1 {
						srcT = v.Arg(0).Type()
					}
					if srcT.Valid() && srcT.Kind() != TypeInterface && !isNonDataKind(srcT.Kind()) {
						enqueue(srcT.ID())
					}
				case OpPanic:
					if v.NumArgs() >= 1 {
						argT := v.Arg(0).Type()
						if argT.Valid() && argT.Kind() != TypeInterface && !isNonDataKind(argT.Kind()) {
							enqueue(argT.ID())
						}
					}
				}
			}
		}

		if f.IsNoInterface() {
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
		recvT := sig.Param(0)
		recvKey := typeKey(recvT)
		if recvKey == "" {
			continue
		}
		enqueue(recvT.ID())
		tset := make(map[string]struct{})
		for pi := 1; pi < sig.NumParams(); pi++ {
			pt := sig.Param(pi)
			if tk := typeKey(pt); tk != "" && tk != recvKey {
				tset[tk] = struct{}{}
				enqueue(pt.ID())
			}
		}
		for ri := range sig.NumResults() {
			rt := sig.Result(ri)
			if tk := typeKey(rt); tk != "" && tk != recvKey {
				tset[tk] = struct{}{}
				enqueue(rt.ID())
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

	for head := 0; head < len(worklist); head++ {
		t := p.Type(worklist[head])
		if isImportedNonGenericNamed(p, t, importedPkgs) {
			continue
		}
		pk := typeKey(t)
		if pk == "" {
			continue
		}
		visitChild := func(ct Type) {
			if ck := typeKey(ct); ck != "" {
				addChild(pk, ck)
				enqueue(ct.ID())
			}
		}
		switch t.Kind() {
		case TypePointer, TypeSlice, TypeArray, TypeChan, TypeVector:
			visitChild(t.Elem())
		case TypeMap:
			visitChild(t.Key())
			visitChild(t.Elem())
		case TypeStruct:
			for fi := range t.NumFields() {
				visitChild(t.FieldType(fi))
			}
		case TypeInterface:
			for mi := range t.NumMethods() {
				visitChild(t.MethodSig(mi))
			}
		case TypeFunc:
			for pi := range t.NumParams() {
				visitChild(t.Param(pi))
			}
			for ri := range t.NumResults() {
				visitChild(t.Result(ri))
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

	return typeChildren, methodEdges, sortedKeys(structSet), sortedKeys(leafSet), hasTypelinks
}
