package goir

import (
	"fmt"
	"strings"
)

type typeBucketKey struct {
	kind TypeKind
	name string
}

// TypeMapper indexes a mutable Package's type table by (TypeKind, Name) bucket
// and caches unnamed basic/pointer lookups so cross-package passes (Stage 4
// devirtualize, inline) map foreign types in amortized O(1) without O(N) scans.
type TypeMapper struct {
	pkg     *Package
	indexed int
	buckets map[typeBucketKey][]TypeID
	basic   map[TypeKind]TypeID
	ptrOf   map[TypeID]TypeID
}

// NewTypeMapper creates a TypeMapper bound to pkg.
func NewTypeMapper(pkg *Package) *TypeMapper {
	m := &TypeMapper{
		pkg:     pkg,
		buckets: make(map[typeBucketKey][]TypeID, pkg.NumTypes()),
		basic:   make(map[TypeKind]TypeID, 16),
		ptrOf:   make(map[TypeID]TypeID, 16),
	}
	m.Sync()
	return m
}

// Sync indexes any types newly added to pkg since the previous Sync call.
func (m *TypeMapper) Sync() {
	n := m.pkg.NumTypes()
	for id := TypeID(m.indexed); int(id) < n; id++ {
		t := m.pkg.Type(id)
		k := typeBucketKey{kind: t.Kind(), name: t.Name()}
		m.buckets[k] = append(m.buckets[k], id)
		if t.Name() == "" {
			switch {
			case t.Kind() == TypePointer:
				elemID := t.Elem().ID()
				if _, ok := m.ptrOf[elemID]; !ok {
					m.ptrOf[elemID] = id
				}
			case IsBasicScalarKind(t.Kind()):
				if _, ok := m.basic[t.Kind()]; !ok {
					m.basic[t.Kind()] = id
				}
			}
		}
	}
	m.indexed = n
}

// IsBasicScalarKind reports whether k is an unnamed primitive scalar or string kind.
func IsBasicScalarKind(k TypeKind) bool {
	switch k {
	case TypeBool, TypeInt8, TypeInt16, TypeInt32, TypeInt64,
		TypeInt, TypeUint8, TypeUint16, TypeUint32, TypeUint64,
		TypeUint, TypeUintptr, TypeFloat32, TypeFloat64,
		TypeComplex64, TypeComplex128, TypeUnsafePtr, TypeString:
		return true
	}
	return false
}

// Lookup finds an existing identical type in pkg without mutating pkg.
func (m *TypeMapper) Lookup(want Type) (TypeID, bool) {
	m.Sync()
	if want.Name() == "" {
		if id, ok := m.basic[want.Kind()]; ok {
			return id, true
		}
	}
	k := typeBucketKey{kind: want.Kind(), name: want.Name()}
	for _, id := range m.buckets[k] {
		if m.pkg.Type(id).Identical(want) {
			return id, true
		}
	}
	return 0, false
}

// FindOrAddBasicType returns pkg's unnamed basic type of kind k, adding it if absent.
func (m *TypeMapper) FindOrAddBasicType(kind TypeKind) TypeID {
	m.Sync()
	if id, ok := m.basic[kind]; ok {
		return id
	}
	id := m.pkg.AddBasicType(kind)
	m.Sync()
	return id
}

// FindOrAddPointerType returns pkg's unnamed *elemTID type, adding it if absent.
func (m *TypeMapper) FindOrAddPointerType(elemTID TypeID) TypeID {
	m.Sync()
	if id, ok := m.ptrOf[elemTID]; ok {
		return id
	}
	id := m.pkg.AddPointerType(elemTID)
	m.Sync()
	return id
}

// CanMap reports without mutating pkg whether want can be mapped into pkg.
func (m *TypeMapper) CanMap(want Type) bool {
	return m.canMapRec(want, nil)
}

