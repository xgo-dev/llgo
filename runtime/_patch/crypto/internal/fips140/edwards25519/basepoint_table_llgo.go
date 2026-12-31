//go:build baremetal && !nogc && go1.27 && !go1.28

/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package edwards25519

import "sync"

//llgo:skip basepointTable basepointTablePrecomp basepointNafTable basepointNafTablePrecomp

// Upstream keeps the two Ed25519 basepoint tables as static .bss arrays:
// basepointTablePrecomp is a [32]affineLookupTable (30,736 bytes) and
// basepointNafTablePrecomp a nafLookupTable8 (7,696 bytes). On a bare-metal
// target without PSRAM those 38 KiB are permanently reserved out of the
// application's SRAM band for an Ed25519 precomputation that a program only
// reaches when it actually does Ed25519 scalar multiplication (crypto/tls
// imports the package but an HTTP-only image never calls it).
//
// Allocate the tables lazily on the GC heap instead: the first scalar
// multiplication pays the same fill cost as upstream's initOnce.Do, and an
// image that never touches Ed25519 keeps the 38 KiB as heap.
//
// The table types and the fill order are identical to upstream, so
// ScalarBaseMult and VarTimeDoubleScalarBaseMult produce the same points.
// The !nogc gate keeps the static upstream tables on no-GC targets, whose
// allocation/scheduler contract is different and where the SRAM trade-off
// has not been validated.

var basepointTablePrecomp struct {
	initOnce sync.Once
	table    *[32]affineLookupTable
}

func basepointTable() *[32]affineLookupTable {
	basepointTablePrecomp.initOnce.Do(func() {
		table := new([32]affineLookupTable)
		p := NewGeneratorPoint()
		for i := 0; i < 32; i++ {
			table[i].FromP3(p)
			for j := 0; j < 8; j++ {
				p.Add(p, p)
			}
		}
		basepointTablePrecomp.table = table
	})
	table := basepointTablePrecomp.table
	if table == nil {
		// sync.Once considers a panicking init function complete; report a
		// clear failure instead of dereferencing a nil table on retry.
		panic("edwards25519: basepoint table initialization failed")
	}
	return table
}

var basepointNafTablePrecomp struct {
	initOnce sync.Once
	table    *nafLookupTable8
}

func basepointNafTable() *nafLookupTable8 {
	basepointNafTablePrecomp.initOnce.Do(func() {
		table := new(nafLookupTable8)
		table.FromP3(NewGeneratorPoint())
		basepointNafTablePrecomp.table = table
	})
	table := basepointNafTablePrecomp.table
	if table == nil {
		panic("edwards25519: basepoint NAF table initialization failed")
	}
	return table
}
