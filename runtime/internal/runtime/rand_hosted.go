//go:build !baremetal

// Copyright 2014 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license.
// See LICENSES/Go-BSD-3-Clause.txt at this module root for license terms.

package runtime

import (
	"github.com/xgo-dev/llgo/runtime/internal/runtime/math"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

const fastrandIncrement = uint64(0xa0761d6478bd642f)

var (
	randProcessSeed   = newRandProcessSeed()
	fallbackRandState uint64
)

func mixFastrand(state uint64) uint64 {
	hi, lo := math.Mul64(state, state^0xe7037ed1a0b428db)
	return hi ^ lo
}

// fastrand64G returns lock-free per-M pseudo-random data using wyrand,
// matching Go's runtime.rand ownership model without touching C.rand's shared
// or thread-unseeded global state.
func fastrand64G(gp *g) uint64 {
	if gp != nil && gp.m != nil {
		mp := gp.m
		state := mp.randomState
		if state == 0 {
			// M IDs are unique within a process. Hash each ID into the
			// seed so adjacent IDs cannot create shifted copies of a stream.
			state = mixFastrand(randProcessSeed ^ uint64(mp.id))
			if state == 0 {
				state = fastrandIncrement
			}
		}
		state += fastrandIncrement
		mp.randomState = state
		return mixFastrand(state)
	}
	// The scheduler system stack can run with no current G or M.
	seq := atomic.Add(&fallbackRandState, uint64(1)) + 1
	return mixFastrand(randProcessSeed ^ (seq * fastrandIncrement))
}

func fastrandG(gp *g) uint32 {
	return uint32(fastrand64G(gp))
}

func fastrand() uint32 {
	return fastrandG(getg())
}

func fastrand64() uint64 {
	return fastrand64G(getg())
}
