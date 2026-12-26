// Package dag owns build action scheduling and artifact cache keys.
package dag

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
)

// Default session limits in bytes. WorkBytes bounds concurrent in-flight action
// weight across all stages; L1 exports and L2 IR share PackageCacheBytes;
// decoded plan entries have a separate PlanCacheBytes FIFO. Oversized entries
// bypass storage.
const (
	DefaultWorkBytes         = 256 << 20
	DefaultPackageCacheBytes = 256 << 20
	DefaultPlanCacheBytes    = 64 << 20
)

// ObjectKey identifies an L3 artifact. config covers target, toolchain, flags,
// package-local `-ldflags -X` string overrides (via StringOverridesConfig),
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

// StringOverridesConfig folds package-local `-ldflags -X` string overrides into
// that package's L3 codegen configuration salt. When overrides is empty, it
// returns config unchanged so unaffected packages keep their shared L3 ObjectKey
// while L2 Canonical goir stays 100% `-X`-free and shared across all entries.
func StringOverridesConfig(config [32]byte, overrides map[string]string) [32]byte {
	if len(overrides) == 0 {
		return config
	}
	h := sha256.New()
	h.Write([]byte("llgo-str-overrides-v1\x00"))
	h.Write(config[:])
	writeStr := func(s string) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	var nbuf [8]byte
	binary.LittleEndian.PutUint64(nbuf[:], uint64(len(overrides)))
	h.Write(nbuf[:])
	for _, sym := range slices.Sorted(maps.Keys(overrides)) {
		writeStr(sym)
		writeStr(overrides[sym])
	}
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

type flightCall struct {
	done    chan struct{}
	waiters int
	val     []byte
	err     error
}

// ObjectFlight deduplicates concurrent in-flight L3 object compilations sharing
// an identical ObjectKey (mirroring llgo2's DoObj singleflight for `llgo test ./...`
// cold starts), while allowing distinct ObjectKeys to compile in parallel.
// Waiters receive an isolated copy of the compiled bytes; errors or panics clear
// the in-flight entry so subsequent callers may retry cleanly.
// Phase 0 L3 disk-cache wiring should share immutable artifact references
// (cached file path + content digest, matching llgo2's DoObj) instead of cloning
// full object byte buffers per waiter to avoid O(waiters * objSize) allocation
// fan-out under concurrent cold builds.
type ObjectFlight struct {
	mu       sync.Mutex
	inFlight map[[32]byte]*flightCall
}

// Waiters reports how many concurrent followers are currently waiting on an
// in-flight compilation for key (0 if none is active).
func (f *ObjectFlight) Waiters(key [32]byte) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.inFlight[key]; ok {
		return c.waiters
	}
	return 0
}

var errInFlightAborted = errors.New("dag: in-flight compile aborted (panic or runtime.Goexit)")

// Do executes compile at most once across concurrent callers sharing key.
// If the leader call panics (including panic(nil) under GODEBUG=panicnil=1) or
// exits abnormally via runtime.Goexit, waiting callers observe a non-nil error
// rather than (nil, nil), the in-flight entry is removed so subsequent callers
// may retry cleanly, and Go propagates the leader's panic or Goexit untouched.
func (f *ObjectFlight) Do(key [32]byte, compile func() ([]byte, error)) ([]byte, error) {
	f.mu.Lock()
	if f.inFlight == nil {
		f.inFlight = make(map[[32]byte]*flightCall)
	}
	if c, ok := f.inFlight[key]; ok {
		c.waiters++
		f.mu.Unlock()
		<-c.done
		return slices.Clone(c.val), c.err
	}
	c := &flightCall{done: make(chan struct{})}
	f.inFlight[key] = c
	f.mu.Unlock()

	completed := false
	defer func() {
		if !completed {
			c.val = nil
			c.err = errInFlightAborted
		}
		f.mu.Lock()
		delete(f.inFlight, key)
		f.mu.Unlock()
		close(c.done)
	}()

	c.val, c.err = compile()
	completed = true
	return slices.Clone(c.val), c.err
}

// ArtifactRef is an immutable handle to a verified, content-addressed on-disk
// artifact (matching cmd/go's cache.GetFile and llgo2's DoObj). Sharing
// ArtifactRef across concurrent waiters avoids O(waiters * objSize) buffer
// cloning under cold builds.
type ArtifactRef struct {
	Path       string
	Digest     [32]byte
	Size       int64
	PCLNPath   string   // Optional companion cached PCLN unit path (external mode)
	PCLNDigest [32]byte // Digest of companion PCLN unit
}

type artifactFlightCall struct {
	done    chan struct{}
	waiters int
	ref     ArtifactRef
	err     error
}

// ArtifactFlight deduplicates concurrent in-flight builds sharing an identical
// key and returns immutable ArtifactRef handles with zero byte-slice copying.
// Leader panics (including panic(nil) under GODEBUG=panicnil=1) or runtime.Goexit
// wake waiters with an error and clear the slot so subsequent callers may retry.
type ArtifactFlight struct {
	mu       sync.Mutex
	inFlight map[[32]byte]*artifactFlightCall
}

// Waiters reports how many concurrent followers are waiting on key.
func (f *ArtifactFlight) Waiters(key [32]byte) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.inFlight[key]; ok {
		return c.waiters
	}
	return 0
}

// Do executes build at most once across concurrent callers sharing key.
func (f *ArtifactFlight) Do(key [32]byte, build func() (ArtifactRef, error)) (ArtifactRef, error) {
	f.mu.Lock()
	if f.inFlight == nil {
		f.inFlight = make(map[[32]byte]*artifactFlightCall)
	}
	if c, ok := f.inFlight[key]; ok {
		c.waiters++
		f.mu.Unlock()
		<-c.done
		return c.ref, c.err
	}
	c := &artifactFlightCall{done: make(chan struct{})}
	f.inFlight[key] = c
	f.mu.Unlock()

	completed := false
	defer func() {
		if !completed {
			c.ref = ArtifactRef{}
			c.err = errInFlightAborted
		}
		f.mu.Lock()
		delete(f.inFlight, key)
		f.mu.Unlock()
		close(c.done)
	}()

	c.ref, c.err = build()
	completed = true
	return c.ref, c.err
}

// MemoryBudget separates in-flight work from resident session caches. The
// scheduler admits actions while the sum of their weights fits WorkBytes.
// Estimates include function instructions, roots, live sets and backend work.
//
// In DriverConfig.Memory, zero values select defaults (DefaultWorkBytes,
// DefaultPackageCacheBytes, DefaultPlanCacheBytes), while negative values for
// PackageCacheBytes or PlanCacheBytes disable the corresponding in-memory cache.
type MemoryBudget struct {
	WorkBytes         int64 // Positive capacity shared by all stages (<= 0 uses DefaultWorkBytes in NewDriver)
	PackageCacheBytes int64 // 0 uses DefaultPackageCacheBytes in NewDriver; < 0 disables in-memory L1/L2 cache
	PlanCacheBytes    int64 // 0 uses DefaultPlanCacheBytes in NewDriver; < 0 disables in-memory plan cache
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
