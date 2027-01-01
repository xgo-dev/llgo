package goir

import (
	"cmp"
	gotypes "go/types"
	"slices"
	"strconv"
	"strings"
)

// augmentDeclaredTypeChildren populates RawSummary.TypeChildren for package-level
// non-generic named types declared in b.rawPkg that were never lowered into
// b.pkg.Types (for example, pure model/schema packages whose exported structs
// are referenced only by downstream importers). Because downstream packages
// skip duplicating children of imported named types in collectPkgTypeGraph,
// emitting these edges from the declaring package preserves complete IPA
// reflect-visibility propagation without adding unused RTTI descriptors.
func (b *pkgBuilder) augmentDeclaredTypeChildren(raw *RawSummary) bool {
	if b.rawPkg == nil || b.rawPkg.Scope() == nil || raw == nil {
		return false
	}
	scope := b.rawPkg.Scope()
	pkgPath := b.pkg.PkgPath()
	keyMemo := make(map[gotypes.Type]string)

	var encode func(t gotypes.Type, active map[gotypes.Type]int) string
	encode = func(t gotypes.Type, active map[gotypes.Type]int) string {
		if t == nil {
			return ""
		}
		u := gotypes.Unalias(t)
		if k, ok := keyMemo[u]; ok && len(active) == 0 {
			return k
		}
		if named, ok := u.(*gotypes.Named); ok {
			if named.TypeParams().Len() > 0 && named.TypeArgs().Len() == 0 {
				return ""
			}
			k := "N(" + strconv.Quote(canonicalTypeName(named, b.localNamedScope)) + ")"
			if len(active) == 0 {
				keyMemo[u] = k
			}
			return k
		}
		if d, ok := active[u]; ok {
			return "$rec(" + strconv.Itoa(d) + ")"
		}
		if active == nil {
			active = make(map[gotypes.Type]int, 4)
		}
		active[u] = len(active)
		defer delete(active, u)

		var k string
		switch x := u.(type) {
		case *gotypes.Basic:
			switch x.Kind() {
			case gotypes.Bool:
				k = "bool"
			case gotypes.Int:
				k = "int"
			case gotypes.Int8:
				k = "int8"
			case gotypes.Int16:
				k = "int16"
			case gotypes.Int32:
				k = "int32"
			case gotypes.Int64:
				k = "int64"
			case gotypes.Uint:
				k = "uint"
			case gotypes.Uint8:
				k = "uint8"
			case gotypes.Uint16:
				k = "uint16"
			case gotypes.Uint32:
				k = "uint32"
			case gotypes.Uint64:
				k = "uint64"
			case gotypes.Uintptr:
				k = "uintptr"
			case gotypes.Float32:
				k = "float32"
			case gotypes.Float64:
				k = "float64"
			case gotypes.Complex64:
				k = "complex64"
			case gotypes.Complex128:
				k = "complex128"
			case gotypes.String:
				k = "string"
			case gotypes.UnsafePointer:
				k = "unsafe.Pointer"
			default:
				return ""
			}
		case *gotypes.Pointer:
			ek := encode(x.Elem(), active)
			if ek == "" {
				return ""
			}
			k = "*" + ek
		case *gotypes.Slice:
			ek := encode(x.Elem(), active)
			if ek == "" {
				return ""
			}
			k = "[]" + ek
		case *gotypes.Array:
			ek := encode(x.Elem(), active)
			if ek == "" {
				return ""
			}
			k = "[" + strconv.FormatInt(x.Len(), 10) + "]" + ek
		case *gotypes.Map:
			kk := encode(x.Key(), active)
			ek := encode(x.Elem(), active)
			if kk == "" || ek == "" {
				return ""
			}
			k = "map[" + kk + "]" + ek
		case *gotypes.Chan:
			ek := encode(x.Elem(), active)
			if ek == "" {
				return ""
			}
			k = "chan(" + strconv.Itoa(int(chanDirFromGo(x.Dir()))) + ")" + ek
		case *gotypes.Struct:
			var sb strings.Builder
			if isHostLayoutStruct(x) {
				sb.WriteString("hoststruct{")
			} else {
				sb.WriteString("struct{")
			}
			for i := range x.NumFields() {
				if i > 0 {
					sb.WriteByte(';')
				}
				f := x.Field(i)
				fp := ""
				if !f.Exported() {
					if f.Pkg() != nil {
						fp = f.Pkg().Path()
					} else {
						fp = pkgPath
					}
				}
				fk := encode(f.Type(), active)
				if fk == "" {
					return ""
				}
				sb.WriteString(strconv.Quote(f.Name()))
				sb.WriteByte(':')
				sb.WriteString(strconv.Quote(fp))
				sb.WriteByte(':')
				if f.Embedded() {
					sb.WriteByte('1')
				} else {
					sb.WriteByte('0')
				}
				sb.WriteByte(':')
				sb.WriteString(strconv.Quote(x.Tag(i)))
				sb.WriteByte(':')
				sb.WriteString(fk)
			}
			sb.WriteByte('}')
			k = sb.String()
		case *gotypes.Interface:
			var sb strings.Builder
			sb.WriteString("interface{")
			for i := range x.NumMethods() {
				if i > 0 {
					sb.WriteByte(';')
				}
				m := x.Method(i)
				mp := ""
				if m.Pkg() != nil {
					mp = m.Pkg().Path()
				}
				mk := encode(m.Type(), active)
				if mk == "" {
					return ""
				}
				sb.WriteString(strconv.Quote(m.Name()))
				sb.WriteByte(':')
				sb.WriteString(strconv.Quote(mp))
				sb.WriteByte(':')
				sb.WriteString(mk)
			}
			sb.WriteByte('}')
			k = sb.String()
		case *gotypes.Signature:
			var sb strings.Builder
			sb.WriteString("func(")
			if ps := x.Params(); ps != nil {
				for i := range ps.Len() {
					if i > 0 {
						sb.WriteByte(',')
					}
					pk := encode(ps.At(i).Type(), active)
					if pk == "" {
						return ""
					}
					sb.WriteString(pk)
				}
			}
			if x.Variadic() {
				sb.WriteString("...")
			}
			sb.WriteString(")->(")
			if rs := x.Results(); rs != nil {
				for i := range rs.Len() {
					if i > 0 {
						sb.WriteByte(',')
					}
					rk := encode(rs.At(i).Type(), active)
					if rk == "" {
						return ""
					}
					sb.WriteString(rk)
				}
			}
			sb.WriteByte(')')
			k = sb.String()
		default:
			return ""
		}
		if len(active) == 1 {
			keyMemo[u] = k
		}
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

	visited := make(map[gotypes.Type]bool)
	var worklist []gotypes.Type
	enqueue := func(t gotypes.Type) {
		if t == nil {
			return
		}
		u := gotypes.Unalias(t)
		if visited[u] || containsUninstantiatedTypeParam(u, nil) {
			return
		}
		if named, ok := u.(*gotypes.Named); ok {
			if named.Obj() == nil || named.Obj().Pkg() != b.rawPkg {
				return
			}
		}
		visited[u] = true
		worklist = append(worklist, u)
	}

	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*gotypes.TypeName)
		if !ok || tn == nil || tn.IsAlias() {
			continue
		}
		named, ok := tn.Type().(*gotypes.Named)
		if !ok || named == nil || named.TypeParams().Len() > 0 {
			continue
		}
		key := canonicalTypeName(named, b.localNamedScope)
		if _, lowered := b.types.namedByKey[key]; lowered {
			continue
		}
		enqueue(named)
	}

	var unexpFieldEdges []MethodTypeEdge
	for head := 0; head < len(worklist); head++ {
		t := worklist[head]
		pk := encode(t, nil)
		if pk == "" {
			continue
		}
		visitChild := func(ct gotypes.Type) {
			if ct == nil {
				return
			}
			ck := encode(ct, nil)
			if ck != "" {
				addChild(pk, ck)
				enqueue(ct)
			}
		}
		switch x := t.Underlying().(type) {
		case *gotypes.Pointer:
			visitChild(x.Elem())
		case *gotypes.Slice:
			visitChild(x.Elem())
		case *gotypes.Array:
			visitChild(x.Elem())
		case *gotypes.Map:
			visitChild(x.Key())
			visitChild(x.Elem())
		case *gotypes.Chan:
			visitChild(x.Elem())
		case *gotypes.Struct:
			var boxableSet, unexpSet map[string]struct{}
			for i := range x.NumFields() {
				f := x.Field(i)
				ft := f.Type()
				visitChild(ft)
				ck := encode(ft, nil)
				if f.Embedded() {
					if ck != "" {
						addEmbed(pk, ck)
					}
					if iface, ok := ft.Underlying().(*gotypes.Interface); ok && iface.NumMethods() > 0 {
						for mi := range iface.NumMethods() {
							m := iface.Method(mi)
							if !m.Exported() {
								continue
							}
							if sig, ok := m.Type().(*gotypes.Signature); ok {
								if ms := b.canonicalGoTypesFuncSigKey(sig); ms != "" {
									raw.ExportedMethodSigs = append(raw.ExportedMethodSigs, MethodFuncSig{
										Receiver:     pk,
										NoRecvSigKey: ms,
									})
								}
							}
						}
					}
				}
				if ck == "" || ck == pk {
					continue
				}
				if !f.Embedded() && f.Name() != "" && !f.Exported() {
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
					unexpFieldEdges = append(unexpFieldEdges, MethodTypeEdge{
						Receiver:  pk,
						MethodKey: "unexpfield:",
						Types:     unexpOnly,
					})
				}
			}
		case *gotypes.Interface:
			for i := range x.NumMethods() {
				visitChild(x.Method(i).Type())
			}
		case *gotypes.Signature:
			if ps := x.Params(); ps != nil {
				for i := range ps.Len() {
					visitChild(ps.At(i).Type())
				}
			}
			if rs := x.Results(); rs != nil {
				for i := range rs.Len() {
					visitChild(rs.At(i).Type())
				}
			}
		}
	}

	if len(childSets) == 0 && len(embedSets) == 0 {
		return false
	}
	changed := false
	if len(childSets) > 0 {
		if raw.TypeChildren == nil {
			raw.TypeChildren = make(map[string][]string, len(childSets))
		}
		for pk, cset := range childSets {
			if existing := raw.TypeChildren[pk]; len(existing) > 0 {
				for _, c := range existing {
					cset[c] = struct{}{}
				}
			}
			merged := sortedKeys(cset)
			if !slices.Equal(raw.TypeChildren[pk], merged) {
				raw.TypeChildren[pk] = merged
				changed = true
			}
		}
	}
	if len(embedSets) > 0 {
		if raw.EmbeddedFields == nil {
			raw.EmbeddedFields = make(map[string][]string, len(embedSets))
		}
		for pk, eset := range embedSets {
			if existing := raw.EmbeddedFields[pk]; len(existing) > 0 {
				for _, c := range existing {
					eset[c] = struct{}{}
				}
			}
			merged := sortedKeys(eset)
			if !slices.Equal(raw.EmbeddedFields[pk], merged) {
				raw.EmbeddedFields[pk] = merged
				changed = true
			}
		}
	}
	if len(unexpFieldEdges) > 0 {
		raw.MethodTypeChildren = append(raw.MethodTypeChildren, unexpFieldEdges...)
		slices.SortFunc(raw.MethodTypeChildren, func(a, b MethodTypeEdge) int {
			return cmp.Or(
				cmp.Compare(a.Receiver, b.Receiver),
				cmp.Compare(a.MethodKey, b.MethodKey),
				slices.Compare(a.Types, b.Types),
			)
		})
		raw.MethodTypeChildren = slices.CompactFunc(raw.MethodTypeChildren, func(a, b MethodTypeEdge) bool {
			return a.Receiver == b.Receiver && a.MethodKey == b.MethodKey && slices.Equal(a.Types, b.Types)
		})
		changed = true
	}
	return changed
}

func (b *pkgBuilder) canonicalGoTypesFuncSigKey(sig *gotypes.Signature) string {
	if sig == nil {
		return ""
	}
	tid := b.types.lower(sig)
	if tid == 0 || !b.pkg.validTypeID(tid) {
		return ""
	}
	return CanonicalFuncSigKey(b.pkg.Type(tid))
}

func isHostLayoutStruct(st *gotypes.Struct) bool {
	if st == nil {
		return false
	}
	for i := range st.NumFields() {
		f := st.Field(i)
		if named, ok := gotypes.Unalias(f.Type()).(*gotypes.Named); ok && named.Obj() != nil {
			if p := named.Obj().Pkg(); p != nil && p.Path() == "structs" && named.Obj().Name() == "HostLayout" {
				return true
			}
		}
	}
	return false
}
