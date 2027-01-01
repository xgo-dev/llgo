package dag

import (
	"context"
	"fmt"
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
	var (
		frontWG       sync.WaitGroup
		frontErrMu    sync.Mutex
		firstFrontErr error
	)
	recordFrontErr := func(err error) {
		if err == nil {
			return
		}
		frontErrMu.Lock()
		if firstFrontErr == nil {
			firstFrontErr = err
			cancelFront()
		}
		frontErrMu.Unlock()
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
		for _, depID := range pkgNode.Imports {
			if depPath, ok := pkgPathByID[depID]; ok && depPath != pkgPath {
				depActIDs = append(depActIDs, "front:"+depPath)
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

				if !decoupleFront || !hasDependents[pkgIdx] {
					builtL1, builtL2, pkgDiags, tms, compiled, err := d.getOrCompileFrontPkg(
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
						parseTypeNS.Add(tms.parseType.Nanoseconds())
						goirNS.Add(tms.goir.Nanoseconds())
						compiledGoIR.Add(1)
						frontSpans[pkgIdx] = tms.endSpan
					}
					l1Results[pkgIdx] = builtL1
					l2Results[pkgIdx] = builtL2
					return nil
				}

				if hitL1, hitL2, hit := d.lookupCachedFrontPkg(cfg, diskCache, pkgPath, srcDigest, l1Key, l2Key, srcBytes); hit {
					l1Results[pkgIdx] = hitL1
					l2Results[pkgIdx] = hitL2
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
						parseTypeNS.Add(res.timings.parseType.Nanoseconds())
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
							recordFrontErr(err)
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
	if schedErr != nil {
		cancelFront()
	}
	frontWG.Wait()
	if firstFrontErr != nil {
		return nil, firstFrontErr
	}
	if schedErr != nil {
		return nil, schedErr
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
