package goir

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/types"
)

func (b *pkgBuilder) registerGlobals() error {
	for _, v := range b.varOrder {
		sym := b.globalSym(v)
		tid := b.types.lower(v.Type())
		lt := b.tpkg.Type(v.Type())
		align := int32(max(lt.Align(), 1))
		var storage types.StorageClass
		var section string
		var external, weak, volatile bool
		if obj := b.tpkg.Object(v); obj != nil {
			storage = obj.StorageClass()
			section = obj.Section()
			weak = obj.IsWeak()
			volatile = obj.IsVolatile()
			if oa := obj.Align(); oa > align {
				align = oa
			}
			if ls, ok := obj.LinkSpec(); ok && ls.IsForeign() {
				external = true
			}
		}
		if volatile {
			b.volatileSyms[sym] = true
		}
		g := Global{
			Sym:      sym,
			TypeID:   tid,
			Storage:  storage,
			External: external,
			Align:    align,
			Section:  section,
			Weak:     weak,
			Volatile: volatile,
		}
		var extraGlobals []Global
		if !external {
			if pats := b.varEmbeds[v]; len(pats) > 0 {
				if err := b.populateEmbedGlobal(v, &g, pats); err != nil {
					return err
				}
				b.staticInitVars[v] = true
			} else if expr, ok := b.varExprs[v]; ok && expr != nil {
				if data, relocs, backing, funcValSigs, ok := b.encodeTopLevelStaticInit(expr, v.Type()); ok {
					g.SetData(data)
					g.SetRelocs(relocs)
					extraGlobals = backing
					recordRelocRefs := func(ownerSym string, rs []GlobalReloc) {
						if len(rs) == 0 {
							return
						}
						refs := make([]string, 0, len(rs))
						for _, rel := range rs {
							refs = append(refs, rel.Sym)
							if section != "" {
								b.sectionRelocRoots[rel.Sym] = true
							}
							if rel.Kind == GlobalRelocFuncVal {
								b.staticFuncValSigs = append(b.staticFuncValSigs, pendingStaticFuncValSig{
									ownerSym:  ownerSym,
									targetSym: rel.Sym,
									sigTypeID: funcValSigs[rel.Sym],
								})
							}
						}
						b.globalInitRefs[ownerSym] = append(b.globalInitRefs[ownerSym], refs...)
					}
					recordRelocRefs(sym, relocs)
					for _, bg := range backing {
						recordRelocRefs(bg.Sym, bg.relocs)
					}
					b.staticInitVars[v] = true
				}
			}
		}
		b.pkg.AddGlobal(g)
		for _, bg := range extraGlobals {
			b.pkg.AddGlobal(bg)
		}
	}
	return nil
}

func (b *pkgBuilder) buildFuncDecl(
	fn *gotypes.Func,
	decl *ast.FuncDecl,
	sym string,
	sig *gotypes.Signature,
	subst map[*gotypes.TypeParam]gotypes.Type,
) error {
	return b.buildFuncDeclWithPolicy(fn, decl, sym, sig, subst, false)
}

func (b *pkgBuilder) buildFuncDeclWithPolicy(
	fn *gotypes.Func,
	decl *ast.FuncDecl,
	sym string,
	sig *gotypes.Signature,
	subst map[*gotypes.TypeParam]gotypes.Type,
	linkOnce bool,
) error {
	pol := b.funcPolicy[fn]
	if pol == 0 {
		pol = b.basePkgPolicy()
	}
	cc := directive.CallConvGo
	isPullOnly := false
	cVariadic := false
	var wasmImportMod, wasmImportName string
	section := b.funcSection[fn]
	interrupt := b.funcInterrupt[fn]

	if obj := b.lookupObject(fn); obj != nil {
		if obj.IsNonBlocking() {
			pol |= PolicyNonBlocking
		}
		if obj.IsNoEscape() {
			pol |= PolicyNoEscape
		}
		if obj.IsUintptrEscapes() {
			pol |= PolicyUintptrEscapes
		}
		if obj.IsWeak() {
			pol |= PolicyWeak
		}
		if obj.IsVolatile() {
			pol |= PolicyVolatile
		}
		if section == "" {
			section = obj.Section()
		}
		if interrupt == "" {
			interrupt = obj.Interrupt()
		}
		if ls, ok := obj.LinkSpec(); ok {
			isPullOnly = ls.IsPullOnly
			cVariadic = ls.Variadic
			if nativeCC, ok := directive.CallConvFromLinkOrigin(ls.Origin); ok {
				cc = nativeCC
			}
			if ls.WasmModule != "" && ls.WasmName != "" {
				isPullOnly = true
				wasmImportMod = ls.WasmModule
				wasmImportName = ls.WasmName
			}
		}
	}
	if interrupt != "" {
		cc = directive.CallConvCdecl
		pol |= PolicyNoSplit | PolicyNoLoopPreempt | PolicyExported
	}
	if linkOnce {
		pol |= PolicyLinkOnce
	}

	sigID := b.types.lowerFuncSig(sig, cc, true, cVariadic)

	// External declaration (bodyless prototype, //llgo:link placeholder, //go:wasmimport).
	if decl == nil || decl.Body == nil || isPullOnly {
		if b.pkg.Func(sym).Valid() {
			return nil
		}
		fb := b.pkg.NewFuncBuilder(sym, sigID)
		fb.SetPolicy(pol)
		if wasmImportMod != "" && wasmImportName != "" {
			fb.SetWasmImport(wasmImportMod, wasmImportName)
		}
		if section != "" {
			fb.SetSection(section)
		}
		if interrupt != "" {
			fb.SetInterrupt(interrupt)
		}
		b.pkg.AddFunc(fb)
		return nil
	}

	return b.buildFuncBody(sym, sig, decl, nil, pol, subst, nil)
}

