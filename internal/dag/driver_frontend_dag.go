package dag

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const (
	// Bound unconsumed pre-parsed source bytes so large multi-package builds
	// overlap zero-dependency parsing with critical-path typechecking without
	// inflating peak RSS or thrashing Go GC during early Stage 1.
	maxPreParseBufferBytes int64 = 8 << 20
	// Skip speculative pre-parse for single giant packages above 4 MiB raw Go
	// source; they parse inline when ready.
	maxPreParsePkgBytes int64 = 4 << 20
)

type preParseState uint8

const (
	preParseNone preParseState = iota
	preParseSkip
	preParseInFlight
	preParseReady
	preParseConsumed
)

type preParseSlot struct {
	state   preParseState
	discard bool
	parsed  *parsedNodeFiles
	dur     time.Duration
	bytes   int64
	done    chan struct{}
	cancel  context.CancelFunc
}

// frontendPreParser performs miss-triggered, bounded parallel parsing of
// unresolved critical-path packages during multi-package in-process builds.
// Warm builds and single-package builds never spawn pre-parse workers.
type frontendPreParser struct {
	d           *Driver
	ctx         context.Context
	cancel      context.CancelFunc
	spec        *target.Spec
	overlay     map[string][]byte
	topo        []*packages.GraphNode
	pkgPaths    []string
	critEst     []int64
	estRawBytes []int64
	cpuSem      *prioritySem
	trace       *traceRecorder
	workerCap   int

	mu            sync.Mutex
	cond          *sync.Cond
	slots         []preParseSlot
	order         []int
	cursor        int
	unclaimed     int
	bufferedBytes int64
	started       bool
	closed        bool
	stopCancel    func() bool
	closeOnce     sync.Once
	wg            sync.WaitGroup
}

func estimatePkgRawSourceBytes(node *packages.GraphNode, ovIdx *overlayIndex, statIdx *StatIndex) int64 {
	if node == nil || len(node.GoFiles) == 0 {
		return 0
	}
	var total int64
	for _, gf := range node.GoFiles {
		if data, ok := ovIdx.lookup(gf, node); ok {
			total += int64(len(data))
			continue
		}
		if sz, ok := statIdx.CachedSize(gf); ok {
			total += sz
			continue
		}
		total += 8 << 10
	}
	return total
}

func newFrontendPreParser(
	d *Driver,
	frontCtx context.Context,
	spec *target.Spec,
	overlay map[string][]byte,
	ovIdx *overlayIndex,
	topo []*packages.GraphNode,
	pkgPathByID map[string]string,
	critEst []int64,
	entryIdx int,
	maxWorkers int,
	cpuSem *prioritySem,
	trace *traceRecorder,
) *frontendPreParser {
	n := len(topo)
	ppCtx, ppCancel := context.WithCancel(frontCtx)
	p := &frontendPreParser{
		d:           d,
		ctx:         ppCtx,
		cancel:      ppCancel,
		spec:        spec,
		overlay:     overlay,
		topo:        topo,
		pkgPaths:    make([]string, n),
		critEst:     critEst,
		estRawBytes: make([]int64, n),
		cpuSem:      cpuSem,
		trace:       trace,
		workerCap:   max(min(maxWorkers/4, 4), 1),
		slots:       make([]preParseSlot, n),
	}
	p.cond = sync.NewCond(&p.mu)
	for i, node := range topo {
		p.pkgPaths[i] = pkgPathByID[node.ID]
		rawEst := estimatePkgRawSourceBytes(node, ovIdx, d.statIndex)
		p.estRawBytes[i] = rawEst
		if i == entryIdx || node.HasImportC() || len(node.GoFiles) == 0 || rawEst > maxPreParsePkgBytes {
			p.slots[i].state = preParseSkip
			continue
		}
		p.unclaimed++
	}
	p.stopCancel = context.AfterFunc(ppCtx, func() {
		p.mu.Lock()
		p.closed = true
		p.cond.Broadcast()
		p.mu.Unlock()
	})
	return p
}

