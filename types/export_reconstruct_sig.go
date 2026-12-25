package types

import (
	"errors"
	"fmt"
	"go/token"
	gotypes "go/types"
)

func (re *typeReconstructor) resolveInterfaceMethodSig(sigIdx, selfIfaceIdx uint32) (gotypes.Type, error) {
	if sigIdx == 0 || int(sigIdx) > len(re.typeDefs) {
		return nil, fmt.Errorf("types: invalid type index %d in export data", sigIdx)
	}
	if t := re.resolved[sigIdx]; t != nil {
		return t, nil
	}
	if re.visiting[sigIdx] {
		return nil, fmt.Errorf("types: cyclic unnamed or unresolvable type reference at index %d in export data", sigIdx)
	}
	r := &binReader{data: re.typeDefs[sigIdx-1]}
	tag, err := r.readByte()
	if err != nil {
		return nil, err
	}
	if tag != encTypeSignature {
		return re.resolve(sigIdx)
	}
	re.visiting[sigIdx] = true
	defer func() { re.visiting[sigIdx] = false }()
	return re.decodeSignature(sigIdx, r, selfIfaceIdx)
}

func (re *typeReconstructor) decodeSignature(idx uint32, r *binReader, selfIfaceIdx uint32) (gotypes.Type, error) {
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
		if selfIfaceIdx != 0 && uint32(rIdx) == selfIfaceIdx {
			// Unnamed interface method receiver refers back to the enclosing
			// interface under construction; leave recv nil so NewInterfaceType
			// attaches the receiver cleanly once constructed.
			recv = nil
		} else {
			rt, err := re.resolve(uint32(rIdx))
			if err != nil {
				return nil, err
			}
			recv = gotypes.NewParam(token.NoPos, re.pkgFor(rPkg, ""), rName, rt)
		}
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
