//go:build baremetal

package runtime

import (
	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/runtime/math"
)

func fastrand() uint32 {
	if EmbeddedStartupProof {
		RequireEmbeddedStartup()
	}
	return uint32(c.Rand())
}

// Bare-metal targets retain their libc source and avoid scheduler or atomic
// dependencies when initializing the runtime.
func fastrandG(_ *g) uint32 {
	return fastrand()
}

func fastrand64() uint64 {
	n := uint64(fastrand()) + 0xa0761d6478bd642f
	hi, lo := math.Mul64(n, n^0xe7037ed1a0b428db)
	return hi ^ lo
}