func (b *pkgBuilder) buildGenericInst(inst pendingInst) error {
	prevInfo := b.info
	prevFSet := b.fset
	if inst.info != nil {
		b.info = inst.info
	}
	if inst.fset != nil {
		b.fset = inst.fset
	}
	defer func() {
		b.info = prevInfo
		b.fset = prevFSet
	}()

	if inst.decl != nil && inst.decl.Body != nil {
		b.indexLocalNamedTypes(inst.decl.Body, inst.sym)
	}

	origSig := inst.origFunc.Type().(*gotypes.Signature)
	subst := make(map[*gotypes.TypeParam]gotypes.Type)
	idx := 0
	if rtp := origSig.RecvTypeParams(); rtp != nil {
		for i := range rtp.Len() {
			if idx < len(inst.typeArgs) {
				subst[rtp.At(i)] = inst.typeArgs[idx]
				idx++
			}
		}
	}
	if ftp := origSig.TypeParams(); ftp != nil {
		for i := range ftp.Len() {
			if idx < len(inst.typeArgs) {
				subst[ftp.At(i)] = inst.typeArgs[idx]
				idx++
			}
		}
	}
	return b.buildFuncDeclWithPolicy(inst.origFunc, inst.decl, inst.sym, inst.sig, subst, inst.linkOnce)
}

func (b *pkgBuilder) collectTopLevelInstances() {
	if len(b.info.Instances) == 0 {
		return
	}
	// Collect in deterministic source position order.
	idents := make([]*ast.Ident, 0, len(b.info.Instances))
	for id := range b.info.Instances {
		idents = append(idents, id)
	}
	slices.SortFunc(idents, func(a, c *ast.Ident) int {
		if c := cmp.Compare(a.Pos(), c.Pos()); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, c.Name)
	})
	for _, id := range idents {
		inst := b.info.Instances[id]
		fn, ok := b.info.Uses[id].(*gotypes.Func)
		if !ok || fn == nil {
			continue
		}
		orig := fn.Origin()
		if origSig, ok := orig.Type().(*gotypes.Signature); ok && origSig.Recv() != nil {
			// Methods (including Go 1.27 generic methods) are instantiated at their
			// selection sites where both receiver and method type arguments are known.
			continue
		}
		targs := make([]gotypes.Type, inst.TypeArgs.Len())
		hasTypeParam := false
		for i := range inst.TypeArgs.Len() {
			ta := inst.TypeArgs.At(i)
			if containsUninstantiatedTypeParam(ta, nil) {
				hasTypeParam = true
				break
			}
			targs[i] = ta
		}
		if hasTypeParam {
			continue
		}
		if sig, ok := inst.Type.(*gotypes.Signature); ok {
			b.enqueueGenericFuncOrExternal(orig, targs, sig)
		}
	}
}

