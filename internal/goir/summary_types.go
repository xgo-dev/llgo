package goir

import (
	"cmp"
	"go/token"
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
		if t.IsNotInHeap() {
			hasNIHField := false
			for i := range t.NumFields() {
				if t.FieldType(i).IsNotInHeap() {
					hasNIHField = true
					break
				}
			}
			if !hasNIHField {
				sb.WriteString("nih")
			}
		}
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

type pkgTypeGraph struct {
	typeChildren       map[string][]string
	embeddedFields     map[string][]string
	methodEdges        []MethodTypeEdge
	funcTypes          []FuncTypeMeta
	exportedMethodSigs []MethodFuncSig
	structTypes        []string
	typelinkLeafTypes  []string
	hasTypelinks       bool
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
//   - FuncTypes records canonical signature and func-parameter metadata for Go
//     function types visited in the type graph (including imported named func
//     types) so IPA can soundly scope reflect.MakeFunc.
//   - ExportedMethodSigs records receiverless and receiver-prepended canonical
//     signatures for exported concrete methods in this package.
//   - StructTypes records only named field-bearing structs (matching reflectdata's
//     shouldDropStructFields eligibility).
//   - TypelinkLeafTypes records non-basic leaf types (named types and rare
//     unnamed non-constructible types such as non-empty unnamed interfaces) whose
//     visibility governs reflectdata isReflectConstructible typelinks filtering.
func collectPkgTypeGraph(p *Package, imports []string) pkgTypeGraph {
	if p == nil {
		return pkgTypeGraph{}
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
	embedSets := make(map[string]map[string]struct{})
	addEmbed := func(parent, child string) {
		if parent == "" || child == "" || parent == child {
			return
		}
		s := embedSets[parent]
		if s == nil {
			s = make(map[string]struct{}, 2)
			embedSets[parent] = s
		}
		s[child] = struct{}{}
	}

	funcTypeMap := make(map[string]FuncTypeMeta)
	recordFuncType := func(t Type) {
		if !t.Valid() || !t.IsComplete() || t.Kind() != TypeFunc || t.IsNativeFunc() {
			return
		}
		tk := typeKey(t)
		if tk == "" {
			return
		}
		if _, exists := funcTypeMap[tk]; exists {
			return
		}
		sk := CanonicalFuncSigKey(t)
		if sk == "" {
			return
		}
		var paramSigs []ParamSig
		for pi := range t.NumParams() {
			if t.IsVariadic() && pi == t.NumParams()-1 {
				continue
			}
			if pi >= 63 {
				break
			}
			if pt := t.Param(pi); pt.Valid() && pt.Kind() == TypeFunc && !pt.IsNativeFunc() {
				if psk := CanonicalFuncSigKey(pt); psk != "" {
					paramSigs = append(paramSigs, ParamSig{ParamIdx: uint8(pi), SigKey: psk})
				}
			}
		}
		funcTypeMap[tk] = FuncTypeMeta{
			TypeKey:   tk,
			SigKey:    sk,
			ParamSigs: paramSigs,
		}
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
			if t.Kind() == TypeFunc && !t.IsNativeFunc() {
				recordFuncType(t)
			}
			if !isImportedNonGenericNamed(p, t, importedPkgs) {
				enqueue(t.ID())
			}
			continue
		}
		if (t.Kind() == TypeInterface && t.NumMethods() > 0) ||
			t.Kind() == TypeVector ||
			t.HasHostLayout() ||
			t.IsNotInHeap() ||
			(t.Kind() == TypeFunc && t.IsNativeFunc()) {
			leafSet[pk] = struct{}{}
		}
	}

	for gi := range p.NumGlobals() {
		g := p.Global(gi)
		for ri := range g.RelocsLen() {
			rel := g.Reloc(ri)
			switch rel.Kind {
			case GlobalRelocTypeDesc:
				if rel.TypeID != 0 && p.validTypeID(rel.TypeID) {
					enqueue(rel.TypeID)
				}
			case GlobalRelocITab:
				if rel.IfaceTypeID != 0 && p.validTypeID(rel.IfaceTypeID) {
					enqueue(rel.IfaceTypeID)
				}
				if rel.TypeID != 0 && p.validTypeID(rel.TypeID) {
					enqueue(rel.TypeID)
				}
			}
		}
	}

	var methodEdges []MethodTypeEdge
	var exportedMethodSigs []MethodFuncSig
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
		if _, exported := exportedMethodNameForFunc(f.Sym()); exported && !sig.IsNativeFunc() {
			noRecvSig := CanonicalFuncSigKeySkipRecv(sig)
			recvSig := CanonicalFuncSigKey(sig)
			if noRecvSig != "" {
				recvFuncSig := ""
				if recvT.Kind() == TypeFunc && !recvT.IsNativeFunc() {
					recvFuncSig = CanonicalFuncSigKey(recvT)
					recordFuncType(recvT)
				}
				var mParams []ParamSig
				for pi := 1; pi < sig.NumParams(); pi++ {
					if sig.IsVariadic() && pi == sig.NumParams()-1 {
						continue
					}
					if pi-1 >= 63 {
						break
					}
					if pt := sig.Param(pi); pt.Valid() && pt.Kind() == TypeFunc && !pt.IsNativeFunc() {
						if psk := CanonicalFuncSigKey(pt); psk != "" {
							mParams = append(mParams, ParamSig{ParamIdx: uint8(pi - 1), SigKey: psk})
						}
					}
				}
				exportedMethodSigs = append(exportedMethodSigs, MethodFuncSig{
					Receiver:     recvKey,
					NoRecvSigKey: noRecvSig,
					RecvSigKey:   recvSig,
					RecvFuncSig:  recvFuncSig,
					TargetSym:    f.Sym(),
					ParamSigs:    mParams,
				})
			}
		}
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
		methodEdges = append(methodEdges, MethodTypeEdge{
			Receiver:  recvKey,
			MethodKey: mk,
			Types:     sortedKeys(tset),
		})
	}

	for head := 0; head < len(worklist); head++ {
		t := p.Type(worklist[head])
		if t.Kind() == TypeFunc && !t.IsNativeFunc() {
			recordFuncType(t)
		}
		if isImportedNonGenericNamed(p, t, importedPkgs) {
			continue
		}
		pk := typeKey(t)
		if pk == "" {
			continue
		}
		visitChild := func(ct Type) {
			if ct.Kind() == TypeFunc && !ct.IsNativeFunc() {
				recordFuncType(ct)
			}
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
			var boxableSet, unexpSet map[string]struct{}
			for fi := range t.NumFields() {
				f := t.Field(fi)
				ft := t.FieldType(fi)
				visitChild(ft)
				ck := typeKey(ft)
				if f.Embedded {
					if ck != "" {
						addEmbed(pk, ck)
					}
					// Embedded interface fields promote dynamic methods onto this struct.
					if ft.Kind() == TypeInterface && ft.NumMethods() > 0 {
						for mi := range ft.NumMethods() {
							m := ft.Method(mi)
							if !token.IsExported(m.Name) {
								continue
							}
							msig := ft.MethodSig(mi)
							if noRecv := CanonicalFuncSigKey(msig); noRecv != "" {
								exportedMethodSigs = append(exportedMethodSigs, MethodFuncSig{
									Receiver:     pk,
									NoRecvSigKey: noRecv,
								})
							}
						}
					}
				}
				if ck == "" || ck == pk {
					continue
				}
				if !f.Embedded && f.Name != "" && !token.IsExported(f.Name) {
					if unexpSet == nil {
						unexpSet = make(map[string]struct{})
					}
					unexpSet[ck] = struct{}{}
				} else {
					if boxableSet == nil {
						boxableSet = make(map[string]struct{})
					}
					boxableSet[ck] = struct{}{}
				}
			}
			if len(unexpSet) > 0 {
				var unexpOnly []string
				for ck := range unexpSet {
					if _, also := boxableSet[ck]; !also {
						unexpOnly = append(unexpOnly, ck)
					}
				}
				if len(unexpOnly) > 0 {
					slices.Sort(unexpOnly)
					methodEdges = append(methodEdges, MethodTypeEdge{
						Receiver:  pk,
						MethodKey: "unexpfield:",
						Types:     unexpOnly,
					})
				}
			}
		case TypeInterface:
			for mi := range t.NumMethods() {
				m := t.Method(mi)
				visitChild(t.MethodSig(mi))
				if m.Name != "" && !token.IsExported(m.Name) {
					mk := m.Name
					if m.PkgPath != "" {
						mk = m.PkgPath + "." + m.Name
					}
					methodEdges = append(methodEdges, MethodTypeEdge{
						Receiver:  pk,
						MethodKey: "iface:" + mk,
					})
				}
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
	var embeddedFields map[string][]string
	if len(embedSets) > 0 {
		embeddedFields = make(map[string][]string, len(embedSets))
		for pk, eset := range embedSets {
			embeddedFields[pk] = sortedKeys(eset)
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

	var funcTypes []FuncTypeMeta
	if len(funcTypeMap) > 0 {
		funcTypes = make([]FuncTypeMeta, 0, len(funcTypeMap))
		for _, ft := range funcTypeMap {
			funcTypes = append(funcTypes, ft)
		}
		slices.SortFunc(funcTypes, func(a, b FuncTypeMeta) int {
			return cmp.Or(cmp.Compare(a.TypeKey, b.TypeKey), cmp.Compare(a.SigKey, b.SigKey))
		})
	}

	if len(exportedMethodSigs) > 0 {
		cmpParamSigs := func(a, b []ParamSig) int {
			for i := 0; i < len(a) && i < len(b); i++ {
				if c := cmp.Or(cmp.Compare(a[i].ParamIdx, b[i].ParamIdx), cmp.Compare(a[i].SigKey, b[i].SigKey)); c != 0 {
					return c
				}
			}
			return cmp.Compare(len(a), len(b))
		}
		cmpMethodSig := func(a, b MethodFuncSig) int {
			return cmp.Or(
				cmp.Compare(a.Receiver, b.Receiver),
				cmp.Compare(a.NoRecvSigKey, b.NoRecvSigKey),
				cmp.Compare(a.RecvSigKey, b.RecvSigKey),
				cmp.Compare(a.RecvFuncSig, b.RecvFuncSig),
				cmp.Compare(a.TargetSym, b.TargetSym),
				cmpParamSigs(a.ParamSigs, b.ParamSigs),
			)
		}
		slices.SortFunc(exportedMethodSigs, cmpMethodSig)
		exportedMethodSigs = slices.CompactFunc(exportedMethodSigs, func(a, b MethodFuncSig) bool {
			return cmpMethodSig(a, b) == 0
		})
	}

	return pkgTypeGraph{
		typeChildren:       typeChildren,
		embeddedFields:     embeddedFields,
		methodEdges:        methodEdges,
		funcTypes:          funcTypes,
		exportedMethodSigs: exportedMethodSigs,
		structTypes:        sortedKeys(structSet),
		typelinkLeafTypes:  sortedKeys(leafSet),
		hasTypelinks:       hasTypelinks,
	}
}
