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
	precomputed := b.precomputeStaticGlobalInits()
	var asmGlobals map[string]bool
	if len(b.cfg.AsmGlobalDefs) > 0 {
		asmGlobals = make(map[string]bool, len(b.cfg.AsmGlobalDefs))
		for _, sym := range b.cfg.AsmGlobalDefs {
			asmGlobals[sym] = true
		}
	}
	seenExternal := make(map[string]int)
	for _, v := range b.varOrder {
		if b.varBuiltin(v) != directive.BuiltinNone {
			continue
		}
		sym := b.globalSym(v)
		tid := b.types.lower(v.Type())
		lt := b.tpkg.Type(v.Type())
		align := int32(max(lt.Align(), 1))
		var storage types.StorageClass
		var external, weak bool
		if obj := b.tpkg.Object(v); obj != nil {
			storage = obj.StorageClass()
			weak = obj.IsWeak()
			if ls, ok := obj.LinkSpec(); ok && ls.IsForeign() {
				external = true
			}
		}
		if !external && asmGlobals[v.Name()] && b.varExprs[v] == nil && len(b.varEmbeds[v]) == 0 {
			external = true
		}
		if external {
			if idx, dup := seenExternal[sym]; dup {
				prev := b.pkg.Global(idx)
				if !weak {
					prev.Weak = false
				}
				if align > prev.Align {
					prev.Align = align
				}
				if b.pkg.Type(tid).Size() > b.pkg.Type(prev.TypeID).Size() {
					prev.TypeID = tid
				}
				if prev.Storage == 0 && storage != 0 {
					prev.Storage = storage
				}
				b.pkg.SetGlobal(idx, prev)
				continue
			}
		}
		g := Global{
			Sym:      sym,
			TypeID:   tid,
			Storage:  storage,
			External: external,
			Align:    align,
			Weak:     weak,
		}
		var extraGlobals []Global
		if !external {
			if pats := b.varEmbeds[v]; len(pats) > 0 {
				if err := b.populateEmbedGlobal(v, &g, pats); err != nil {
					return err
				}
				b.staticInitVars[v] = true
			} else if pre, ok := precomputed[v]; ok {
				g.SetData(pre.data)
				g.SetRelocs(pre.relocs)
				extraGlobals = pre.backing
				b.recordStaticRelocRefs(sym, pre.relocs, pre.funcValSigs)
				b.recordGlobalBoxed(sym, pre.boxed)
				for _, bg := range pre.backing {
					b.recordStaticRelocRefs(bg.Sym, bg.relocs, pre.funcValSigs)
				}
			} else if expr, ok := b.varExprs[v]; ok && expr != nil {
				if data, relocs, backing, funcValSigs, boxed, ok := b.encodeTopLevelStaticInit(expr, v.Type(), false); ok {
					g.SetData(data)
					g.SetRelocs(relocs)
					extraGlobals = backing
					b.recordStaticRelocRefs(sym, relocs, funcValSigs)
					b.recordGlobalBoxed(sym, boxed)
					for _, bg := range backing {
						b.recordStaticRelocRefs(bg.Sym, bg.relocs, funcValSigs)
					}
					b.staticInitVars[v] = true
				}
			}
		}
		idx := b.pkg.AddGlobal(g)
		if external {
			seenExternal[sym] = idx
		}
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
		if obj.IsNoInterface() {
			pol |= PolicyNoInterface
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
	if linkOnce {
		pol |= PolicyLinkOnce
	}
	if isArchSIMDFeatureQuery(sym) {
		pol |= PolicyNoInline | PolicySkipCrossInl
	}

	if ls, ok := b.isForeignNonVariadicMethod(fn); ok {
		return b.buildForeignMethodWrapper(fn, decl, sym, ls, sig, subst, pol)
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
		b.pkg.AddFunc(fb)
		return nil
	}

	return b.buildFuncBody(sym, sig, decl, nil, pol, subst, nil)
}

func (b *pkgBuilder) buildGenericInst(inst pendingInst) error {
	prevInfo := b.info
	prevFSet := b.fset
	prevFileByTok := b.fileByTokFile
	prevInExt := b.inExternalGeneric
	prevGoVer := b.curGoVersion
	prevGenScope := b.curGenScope
	prevGenArgs := b.curGenTypeArgs
	if inst.info != nil {
		b.info = inst.info
	}
	if inst.fset != nil {
		b.fset = inst.fset
	}
	if inst.fileByTokFile != nil {
		b.fileByTokFile = inst.fileByTokFile
	}
	b.inExternalGeneric = inst.isExternal
	b.curGoVersion = inst.goVersion
	var genScope *gotypes.Scope
	if inst.decl != nil {
		if inst.decl.Type != nil {
			genScope = b.info.Scopes[inst.decl.Type]
		}
		if genScope == nil && inst.decl.Body != nil {
			genScope = b.info.Scopes[inst.decl.Body]
		}
	}
	b.curGenScope = genScope
	b.curGenTypeArgs = inst.typeArgs
	defer func() {
		b.info = prevInfo
		b.fset = prevFSet
		b.fileByTokFile = prevFileByTok
		b.inExternalGeneric = prevInExt
		b.curGoVersion = prevGoVer
		b.curGenScope = prevGenScope
		b.curGenTypeArgs = prevGenArgs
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
	fl.allowPkgVarRead = true
	fl.trackInitRefs = true

	for _, initItem := range b.info.InitOrder {
		stmtSum := b.analyzeInitStmt(initItem)
		stmtIdx := len(b.initStmts)
		b.initStmts = append(b.initStmts, stmtSum)
		fl.initExtraRefs = fl.initExtraRefs[:0]

		lhsVars := initItem.Lhs
		if len(lhsVars) == 1 {
			v := lhsVars[0]
			if b.staticInitVars[v] {
				continue
			}
			if v.Name() == "_" && b.isTrivialNoPanicBlankInit(initItem.Rhs) {
				continue
			}
			if !b.isPureInitExpr(initItem.Rhs) {
				fl.allowPkgVarRead = false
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
			fl.allowPkgVarRead = false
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
		if len(fl.initExtraRefs) > 0 {
			st := &b.initStmts[stmtIdx]
			st.Refs = append(st.Refs, fl.initExtraRefs...)
			slices.Sort(st.Refs)
			st.Refs = slices.Compact(st.Refs)
			for _, defSym := range st.Defines {
				b.globalInitRefs[defSym] = append(b.globalInitRefs[defSym], fl.initExtraRefs...)
			}
		}
	}
	fl.allowPkgVarRead = false
	fl.trackInitRefs = false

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
		obj := x.Obj()
		localToGen := isTypeNameInScope(obj, fl.enclosingGenScope)
		if targs == nil || targs.Len() == 0 {
			if obj != nil && obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() &&
				(localToGen || containsUninstantiatedTypeParam(x.Underlying(), nil)) {
				return fl.substLocalNamed(x, nil, seen)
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
		if localToGen {
			return fl.substLocalNamed(x, newArgs, seen)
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
