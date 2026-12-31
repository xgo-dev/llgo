//go:build baremetal && !nogc && go1.27 && !go1.28

package big

import "sync"

//llgo:skip cacheBase10 divisors

// Upstream keeps the base-10 divisor cache as a static [64]divisor (1,280
// bytes of .bss) that the first recursive decimal conversion fills. A
// bare-metal image without PSRAM pays that 1.3 KiB permanently even if it
// only uses math/big for its binary paths (crypto, x509 key sizes), and on
// the ESP32-C3 every KiB of .bss is a KiB the GC heap window does not get.
//
// Keep the cache on the GC heap instead: it is allocated on the first
// decimal conversion that needs it, and the lock serialises the allocation
// the same way it serialised the table fill.
var cacheBase10 struct {
	sync.Mutex
	table *[cacheBase10Len]divisor
}

const cacheBase10Len = 64

// divisors is upstream's table builder reading the lazily allocated cache.
func divisors(stk *stack, m int, b Word, ndigits int, bb Word) []divisor {
	// only compute table when recursive conversion is enabled and x is large
	if leafSize == 0 || m <= leafSize {
		return nil
	}

	// determine k where (bb**leafSize)**(2**k) >= sqrt(x)
	k := 1
	for words := leafSize; words < m>>1 && k < cacheBase10Len; words <<= 1 {
		k++
	}

	// reuse and extend existing table of divisors or create new table as appropriate
	var table []divisor // for b == 10, table overlaps with cacheBase10.table
	if b == 10 {
		cacheBase10.Lock()
		if cacheBase10.table == nil {
			cacheBase10.table = new([cacheBase10Len]divisor)
		}
		table = cacheBase10.table[0:k] // reuse old table for this conversion
	} else {
		table = make([]divisor, k) // create new table for this conversion
	}

	// extend table
	if table[k-1].ndigits == 0 {
		// add new entries as needed
		var larger nat
		for i := 0; i < k; i++ {
			if table[i].ndigits == 0 {
				if i == 0 {
					table[0].bbb = nat(nil).expWW(stk, bb, Word(leafSize))
					table[0].ndigits = ndigits * leafSize
				} else {
					table[i].bbb = nat(nil).sqr(stk, table[i-1].bbb)
					table[i].ndigits = 2 * table[i-1].ndigits
				}

				// optimization: exploit aggregated extra bits in macro blocks
				larger = nat(nil).set(table[i].bbb)
				for mulAddVWW(larger, larger, b, 0) == 0 {
					table[i].bbb = table[i].bbb.set(larger)
					table[i].ndigits++
				}

				table[i].nbits = table[i].bbb.bitLen()
			}
		}
	}

	if b == 10 {
		cacheBase10.Unlock()
	}

	return table
}
