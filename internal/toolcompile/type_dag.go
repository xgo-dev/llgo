package toolcompile

import (
	gotypes "go/types"
	"slices"
)

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

func hashMixU64(h, v uint64) uint64 {
	h ^= v
	return h * fnvPrime64
}

func hashMixString(h uint64, s string) uint64 {
	h = hashMixU64(h, uint64(len(s)))
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

func hashTypeArgsDAG(args []gotypes.Type) uint64 {
	memo := make(map[gotypes.Type]uint64)
	h := hashMixU64(fnvOffset64, uint64(len(args)))
	for _, arg := range args {
		h = hashMixU64(h, hashTypeDAG(arg, memo))
	}
	return h
}

// typeArgsMaxDepth returns the maximum composite type nesting depth across
// args in O(V+E) time, used to detect strictly growing polymorphic recursion
// without falsely throttling finite same-depth type-parameter permutations.
func typeArgsMaxDepth(args []gotypes.Type) int {
	memo := make(map[gotypes.Type]int)
	visiting := make(map[gotypes.Type]bool)
	best := 0
	for _, arg := range args {
		if d := typeMaxDepthDAG(arg, visiting, memo); d > best {
			best = d
		}
	}
	return best
}

func typeMaxDepthDAG(t gotypes.Type, visiting map[gotypes.Type]bool, memo map[gotypes.Type]int) int {
	if t == nil {
		return 0
	}
	u := gotypes.Unalias(t)
	if d, ok := memo[u]; ok {
		return d
	}
	if visiting[u] {
		return 0
	}
	visiting[u] = true
	defer delete(visiting, u)

	d := 0
	switch x := u.(type) {
	case *gotypes.Basic, *gotypes.TypeParam:
		d = 0
	case *gotypes.Named:
		if ta := x.TypeArgs(); ta != nil && ta.Len() > 0 {
			mx := 0
			for i := range ta.Len() {
				if cd := typeMaxDepthDAG(ta.At(i), visiting, memo); cd > mx {
					mx = cd
				}
			}
			d = 1 + mx
		} else if isLocalNamedType(x) {
			d = 1 + typeMaxDepthDAG(x.Underlying(), visiting, memo)
		}
	case *gotypes.Pointer:
		d = 1 + typeMaxDepthDAG(x.Elem(), visiting, memo)
	case *gotypes.Slice:
		d = 1 + typeMaxDepthDAG(x.Elem(), visiting, memo)
	case *gotypes.Array:
		d = 1 + typeMaxDepthDAG(x.Elem(), visiting, memo)
	case *gotypes.Chan:
		d = 1 + typeMaxDepthDAG(x.Elem(), visiting, memo)
	case *gotypes.Map:
		dk := typeMaxDepthDAG(x.Key(), visiting, memo)
		dv := typeMaxDepthDAG(x.Elem(), visiting, memo)
		d = 1 + max(dk, dv)
	case *gotypes.Struct:
		mx := 0
		for i := range x.NumFields() {
			if cd := typeMaxDepthDAG(x.Field(i).Type(), visiting, memo); cd > mx {
				mx = cd
			}
		}
		d = 1 + mx
	case *gotypes.Tuple:
		mx := 0
		for i := range x.Len() {
			if cd := typeMaxDepthDAG(x.At(i).Type(), visiting, memo); cd > mx {
				mx = cd
			}
		}
		d = 1 + mx
	case *gotypes.Signature:
		dp := typeMaxDepthDAG(x.Params(), visiting, memo)
		dr := typeMaxDepthDAG(x.Results(), visiting, memo)
		d = 1 + max(dp, dr)
	case *gotypes.Interface:
		x.Complete()
		mx := 0
		for i := range x.NumMethods() {
			if cd := typeMaxDepthDAG(x.Method(i).Type(), visiting, memo); cd > mx {
				mx = cd
			}
		}
		d = 1 + mx
	case *gotypes.Union:
		mx := 0
		for i := range x.Len() {
			if cd := typeMaxDepthDAG(x.Term(i).Type(), visiting, memo); cd > mx {
				mx = cd
			}
		}
		d = 1 + mx
	}
	memo[u] = d
	return d
}

// hashTypeDAG computes a structural 64-bit hash over a go/types Type graph in
// O(V+E) time by memoizing every visited pointer-identical type node, avoiding
// exponential TypeString expansion on shared anonymous composite DAGs.
func hashTypeDAG(t gotypes.Type, memo map[gotypes.Type]uint64) uint64 {
	if t == nil {
		return 0
	}
	u := gotypes.Unalias(t)
	if h, ok := memo[u]; ok {
		return h
	}
	// Mark in-progress to break recursive type cycles deterministically.
	memo[u] = fnvOffset64 ^ 0x9e3779b97f4a7c15

	var h uint64 = fnvOffset64
	switch x := u.(type) {
	case *gotypes.Basic:
		h = hashMixU64(h, 1)
		h = hashMixU64(h, uint64(x.Kind()))
	case *gotypes.TypeParam:
		h = hashMixU64(h, 2)
		h = hashMixU64(h, uint64(x.Index()))
		if obj := x.Obj(); obj != nil {
			h = hashMixString(h, obj.Name())
		}
	case *gotypes.Named:
		h = hashMixU64(h, 3)
		if obj := x.Origin().Obj(); obj != nil {
			if obj.Pkg() != nil {
				h = hashMixString(h, obj.Pkg().Path())
			}
			h = hashMixString(h, obj.Name())
			h = hashMixU64(h, uint64(obj.Pos()))
		}
		if ta := x.TypeArgs(); ta != nil {
			h = hashMixU64(h, uint64(ta.Len()))
			for i := range ta.Len() {
				h = hashMixU64(h, hashTypeDAG(ta.At(i), memo))
			}
		} else if isLocalNamedType(x) {
			h = hashMixU64(h, hashTypeDAG(x.Underlying(), memo))
		}
	case *gotypes.Pointer:
		h = hashMixU64(h, 4)
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Slice:
		h = hashMixU64(h, 5)
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Array:
		h = hashMixU64(h, 6)
		h = hashMixU64(h, uint64(x.Len()))
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Chan:
		h = hashMixU64(h, 7)
		h = hashMixU64(h, uint64(x.Dir()))
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Map:
		h = hashMixU64(h, 8)
		h = hashMixU64(h, hashTypeDAG(x.Key(), memo))
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Struct:
		h = hashMixU64(h, 9)
		h = hashMixU64(h, uint64(x.NumFields()))
		for i := range x.NumFields() {
			f := x.Field(i)
			h = hashMixString(h, f.Name())
			if f.Embedded() {
				h = hashMixU64(h, 1)
			} else {
				h = hashMixU64(h, 0)
			}
			h = hashMixString(h, x.Tag(i))
			h = hashMixU64(h, hashTypeDAG(f.Type(), memo))
		}
	case *gotypes.Tuple:
		h = hashMixU64(h, 10)
		h = hashMixU64(h, uint64(x.Len()))
		for i := range x.Len() {
			h = hashMixU64(h, hashTypeDAG(x.At(i).Type(), memo))
		}
	case *gotypes.Signature:
		h = hashMixU64(h, 11)
		if x.Variadic() {
			h = hashMixU64(h, 1)
		}
		h = hashMixU64(h, hashTypeDAG(x.Params(), memo))
		h = hashMixU64(h, hashTypeDAG(x.Results(), memo))
	case *gotypes.Interface:
		// Hash the effective method set (not syntactic NumEmbeddeds/EmbeddedType)
		// so equivalent interfaces like `interface{ M() T }` and
		// `interface{ interface{ M() T } }` always hash identically.
		x.Complete()
		h = hashMixU64(h, 12)
		h = hashMixU64(h, uint64(x.NumMethods()))
		for i := range x.NumMethods() {
			m := x.Method(i)
			h = hashMixString(h, m.Name())
			if !m.Exported() && m.Pkg() != nil {
				h = hashMixString(h, m.Pkg().Path())
			}
			h = hashMixU64(h, hashTypeDAG(m.Type(), memo))
		}
		if x.IsComparable() {
			h = hashMixU64(h, 1)
		}
		if !x.IsMethodSet() {
			if terms, ok := collectConstraintUnderlyingTypes(x, nil, nil); ok {
				termHashes := make([]uint64, len(terms))
				for i, tm := range terms {
					termHashes[i] = hashTypeDAG(tm, memo)
				}
				slices.Sort(termHashes)
				h = hashMixU64(h, uint64(len(termHashes)))
				for _, th := range termHashes {
					h = hashMixU64(h, th)
				}
			}
		}
	case *gotypes.Union:
		h = hashMixU64(h, 13)
		h = hashMixU64(h, uint64(x.Len()))
		for i := range x.Len() {
			tm := x.Term(i)
			if tm.Tilde() {
				h = hashMixU64(h, 1)
			}
			h = hashMixU64(h, hashTypeDAG(tm.Type(), memo))
		}
	}
	memo[u] = h
	return h
}

func identicalTypeArgsDAG(a, b []gotypes.Type) bool {
	if len(a) != len(b) {
		return false
	}
	memo := make(map[[2]gotypes.Type]bool)
	for i := range a {
		if !identicalTypeDAG(a[i], b[i], memo) {
			return false
		}
	}
	return true
}

// identicalTypeDAG checks Go type identity over arbitrary DAG-shared composite
// types in O(V+E) time by memoizing identical pairs.
func identicalTypeDAG(a, b gotypes.Type, memo map[[2]gotypes.Type]bool) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ua := gotypes.Unalias(a)
	ub := gotypes.Unalias(b)
	if ua == ub {
		return true
	}
	pair := [2]gotypes.Type{ua, ub}
	if prev, ok := memo[pair]; ok {
		return prev
	}
	// Assume true while active to handle co-inductive cycles; overwrite on return.
	memo[pair] = true
	eq := false
	switch xa := ua.(type) {
	case *gotypes.Basic:
		if xb, ok := ub.(*gotypes.Basic); ok {
			eq = xa.Kind() == xb.Kind()
		}
	case *gotypes.TypeParam:
		eq = false
	case *gotypes.Named:
		if xb, ok := ub.(*gotypes.Named); ok {
			if xa.Origin().Obj() == xb.Origin().Obj() {
				ta, tb := xa.TypeArgs(), xb.TypeArgs()
				if (ta == nil || ta.Len() == 0) && (tb == nil || tb.Len() == 0) {
					eq = identicalTypeDAG(xa.Underlying(), xb.Underlying(), memo)
				} else if ta != nil && tb != nil && ta.Len() == tb.Len() {
					eq = true
					for i := range ta.Len() {
						if !identicalTypeDAG(ta.At(i), tb.At(i), memo) {
							eq = false
							break
						}
					}
				}
			}
		}
	case *gotypes.Pointer:
		if xb, ok := ub.(*gotypes.Pointer); ok {
			eq = identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Slice:
		if xb, ok := ub.(*gotypes.Slice); ok {
			eq = identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Array:
		if xb, ok := ub.(*gotypes.Array); ok {
			eq = xa.Len() == xb.Len() && identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Chan:
		if xb, ok := ub.(*gotypes.Chan); ok {
			eq = xa.Dir() == xb.Dir() && identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Map:
		if xb, ok := ub.(*gotypes.Map); ok {
			eq = identicalTypeDAG(xa.Key(), xb.Key(), memo) && identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Struct:
		if xb, ok := ub.(*gotypes.Struct); ok && xa.NumFields() == xb.NumFields() {
			eq = true
			for i := range xa.NumFields() {
				fa, fb := xa.Field(i), xb.Field(i)
				if fa.Name() != fb.Name() || fa.Embedded() != fb.Embedded() || xa.Tag(i) != xb.Tag(i) ||
					(!fa.Exported() && fa.Pkg() != fb.Pkg()) ||
					!identicalTypeDAG(fa.Type(), fb.Type(), memo) {
					eq = false
					break
				}
			}
		}
	case *gotypes.Tuple:
		if xb, ok := ub.(*gotypes.Tuple); ok && xa.Len() == xb.Len() {
			eq = true
			for i := range xa.Len() {
				if !identicalTypeDAG(xa.At(i).Type(), xb.At(i).Type(), memo) {
					eq = false
					break
				}
			}
		}
	case *gotypes.Signature:
		if xb, ok := ub.(*gotypes.Signature); ok && xa.Variadic() == xb.Variadic() {
			eq = identicalTypeDAG(xa.Params(), xb.Params(), memo) &&
				identicalTypeDAG(xa.Results(), xb.Results(), memo)
		}
	case *gotypes.Interface:
		if xb, ok := ub.(*gotypes.Interface); ok {
			xa.Complete()
			xb.Complete()
			if xa.IsMethodSet() && xb.IsMethodSet() {
				if xa.IsComparable() == xb.IsComparable() && xa.NumMethods() == xb.NumMethods() {
					eq = true
					for i := range xa.NumMethods() {
						ma, mb := xa.Method(i), xb.Method(i)
						if ma.Name() != mb.Name() ||
							(!ma.Exported() && ma.Pkg() != mb.Pkg()) ||
							!identicalTypeDAG(ma.Type(), mb.Type(), memo) {
							eq = false
							break
						}
					}
				}
			} else {
				eq = gotypes.Identical(ua, ub)
			}
		}
	default:
		eq = gotypes.Identical(ua, ub)
	}
	memo[pair] = eq
	return eq
}
