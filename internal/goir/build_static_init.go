package goir

import (
	"encoding/binary"
	"go/ast"
	"go/constant"
	gotypes "go/types"
	"math"
)

func (b *pkgBuilder) encodeStaticConstInit(expr ast.Expr, dstType gotypes.Type, topLevel bool) ([]byte, bool) {
	expr = ast.Unparen(expr)
	if expr == nil {
		return nil, false
	}
	tid := b.types.lower(dstType)
	t := b.pkg.Type(tid)

	if cl, ok := expr.(*ast.CompositeLit); ok {
		return b.encodeStaticCompositeInit(cl, dstType, t, topLevel)
	}

	tv, ok := b.info.Types[expr]
	if !ok || tv.Value == nil {
		return nil, false
	}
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
		if !topLevel {
			return nil, false
		}
		return []byte(constant.StringVal(tv.Value)), true
	}
	return nil, false
}

// encodeStaticCompositeInit folds pure-constant array, slice, and struct
// composite literals (such as unicode/norm/idna lookup tables) directly into
// static global byte payloads, eliminating giant runtime init() functions.
func (b *pkgBuilder) encodeStaticCompositeInit(cl *ast.CompositeLit, dstType gotypes.Type, t Type, topLevel bool) ([]byte, bool) {
	if cl == nil {
		return nil, false
	}
	switch t.Kind() {
	case TypeArray:
		arrU, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Array)
		if !ok {
			return nil, false
		}
		arrLen := t.ArrayLen()
		elemSz := t.Elem().Size()
		if arrLen < 0 || elemSz < 0 || arrLen*elemSz > 16<<20 {
			return nil, false
		}
		buf := make([]byte, arrLen*elemSz)
		elemGoT := arrU.Elem()
		var idx int64
		for _, elt := range cl.Elts {
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				ktv, ok := b.info.Types[kv.Key]
				if !ok || ktv.Value == nil {
					return nil, false
				}
				k, ok := constant.Int64Val(constant.ToInt(ktv.Value))
				if !ok || k < 0 || k >= arrLen {
					return nil, false
				}
				idx = k
				valExpr = kv.Value
			}
			if idx < 0 || idx >= arrLen {
				return nil, false
			}
			eb, ok := b.encodeStaticConstInit(valExpr, elemGoT, false)
			if !ok || int64(len(eb)) != elemSz {
				return nil, false
			}
			copy(buf[idx*elemSz:(idx+1)*elemSz], eb)
			idx++
		}
		return buf, true

	case TypeSlice:
		if !topLevel {
			return nil, false
		}
		slU, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Slice)
		if !ok {
			return nil, false
		}
		elemGoT := slU.Elem()
		elemSz := t.Elem().Size()
		if elemSz <= 0 || len(cl.Elts) == 0 {
			return nil, false
		}
		var maxLen int64
		var curIdx int64
		for _, elt := range cl.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				ktv, ok := b.info.Types[kv.Key]
				if !ok || ktv.Value == nil {
					return nil, false
				}
				k, ok := constant.Int64Val(constant.ToInt(ktv.Value))
				if !ok || k < 0 {
					return nil, false
				}
				curIdx = k
			}
			if curIdx+1 > maxLen {
				maxLen = curIdx + 1
			}
			curIdx++
		}
		if maxLen <= 0 || maxLen*elemSz > 16<<20 {
			return nil, false
		}
		buf := make([]byte, maxLen*elemSz)
		curIdx = 0
		for _, elt := range cl.Elts {
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				ktv := b.info.Types[kv.Key]
				k, _ := constant.Int64Val(constant.ToInt(ktv.Value))
				curIdx = k
				valExpr = kv.Value
			}
			eb, ok := b.encodeStaticConstInit(valExpr, elemGoT, false)
			if !ok || int64(len(eb)) != elemSz {
				return nil, false
			}
			copy(buf[curIdx*elemSz:(curIdx+1)*elemSz], eb)
			curIdx++
		}
		return buf, true

	case TypeStruct:
		stU, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Struct)
		if !ok || stU.NumFields() != t.NumFields() {
			return nil, false
		}
		sz := t.Size()
		if sz < 0 || sz > 16<<20 {
			return nil, false
		}
		buf := make([]byte, sz)
		for i, elt := range cl.Elts {
			fi := i
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				id, ok := kv.Key.(*ast.Ident)
				if !ok {
					return nil, false
				}
				fi = -1
				for j := range stU.NumFields() {
					if stU.Field(j).Name() == id.Name {
						fi = j
						break
					}
				}
				if fi < 0 {
					return nil, false
				}
				valExpr = kv.Value
			}
			if fi < 0 || fi >= t.NumFields() {
				return nil, false
			}
			fDesc := t.Field(fi)
			fGoT := stU.Field(fi).Type()
			fSz := t.FieldType(fi).Size()
			fb, ok := b.encodeStaticConstInit(valExpr, fGoT, false)
			if !ok || int64(len(fb)) != fSz || fDesc.Offset+fSz > sz {
				return nil, false
			}
			copy(buf[fDesc.Offset:fDesc.Offset+fSz], fb)
		}
		return buf, true
	}
	return nil, false
}