func (m *TypeMapper) canMapRec(want Type, visiting map[TypeID]bool) bool {
	if !want.Valid() {
		return false
	}
	if want.IsMemory() {
		return true
	}
	if _, ok := m.Lookup(want); ok {
		return true
	}
	if want.Kind() == TypeVector && (want.Name() == "" || isExportedTypeName(want.Name())) {
		return want.IsComplete() && m.canMapRec(want.Elem(), visiting)
	}
	if want.Kind() == TypeStruct && (want.Name() == "" || isExportedTypeName(want.Name())) {
		if !want.IsComplete() || visiting[want.ID()] {
			return false
		}
		if visiting == nil {
			visiting = make(map[TypeID]bool, 4)
		}
		visiting[want.ID()] = true
		defer delete(visiting, want.ID())
		for i := range want.NumFields() {
			if !m.canMapRec(want.FieldType(i), visiting) {
				return false
			}
		}
		return true
	}
	if want.Name() != "" {
		return false
	}
	if IsBasicScalarKind(want.Kind()) {
		return true
	}
	switch want.Kind() {
	case TypePointer, TypeSlice, TypeArray:
		return m.canMapRec(want.Elem(), visiting)
	case TypeMap:
		return m.canMapRec(want.Key(), visiting) && m.canMapRec(want.Elem(), visiting)
	case TypeInterface:
		return want.NumMethods() == 0
	case TypeFunc:
		for i := range want.NumParams() {
			if !m.canMapRec(want.Param(i), visiting) {
				return false
			}
		}
		for i := range want.NumResults() {
			if !m.canMapRec(want.Result(i), visiting) {
				return false
			}
		}
		return true
	}
	return false
}

// MapType resolves or constructs want inside pkg. When crossPkg is false, it
// returns want.ID() unchanged. Optional memo caches source->target mappings.
//
// Side effect: when crossPkg is true and pkg is mutable, MapType also copies
// declared package names (pkgNames) from want's source package for the package
// paths actually referenced by want (and its component types) so RTTI formatting
// in pkg preserves declared package names without copying unrelated transitive
// package entries. When pkg is frozen, that metadata copy is silently skipped
// and downstream formatters fall back to path-derived qualifiers.
func (m *TypeMapper) MapType(want Type, crossPkg bool, memo map[TypeID]TypeID) (TypeID, error) {
	return m.mapTypeRec(want, crossPkg, memo, nil)
}

// copyTypePkgNames copies declared package names from src into m.pkg only for
// package paths actually referenced by want (its canonical name, generic type
// arguments, unexported field/method package paths, and component types).
// Silently skipped when m.pkg is frozen.
func (m *TypeMapper) copyTypePkgNames(src *Package, want Type) {
	if src == nil || src == m.pkg || len(src.pkgNames) == 0 || m.pkg.IsFrozen() {
		return
	}
	m.copyTypePkgNamesRec(src, want, nil)
}

func (m *TypeMapper) copyTypePkgNamesRec(src *Package, t Type, seen map[TypeID]bool) {
	if !t.Valid() || t.pkg != src {
		return
	}
	if seen[t.ID()] {
		return
	}
	if seen == nil {
		seen = make(map[TypeID]bool, 4)
	}
	seen[t.ID()] = true

	copyPath := func(path string) {
		if path == "" {
			return
		}
		if _, exists := m.pkg.pkgNames[path]; exists {
			return
		}
		if name, ok := src.pkgNames[path]; ok {
			m.pkg.SetPkgName(path, name)
		}
	}

	if name := t.Name(); name != "" {
		// Split canonical Go type names on punctuation delimiters so package-level,
		// function/method-local, and generic [arg1,arg2] declaring paths are all
		// discovered without copying unrelated entries from src.pkgNames.
		for _, tok := range strings.FieldsFunc(name, func(r rune) bool {
			switch r {
			case '[', ']', ',', '(', ')', '*', '{', '}', ';', ' ', '\t':
				return true
			}
			return false
		}) {
			slash := strings.LastIndexByte(tok, '/')
			start := 0
			if slash >= 0 {
				start = slash + 1
			}
			for i := start; i < len(tok); i++ {
				if tok[i] == '.' {
					copyPath(tok[:i])
				}
			}
		}
	}

	switch t.Kind() {
	case TypePointer, TypeSlice, TypeArray, TypeChan, TypeVector:
		m.copyTypePkgNamesRec(src, t.Elem(), seen)
	case TypeMap:
		m.copyTypePkgNamesRec(src, t.Key(), seen)
		m.copyTypePkgNamesRec(src, t.Elem(), seen)
	case TypeStruct:
		for i := range t.NumFields() {
			copyPath(t.Field(i).PkgPath)
			m.copyTypePkgNamesRec(src, t.FieldType(i), seen)
		}
	case TypeInterface:
		for i := range t.NumMethods() {
			md := t.Method(i)
			copyPath(md.PkgPath)
			m.copyTypePkgNamesRec(src, src.Type(md.SigID), seen)
		}
	case TypeFunc:
		for i := range t.NumParams() {
			m.copyTypePkgNamesRec(src, t.Param(i), seen)
		}
		for i := range t.NumResults() {
			m.copyTypePkgNamesRec(src, t.Result(i), seen)
		}
	}
}