func (p *frontendPreParser) MarkDone(idx int) {
	p.mu.Lock()
	slot := &p.slots[idx]
	switch slot.state {
	case preParseNone:
		slot.state = preParseConsumed
		p.unclaimed--
	case preParseInFlight:
		slot.discard = true
		if slot.cancel != nil {
			slot.cancel()
		}
	case preParseReady:
		slot.parsed = nil
		p.bufferedBytes -= slot.bytes
		slot.bytes = 0
		slot.state = preParseConsumed
		p.cond.Broadcast()
	}
	p.mu.Unlock()
}

func (p *frontendPreParser) Claim(ctx context.Context, idx int) (*parsedNodeFiles, time.Duration) {
	p.mu.Lock()
	slot := &p.slots[idx]
	switch slot.state {
	case preParseNone:
		slot.state = preParseConsumed
		p.unclaimed--
		p.mu.Unlock()
		return nil, 0
	case preParseReady:
		pf, dur, b := slot.parsed, slot.dur, slot.bytes
		slot.parsed = nil
		slot.bytes = 0
		slot.state = preParseConsumed
		p.bufferedBytes -= b
		p.cond.Broadcast()
		p.mu.Unlock()
		return pf, dur
	case preParseInFlight:
		done := slot.done
		p.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, 0
		}
		p.mu.Lock()
		slot = &p.slots[idx]
		if slot.state == preParseReady {
			pf, dur, b := slot.parsed, slot.dur, slot.bytes
			slot.parsed = nil
			slot.bytes = 0
			slot.state = preParseConsumed
			p.bufferedBytes -= b
			p.cond.Broadcast()
			p.mu.Unlock()
			return pf, dur
		}
		p.mu.Unlock()
		return nil, 0
	default:
		p.mu.Unlock()
		return nil, 0
	}
}

func (p *frontendPreParser) Trigger() {
	p.mu.Lock()
	if p.started || p.closed || p.unclaimed <= 0 {
		p.mu.Unlock()
		return
	}
	p.started = true
	order := make([]int, 0, p.unclaimed)
	for i := range p.slots {
		if p.slots[i].state == preParseNone {
			order = append(order, i)
		}
	}
	slices.SortFunc(order, func(a, b int) int {
		if p.critEst[a] != p.critEst[b] {
			return cmp.Compare(p.critEst[b], p.critEst[a])
		}
		return cmp.Compare(a, b)
	})
	p.order = order
	workers := min(p.workerCap, len(order))
	if workers == 0 {
		p.mu.Unlock()
		return
	}
	p.wg.Add(workers)
	p.mu.Unlock()
	for range workers {
		go p.worker()
	}
}

func (p *frontendPreParser) worker() {
	defer p.wg.Done()
	for {
		prio, ok := p.waitBudgetAndPeekPrio()
		if !ok {
			return
		}
		var release func()
		if p.cpuSem != nil {
			var err error
			release, err = p.cpuSem.Acquire(p.ctx, packCPUPriority(cpuPrioFrontPreParse, 0, prio))
			if err != nil {
				return
			}
		}
		idx, retry, estRaw, done, slotCtx, slotCancel := p.claimNextCandidate()
		if idx < 0 {
			if release != nil {
				release()
			}
			if retry {
				continue
			}
			return
		}
		p.parseOne(idx, estRaw, done, slotCtx, slotCancel)
		if release != nil {
			release()
		}
	}
}

func (p *frontendPreParser) waitBudgetAndPeekPrio() (int64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if p.closed || p.ctx.Err() != nil {
			return 0, false
		}
		for p.cursor < len(p.order) && p.slots[p.order[p.cursor]].state != preParseNone {
			p.cursor++
		}
		if p.cursor >= len(p.order) {
			return 0, false
		}
		if p.bufferedBytes >= maxPreParseBufferBytes {
			p.cond.Wait()
			continue
		}
		return p.critEst[p.order[p.cursor]], true
	}
}

