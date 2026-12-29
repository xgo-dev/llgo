package types

import (
	gotypes "go/types"
	"maps"
	"math"
	"runtime"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

type typeKey struct {
	pkgPath string
	name    string
}

type exportMetadataProvider interface {
	lookupCallConv(pkgPath, name string) (directive.CallConv, bool)
	pkgGenericPkg(pkgPath string) *GenericPackage
	visitPkgMeta(pkgPath string, onCallConv func(name string, cc directive.CallConv), onObjMeta func(obj gotypes.Object, meta objectMeta))
}

// targetSizes implements go/types.Sizes using LLGo NewGen's target physical ABI rules
// (aligned with internal/goir/type.go):
//   - Ordinary Go functions are 1-word *funcval (WordSize, matching official Go and goir).
//   - Native //llgo:cdecl and //llgo:stdcall function pointer types are 1 physical pointer
//     word (PtrSize, matching goir.Package.AddFuncType across LP64, ILP32, and Wasm32/64;
//     structs.HostLayout does not alter callback field widths relative to ordinary structs).
//   - sync/atomic.align64 and internal/runtime/atomic.align64 force 8-byte alignment
//     even on 32-bit architectures (e.g. linux/386).
//   - structs.HostLayout structs apply target C-ABI scalar alignment rules strictly to
//     direct fields of the marked struct without leaking to containing or nested structs
//     and without narrowing addressable Go pointer/word storage widths.
type targetSizes struct {
	goos         string
	goarch       string
	wordSize     int64
	physPtrSize  int64
	maxAlign     int64
	wordAlign    int64
	goPtrAlign   int64
	physPtrAlign int64
	hostI64Align int64
	callConvs    map[typeKey]directive.CallConv
	extMeta      exportMetadataProvider // Cleared before freezing Package

	// Concurrency-safe memo tables populated lazily. Never copied on freeze().
	markerMemo sync.Map // gotypes.Type -> bool
	structMemo sync.Map // *gotypes.Struct -> LayoutInfo
	typeMemo   sync.Map // gotypes.Type -> *Type
}

// SizesFor returns a standalone go/types.Sizes implementation matching LLGo's target
// Go ABI, structs.HostLayout, and sync/atomic.align64 layout rules for spec (defaulting
// to the host platform when spec is nil).
//
// Because SizesFor has no directive metadata, standalone queries treat all function types
// as CallConvGo (WordSize). To account for //llgo:cdecl and //llgo:stdcall native function
// pointer widths (e.g. 4-byte PtrSize on wasm32), use (*Config).Check and (*Package).Sizes().
func SizesFor(spec *target.Spec) gotypes.Sizes {
	return newTargetSizes(spec, nil, nil)
}

func resolveTargetSpec(spec *target.Spec) *target.Spec {
	if spec == nil {
		resolved, err := target.Resolve("", "", "")
		if err == nil {
			return resolved
		}
		return &target.Spec{
			Name:   runtime.GOOS + "/" + runtime.GOARCH,
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
		}
	}
	if spec.WordSize() == 0 || spec.PtrSize() == 0 {
		if resolved, err := target.Resolve(spec.GOOS, spec.GOARCH, ""); err == nil {
			return resolved
		}
	}
	return spec
}

func newTargetSizes(
	spec *target.Spec,
	callConvs map[typeKey]directive.CallConv,
	extMeta exportMetadataProvider,
) *targetSizes {
	spec = resolveTargetSpec(spec)
	info := spec.Info()
	wordSize := info.WordSize
	physPtrSize := info.PtrSize
	maxAlign := info.I64Align
	if wordSize <= 0 {
		wordSize = 8
	}
	if physPtrSize <= 0 {
		physPtrSize = wordSize
	}
	if maxAlign <= 0 {
		maxAlign = wordSize
	}
	wordAlign := min(wordSize, maxAlign)
	physPtrAlign := min(physPtrSize, maxAlign)

	hostI64Align := maxAlign
	if maxAlign < 8 && maxAlign > 1 {
		// On 32-bit targets where Go ABI aligns int64/float64 to 4 bytes:
		// SysV i386 C ABI also aligns int64/double to 4 bytes, whereas Windows MSVC i386,
		// ARM AAPCS/EABI, Thumb, and RISC-V ILP32 C ABIs align 64-bit scalars to 8 bytes.
		if spec.Caps().Has(target.CapX86_32) {
			if spec.IsWindows() {
				hostI64Align = 8
			} else {
				hostI64Align = 4
			}
		} else {
			hostI64Align = 8
		}
	}

	return &targetSizes{
		goos:         spec.GOOS,
		goarch:       spec.GOARCH,
		wordSize:     wordSize,
		physPtrSize:  physPtrSize,
		maxAlign:     maxAlign,
		wordAlign:    wordAlign,
		goPtrAlign:   wordSize,
		physPtrAlign: physPtrAlign,
		hostI64Align: hostI64Align,
		callConvs:    maps.Clone(callConvs),
		extMeta:      extMeta,
	}
}

// freeze detaches any transient importer hooks and builds a fresh frozen sizer
// with clean memo tables and the final validated call-convention table.
func (s *targetSizes) freeze(finalCallConvs map[typeKey]directive.CallConv) *targetSizes {
	return &targetSizes{
		goos:         s.goos,
		goarch:       s.goarch,
		wordSize:     s.wordSize,
		physPtrSize:  s.physPtrSize,
		maxAlign:     s.maxAlign,
		wordAlign:    s.wordAlign,
		goPtrAlign:   s.goPtrAlign,
		physPtrAlign: s.physPtrAlign,
		hostI64Align: s.hostI64Align,
		callConvs:    maps.Clone(finalCallConvs),
	}
}

func (s *targetSizes) callConvOf(t gotypes.Type) directive.CallConv {
	if s == nil || t == nil {
		return directive.CallConvGo
	}
	named, ok := gotypes.Unalias(t).(*gotypes.Named)
	if !ok {
		return directive.CallConvGo
	}
	obj := named.Obj()
	if obj == nil {
		return directive.CallConvGo
	}
	pkgPath := ""
	if obj.Pkg() != nil {
		pkgPath = obj.Pkg().Path()
	}
	key := typeKey{pkgPath: pkgPath, name: obj.Name()}
	if cc, ok := s.callConvs[key]; ok {
		return cc
	}
	if s.extMeta != nil {
		if cc, ok := s.extMeta.lookupCallConv(pkgPath, obj.Name()); ok {
			return cc
		}
	}
	return directive.CallConvGo
}

func alignUp(x, a int64) int64 {
	if x < 0 || a < 1 || a&(a-1) != 0 {
		return -1
	}
	if x > math.MaxInt64-(a-1) {
		return -1
	}
	return (x + a - 1) &^ (a - 1)
}

var basicTypeSizes = [...]int64{
	gotypes.Bool:       1,
	gotypes.Int8:       1,
	gotypes.Int16:      2,
	gotypes.Int32:      4,
	gotypes.Int64:      8,
	gotypes.Uint8:      1,
	gotypes.Uint16:     2,
	gotypes.Uint32:     4,
	gotypes.Uint64:     8,
	gotypes.Float32:    4,
	gotypes.Float64:    8,
	gotypes.Complex64:  8,
	gotypes.Complex128: 16,
}

// isSyncAtomicAlign64 matches go/types/sizes.go and cmd/compile/internal/types/size.go:
// empty struct `align64` in `sync/atomic` or `internal/runtime/atomic` forces
// 8-byte alignment on all architectures (including ILP32 targets such as 386).
func isSyncAtomicAlign64(t gotypes.Type) bool {
	named, ok := gotypes.Unalias(t).(*gotypes.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	if obj == nil || obj.Name() != "align64" || obj.Pkg() == nil {
		return false
	}
	p := obj.Pkg().Path()
	if p != "sync/atomic" && p != "internal/runtime/atomic" {
		return false
	}
	st, ok := named.Underlying().(*gotypes.Struct)
	return ok && st.NumFields() == 0
}

func isCanonicalHostLayoutNamed(t gotypes.Type) bool {
	named, ok := gotypes.Unalias(t).(*gotypes.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "structs" {
		return false
	}
	return obj.Name() == "HostLayout" || obj.Name() == "hostLayout"
}

// isHostLayoutMarker reports whether t is structs.HostLayout, structs.hostLayout,
// an alias or defined type wrapping it (e.g. `type HL structs.HostLayout`), or a
// pure zero-sized marker struct composed solely of HostLayout / empty marker fields.
func (s *targetSizes) isHostLayoutMarker(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if s != nil {
		if v, ok := s.markerMemo.Load(u); ok {
			return v.(bool)
		}
	}
	res := s.isHostLayoutMarkerSeen(u, nil)
	if s != nil {
		s.markerMemo.Store(u, res)
	}
	return res
}

func (s *targetSizes) isHostLayoutMarkerSeen(t gotypes.Type, seen map[*gotypes.Struct]bool) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if isCanonicalHostLayoutNamed(u) {
		return true
	}
	st, ok := u.Underlying().(*gotypes.Struct)
	if !ok || st.NumFields() == 0 {
		return false
	}
	if seen[st] {
		return false
	}
	if seen == nil {
		seen = make(map[*gotypes.Struct]bool)
	}
	seen[st] = true
	defer delete(seen, st)

	hasMarker := false
	for i := range st.NumFields() {
		ft := st.Field(i).Type()
		if s.isHostLayoutMarkerSeen(ft, seen) {
			hasMarker = true
			continue
		}
		// Only pure zero-sized marker structs qualify as marker types themselves.
		if fst, ok := gotypes.Unalias(ft).Underlying().(*gotypes.Struct); ok && fst.NumFields() == 0 {
			continue
		}
		return false
	}
	return hasMarker
}

// hasHostLayout reports whether t is marked with structs.HostLayout directly via a
// HostLayout marker field (including aliases, defined marker wrappers, anonymous structs,
// and generic instantiations). Per Go's structs.HostLayout contract, containing structs
// do NOT inherit HostLayout by embedding or containing a non-marker HostLayout data struct.
func (s *targetSizes) hasHostLayout(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if isCanonicalHostLayoutNamed(u) {
		return true
	}
	st, ok := u.Underlying().(*gotypes.Struct)
	if !ok {
		return false
	}
	return s.hasHostLayoutStruct(st)
}

func (s *targetSizes) hasHostLayoutStruct(st *gotypes.Struct) bool {
	if st == nil || st.NumFields() == 0 {
		return false
	}
	for i := range st.NumFields() {
		if s.isHostLayoutMarker(st.Field(i).Type()) {
			return true
		}
	}
	return false
}

func (s *targetSizes) hasHostLayoutFields(fields []*gotypes.Var) bool {
	for _, f := range fields {
		if s.isHostLayoutMarker(f.Type()) {
			return true
		}
	}
	return false
}

// structLayout computes Size, Align, HostLayout, and FieldOffsets for st in a single pass,
// memoizing acyclic results in s.structMemo across recursive calls.
func (s *targetSizes) structLayout(st *gotypes.Struct, seen map[gotypes.Type]bool, cyclic *bool) LayoutInfo {
	if st == nil || st.NumFields() == 0 {
		return LayoutInfo{Size: 0, Align: 1}
	}
	if seen[st] {
		if cyclic != nil {
			*cyclic = true
		}
		return LayoutInfo{Size: 0, Align: 1}
	}
	if v, ok := s.structMemo.Load(st); ok {
		return v.(LayoutInfo)
	}

	if seen == nil {
		seen = make(map[gotypes.Type]bool)
	}
	seen[st] = true
	defer delete(seen, st)

	localCyclic := false
	cPtr := &localCyclic

	n := st.NumFields()
	host := s.hasHostLayoutStruct(st)
	offsets := make([]int64, n)
	var offs int64
	stAlign := int64(1)
	var lastSize int64

	for i := range n {
		ft := st.Field(i).Type()
		fa := s.alignof(ft, host, seen, cPtr)
		if fa > stAlign {
			stAlign = fa
		}
		if offs < 0 {
			offsets[i] = -1
			if i == n-1 {
				lastSize = -1
			}
			continue
		}
		offs = alignUp(offs, fa)
		offsets[i] = offs
		if offs < 0 {
			if i == n-1 {
				lastSize = -1
			}
			continue
		}
		d := s.fieldSizeof(ft, host, seen, cPtr)
		if i == n-1 {
			lastSize = d
		}
		if d < 0 || d > math.MaxInt64-offs {
			offs = -1
		} else {
			offs += d
		}
	}

	var totalSize int64
	lastOff := offsets[n-1]
	if lastOff < 0 || lastSize < 0 {
		totalSize = -1
	} else {
		if lastOff > 0 && lastSize == 0 {
			lastSize = 1
		}
		if lastSize > math.MaxInt64-lastOff {
			totalSize = -1
		} else {
			totalSize = alignUp(lastOff+lastSize, stAlign)
		}
	}

	li := LayoutInfo{
		Size:         totalSize,
		Align:        stAlign,
		HostLayout:   host,
		FieldOffsets: offsets,
	}
	if localCyclic {
		if cyclic != nil {
			*cyclic = true
		}
	} else {
		s.structMemo.Store(st, li)
	}
	return li
}

func (s *targetSizes) Alignof(T gotypes.Type) int64 {
	return s.alignof(T, false, nil, nil)
}

func (s *targetSizes) alignof(T gotypes.Type, hostCtx bool, seen map[gotypes.Type]bool, cyclic *bool) int64 {
	if T == nil {
		return 1
	}
	u := gotypes.Unalias(T)
	if s.callConvOf(u).IsNative() {
		return max(s.physPtrAlign, 1)
	}
	if isSyncAtomicAlign64(u) {
		return 8
	}
	if a := archsimdVectorAlign(u); a > 0 {
		return a
	}
	if isRuntimeGCZeroSentinel(u) {
		return 64
	}
	if seen[u] {
		if cyclic != nil {
			*cyclic = true
		}
		return 1
	}

	switch t := u.Underlying().(type) {
	case *gotypes.Array:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		defer delete(seen, u)
		return s.alignof(t.Elem(), hostCtx, seen, cyclic)

	case *gotypes.Struct:
		return s.structLayout(t, seen, cyclic).Align

	case *gotypes.Slice, *gotypes.Interface:
		return max(s.goPtrAlign, 1)

	case *gotypes.Basic:
		if t.Info()&gotypes.IsString != 0 {
			return max(s.goPtrAlign, 1)
		}
		k := t.Kind()
		if k == gotypes.UnsafePointer {
			if hostCtx && s.physPtrSize == 2 {
				return max(s.physPtrAlign, 1)
			}
			return max(s.goPtrAlign, 1)
		}
		if k == gotypes.Int || k == gotypes.Uint || k == gotypes.Uintptr {
			return max(s.wordAlign, 1)
		}
		a := s.sizeof(u, seen, cyclic)
		if a < 1 {
			return 1
		}
		if t.Info()&gotypes.IsComplex != 0 {
			a /= 2
		}
		limit := s.maxAlign
		if hostCtx {
			limit = s.hostI64Align
		}
		if a > limit {
			return max(limit, 1)
		}
		return a

	case *gotypes.Signature:
		return max(s.goPtrAlign, 1)

	case *gotypes.Pointer:
		if hostCtx && s.physPtrSize == 2 {
			return max(s.physPtrAlign, 1)
		}
		return max(s.goPtrAlign, 1)

	case *gotypes.Map, *gotypes.Chan:
		return max(s.goPtrAlign, 1)

	default:
		return 1
	}
}

func (s *targetSizes) Offsetsof(fields []*gotypes.Var) []int64 {
	return s.offsetsof(fields, s.hasHostLayoutFields(fields), nil, nil)
}

func (s *targetSizes) offsetsof(fields []*gotypes.Var, hostLayout bool, seen map[gotypes.Type]bool, cyclic *bool) []int64 {
	offsets := make([]int64, len(fields))
	var offs int64
	for i, f := range fields {
		if offs < 0 {
			offsets[i] = -1
			continue
		}
		a := s.alignof(f.Type(), hostLayout, seen, cyclic)
		offs = alignUp(offs, a)
		offsets[i] = offs
		if offs < 0 {
			continue
		}
		d := s.fieldSizeof(f.Type(), hostLayout, seen, cyclic)
		if d < 0 || d > math.MaxInt64-offs {
			offs = -1
		} else {
			offs += d
		}
	}
	return offsets
}

func (s *targetSizes) Sizeof(T gotypes.Type) int64 {
	return s.sizeof(T, nil, nil)
}

func (s *targetSizes) fieldSizeof(T gotypes.Type, hostCtx bool, seen map[gotypes.Type]bool, cyclic *bool) int64 {
	if hostCtx && s.physPtrSize == 2 && T != nil {
		u := gotypes.Unalias(T).Underlying()
		switch t := u.(type) {
		case *gotypes.Pointer:
			return s.physPtrSize
		case *gotypes.Basic:
			if t.Kind() == gotypes.UnsafePointer {
				return s.physPtrSize
			}
		}
	}
	return s.sizeof(T, seen, cyclic)
}

func (s *targetSizes) sizeof(T gotypes.Type, seen map[gotypes.Type]bool, cyclic *bool) int64 {
	if T == nil {
		return 0
	}
	u := gotypes.Unalias(T)
	if s.callConvOf(u).IsNative() {
		return s.physPtrSize
	}
	if a := archsimdVectorAlign(u); a > 0 {
		return a
	}
	if isRuntimeGCZeroSentinel(u) {
		return 64
	}
	if seen[u] {
		if cyclic != nil {
			*cyclic = true
		}
		return 0
	}

	switch t := u.Underlying().(type) {
	case *gotypes.Basic:
		k := t.Kind()
		if int(k) < len(basicTypeSizes) && basicTypeSizes[k] > 0 {
			return basicTypeSizes[k]
		}
		if k == gotypes.String {
			return s.wordSize * 2
		}
		if k == gotypes.Int || k == gotypes.Uint || k == gotypes.Uintptr || k == gotypes.UnsafePointer {
			return s.wordSize
		}
		return 0

	case *gotypes.Array:
		n := t.Len()
		if n <= 0 {
			return 0
		}
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		defer delete(seen, u)
		esize := s.sizeof(t.Elem(), seen, cyclic)
		if esize < 0 {
			return -1
		}
		if esize == 0 {
			return 0
		}
		if esize > math.MaxInt64/n {
			return -1
		}
		return esize * n

	case *gotypes.Slice:
		return s.wordSize * 3

	case *gotypes.Interface:
		return s.wordSize * 2

	case *gotypes.Pointer, *gotypes.Map, *gotypes.Chan:
		return s.wordSize

	case *gotypes.Signature:
		// Ordinary Go function values are 1-word *runtime.funcval pointers.
		return s.wordSize

	case *gotypes.Struct:
		return s.structLayout(t, seen, cyclic).Size

	default:
		return 0
	}
}

func containsTypeParam(t gotypes.Type, seen map[gotypes.Type]bool) bool {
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
	case *gotypes.Basic:
		return x.Kind() == gotypes.Invalid || x.Info()&gotypes.IsUntyped != 0
	case *gotypes.Named:
		if x.TypeParams().Len() > 0 && x.TypeArgs().Len() == 0 {
			return true
		}
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		return containsTypeParam(x.Underlying(), seen)
	case *gotypes.Array:
		return containsTypeParam(x.Elem(), seen)
	case *gotypes.Struct:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		for i := range x.NumFields() {
			if containsTypeParam(x.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (s *targetSizes) layoutOf(T gotypes.Type) LayoutInfo {
	if s == nil || T == nil {
		return LayoutInfo{}
	}
	u := gotypes.Unalias(T)
	if containsTypeParam(u, nil) {
		return LayoutInfo{HostLayout: s.hasHostLayout(u)}
	}
	if _, isTuple := u.Underlying().(*gotypes.Tuple); isTuple {
		return LayoutInfo{}
	}
	if isSyncAtomicAlign64(u) {
		return LayoutInfo{Size: 0, Align: 8}
	}
	if a := archsimdVectorAlign(u); a > 0 {
		return LayoutInfo{Size: a, Align: a, FieldOffsets: []int64{0, 0}}
	}
	if isRuntimeGCZeroSentinel(u) {
		return LayoutInfo{Size: 64, Align: 64, FieldOffsets: []int64{0}}
	}
	if st, ok := u.Underlying().(*gotypes.Struct); ok {
		li := s.structLayout(st, nil, nil)
		if isCanonicalHostLayoutNamed(u) {
			li.HostLayout = true
		}
		li.FieldOffsets = slices.Clone(li.FieldOffsets)
		return li
	}
	return LayoutInfo{
		Size:       s.Sizeof(u),
		Align:      s.Alignof(u),
		HostLayout: false,
	}
}

func (s *targetSizes) buildTypeHandle(p *Package, T gotypes.Type) *Type {
	if T == nil {
		return nil
	}
	li := s.layoutOf(T)
	return &Type{
		raw:        T,
		callConv:   s.callConvOf(T),
		layout:     li,
		hostLayout: li.HostLayout,
		pkg:        p,
	}
}

func (s *targetSizes) cachedTypeHandle(p *Package, T gotypes.Type) *Type {
	if v, ok := s.typeMemo.Load(T); ok {
		cp := *(v.(*Type))
		return &cp
	}
	h := s.buildTypeHandle(p, T)
	actual, _ := s.typeMemo.LoadOrStore(T, h)
	cp := *(actual.(*Type))
	return &cp
}