func (m *TypeMapper) mapTypeRec(want Type, crossPkg bool, memo map[TypeID]TypeID, visiting map[TypeID]bool) (TypeID, error) {
	if !crossPkg {
		return want.ID(), nil
	}
	m.copyTypePkgNames(want.pkg, want)
	if want.IsMemory() {
		return m.pkg.MemType(), nil
	}
	if memo != nil {
		if id, ok := memo[want.ID()]; ok {
			return id, nil
		}
	}
	cache := func(id TypeID) (TypeID, error) {
		if memo != nil {
			memo[want.ID()] = id
		}
		return id, nil
	}
	if id, ok := m.Lookup(want); ok {
		return cache(id)
	}
	if want.Kind() == TypeVector && want.IsComplete() && (want.Name() == "" || isExportedTypeName(want.Name())) {
		elemID, err := m.mapTypeRec(want.Elem(), true, memo, visiting)
		if err != nil {
			return 0, err
		}
		var id TypeID
		if want.Name() != "" {
			id = m.pkg.DeclareNamedType(want.Name())
			m.pkg.CompleteVectorType(id, elemID, want.ArrayLen(), want.Align())
		} else {
			id = m.pkg.AddVectorType(elemID, want.ArrayLen(), want.Align())
		}
		m.Sync()
		return cache(id)
	}
	if want.Kind() == TypeStruct && want.IsComplete() && (want.Name() == "" || isExportedTypeName(want.Name())) && !visiting[want.ID()] {
		if visiting == nil {
			visiting = make(map[TypeID]bool, 4)
		}
		visiting[want.ID()] = true
		defer delete(visiting, want.ID())
		fields := make([]FieldDesc, want.NumFields())
		for i := range fields {
			fd := want.Field(i)
			ft, err := m.mapTypeRec(want.FieldType(i), true, memo, visiting)
			if err != nil {
				return 0, err
			}
			fd.TypeID = ft
			fields[i] = fd
		}
		var id TypeID
		if want.HasHostLayout() {
			id = m.pkg.AddHostStructType(want.Name(), want.Size(), want.Align(), fields)
		} else if want.Align() > 1 {
			id = m.pkg.AddAlignedStructType(want.Name(), want.Align(), fields)
		} else {
			id = m.pkg.AddStructType(want.Name(), fields)
		}
		if want.IsNotInHeap() && !m.pkg.Type(id).IsNotInHeap() {
			m.pkg.MarkTypeNotInHeap(id)
		}
		m.Sync()
		return cache(id)
	}
	if want.Name() == "" {
		if IsBasicScalarKind(want.Kind()) {
			return cache(m.FindOrAddBasicType(want.Kind()))
		}
		switch want.Kind() {
		case TypePointer:
			elemID, err := m.mapTypeRec(want.Elem(), true, memo, visiting)
			if err != nil {
				return 0, err
			}
			return cache(m.FindOrAddPointerType(elemID))
		case TypeSlice:
			elemID, err := m.mapTypeRec(want.Elem(), true, memo, visiting)
			if err != nil {
				return 0, err
			}
			id := m.pkg.AddSliceType(elemID)
			m.Sync()
			return cache(id)
		case TypeArray:
			elemID, err := m.mapTypeRec(want.Elem(), true, memo, visiting)
			if err != nil {
				return 0, err
			}
			id := m.pkg.AddArrayType(elemID, want.ArrayLen())
			m.Sync()
			return cache(id)
		case TypeMap:
			keyID, err := m.mapTypeRec(want.Key(), true, memo, visiting)
			if err != nil {
				return 0, err
			}
			elemID, err := m.mapTypeRec(want.Elem(), true, memo, visiting)
			if err != nil {
				return 0, err
			}
			id := m.pkg.AddMapType(keyID, elemID)
			m.Sync()
			return cache(id)
		case TypeInterface:
			if want.NumMethods() == 0 {
				id := m.pkg.AddInterfaceType("", nil)
				m.Sync()
				return cache(id)
			}
		case TypeFunc:
			params := make([]TypeID, want.NumParams())
			for i := range want.NumParams() {
				pt, err := m.mapTypeRec(want.Param(i), true, memo, visiting)
				if err != nil {
					return 0, err
				}
				params[i] = pt
			}
			results := make([]TypeID, want.NumResults())
			for i := range want.NumResults() {
				rt, err := m.mapTypeRec(want.Result(i), true, memo, visiting)
				if err != nil {
					return 0, err
				}
				results[i] = rt
			}
			id := m.pkg.AddFuncType(params, results, want.CallConv(), want.IsVariadic())
			m.Sync()
			return cache(id)
		}
	}
	return 0, fmt.Errorf("goir: cannot map cross-package type %s into %s", want, m.pkg.PkgPath())
}
