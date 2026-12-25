package types

import (
	"errors"
	"fmt"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
)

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
			fields[i] = gotypes.NewField(token.NoPos, re.pkgFor(fPkgPath, ""), fName, ft, fEmb)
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
			recv = gotypes.NewParam(token.NoPos, re.pkgFor(rPkg, ""), rName, rt)
		}
		recvTParams, err := re.readTypeParamsDeferConstraints(r)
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
		tparams, err := re.readTypeParamsDeferConstraints(r)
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
			if err := re.drainUnderlyingsAndConstraints(); err != nil {
				return nil, err
			}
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
			meths[i] = gotypes.NewFunc(token.NoPos, re.pkgFor(mPkg, ""), mName, sig)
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
		// cross-package type identity matches Origin[TArgs...].
		if originIdx != 0 {
			orig, err := re.resolve(uint32(originIdx))
			if err != nil {
				return nil, err
			}
			origNamed, ok := orig.(*gotypes.Named)
			if !ok || origNamed.TypeParams().Len() == 0 {
				return nil, fmt.Errorf("types: invalid generic origin at index %d in export data", originIdx)
			}
			if _, err := re.readTypeParamIndices(r); err != nil {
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

		// Allocate placeholder Named and bind TypeParams BEFORE resolving type-param
		// constraints or underlying types so F-bounded generics (type Self[T Self[T]])
		// and recursive aliases through structs (type A = *S; type S struct { P A })
		// terminate cleanly in any order.
		tn := gotypes.NewTypeName(token.NoPos, ownerPkg, tName, nil)
		named := gotypes.NewNamed(tn, nil, nil)
		re.resolved[idx] = named
		if ownerPkg != nil && ownerPkg.Scope().Lookup(tName) == nil {
			ownerPkg.Scope().Insert(tn)
		}

		tparams, err := re.readTypeParamsDeferConstraints(r)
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

		nMeth, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nMeth); err != nil {
			return nil, err
		}
		var methods []pendingNamedMethod
		if nMeth > 0 {
			methods = make([]pendingNamedMethod, nMeth)
		}
		for mi := range nMeth {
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
			meta, err := r.readFuncMeta()
			if err != nil {
				return nil, err
			}
			methods[mi] = pendingNamedMethod{
				name:    mName,
				pkgPath: mPkg,
				sigIdx:  uint32(mIdx),
				meta:    meta,
			}
		}
		re.pendingNamed = append(re.pendingNamed, &pendingNamedDef{
			named:    named,
			ownerPkg: ownerPkg,
			tName:    tName,
			uIdx:     uint32(uIdx),
			methods:  methods,
		})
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
		originIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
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

		// Instantiated generic alias: instantiate from its generic origin so
		// Origin() and TypeArgs() round-trip faithfully.
		if originIdx != 0 {
			orig, err := re.resolve(uint32(originIdx))
			if err != nil {
				return nil, err
			}
			origAlias, ok := orig.(*gotypes.Alias)
			if !ok || origAlias.TypeParams().Len() == 0 {
				return nil, fmt.Errorf("types: invalid generic alias origin at index %d in export data", originIdx)
			}
			if _, err := re.readTypeParamIndices(r); err != nil {
				return nil, err
			}
			nTArgs, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			if err := r.checkCount(nTArgs); err != nil {
				return nil, err
			}
			if int(nTArgs) != origAlias.TypeParams().Len() {
				return nil, fmt.Errorf("types: generic alias arg count mismatch for %q: got %d, want %d", tName, nTArgs, origAlias.TypeParams().Len())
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
			if _, err := r.readUvarint(); err != nil { // rhsIdx (derived via Instantiate)
				return nil, err
			}
			inst, err := gotypes.Instantiate(re.ctxt, origAlias, targs, false)
			if err != nil {
				return nil, err
			}
			re.resolved[idx] = inst
			return inst, nil
		}

		tparams, err := re.readTypeParamsDeferConstraints(r)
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
		tn := gotypes.NewTypeName(token.NoPos, re.pkgFor(pPath, ""), tpName, nil)
		tp := gotypes.NewTypeParam(tn, nil)
		re.resolved[idx] = tp
		re.pendingConstraints = append(re.pendingConstraints, pendingConstraint{tp: tp, cIdx: uint32(cIdx)})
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
		vars[i] = gotypes.NewParam(token.NoPos, re.pkgFor(pPath, ""), name, t)
	}
	return gotypes.NewTuple(vars...), nil
}

func (re *typeReconstructor) drainNamedUnderlyings() error {
	for i := 0; i < len(re.pendingNamed); i++ {
		nd := re.pendingNamed[i]
		if nd.underDone {
			continue
		}
		nd.underDone = true
		under, err := re.resolve(nd.uIdx)
		if err != nil {
			return err
		}
		if _, isNamed := gotypes.Unalias(under).(*gotypes.Named); isNamed {
			return fmt.Errorf("types: named type %q cannot have named underlying type in export data", nd.tName)
		}
		nd.named.SetUnderlying(under)
	}
	return nil
}
