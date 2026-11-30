// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

// Package frontcache describes the frontend information needed from an
// already compiled dependency, independently of its instruction bodies.
package frontcache

import (
	"github.com/xgo-dev/llgo/types"
	"go/token"
	"strconv"
	"strings"
)

// Types binds exported type identities to this invocation's checked types.
// Package IDs, rather than import paths, distinguish test and alternate
// packages. Ambiguous identities fail closed instead of selecting a type.
type Types struct {
	packages map[*types.Package]string
	keys     map[types.Type]string
	values   map[string]types.Type
	added    map[types.Type]bool
	hasParam map[types.Type]bool
	fset     *token.FileSet
}

func NewTypes(packages map[*types.Package]string, sets ...*token.FileSet) *Types {
	t := &Types{
		packages: packages,
		keys:     make(map[types.Type]string),
		values:   make(map[string]types.Type),
		added:    make(map[types.Type]bool),
		hasParam: make(map[types.Type]bool),
	}
	if len(sets) != 0 {
		t.fset = sets[0]
	}
	return t
}

func (t *Types) qualifier(pkg *types.Package) string {
	if pkg == nil {
		return ""
	}
	if id, ok := t.packages[pkg]; ok {
		return id
	}
	return pkg.Path()
}

// Key deliberately ignores parameter names and signature receivers, just as
// Go function-type identity does. Method receivers are exported separately.
// Named bodies are validated by the owning package's input fingerprint.
func (t *Types) Key(typ types.Type) string {
	if typ == nil {
		return ""
	}
	typ = types.Unalias(typ)
	if key, ok := t.keys[typ]; ok {
		return key
	}
	var b strings.Builder
	var numBuf [20]byte
	writeInt := func(n int64) {
		b.Write(strconv.AppendInt(numBuf[:0], n, 10))
	}
	writePart := func(s string) {
		writeInt(int64(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
	list := func(tuple *types.Tuple) {
		for i := 0; i < tuple.Len(); i++ {
			writePart(t.Key(tuple.At(i).Type()))
			b.WriteByte(';')
		}
	}
	switch v := typ.(type) {
	case *types.Basic:
		b.WriteString("basic:")
		writeInt(int64(v.Kind()))
	case *types.Named:
		b.WriteString("named:")
		writePart(t.qualifier(v.Obj().Pkg()))
		b.WriteByte(':')
		writePart(v.Obj().Name())
		b.WriteByte('[')
		for i := 0; i < v.TypeArgs().Len(); i++ {
			writePart(t.Key(v.TypeArgs().At(i)))
			b.WriteByte(';')
		}
		b.WriteByte(']')
		if obj := v.Obj(); obj.Pkg() != nil && obj.Parent() != nil && obj.Parent() != obj.Pkg().Scope() {
			b.WriteString("local:")
			writePart(Position(t.fset, obj.Pos()))
		}
	case *types.Pointer:
		if v.Kind() != types.GoPtr {
			b.WriteString("pointer:")
			writeInt(int64(v.Kind()))
			b.WriteByte(':')
			writePart(t.Key(v.Elem()))
		} else {
			b.WriteString("pointer:")
			writePart(t.Key(v.Elem()))
		}
	case *types.Slice:
		b.WriteString("slice:")
		writePart(t.Key(v.Elem()))
	case *types.Array:
		b.WriteString("array:")
		writeInt(v.Len())
		b.WriteByte(':')
		writePart(t.Key(v.Elem()))
	case *types.Map:
		b.WriteString("map:")
		writePart(t.Key(v.Key()))
		b.WriteByte(':')
		writePart(t.Key(v.Elem()))
	case *types.Chan:
		b.WriteString("chan:")
		writeInt(int64(v.Dir()))
		b.WriteByte(':')
		writePart(t.Key(v.Elem()))
	case *types.Signature:
		if v.CallConv() != types.Go {
			b.WriteString("func:")
			writeInt(int64(v.CallConv()))
			b.WriteByte(':')
			b.WriteString(strconv.FormatBool(v.Variadic()))
			b.WriteByte('[')
		} else {
			b.WriteString("func:")
			b.WriteString(strconv.FormatBool(v.Variadic()))
			b.WriteByte('[')
		}
		for i := 0; i < v.TypeParams().Len(); i++ {
			writePart(t.Key(v.TypeParams().At(i)))
			b.WriteByte(';')
		}
		b.WriteString("](")
		list(v.Params())
		b.WriteString(")(")
		list(v.Results())
		b.WriteByte(')')
	case *types.Tuple:
		b.WriteString("tuple:")
		list(v)
	case *types.Struct:
		if v.NativeLayout() {
			b.WriteString("struct:native:")
		} else {
			b.WriteString("struct:")
		}
		for i := 0; i < v.NumFields(); i++ {
			f := v.Field(i)
			owner := ""
			if !f.Exported() {
				owner = t.qualifier(f.Pkg())
			}
			writePart(owner)
			b.WriteByte(':')
			writePart(f.Name())
			b.WriteByte(':')
			b.WriteString(strconv.FormatBool(f.Embedded()))
			b.WriteByte(':')
			writePart(v.Tag(i))
			b.WriteByte(':')
			writePart(t.Key(f.Type()))
			b.WriteByte(';')
		}
	case *types.SIMDVec:
		b.WriteString("simd:")
		writeInt(int64(v.Elem().Kind()))
		b.WriteByte(':')
		writeInt(int64(v.Len()))
		b.WriteByte(':')
		b.WriteString(strconv.FormatBool(v.IsMask()))
	case *types.Interface:
		v.Complete()
		b.WriteString("interface:")
		for i := 0; i < v.NumMethods(); i++ {
			m := v.Method(i)
			owner := ""
			if !m.Exported() {
				owner = t.qualifier(m.Pkg())
			}
			writePart(owner)
			b.WriteByte(':')
			writePart(m.Name())
			b.WriteByte(':')
			writePart(t.Key(m.Type()))
			b.WriteByte(';')
		}
		// Non-basic interfaces cannot be runtime values. Retaining their
		// terms and comparability also prevents unrelated constraints (such as
		// predeclared comparable vs empty interface{}) from sharing a key.
		if !v.IsMethodSet() {
			if v.IsComparable() {
				b.WriteString("comparable;")
			}
			for i := 0; i < v.NumEmbeddeds(); i++ {
				b.WriteString("embed:")
				writePart(t.Key(v.EmbeddedType(i)))
				b.WriteByte(';')
			}
		}
	case *types.Union:
		b.WriteString("union:")
		for i := 0; i < v.Len(); i++ {
			b.WriteString(strconv.FormatBool(v.Term(i).Tilde()))
			b.WriteByte(':')
			writePart(t.Key(v.Term(i).Type()))
			b.WriteByte(';')
		}
	case *types.TypeParam:
		// Parameters are scoped to their enclosing generic declaration and are
		// never looked up globally in Types.Lookup. Omit token.Pos so
		// source-parsed and .llgotypes-loaded generic declarations produce
		// identical function and signature identities.
		b.WriteString("parameter:")
		writePart(t.qualifier(v.Obj().Pkg()))
		b.WriteByte(':')
		writePart(v.Obj().Name())
		b.WriteByte(':')
		writeInt(int64(v.Index()))
	default:
		return ""
	}
	key := b.String()
	t.keys[typ] = key
	return key
}

// Add records all constituent types, including the receiver-free method-value
// signatures and pointer types that SSA may synthesize from declarations.
func (t *Types) Add(typ types.Type) {
	if t.added == nil {
		t.added = make(map[types.Type]bool)
	}
	t.add(typ, t.added, false)
}

func (t *Types) add(typ types.Type, seen map[types.Type]bool, skipUnindexed bool) {
	if typ == nil || seen[typ] {
		return
	}
	unaliased := types.Unalias(typ)
	if unaliased != typ {
		seen[typ] = true
		typ = unaliased
		if seen[typ] {
			return
		}
	}
	seen[typ] = true
	var namedKey string
	// TypeImporter never queries Existing.Lookup for Signature or Tuple nodes;
	// bulk package indexing still walks their constituent types without paying
	// to build and index unreachable signature/tuple keys.
	indexSelf := true
	if skipUnindexed {
		switch typ.(type) {
		case *types.Signature, *types.Tuple, *types.Basic:
			indexSelf = false
		}
	}
	if indexSelf && !t.hasTypeParam(typ) {
		key := t.Key(typ)
		namedKey = key
		if previous, ok := t.values[key]; !ok {
			t.values[key] = typ
		} else if previous != nil && !types.Identical(previous, typ) {
			t.values[key] = nil
		}
	}
	switch v := typ.(type) {
	case *types.Named:
		t.add(v.Underlying(), seen, skipUnindexed)
		if namedKey != "" {
			var numBuf [20]byte
			ptrKey := "pointer:" + string(strconv.AppendInt(numBuf[:0], int64(len(namedKey)), 10)) + ":" + namedKey
			if _, ok := t.values[ptrKey]; !ok {
				pointer := types.NewPointer(v)
				t.keys[pointer] = ptrKey
				t.values[ptrKey] = pointer
			}
		} else if !skipUnindexed {
			pointer := types.NewPointer(v)
			ptrKey := t.Key(pointer)
			if _, ok := t.values[ptrKey]; !ok {
				t.values[ptrKey] = pointer
			}
		}
		for i := 0; i < v.NumMethods(); i++ {
			t.add(v.Method(i).Type(), seen, skipUnindexed)
		}
		for i := 0; i < v.TypeArgs().Len(); i++ {
			t.add(v.TypeArgs().At(i), seen, skipUnindexed)
		}
	case *types.Signature:
		if v.Recv() != nil {
			t.add(v.Recv().Type(), seen, skipUnindexed)
		}
		t.add(v.Params(), seen, skipUnindexed)
		t.add(v.Results(), seen, skipUnindexed)
	case *types.Tuple:
		for i := 0; i < v.Len(); i++ {
			t.add(v.At(i).Type(), seen, skipUnindexed)
		}
	case *types.Struct:
		for i := 0; i < v.NumFields(); i++ {
			t.add(v.Field(i).Type(), seen, skipUnindexed)
		}
	case *types.Interface:
		for i := 0; i < v.NumMethods(); i++ {
			t.add(v.Method(i).Type(), seen, skipUnindexed)
		}
	case *types.Pointer:
		t.add(v.Elem(), seen, skipUnindexed)
	case *types.Slice:
		t.add(v.Elem(), seen, skipUnindexed)
	case *types.Array:
		t.add(v.Elem(), seen, skipUnindexed)
	case *types.Chan:
		t.add(v.Elem(), seen, skipUnindexed)
	case *types.Map:
		t.add(v.Key(), seen, skipUnindexed)
		t.add(v.Elem(), seen, skipUnindexed)
	}
}

func (t *Types) AddPackage(pkg *types.Package, info *types.Info) {
	if t.added == nil {
		t.added = make(map[types.Type]bool)
	}
	seen := t.added
	if pkg != nil {
		for _, name := range pkg.Scope().Names() {
			t.add(pkg.Scope().Lookup(name).Type(), seen, true)
		}
	}
	if info == nil {
		return
	}
	for _, tv := range info.Types {
		t.add(tv.Type, seen, true)
	}
	for _, obj := range info.Defs {
		if obj != nil {
			t.add(obj.Type(), seen, true)
		}
	}
	for _, instance := range info.Instances {
		t.add(instance.Type, seen, true)
	}
}

func (t *Types) Lookup(key string) (types.Type, bool) {
	typ := t.values[key]
	return typ, typ != nil && key != ""
}

// Bind retains the exported identity of a private type imported without its
// original lexical scope. Package fingerprints validate its defining source.
func (t *Types) Bind(key string, typ types.Type) bool {
	if old, exists := t.values[key]; exists && (old == nil || !types.Identical(old, typ)) {
		return false
	}
	t.keys[typ], t.values[key] = key, typ
	return true
}

func (t *Types) PackageID(pkg *types.Package) string { return t.qualifier(pkg) }

// Position is stable across independent token.FileSets.
func Position(fset *token.FileSet, pos token.Pos) string {
	if fset == nil || !pos.IsValid() {
		return ""
	}
	f := fset.File(pos)
	if f == nil {
		return ""
	}
	return f.Name() + ":" + strconv.Itoa(f.Offset(pos))
}

func (t *Types) hasTypeParam(typ types.Type) bool {
	if typ == nil {
		return false
	}
	if res, ok := t.hasParam[typ]; ok {
		return res
	}
	if t.hasParam == nil {
		t.hasParam = make(map[types.Type]bool)
	}
	var visiting map[types.Type]bool
	var visit func(types.Type) (has bool, hitCycle bool)
	visit = func(tt types.Type) (bool, bool) {
		if tt == nil {
			return false, false
		}
		tt = types.Unalias(tt)
		if res, ok := t.hasParam[tt]; ok {
			return res, false
		}
		if visiting != nil && visiting[tt] {
			return false, true
		}
		var res, cycle bool
		switch v := tt.(type) {
		case *types.Basic:
			return false, false
		case *types.TypeParam:
			t.hasParam[tt] = true
			return true, false
		case *types.Named:
			if v.Origin() == v && v.TypeParams() != nil && v.TypeParams().Len() > 0 && (v.TypeArgs() == nil || v.TypeArgs().Len() == 0) {
				t.hasParam[tt] = false
				return false, false
			}
			if ta := v.TypeArgs(); ta != nil {
				if visiting == nil {
					visiting = make(map[types.Type]bool)
				}
				visiting[tt] = true
				for i := 0; i < ta.Len(); i++ {
					h, c := visit(ta.At(i))
					cycle = cycle || c
					if h {
						res = true
						break
					}
				}
				delete(visiting, tt)
			}
		case *types.Pointer:
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			res, cycle = visit(v.Elem())
			delete(visiting, tt)
		case *types.Slice:
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			res, cycle = visit(v.Elem())
			delete(visiting, tt)
		case *types.Array:
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			res, cycle = visit(v.Elem())
			delete(visiting, tt)
		case *types.Chan:
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			res, cycle = visit(v.Elem())
			delete(visiting, tt)
		case *types.Map:
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			h1, c1 := visit(v.Key())
			if h1 {
				res = true
			} else {
				h2, c2 := visit(v.Elem())
				res = h2
				cycle = c1 || c2
			}
			delete(visiting, tt)
		case *types.Signature:
			if tp := v.TypeParams(); tp != nil && tp.Len() > 0 {
				t.hasParam[tt] = true
				return true, false
			}
			if rtp := v.RecvTypeParams(); rtp != nil && rtp.Len() > 0 {
				t.hasParam[tt] = true
				return true, false
			}
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			if v.Recv() != nil {
				h, c := visit(v.Recv().Type())
				cycle = cycle || c
				if h {
					res = true
				}
			}
			if !res {
				if params := v.Params(); params != nil {
					for i := 0; i < params.Len(); i++ {
						h, c := visit(params.At(i).Type())
						cycle = cycle || c
						if h {
							res = true
							break
						}
					}
				}
			}
			if !res {
				if results := v.Results(); results != nil {
					for i := 0; i < results.Len(); i++ {
						h, c := visit(results.At(i).Type())
						cycle = cycle || c
						if h {
							res = true
							break
						}
					}
				}
			}
			delete(visiting, tt)
		case *types.Tuple:
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			for i := 0; i < v.Len(); i++ {
				h, c := visit(v.At(i).Type())
				cycle = cycle || c
				if h {
					res = true
					break
				}
			}
			delete(visiting, tt)
		case *types.Struct:
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			for i := 0; i < v.NumFields(); i++ {
				h, c := visit(v.Field(i).Type())
				cycle = cycle || c
				if h {
					res = true
					break
				}
			}
			delete(visiting, tt)
		case *types.Interface:
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			for i := 0; i < v.NumMethods(); i++ {
				h, c := visit(v.Method(i).Type())
				cycle = cycle || c
				if h {
					res = true
					break
				}
			}
			if !res {
				for i := 0; i < v.NumEmbeddeds(); i++ {
					h, c := visit(v.EmbeddedType(i))
					cycle = cycle || c
					if h {
						res = true
						break
					}
				}
			}
			delete(visiting, tt)
		case *types.Union:
			if visiting == nil {
				visiting = make(map[types.Type]bool)
			}
			visiting[tt] = true
			for i := 0; i < v.Len(); i++ {
				h, c := visit(v.Term(i).Type())
				cycle = cycle || c
				if h {
					res = true
					break
				}
			}
			delete(visiting, tt)
		}
		if res || !cycle {
			t.hasParam[tt] = res
		}
		return res, cycle
	}
	res, _ := visit(typ)
	return res
}