func containsUninstantiatedTypeParam(t gotypes.Type, seen map[gotypes.Type]bool) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if seen[u] {
		return false
	}
	switch x := u.(type) {
	case *gotypes.TypeParam, *gotypes.Union:
		return true
	case *gotypes.Pointer:
		return containsUninstantiatedTypeParam(x.Elem(), seen)
	case *gotypes.Slice:
		return containsUninstantiatedTypeParam(x.Elem(), seen)
	case *gotypes.Array:
		return containsUninstantiatedTypeParam(x.Elem(), seen)
	case *gotypes.Chan:
		return containsUninstantiatedTypeParam(x.Elem(), seen)
	case *gotypes.Map:
		return containsUninstantiatedTypeParam(x.Key(), seen) || containsUninstantiatedTypeParam(x.Elem(), seen)
	case *gotypes.Named:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		if targs := x.TypeArgs(); targs != nil && targs.Len() > 0 {
			for i := range targs.Len() {
				if containsUninstantiatedTypeParam(targs.At(i), seen) {
					return true
				}
			}
			return false
		}
		if x.TypeParams() != nil && x.TypeParams().Len() > 0 {
			return true
		}
		if obj := x.Obj(); obj != nil && obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() {
			return containsUninstantiatedTypeParam(x.Underlying(), seen)
		}
		return false
	case *gotypes.Signature:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		if p := x.Params(); p != nil {
			for i := range p.Len() {
				if containsUninstantiatedTypeParam(p.At(i).Type(), seen) {
					return true
				}
			}
		}
		if r := x.Results(); r != nil {
			for i := range r.Len() {
				if containsUninstantiatedTypeParam(r.At(i).Type(), seen) {
					return true
				}
			}
		}
		return false
	case *gotypes.Struct:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		for i := range x.NumFields() {
			if containsUninstantiatedTypeParam(x.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	case *gotypes.Interface:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		for i := range x.NumExplicitMethods() {
			if containsUninstantiatedTypeParam(x.ExplicitMethod(i).Type(), seen) {
				return true
			}
		}
		for i := range x.NumEmbeddeds() {
			if containsUninstantiatedTypeParam(x.EmbeddedType(i), seen) {
				return true
			}
		}
		return false
	}
	return false
}

func (b *pkgBuilder) buildPkgInit() error {
	sym := b.pkg.PkgPath() + ".init"
	sig := gotypes.NewSignatureType(nil, nil, nil, nil, nil, false)
	sigID := b.types.lowerFuncSig(sig, directive.CallConvGo, false, false)
	fl := newFuncLowerer(b, sym, sig, sigID, b.basePkgPolicy(), nil, nil)

	for _, initItem := range b.info.InitOrder {
		stmtSum := b.analyzeInitStmt(initItem)
		b.initStmts = append(b.initStmts, stmtSum)

		lhsVars := initItem.Lhs
		if len(lhsVars) == 1 {
			v := lhsVars[0]
			if b.staticInitVars[v] {
				continue
			}
			if !fl.funcPos.IsValid() && initItem.Rhs != nil {
				fl.funcPos = initItem.Rhs.Pos()
			}
			val := fl.lowerExprAs(initItem.Rhs, v.Type())
			if v.Name() != "_" {
				gPtr := fl.emitGlobalAddr(v)
				fl.emitStore(gPtr, val, initItem.Rhs.Pos())
			}
		} else {
			if !fl.funcPos.IsValid() && initItem.Rhs != nil {
				fl.funcPos = initItem.Rhs.Pos()
			}
			vals := fl.lowerMultiExpr(initItem.Rhs, len(lhsVars))
			for i, v := range lhsVars {
				if v.Name() == "_" || i >= len(vals) {
					continue
				}
				srcT := fl.tupleElemType(initItem.Rhs, i)
				conv := fl.emitAssignConvert(vals[i], srcT, v.Type(), initItem.Rhs.Pos())
				gPtr := fl.emitGlobalAddr(v)
				fl.emitStore(gPtr, conv, initItem.Rhs.Pos())
			}
		}
	}

	for _, initFnSym := range b.initSyms {
		fl.emitDirectCall(initFnSym, nil, nil, token.NoPos)
		b.initStmts = append(b.initStmts, InitStmtSummary{
			Pure: false,
			Refs: []string{initFnSym},
		})
	}

	fl.termRet()
	if err := fl.finish(); err != nil {
		return err
	}
	b.pkg.AddInitSym(b.internSym(sym))
	return nil
}

type localSubstKey struct {
	obj      *gotypes.TypeName
	substKey string
}

func (fl *funcLowerer) getSubstKey() string {
	if fl.substCacheKey != "" || len(fl.subst) == 0 {
		return fl.substCacheKey
	}
	parts := make([]string, 0, len(fl.subst))
	for tp, rep := range fl.subst {
		name := ""
		if tp.Obj() != nil {
			name = tp.Obj().Name()
		}
		parts = append(parts, fmt.Sprintf("%d:%s=%s", tp.Index(), name, canonicalTypeName(rep, fl.b.localNamedScope)))
	}
	slices.Sort(parts)
	fl.substCacheKey = strings.Join(parts, ";")
	return fl.substCacheKey
}

func (fl *funcLowerer) substLocalNamed(x *gotypes.Named, seen map[gotypes.Type]gotypes.Type) *gotypes.Named {
	origObj := x.Obj()
	if origObj == nil {
		return x
	}
	k := localSubstKey{obj: origObj, substKey: fl.getSubstKey()}
	if prev, ok := fl.b.localSubstNamed[k]; ok {
		return prev
	}
	newTN := gotypes.NewTypeName(origObj.Pos(), origObj.Pkg(), origObj.Name(), nil)
	nn := gotypes.NewNamed(newTN, nil, nil)
	localName := origObj.Name()
	if scopeName, ok := fl.b.localNamedScope[origObj]; ok {
		if dot := strings.LastIndexByte(scopeName, '.'); dot >= 0 && dot+1 < len(scopeName) {
			localName = scopeName[dot+1:]
		}
	}
	fl.b.localNamedScope[newTN] = fl.sym + "." + localName
	fl.b.localSubstNamed[k] = nn
	if seen == nil {
		seen = make(map[gotypes.Type]gotypes.Type)
	}
	seen[x] = nn
	nn.SetUnderlying(fl.substTypeSeen(x.Underlying(), seen))
	return nn
}

func (fl *funcLowerer) substType(t gotypes.Type) gotypes.Type {
	if t == nil || len(fl.subst) == 0 {
		return t
	}
	return fl.substTypeSeen(t, nil)
}

func (fl *funcLowerer) substTypeSeen(t gotypes.Type, seen map[gotypes.Type]gotypes.Type) gotypes.Type {
	if t == nil {
		return nil
	}
	u := gotypes.Unalias(t)
	if prev, ok := seen[u]; ok {
		return prev
	}
	switch x := u.(type) {
	case *gotypes.TypeParam:
		if rep, ok := fl.subst[x]; ok {
			return rep
		}
		for tp, rep := range fl.subst {
			if tp.Obj() == x.Obj() {
				return rep
			}
		}
		return x
	case *gotypes.Pointer:
		e := fl.substTypeSeen(x.Elem(), seen)
		if e == x.Elem() {
			return x
		}
		return gotypes.NewPointer(e)
	case *gotypes.Slice:
		e := fl.substTypeSeen(x.Elem(), seen)
		if e == x.Elem() {
			return x
		}
		return gotypes.NewSlice(e)
	case *gotypes.Array:
		e := fl.substTypeSeen(x.Elem(), seen)
		if e == x.Elem() {
			return x
		}
		return gotypes.NewArray(e, x.Len())
	case *gotypes.Map:
		k := fl.substTypeSeen(x.Key(), seen)
		e := fl.substTypeSeen(x.Elem(), seen)
		if k == x.Key() && e == x.Elem() {
			return x
		}
		return gotypes.NewMap(k, e)
	case *gotypes.Chan:
		e := fl.substTypeSeen(x.Elem(), seen)
		if e == x.Elem() {
			return x
		}
		return gotypes.NewChan(x.Dir(), e)
	case *gotypes.Named:
		targs := x.TypeArgs()
		if targs == nil || targs.Len() == 0 {
			if obj := x.Obj(); obj != nil && obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() &&
				containsUninstantiatedTypeParam(x.Underlying(), nil) {
				return fl.substLocalNamed(x, seen)
			}
			return x
		}
		newArgs := make([]gotypes.Type, targs.Len())
		changed := false
		for i := range targs.Len() {
			na := fl.substTypeSeen(targs.At(i), seen)
			newArgs[i] = na
			if na != targs.At(i) {
				changed = true
			}
		}
		if !changed {
			return x
		}
		inst, err := gotypes.Instantiate(nil, x.Origin(), newArgs, false)
		if err != nil {
			return x
		}
		return inst
	case *gotypes.Tuple:
		n := x.Len()
		vars := make([]*gotypes.Var, n)
		changed := false
		for i := range n {
			v := x.At(i)
			nt := fl.substTypeSeen(v.Type(), seen)
			if nt != v.Type() {
				changed = true
				vars[i] = gotypes.NewVar(v.Pos(), v.Pkg(), v.Name(), nt)
			} else {
				vars[i] = v
			}
		}
		if !changed {
			return x
		}
		return gotypes.NewTuple(vars...)
	case *gotypes.Signature:
		if seen == nil {
			seen = make(map[gotypes.Type]gotypes.Type)
		}
		seen[x] = x
		var newRecv *gotypes.Var
		changed := false
		if r := x.Recv(); r != nil {
			rt := fl.substTypeSeen(r.Type(), seen)
			if rt != r.Type() {
				changed = true
				newRecv = gotypes.NewVar(r.Pos(), r.Pkg(), r.Name(), rt)
			} else {
				newRecv = r
			}
		}
		newParams := x.Params()
		if newParams != nil {
			pt := fl.substTypeSeen(newParams, seen).(*gotypes.Tuple)
			if pt != newParams {
				changed = true
				newParams = pt
			}
		}
		newResults := x.Results()
		if newResults != nil {
			rt := fl.substTypeSeen(newResults, seen).(*gotypes.Tuple)
			if rt != newResults {
				changed = true
				newResults = rt
			}
		}
		if !changed {
			return x
		}
		res := gotypes.NewSignatureType(newRecv, nil, nil, newParams, newResults, x.Variadic())
		seen[x] = res
		return res
	case *gotypes.Struct:
		if seen == nil {
			seen = make(map[gotypes.Type]gotypes.Type)
		}
		seen[x] = x
		n := x.NumFields()
		fields := make([]*gotypes.Var, n)
		tags := make([]string, n)
		changed := false
		for i := range n {
			f := x.Field(i)
			tags[i] = x.Tag(i)
			ft := fl.substTypeSeen(f.Type(), seen)
			if ft != f.Type() {
				changed = true
				fields[i] = gotypes.NewField(f.Pos(), f.Pkg(), f.Name(), ft, f.Embedded())
			} else {
				fields[i] = f
			}
		}
		if !changed {
			return x
		}
		res := gotypes.NewStruct(fields, tags)
		seen[x] = res
		return res
	case *gotypes.Interface:
		nMeth := x.NumExplicitMethods()
		nEmb := x.NumEmbeddeds()
		if nMeth == 0 && nEmb == 0 {
			return x
		}
		if seen == nil {
			seen = make(map[gotypes.Type]gotypes.Type)
		}
		seen[x] = x
		methSigs := make([]*gotypes.Signature, nMeth)
		changed := false
		for i := range nMeth {
			m := x.ExplicitMethod(i)
			origSig := m.Type().(*gotypes.Signature)
			newParams := origSig.Params()
			if newParams != nil {
				if pt := fl.substTypeSeen(newParams, seen).(*gotypes.Tuple); pt != newParams {
					changed = true
					newParams = pt
				}
			}
			newResults := origSig.Results()
			if newResults != nil {
				if rt := fl.substTypeSeen(newResults, seen).(*gotypes.Tuple); rt != newResults {
					changed = true
					newResults = rt
				}
			}
			methSigs[i] = gotypes.NewSignatureType(nil, nil, nil, newParams, newResults, origSig.Variadic())
		}
		embs := make([]gotypes.Type, nEmb)
		for i := range nEmb {
			et := x.EmbeddedType(i)
			net := fl.substTypeSeen(et, seen)
			if net != et {
				changed = true
			}
			embs[i] = net
		}
		if !changed {
			return x
		}
		meths := make([]*gotypes.Func, nMeth)
		for i := range nMeth {
			m := x.ExplicitMethod(i)
			meths[i] = gotypes.NewFunc(m.Pos(), m.Pkg(), m.Name(), methSigs[i])
		}
		res := gotypes.NewInterfaceType(meths, embs)
		res.Complete()
		seen[x] = res
		return res
	case *gotypes.Union:
		n := x.Len()
		terms := make([]*gotypes.Term, n)
		changed := false
		for i := range n {
			tm := x.Term(i)
			nt := fl.substTypeSeen(tm.Type(), seen)
			if nt != tm.Type() {
				changed = true
				terms[i] = gotypes.NewTerm(tm.Tilde(), nt)
			} else {
				terms[i] = tm
			}
		}
		if !changed {
			return x
		}
		return gotypes.NewUnion(terms)
	default:
		return u
	}
}
