package types

import (
	gotypes "go/types"
	"maps"
	"math"
	"runtime"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

type typeKey struct {
	pkgPath string
	name    string
}

type exportMetadataProvider interface {
	lookupCallConv(pkgPath, name string) (directive.CallConv, bool)
}

// targetSizes implements go/types.Sizes using LLGo's exact target physical ABI rules:
//   - Ordinary Go functions are 1-word *funcval (matching official Go and goir).
//   - Native //llgo:cdecl and //llgo:stdcall function pointers are 1 physical pointer word.
//   - sync/atomic.align64 and internal/runtime/atomic.align64 force 8-byte alignment
//     even on 32-bit architectures (e.g. linux/386).
//   - structs.HostLayout structs apply target C-ABI scalar alignment rules without
//     narrowing addressable Go field storage widths.
type targetSizes struct {
	goos         string
	goarch       string
	wordSize     int64
	physPtrSize  int64
	maxAlign     int64
	wordAlign    int64
	physPtrAlign int64
	hostI64Align int64
	callConvs    map[typeKey]directive.CallConv
	extMeta      exportMetadataProvider // Cleared before freezing Package
}

// SizesFor returns a go/types.Sizes implementation matching LLGo's target ABI layout
// for spec (defaulting to the host platform when spec is nil).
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
		physPtrAlign: physPtrAlign,
		hostI64Align: hostI64Align,
		callConvs:    maps.Clone(callConvs),
		extMeta:      extMeta,
	}
}