func (p *frontendPreParser) claimNextCandidate() (int, bool, int64, chan struct{}, context.Context, context.CancelFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil {
		return -1, false, 0, nil, nil, nil
	}
	for p.cursor < len(p.order) && p.slots[p.order[p.cursor]].state != preParseNone {
		p.cursor++
	}
	if p.cursor >= len(p.order) {
		return -1, false, 0, nil, nil, nil
	}
	if p.bufferedBytes >= maxPreParseBufferBytes {
		return -1, true, 0, nil, nil, nil
	}
	idx := p.order[p.cursor]
	p.cursor++
	estRaw := p.estRawBytes[idx]
	done := make(chan struct{})
	slotCtx, slotCancel := context.WithCancel(p.ctx)
	p.slots[idx].state = preParseInFlight
	p.slots[idx].bytes = estRaw
	p.slots[idx].done = done
	p.slots[idx].cancel = slotCancel
	p.bufferedBytes += estRaw
	p.unclaimed--
	return idx, false, estRaw, done, slotCtx, slotCancel
}

func (p *frontendPreParser) parseOne(idx int, estRaw int64, done chan struct{}, slotCtx context.Context, slotCancel context.CancelFunc) {
	var (
		parsed *parsedNodeFiles
		dur    time.Duration
	)
	defer func() {
		if r := recover(); r != nil && p.trace != nil {
			now := time.Now()
			p.trace.recordSpan("parse-panic:"+p.pkgPaths[idx], "stage1", 0, now, now, map[string]any{
				"pkg":   p.pkgPaths[idx],
				"panic": fmt.Sprint(r),
			})
		}
		p.finishCandidate(idx, estRaw, parsed, dur, done, slotCancel)
	}()
	if slotCtx.Err() != nil {
		return
	}
	node := p.topo[idx]
	pkgPath := p.pkgPaths[idx]
	lane := p.trace.acquireLane()
	start := time.Now()
	pf, perr := p.d.parseNodeGoFilesCtx(slotCtx, node, p.spec, p.overlay)
	end := time.Now()
	p.trace.releaseLane(lane)
	// Only keep complete error-free parses; on syntax/read errors let Stage 1
	// parse inline to emit canonical diagnostics.
	if perr == nil && pf != nil && len(pf.files) == len(node.GoFiles) {
		parsed = pf
		dur = end.Sub(start)
		if p.trace != nil {
			p.trace.recordSpan("parse:"+pkgPath, "stage1", lane, start, end, map[string]any{"pkg": pkgPath, "preparse": true})
		}
	}
}

func (p *frontendPreParser) finishCandidate(idx int, estRaw int64, parsed *parsedNodeFiles, dur time.Duration, done chan struct{}, slotCancel context.CancelFunc) {
	p.mu.Lock()
	slot := &p.slots[idx]
	slot.cancel = nil
	if parsed != nil && !slot.discard && !p.closed && p.ctx.Err() == nil {
		actualBytes := parsed.rawBytes
		p.bufferedBytes += actualBytes - estRaw
		slot.parsed = parsed
		slot.dur = dur
		slot.bytes = actualBytes
		slot.state = preParseReady
	} else {
		p.bufferedBytes -= estRaw
		slot.bytes = 0
		slot.parsed = nil
		slot.state = preParseConsumed
	}
	close(done)
	p.cond.Broadcast()
	p.mu.Unlock()
	if slotCancel != nil {
		slotCancel()
	}
}

func (p *frontendPreParser) Close() {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		for i := range p.slots {
			if c := p.slots[i].cancel; c != nil {
				p.slots[i].cancel = nil
				c()
			}
		}
		p.cond.Broadcast()
		p.mu.Unlock()
		p.cancel()
		p.wg.Wait()
		if p.stopCancel != nil {
			p.stopCancel()
		}
		p.mu.Lock()
		for i := range p.slots {
			p.slots[i].parsed = nil
			p.slots[i].bytes = 0
		}
		p.bufferedBytes = 0
		p.mu.Unlock()
	})
}

type frontendDAGResult struct {
	l1Results      []*l1Entry
	l2Results      []*l2Entry
	diagResults    [][]diag.Diagnostic
	frontSpans     []traceSpanRef
	cgoDur         time.Duration
	parseTypeDur   time.Duration
	goirDur        time.Duration
	compiledGoIRCt int
}

