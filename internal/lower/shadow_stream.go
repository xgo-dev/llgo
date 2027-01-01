package lower

import (
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type shadowJob struct {
	fnIdx       int
	fn          goir.Func
	meta        *funcLowerMeta
	caps        gc.GCModeCaps
	restoreLPad bool
}

const (
	shadowWindowFuncs   = 8
	shadowWindowValues  = 32768
	shadowLargeFuncVals = 8192
)

// shadowStream runs per-function GC shadow-stack lowering and unwind/tail-call
// attribute tagging incrementally across a small bounded window so per-function
// lowering metadata and pre-shadow LIR bodies are released immediately rather
// than buffered across the entire package.
type shadowStream struct {
	pkg          *goir.Package
	cgu          *lir.CGU
	facts        *ipa.ProgramFacts
	tl           *typeLowerer
	mayRecover   map[string]bool
	opts         Options
	prePaths     map[goir.TypeID][][]int
	inlineCache  *ssa.Cache
	localCache   ssa.Cache
	workerCaches []ssa.Cache
	workers      int
	pending      []shadowJob
	pendingVals  int
}

func newShadowStream(
	pkg *goir.Package,
	cgu *lir.CGU,
	facts *ipa.ProgramFacts,
	tl *typeLowerer,
	mayRecover map[string]bool,
	opts Options,
	cache *ssa.Cache,
) *shadowStream {
	s := &shadowStream{
		pkg:        pkg,
		cgu:        cgu,
		facts:      facts,
		tl:         tl,
		mayRecover: mayRecover,
		opts:       opts,
		prePaths:   make(map[goir.TypeID][][]int),
		workers:    min(runtime.GOMAXPROCS(0), 4),
	}
	if cache != nil {
		s.inlineCache = cache
	} else {
		s.inlineCache = &s.localCache
	}
	if s.workers > 1 {
		s.pending = make([]shadowJob, 0, shadowWindowFuncs)
		s.workerCaches = make([]ssa.Cache, s.workers)
	}
	return s
}

func (s *shadowStream) runOne(job shadowJob, cache *ssa.Cache) error {
	markNoUnwindCalls(s.cgu.Funcs[job.fnIdx], s.facts)
	faultPath := job.meta.hasDefer && (job.meta.usedImplicitNilCheck ||
		funcHasDeferFaultPath(s.pkg, s.facts, s.opts, s.cgu.Funcs[job.fnIdx], nil, job.fn.Sym()))
	localFaultPath := job.meta.hasDefer && (s.facts == nil || s.facts.HasPanicOnFault() || job.meta.usedImplicitNilCheck)
	if err := applyShadowAndTLS(s.cgu, job.fnIdx, s.tl, job.meta, job.caps, job.restoreLPad, faultPath, cache, s.prePaths); err != nil {
		return err
	}
	applyDeferRecoverCallAttrs(s.pkg, s.cgu.Funcs[job.fnIdx], job.fn, job.meta, s.facts, s.mayRecover, faultPath, localFaultPath)
	applyFuncNoUnwindAttr(s.pkg, s.cgu.Funcs[job.fnIdx], job.fn, job.meta, s.facts, s.opts.Target)
	applyNoInlineTailCallAttr(s.pkg, s.cgu.Funcs[job.fnIdx], job.fn)
	return nil
}

func (s *shadowStream) populatePaths(meta *funcLowerMeta) {
	for _, goTID := range meta.rootType {
		if _, ok := s.prePaths[goTID]; !ok {
			s.prePaths[goTID] = s.tl.ptrExtractPaths(s.tl.pkg.Type(goTID))
		}
	}
}

func (s *shadowStream) Submit(job shadowJob) error {
	s.populatePaths(job.meta)
	nVals := s.cgu.Funcs[job.fnIdx].NumValues()
	if s.workers <= 1 || nVals >= shadowLargeFuncVals {
		if err := s.Flush(); err != nil {
			return err
		}
		err := s.runOne(job, s.inlineCache)
		job.meta = nil
		return err
	}
	s.pending = append(s.pending, job)
	s.pendingVals += nVals
	if len(s.pending) >= shadowWindowFuncs || s.pendingVals >= shadowWindowValues {
		return s.Flush()
	}
	return nil
}

func (s *shadowStream) Flush() error {
	if len(s.pending) == 0 {
		return nil
	}
	defer func() {
		clear(s.pending)
		s.pending = s.pending[:0]
		s.pendingVals = 0
	}()
	if len(s.pending) == 1 || s.workers <= 1 {
		err := s.runOne(s.pending[0], s.inlineCache)
		s.pending[0].meta = nil
		return err
	}
	nWorkers := min(s.workers, len(s.pending))
	var (
		nextIdx  atomic.Int64
		errMu    sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	wg.Add(nWorkers)
	for wi := range nWorkers {
		workerCache := &s.workerCaches[wi]
		go func() {
			defer wg.Done()
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(s.pending) {
					return
				}
				err := s.runOne(s.pending[idx], workerCache)
				s.pending[idx].meta = nil
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}
