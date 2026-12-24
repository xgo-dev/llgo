package goir

import (
	"cmp"
	"encoding/binary"
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
	"math"
	"slices"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/types"
)

func (b *pkgBuilder) registerGlobals() {
	for _, v := range b.varOrder {
		sym := b.globalSym(v)
		tid := b.types.lower(v.Type())
		lt := b.tpkg.Type(v.Type())
		align := int32(max(lt.Align(), 1))
		var storage types.StorageClass
		if obj := b.tpkg.Object(v); obj != nil {
			storage = obj.StorageClass()
		}
		g := Global{
			Sym:     sym,
			TypeID:  tid,
			Storage: storage,
			Align:   align,
		}
		if expr, ok := b.varExprs[v]; ok && expr != nil {
			if data, ok := b.encodeStaticConstInit(expr, v.Type()); ok {
				g.SetData(data)
			}
		}
		b.pkg.AddGlobal(g)
	}
}

func (b *pkgBuilder) encodeStaticConstInit(expr ast.Expr, dstType gotypes.Type) ([]byte, bool) {
	tv, ok := b.info.Types[expr]
	if !ok || tv.Value == nil {
		return nil, false
	}
	tid := b.types.lower(dstType)
	t := b.pkg.Type(tid)
	switch t.Kind() {
	case TypeBool:
		if constant.BoolVal(tv.Value) {
			return []byte{1}, true
		}
		return []byte{0}, true
	case TypeInt8:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		return []byte{byte(int8(v))}, true
	case TypeUint8:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		return []byte{byte(v)}, true
	case TypeInt16:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		var buf [2]byte
		binary.LittleEndian.PutUint16(buf[:], uint16(int16(v)))
		return buf[:], true
	case TypeUint16:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		var buf [2]byte
		binary.LittleEndian.PutUint16(buf[:], uint16(v))
		return buf[:], true
	case TypeInt32:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], uint32(int32(v)))
		return buf[:], true
	case TypeUint32:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], uint32(v))
		return buf[:], true
	case TypeInt64:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		return buf[:], true
	case TypeUint64:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], v)
		return buf[:], true
	case TypeInt:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		if b.pkg.WordSize() == 4 {
			var buf [4]byte
			binary.LittleEndian.PutUint32(buf[:], uint32(int32(v)))
			return buf[:], true
		}
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		return buf[:], true
	case TypeUint, TypeUintptr:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		if b.pkg.WordSize() == 4 {
			var buf [4]byte
			binary.LittleEndian.PutUint32(buf[:], uint32(v))
			return buf[:], true
		}
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], v)
		return buf[:], true
	case TypeFloat32:
		f, _ := constant.Float32Val(tv.Value)
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], math.Float32bits(f))
		return buf[:], true
	case TypeFloat64:
		f, _ := constant.Float64Val(tv.Value)
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], math.Float64bits(f))
		return buf[:], true
	case TypeComplex64:
		r, _ := constant.Float32Val(constant.Real(tv.Value))
		im, _ := constant.Float32Val(constant.Imag(tv.Value))
		var buf [8]byte
		binary.LittleEndian.PutUint32(buf[0:4], math.Float32bits(r))
		binary.LittleEndian.PutUint32(buf[4:8], math.Float32bits(im))
		return buf[:], true
	case TypeComplex128:
		r, _ := constant.Float64Val(constant.Real(tv.Value))
		im, _ := constant.Float64Val(constant.Imag(tv.Value))
		var buf [16]byte
		binary.LittleEndian.PutUint64(buf[0:8], math.Float64bits(r))
		binary.LittleEndian.PutUint64(buf[8:16], math.Float64bits(im))
		return buf[:], true
	case TypeString:
		return []byte(constant.StringVal(tv.Value)), true
	}
	return nil, false
}

func (b *pkgBuilder) buildFuncDecl(
	fn *gotypes.Func,
	decl *ast.FuncDecl,
	sym string,
	sig *gotypes.Signature,
	subst map[*gotypes.TypeParam]gotypes.Type,
) error {
	pol := b.funcPolicy[fn]
	cc := directive.CallConvGo
	isPullOnly := false
	cVariadic := false
	var wasmImportMod, wasmImportName string

	if obj := b.tpkg.Object(fn); obj != nil {
		if ls, ok := obj.LinkSpec(); ok {
			isPullOnly = ls.IsPullOnly
			cVariadic = ls.Variadic
			switch ls.Origin {
			case directive.LinkOriginC:
				cc = directive.CallConvCdecl
			case directive.LinkOriginStdcall:
				cc = directive.CallConvStdcall
			}
			if ls.WasmModule != "" && ls.WasmName != "" {
				isPullOnly = true
				wasmImportMod = ls.WasmModule
				wasmImportName = ls.WasmName
			}
		}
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
	return b.buildFuncDecl(inst.origFunc, inst.decl, inst.sym, inst.sig, subst)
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
		decl := b.genericDecls[orig]
		if decl == nil {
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
			b.enqueueGenericInst(orig, decl, targs, sig)
		}
	}
}

func (b *pkgBuilder) enqueueGenericInst(orig *gotypes.Func, decl *ast.FuncDecl, targs []gotypes.Type, sig *gotypes.Signature) string {
	sym := b.instantiatedFuncSym(orig, targs)
	if !b.instQueued[sym] {
		b.instQueued[sym] = true
		b.instQueue = append(b.instQueue, pendingInst{
			sym:      sym,
			origFunc: orig,
			decl:     decl,
			typeArgs: slices.Clone(targs),
			sig:      sig,
		})
	}
	return sym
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
		if targs := x.TypeArgs(); targs != nil {
			for i := range targs.Len() {
				if containsUninstantiatedTypeParam(targs.At(i), seen) {
					return true
				}
			}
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
			val := fl.lowerExprAs(initItem.Rhs, v.Type())
			if v.Name() != "_" {
				gPtr := fl.emitGlobalAddr(v)
				fl.emitStore(gPtr, val, initItem.Rhs.Pos())
			}
		} else {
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