// runFrontendDAG executes package type checking (L1 export publication) and
// GoIR construction across topo. When running concurrently in-process, each
// package publishes its L1 export data immediately after type checking so
// downstream importers start without waiting for upstream GoIR construction.
func (d *Driver) runFrontendDAG(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveTags []string,
	effectiveOverlay map[string][]byte,
	ovIndex *overlayIndex,
	diskCache *DiskCache,
	diskWriter *asyncDiskWriter,
	sched *Scheduler,
	frontSem *prioritySem,
	topo []*packages.GraphNode,
	pkgPathByID map[string]string,
	idxByPkg map[string]int,
	transDepsByPkg map[string][]string,
	entryParsed *parsedNodeFiles,
	trace *traceRecorder,
) (*frontendDAGResult, error) {
	l1Results := make([]*l1Entry, len(topo))
	l2Results := make([]*l2Entry, len(topo))
	diagResults := make([][]diag.Diagnostic, len(topo))
	frontSpans := make([]traceSpanRef, len(topo))
	var cgoNS, parseTypeNS, goirNS, compiledGoIR atomic.Int64

	decoupleFront := len(topo) > 1 && sched.maxWorkers > 1 && !d.isExecCompiler()
	ownFrontEst := make([]int64, len(topo))
	for i, node := range topo {
		ownFrontEst[i] = estimateSourceWorkBytesFast(node, ovIndex, d.statIndex)
	}
	var (
		critFrontEst  []int64
		hasDependents []bool
		frontInFlight *prioritySem
	)
	if decoupleFront {
		critFrontEst = make([]int64, len(topo))
		hasDependents = make([]bool, len(topo))
		for i := len(topo) - 1; i >= 0; i-- {
			critFrontEst[i] = max(critFrontEst[i], ownFrontEst[i])
			for _, depID := range topo[i].Imports {
				if depPath, ok := pkgPathByID[depID]; ok {
					if depIdx, ok := idxByPkg[depPath]; ok && depIdx != i {
						hasDependents[depIdx] = true
						critFrontEst[depIdx] = max(critFrontEst[depIdx], ownFrontEst[depIdx]+critFrontEst[i])
					}
				}
			}
		}
		frontInFlight = newPrioritySem(frontInFlightCap(sched.maxWorkers))
	}

	frontCtx, cancelFront := context.WithCancel(ctx)
	defer cancelFront()
	var frontWG sync.WaitGroup
	errLatch := newDAGErrLatch(ctx, cancelFront)

	var preParser *frontendPreParser
	var pkgMissed []atomic.Bool
	if decoupleFront {
		pkgMissed = make([]atomic.Bool, len(topo))
		entryIdx := -1
		if entryParsed != nil && entryParsed.node != nil {
			for i, node := range topo {
				if node.ID == entryParsed.node.ID {
					entryIdx = i
					break
				}
			}
		}
		preParser = newFrontendPreParser(
			d, frontCtx, spec, effectiveOverlay, ovIndex, topo, pkgPathByID, critFrontEst, entryIdx, sched.maxWorkers, frontSem, trace,
		)
		defer preParser.Close()
		if cfg.ForceRebuild {
			preParser.Trigger()
		}
	}

	frontActions := make([]Action, len(topo))
	for i, node := range topo {
		pkgIdx := i
		pkgNode := node
		pkgPath := pkgPathByID[pkgNode.ID]

		var preParsed *parsedNodeFiles
		if entryParsed != nil && entryParsed.node != nil && pkgNode.ID == entryParsed.node.ID {
			preParsed = entryParsed
			entryParsed = nil
		}
		depActIDs := make([]string, 0, len(pkgNode.Imports))
		depIdxs := make([]int, 0, len(pkgNode.Imports))
		for _, depID := range pkgNode.Imports {
			if depPath, ok := pkgPathByID[depID]; ok && depPath != pkgPath {
				depActIDs = append(depActIDs, "front:"+depPath)
				if depIdx, ok := idxByPkg[depPath]; ok && depIdx != pkgIdx {
					depIdxs = append(depIdxs, depIdx)
				}
			}
		}

		frontActions[i] = Action{
			ID:       "front:" + pkgPath,
			Stage:    "frontend",
			Priority: PriorityFront,
			EstBytes: ownFrontEst[i],
			Deps:     depActIDs,
			Run: func(runCtx context.Context) error {
				localPreParsed := preParsed
				preParsed = nil
				if err := runCtx.Err(); err != nil {
					return err
				}
				srcDigest, srcBytes, err := d.computeNodeSourceDigestWithIndex(pkgNode, pkgPath, spec, goTC, effectiveTags, ovIndex)
				if err != nil {
					return fmt.Errorf("dag: digest package %s: %w", pkgPath, err)
				}
				srcDigest, err = mixBuildOptionsDigest(srcDigest, cfg)
				if err != nil {
					return fmt.Errorf("dag: digest build options %s: %w", pkgPath, err)
				}

				transDeps := transDepsByPkg[pkgPath]
				depExportHashes := make([][32]byte, 0, len(transDeps))
				for _, depPkgPath := range transDeps {
					if depIdx, ok := idxByPkg[depPkgPath]; ok {
						if depL1 := l1Results[depIdx]; depL1 != nil {
							depExportHashes = append(depExportHashes, depL1.exportHash)
						}
					}
				}

				l1Key := computeStage12Key("llgo-l1-v2", srcDigest, depExportHashes)
				l2Key := mixL2InlineCostKey(computeL2CacheKey(srcDigest, depExportHashes, cfg.TrimPath, pkgNode.PkgPath, pkgNode.Dir), compiler.PGOInlineCostLimit(spec, pkgPath))

				depLookup := depExportLookup{
					knownPaths: transDeps,
					lookup: func(dp string) ([]byte, bool) {
						if depIdx, ok := idxByPkg[dp]; ok {
							if depL1 := l1Results[depIdx]; depL1 != nil {
								return depL1.ExportData(), true
							}
						}
						return nil, false
					},
				}
				goirPrio := max(srcBytes*8, 16<<10)
				exportPrio := goirPrio
				if critFrontEst != nil {
					exportPrio = max(critFrontEst[pkgIdx], goirPrio)
				}

				var preParseDur time.Duration
				if decoupleFront {
					if hitL1, hitL2, hit := d.lookupCachedFrontPkg(cfg, diskCache, pkgPath, srcDigest, l1Key, l2Key, srcBytes); hit {
						preParser.MarkDone(pkgIdx)
						l1Results[pkgIdx] = hitL1
						l2Results[pkgIdx] = hitL2
						return nil
					}
					pkgMissed[pkgIdx].Store(true)
					if localPreParsed == nil {
						localPreParsed, preParseDur = preParser.Claim(runCtx, pkgIdx)
						if err := runCtx.Err(); err != nil {
							return err
						}
					}
					// Trigger speculative pre-parse only on cold roots (no deps)
					// or cascading invalidation (a direct dep also missed), so a
					// single warm body-only edit with early cutoff wastes zero parses.
					triggerPreParse := len(depIdxs) == 0
					if !triggerPreParse {
						for _, dIdx := range depIdxs {
							if pkgMissed[dIdx].Load() {
								triggerPreParse = true
								break
							}
						}
					}
					if triggerPreParse {
						preParser.Trigger()
					}
				}

				if !decoupleFront || !hasDependents[pkgIdx] {
					compileFn := d.getOrCompileFrontPkg
					if decoupleFront {
						compileFn = d.compileFrontPkgAfterMiss
					}
					builtL1, builtL2, pkgDiags, tms, compiled, err := compileFn(
						runCtx, cfg, spec, goTC, diskCache, diskWriter, effectiveOverlay, ovIndex,
						pkgNode, pkgPath, srcDigest, l1Key, l2Key, srcBytes, depLookup, localPreParsed, frontSem, exportPrio, trace,
					)
					localPreParsed = nil
					diagResults[pkgIdx] = pkgDiags
					if err != nil {
						return err
					}
					if compiled {
						cgoNS.Add(tms.cgo.Nanoseconds())
						parseTypeNS.Add(tms.parseType.Nanoseconds() + preParseDur.Nanoseconds())
						goirNS.Add(tms.goir.Nanoseconds())
						compiledGoIR.Add(1)
						frontSpans[pkgIdx] = tms.endSpan
					}
					l1Results[pkgIdx] = builtL1
					l2Results[pkgIdx] = builtL2
					return nil
				}

				releaseInFlight, gerr := frontInFlight.Acquire(runCtx, exportPrio)
				if gerr != nil {
					return gerr
				}
				call, shared := d.startDecoupledFrontPkg(
					frontCtx, cfg, spec, goTC, diskCache, diskWriter, effectiveOverlay, ovIndex,
					pkgNode, pkgPath, srcDigest, l1Key, l2Key, srcBytes, depLookup, localPreParsed,
					frontSem, exportPrio, goirPrio, trace,
				)
				localPreParsed = nil
				finish := func(c *frontFlightCall, isShared bool) error {
					res := c.res
					if isShared && res.err != nil && frontCtx.Err() == nil {
						bL1, bL2, pDiags, tms, comp, rerr := d.getOrCompileFrontPkg(
							frontCtx, cfg, spec, goTC, diskCache, diskWriter, effectiveOverlay, ovIndex,
							pkgNode, pkgPath, srcDigest, l1Key, l2Key, srcBytes, depLookup, nil, frontSem, exportPrio, trace,
						)
						diagResults[pkgIdx] = pDiags
						if rerr != nil {
							return rerr
						}
						if comp {
							cgoNS.Add(tms.cgo.Nanoseconds())
							parseTypeNS.Add(tms.parseType.Nanoseconds())
							goirNS.Add(tms.goir.Nanoseconds())
							compiledGoIR.Add(1)
							frontSpans[pkgIdx] = tms.endSpan
						}
						l1Results[pkgIdx] = bL1
						l2Results[pkgIdx] = bL2
						return nil
					}
					diagResults[pkgIdx] = res.diags
					if res.err != nil {
						return res.err
					}
					if !isShared {
						cgoNS.Add(res.timings.cgo.Nanoseconds())
						parseTypeNS.Add(res.timings.parseType.Nanoseconds() + preParseDur.Nanoseconds())
						goirNS.Add(res.timings.goir.Nanoseconds())
						compiledGoIR.Add(1)
						frontSpans[pkgIdx] = res.timings.endSpan
					}
					if l1Results[pkgIdx] == nil {
						l1Results[pkgIdx] = res.l1
					}
					l2Results[pkgIdx] = res.l2
					return nil
				}

				select {
				case <-call.l1Ready:
					l1Results[pkgIdx] = call.l1
					frontWG.Add(1)
					go func() {
						defer frontWG.Done()
						defer releaseInFlight()
						<-call.done
						if err := finish(call, shared); err != nil {
							errLatch.Record(err)
						}
					}()
					return nil
				case <-call.done:
					releaseInFlight()
					return finish(call, shared)
				case <-runCtx.Done():
					frontWG.Add(1)
					go func() {
						defer frontWG.Done()
						defer releaseInFlight()
						<-call.done
					}()
					return runCtx.Err()
				}
			},
		}
	}

	entryParsed = nil
	_, schedErr := sched.Run(frontCtx, frontActions)
	// Record schedErr before canceling frontCtx (via errLatch) so decoupled
	// background GoIR workers observing frontCtx cancellation cannot mask the
	// root diagnostic error with a derived context.Canceled.
	errLatch.Record(schedErr)
	if preParser != nil {
		preParser.Close()
	}
	frontWG.Wait()
	if err := errLatch.Err(); err != nil {
		return nil, err
	}
	return &frontendDAGResult{
		l1Results:      l1Results,
		l2Results:      l2Results,
		diagResults:    diagResults,
		frontSpans:     frontSpans,
		cgoDur:         time.Duration(cgoNS.Load()),
		parseTypeDur:   time.Duration(parseTypeNS.Load()),
		goirDur:        time.Duration(goirNS.Load()),
		compiledGoIRCt: int(compiledGoIR.Load()),
	}, nil
}
