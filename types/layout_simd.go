package types

import gotypes "go/types"

// archsimdVectorAlign recognizes official Go 1.26+ simd/archsimd fixed-width
// vector and mask types (and defined types wrapping them, such as
// simd/internal/bridge.Int32x4) and returns their native vector alignment in
// bytes (16, 32, or 64). Returns 0 for all other types.
func archsimdVectorAlign(t gotypes.Type) int64 {
	named, ok := gotypes.Unalias(t).(*gotypes.Named)
	if !ok || named == nil {
		return 0
	}
	st, ok := named.Underlying().(*gotypes.Struct)
	if !ok || st.NumFields() != 2 {
		return 0
	}
	wantBytes := archsimdTagBytes(st.Field(0).Type())
	if wantBytes == 0 {
		return 0
	}
	arr, ok := gotypes.Unalias(st.Field(1).Type()).(*gotypes.Array)
	if !ok || arr.Len() <= 0 {
		return 0
	}
	basic, ok := gotypes.Unalias(arr.Elem()).Underlying().(*gotypes.Basic)
	if !ok {
		return 0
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
		return 0
	}
	if arr.Len()*elemBytes != wantBytes {
		return 0
	}
	return wantBytes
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

// isRuntimeGCZeroSentinel recognizes runtime.gcZeroSentinel so runtime.gcZeroBase
// receives 64-byte static alignment for zero-sized SIMD allocations (e.g. new([0]Float32x4)).
func isRuntimeGCZeroSentinel(t gotypes.Type) bool {
	named, ok := gotypes.Unalias(t).(*gotypes.Named)
	if !ok || named == nil {
		return false
	}
	obj := named.Obj()
	return obj != nil && obj.Name() == "gcZeroSentinel" && obj.Pkg() != nil && obj.Pkg().Path() == "runtime"
}
