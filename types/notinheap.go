package types

import gotypes "go/types"

// NotInHeapChecker memoizes recursive not-in-heap type checks in O(V+E) over
// arbitrary type DAGs, preventing exponential traversal on nested alias/struct
// graphs.
type NotInHeapChecker struct {
	memo   map[gotypes.Type]bool
	Visits int
}

// IsNotInHeap reports whether t is or contains a compiler-recognized
// not-in-heap marker type:
//   - internal/runtime/sys.nih / internal/runtime/sys.NotInHeap
//     (and legacy runtime/internal/sys equivalents)
//   - runtime/cgo.Incomplete
//   - runtime.rtNotInHeap (zero-dependency freestanding runtime companion)
//
// Propagation follows Go's rules: recursively through Named, Alias, Array, and
// Struct, never through Pointer, Slice, Map, Chan, Signature, or Interface.
func (c *NotInHeapChecker) IsNotInHeap(t gotypes.Type) bool {
	c.Visits++
	if t == nil {
		return false
	}
	t = gotypes.Unalias(t)
	if res, ok := c.memo[t]; ok {
		return res
	}
	if c.memo == nil {
		c.memo = make(map[gotypes.Type]bool)
	}
	// Mark false while active to break cycles on malformed recursive types.
	c.memo[t] = false

	var res bool
	switch u := t.(type) {
	case *gotypes.Named:
		if obj := u.Obj(); obj != nil && obj.Pkg() != nil {
			pkgPath := obj.Pkg().Path()
			if isNotInHeapMarker(pkgPath, obj.Name()) {
				res = true
				break
			}
		}
		res = c.IsNotInHeap(u.Underlying())
	case *gotypes.Array:
		res = c.IsNotInHeap(u.Elem())
	case *gotypes.Struct:
		for i := range u.NumFields() {
			if c.IsNotInHeap(u.Field(i).Type()) {
				res = true
				break
			}
		}
	}
	c.memo[t] = res
	return res
}

// IsNotInHeap reports whether t is a not-in-heap type (convenience wrapper
// around a fresh NotInHeapChecker).
func IsNotInHeap(t gotypes.Type) bool {
	var c NotInHeapChecker
	return c.IsNotInHeap(t)
}

func isNotInHeapMarker(pkgPath, name string) bool {
	switch pkgPath {
	case "internal/runtime/sys", "runtime/internal/sys":
		return name == "nih" || name == "NotInHeap"
	case "runtime/cgo":
		return name == "Incomplete"
	case "runtime":
		return name == "rtNotInHeap"
	default:
		return false
	}
}
