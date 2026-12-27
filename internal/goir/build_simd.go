package goir

import (
	gotypes "go/types"
	"strings"
)

// archsimdVectorShape recognizes official Go 1.26+ simd/archsimd fixed-width
// vector and mask types (v128/v256/v512 tag struct + scalar array field),
// including defined wrapper types in other packages such as simd/internal/bridge
// (e.g. `type Int32x4 archsimd.Int32x4`). Because v128/v256/v512 are unexported
// tag types inside simd/archsimd, archsimdTagBytes strictly guarantees only real
// archsimd-derived vector types match.
func archsimdVectorShape(named *gotypes.Named) (elemKind TypeKind, length int64, ok bool) {
	if named == nil {
		return 0, 0, false
	}
	st, ok := named.Underlying().(*gotypes.Struct)
	if !ok || st.NumFields() != 2 {
		return 0, 0, false
	}
	wantBytes := archsimdTagBytes(st.Field(0).Type())
	if wantBytes == 0 {
		return 0, 0, false
	}
	arr, ok := gotypes.Unalias(st.Field(1).Type()).(*gotypes.Array)
	if !ok || arr.Len() <= 0 {
		return 0, 0, false
	}
	basic, ok := gotypes.Unalias(arr.Elem()).Underlying().(*gotypes.Basic)
	if !ok {
		return 0, 0, false
	}
	var elemBytes int64
	switch basic.Kind() {
	case gotypes.Int8, gotypes.Uint8:
		elemBytes = 1
	case gotypes.Int16, gotypes.Uint16:
		elemBytes = 2
	case gotypes.Int32, gotypes.Uint32, gotypes.Float32:
		elemBytes = 4
	case gotypes.Int64, gotypes.Uint64, gotypes.Float64:
		elemBytes = 8
	default:
		return 0, 0, false
	}
	if arr.Len()*elemBytes != wantBytes {
		return 0, 0, false
	}
	return basicKindFromGo(basic.Kind()), arr.Len(), true
}

func archsimdTagBytes(t gotypes.Type) int64 {
	n, ok := gotypes.Unalias(t).(*gotypes.Named)
	if !ok || n.Obj() == nil || n.Obj().Pkg() == nil || n.Obj().Pkg().Path() != "simd/archsimd" {
		return 0
	}
	var bytes int64
	switch n.Obj().Name() {
	case "v128":
		bytes = 16
	case "v256":
		bytes = 32
	case "v512":
		bytes = 64
	default:
		return 0
	}
	st, ok := n.Underlying().(*gotypes.Struct)
	if !ok || st.NumFields() != 1 {
		return 0
	}
	arr, ok := st.Field(0).Type().(*gotypes.Array)
	if !ok || arr.Len() != 0 {
		return 0
	}
	return bytes
}

// isArchSIMDFeatureQuery reports whether sym must remain non-inlined through
// GoIR optimization so downstream lowering observes the canonical archsimd call:
//   - simd/archsimd.X86Features.* and ARM64Features.* runtime CPU queries (FMV)
//   - simd/archsimd.Load*Part partial slice loads (guard-page-safe masked load)
func isArchSIMDFeatureQuery(sym string) bool {
	if strings.HasPrefix(sym, "(simd/archsimd.X86Features).") ||
		strings.HasPrefix(sym, "(simd/archsimd.ARM64Features).") {
		return true
	}
	if rest, ok := strings.CutPrefix(sym, "simd/archsimd.Load"); ok && strings.HasSuffix(rest, "Part") {
		return true
	}
	return false
}
