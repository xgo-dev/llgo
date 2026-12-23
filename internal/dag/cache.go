// Package dag owns build action scheduling and artifact cache keys.
package dag

import (
	"crypto/sha256"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
)

// Default session limits in bytes. L1 exports and L2 IR share one FIFO;
// decoded plan entries have a separate FIFO. Oversized entries bypass storage.
const (
	DefaultPackageCacheBytes = 256 << 20
	DefaultPlanCacheBytes    = 64 << 20
)

// ObjectKey identifies an L3 artifact. config covers target, toolchain, flags,
// and output kind. The CGU digest covers local code and data; slice covers
// the closed-world assumptions used to compile this package.
func ObjectKey(b backend.Backend, cgu, slice, config [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("llgo-object-v1\x00"))
	h.Write(cgu[:])
	h.Write(slice[:])
	h.Write(config[:])
	fp := b.Fingerprint()
	h.Write(fp[:])
	h.Write([]byte(b.ID()))
	return [32]byte(h.Sum(nil))
}

// StartupConfig adds the runtime services selected by IPA to the codegen
// configuration of the CGU that emits entry startup.
func StartupConfig(config [32]byte, flags goir.RuntimeInitFlags) [32]byte {
	return sha256.Sum256(append(config[:], byte(flags)))
}

// LinkKey includes every selected object, archive, script and external input
// by content in linker order. config identifies the linker, flags, input
// names, grouping and target. A hit requires the recorded output to exist and
// match its digest (or a verified artifact to be restored).
func LinkKey(config [32]byte, inputs [][32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("llgo-link-v1\x00"))
	h.Write(config[:])
	for _, in := range inputs {
		h.Write(in[:])
	}
	return [32]byte(h.Sum(nil))
}

// MemoryBudget separates in-flight work from resident session caches. The
// scheduler admits actions while the sum of their weights fits WorkBytes.
// Estimates include function instructions, roots, live sets and backend work.
type MemoryBudget struct {
	WorkBytes         int64 // Positive capacity shared by all stages
	PackageCacheBytes int64 // Zero disables the cache
	PlanCacheBytes    int64 // Zero disables the cache
}

// Weight reserves the full work budget for an oversized or unestimated action,
// allowing it to run alone rather than waiting forever.
func (b MemoryBudget) Weight(estimatedBytes int64) int64 {
	if b.WorkBytes <= 0 {
		panic("dag: nonpositive work budget")
	}
	if estimatedBytes <= 0 {
		return b.WorkBytes
	}
	return min(estimatedBytes, b.WorkBytes)
}
