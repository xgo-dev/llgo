package reduce

import "slices"

// DDMin runs Zeller and Hildebrandt's deterministic delta debugging algorithm
// on items, returning a 1-minimal subset of length >= minKeep for which
// test(candidate) returns true.
//
// Callers must verify test(items) == true before calling DDMin. If test returns
// a non-nil error (such as a step budget limit or context cancellation), DDMin
// stops immediately and returns the smallest verified subset found so far along
// with that error.
func DDMin[T any](items []T, minKeep int, test func([]T) (bool, error)) ([]T, error) {
	if minKeep < 0 {
		minKeep = 0
	}
	cur := slices.Clone(items)
	if len(cur) <= minKeep {
		return cur, nil
	}

	// Fast path when empty set is permitted: try dropping everything in 1 step.
	if minKeep == 0 {
		ok, err := test([]T{})
		if err != nil {
			return cur, err
		}
		if ok {
			return nil, nil
		}
	}

	n := 2
	for len(cur) > minKeep {
		if n > len(cur) {
			n = len(cur)
		}
		if n < 2 {
			break
		}

		reduced := false
		// Phase 1: try each chunk alone (O(log N) binary narrowing).
		for i := range n {
			start, end := chunkBounds(len(cur), n, i)
			chunkLen := end - start
			if chunkLen < minKeep || chunkLen >= len(cur) {
				continue
			}
			cand := slices.Clone(cur[start:end])
			ok, err := test(cand)
			if err != nil {
				return cur, err
			}
			if ok {
				cur = cand
				n = 2
				reduced = true
				break
			}
		}
		if reduced {
			continue
		}

		// Phase 2: try complements (removing one chunk at a time).
		// When n == 2, complements are identical to the chunks already tested
		// in Phase 1, so skip them to avoid duplicate oracle evaluations.
		if n > 2 {
			for i := range n {
				start, end := chunkBounds(len(cur), n, i)
				compLen := len(cur) - (end - start)
				if compLen < minKeep || compLen >= len(cur) {
					continue
				}
				cand := make([]T, 0, compLen)
				cand = append(cand, cur[:start]...)
				cand = append(cand, cur[end:]...)
				ok, err := test(cand)
				if err != nil {
					return cur, err
				}
				if ok {
					cur = cand
					n = max(n-1, 2)
					reduced = true
					break
				}
			}
			if reduced {
				continue
			}
		}

		if n >= len(cur) {
			break
		}
		n = min(2*n, len(cur))
	}
	return cur, nil
}

// chunkBounds returns the [start, end) slice bounds for chunk i of n chunks
// partitioning total elements as evenly as possible.
func chunkBounds(total, n, i int) (int, int) {
	base := total / n
	rem := total % n
	start := i*base + min(i, rem)
	size := base
	if i < rem {
		size++
	}
	return start, start + size
}
