package dag

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/internal/goir"
)

const (
	// defaultGoIRResidentBudget caps estimated non-runtime frontend
	// *goir.Package bytes retained in memory between GoIR construction and
	// optimization. Because estimateGoIRBytes excludes slice/debug overhead
	// (~3x actual Go heap) and package runtime is kept resident separately,
	// 16 MiB estimated keeps small and medium builds (including stdlib
	// testing/fmt/net suites) 100% in memory with zero spill overhead while
	// large multi-hundred-package builds spill excess frozen packages to disk.
	defaultGoIRResidentBudget int64 = 16 << 20
	lowMemGoIRResidentBudget  int64 = 12 << 20
	minGoIRResidentBudget     int64 = 8 << 20
	defaultMinSpillPkgBytes   int64 = 64 << 10
)

type goirSpillCtxKey struct{}

func withGoIRSpillStore(ctx context.Context, s *goirSpillStore) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, goirSpillCtxKey{}, s)
}

func goirSpillStoreFrom(ctx context.Context) *goirSpillStore {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(goirSpillCtxKey{}).(*goirSpillStore)
	return s
}

func goirSpillBudget(workBytes int64) int64 {
	return goirSpillBudgetForLimit(workBytes, effectiveNativeCodegenMemLimit())
}

func goirSpillBudgetForLimit(workBytes, memLimit int64) int64 {
	budget := defaultGoIRResidentBudget
	if workBytes > 0 && workBytes/4 < budget {
		budget = max(workBytes/4, minGoIRResidentBudget)
	}
	if memLimit > 0 && memLimit <= giantShardLowMemLimit {
		budget = min(budget, lowMemGoIRResidentBudget)
	}
	return budget
}

// withSessionGoIRSpill attaches a disk-backed build-scoped GoIR spill store
// rooted under diskCache.Dir()/spill (never RAM-backed /tmp tmpfs) unless the
// Go race detector is active or an outer session already attached one.
func (d *Driver) withSessionGoIRSpill(ctx context.Context, diskCache *DiskCache) (context.Context, func()) {
	if goirSpillRaceEnabled || diskCache == nil || goirSpillStoreFrom(ctx) != nil {
		return ctx, func() {}
	}
	baseDir := ""
	if cacheDir := diskCache.Dir(); cacheDir != "" {
		baseDir = filepath.Join(cacheDir, "spill")
	}
	spill := newGoIRSpillStore(baseDir, goirSpillBudget(d.memory.WorkBytes))
	return withGoIRSpillStore(ctx, spill), spill.Close
}

// goirSpillStore bounds in-memory frontend *goir.Package residency for one
// build session by spilling excess frozen packages to a lazily created
// directory under baseDir. Close clears all spill references and removes the
// directory completely.
type goirSpillStore struct {
	baseDir   string
	budget    int64
	minPkg    int64
	resident  atomic.Int64
	spilled   atomic.Int64
	encodeSem chan struct{}

	dirOnce sync.Once
	dir     string
	dirErr  error

	mu      sync.Mutex
	closed  bool
	seq     uint64
	entries []*l2Entry
}

func newGoIRSpillStore(baseDir string, budget int64) *goirSpillStore {
	if budget <= 0 {
		budget = defaultGoIRResidentBudget
	}
	minPkg := defaultMinSpillPkgBytes
	if budget < minPkg {
		minPkg = 0
	}
	encCap := min(max(runtime.GOMAXPROCS(0)/2, 2), 4)
	return &goirSpillStore{
		baseDir:   baseDir,
		budget:    budget,
		minPkg:    minPkg,
		encodeSem: make(chan struct{}, encCap),
	}
}

func (s *goirSpillStore) didSpill() bool {
	return s != nil && s.spilled.Load() > 0
}

func (s *goirSpillStore) ensureDir() (string, error) {
	s.dirOnce.Do(func() {
		if s.baseDir != "" {
			if err := os.MkdirAll(s.baseDir, 0o700); err != nil {
				s.dirErr = err
				return
			}
		}
		s.dir, s.dirErr = os.MkdirTemp(s.baseDir, "llgo-goir-spill-*")
	})
	return s.dir, s.dirErr
}

// maybeSpill spills pkg to a build-scoped file and clears l2.pkg when keeping
// pkg resident would exceed s.budget. Returns true iff l2.pkg was spilled and
// released. Small builds below budget never create the spill directory.
func (s *goirSpillStore) maybeSpill(l2 *l2Entry, pkg *goir.Package, estBytes int64) bool {
	if s == nil || l2 == nil || pkg == nil || estBytes <= 0 {
		return false
	}
	if !l2.hasExportBackup() {
		return false
	}
	if s.minPkg > 0 && estBytes < s.minPkg {
		return false
	}
	if s.resident.Add(estBytes) <= s.budget {
		return false
	}
	s.encodeSem <- struct{}{}
	raw, err := goir.EncodePackage(pkg)
	<-s.encodeSem
	if err != nil || len(raw) == 0 {
		return false
	}
	dir, err := s.ensureDir()
	if err != nil {
		return false
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	s.seq++
	path := filepath.Join(dir, strconv.FormatUint(s.seq, 10)+".goir")
	s.mu.Unlock()

	if err := os.WriteFile(path, raw, 0o600); err != nil {
		_ = os.Remove(path)
		return false
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = os.Remove(path)
		return false
	}
	s.entries = append(s.entries, l2)
	s.mu.Unlock()

	l2.pkgMu.Lock()
	l2.pkgSpillPath = path
	l2.pkg = nil
	l2.pkgMu.Unlock()

	s.resident.Add(-estBytes)
	s.spilled.Add(1)
	return true
}

func (s *goirSpillStore) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	entries := s.entries
	s.entries = nil
	s.mu.Unlock()

	for _, l2 := range entries {
		l2.clearSpillPath()
	}
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

func decodeSpilledGoIR(path string) (*goir.Package, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pkg, err := goir.DecodePackage(raw)
	if err != nil {
		return nil, fmt.Errorf("decode spilled goir %s: %w", path, err)
	}
	return pkg, nil
}