// freeze detaches any transient importer hooks and freezes a clean copy of callConvs.
func (s *targetSizes) freeze(extra map[typeKey]directive.CallConv) *targetSizes {
	cp := *s
	cp.extMeta = nil
	if len(s.callConvs) > 0 || len(extra) > 0 {
		merged := make(map[typeKey]directive.CallConv, len(s.callConvs)+len(extra))
		maps.Copy(merged, s.callConvs)
		maps.Copy(merged, extra)
		cp.callConvs = merged
	} else {
		cp.callConvs = nil
	}
	return &cp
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
// zero-sized marker struct composed solely of HostLayout marker fields.
func isHostLayoutMarker(t gotypes.Type) bool {
	return isHostLayoutMarkerSeen(t, nil)
}

func isHostLayoutMarkerSeen(t gotypes.Type, seen map[*gotypes.Struct]bool) bool {
	if t == nil {
		return false
	}
	if isCanonicalHostLayoutNamed(t) {
		return true
	}
	st, ok := gotypes.Unalias(t).Underlying().(*gotypes.Struct)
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
		if isHostLayoutMarkerSeen(ft, seen) {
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

func hasHostLayout(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	if isCanonicalHostLayoutNamed(t) {
		return true
	}
	st, ok := gotypes.Unalias(t).Underlying().(*gotypes.Struct)
	if !ok {
		return false
	}
	return hasHostLayoutStruct(st, nil)
}

func hasHostLayoutStruct(st *gotypes.Struct, seen map[*gotypes.Struct]bool) bool {
	if st == nil || st.NumFields() == 0 {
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

	for i := range st.NumFields() {
		f := st.Field(i)
		ft := f.Type()
		if isHostLayoutMarker(ft) {
			return true
		}
		if f.Embedded() {
			if emb, ok := gotypes.Unalias(ft).Underlying().(*gotypes.Struct); ok {
				if hasHostLayoutStruct(emb, seen) {
					return true
				}
			}
		}
	}
	return false
}

func hasHostLayoutFields(fields []*gotypes.Var) bool {
	for _, f := range fields {
		ft := f.Type()
		if isHostLayoutMarker(ft) {
			return true
		}
		if f.Embedded() {
			if emb, ok := gotypes.Unalias(ft).Underlying().(*gotypes.Struct); ok {
				if hasHostLayoutStruct(emb, nil) {
					return true
				}
			}
		}
	}
	return false
}

func (s *targetSizes) Alignof(T gotypes.Type) int64 {
	return s.alignof(T, false, nil)
}

func (s *targetSizes) alignof(T gotypes.Type, hostCtx bool, seen map[gotypes.Type]bool) int64 {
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
	if seen[u] {
		return 1
	}

	switch t := u.Underlying().(type) {
	case *gotypes.Array:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		defer delete(seen, u)
		return s.alignof(t.Elem(), hostCtx, seen)

	case *gotypes.Struct:
		if t.NumFields() == 0 {
			return 1
		}
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		defer delete(seen, u)
		// HostLayout affects direct fields of a HostLayout struct without rewriting
		// non-HostLayout nested struct fields.
		childHost := hasHostLayoutStruct(t, nil)
		maxA := int64(1)
		for i := range t.NumFields() {
			if a := s.alignof(t.Field(i).Type(), childHost, seen); a > maxA {
				maxA = a
			}
		}
		return maxA

	case *gotypes.Slice, *gotypes.Interface:
		return max(s.wordAlign, 1)

	case *gotypes.Basic:
		if t.Info()&gotypes.IsString != 0 {
			return max(s.wordAlign, 1)
		}
		k := t.Kind()
		if k == gotypes.Int || k == gotypes.Uint || k == gotypes.Uintptr || k == gotypes.UnsafePointer {
			return max(s.wordAlign, 1)
		}
		a := s.sizeof(u, seen)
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
		return max(s.wordAlign, 1)

	case *gotypes.Pointer, *gotypes.Map, *gotypes.Chan:
		return max(s.wordAlign, 1)

	default:
		return 1
	}
}

func (s *targetSizes) Offsetsof(fields []*gotypes.Var) []int64 {
	return s.offsetsof(fields, hasHostLayoutFields(fields), nil)
}

func (s *targetSizes) offsetsof(fields []*gotypes.Var, hostLayout bool, seen map[gotypes.Type]bool) []int64 {
	offsets := make([]int64, len(fields))
	var offs int64
	for i, f := range fields {
		if offs < 0 {
			offsets[i] = -1
			continue
		}
		a := s.alignof(f.Type(), hostLayout, seen)
		offs = alignUp(offs, a)
		offsets[i] = offs
		if offs < 0 {
			continue
		}
		d := s.sizeof(f.Type(), seen)
		if d < 0 || d > math.MaxInt64-offs {
			offs = -1
		} else {
			offs += d
		}
	}
	return offsets
}

func (s *targetSizes) Sizeof(T gotypes.Type) int64 {
	return s.sizeof(T, nil)
}

func (s *targetSizes) sizeof(T gotypes.Type, seen map[gotypes.Type]bool) int64 {
	if T == nil {
		return 0
	}
	u := gotypes.Unalias(T)
	if s.callConvOf(u).IsNative() {
		return s.physPtrSize
	}
	if seen[u] {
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
		esize := s.sizeof(t.Elem(), seen)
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
		n := t.NumFields()
		if n == 0 {
			return 0
		}
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		defer delete(seen, u)

		fields := make([]*gotypes.Var, n)
		for i := range n {
			fields[i] = t.Field(i)
		}
		host := hasHostLayoutStruct(t, nil)
		offsets := s.offsetsof(fields, host, seen)
		lastOff := offsets[n-1]
		lastSize := s.sizeof(fields[n-1].Type(), seen)
		if lastOff < 0 || lastSize < 0 {
			return -1
		}
		if lastOff > 0 && lastSize == 0 {
			lastSize = 1
		}
		if lastSize > math.MaxInt64-lastOff {
			return -1
		}
		stAlign := int64(1)
		for _, f := range fields {
			if a := s.alignof(f.Type(), host, seen); a > stAlign {
				stAlign = a
			}
		}
		return alignUp(lastOff+lastSize, stAlign)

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
	host := hasHostLayout(T)
	if containsTypeParam(T, nil) {
		return LayoutInfo{HostLayout: host}
	}
	// Do not compute physical layout for tuple/package-invalid non-value types.
	if _, isTuple := gotypes.Unalias(T).Underlying().(*gotypes.Tuple); isTuple {
		return LayoutInfo{}
	}

	li := LayoutInfo{
		Size:       s.Sizeof(T),
		Align:      s.Alignof(T),
		HostLayout: host,
	}
	if st, ok := gotypes.Unalias(T).Underlying().(*gotypes.Struct); ok && st.NumFields() > 0 {
		fields := make([]*gotypes.Var, st.NumFields())
		for i := range st.NumFields() {
			fields[i] = st.Field(i)
		}
		li.FieldOffsets = s.offsetsof(fields, host, nil)
	}
	return li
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
