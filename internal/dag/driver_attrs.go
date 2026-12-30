package dag

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/packages"
)

// InspectPackageAttrs runs package loading, GoIR construction, and whole-program
// IPA with full provenance tracing (skipping LLVM codegen) and returns the
// compiler-proven function attribute report alongside the entry package path.
func (d *Driver) InspectPackageAttrs(
	ctx context.Context,
	cfg build.Config,
	patterns ...string,
) (*ipa.AttrReport, string, *BuildMetrics, error) {
	if d == nil || d.closed.Load() {
		return nil, "", nil, errors.New("dag: driver is nil or closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateBuildConfig(cfg); err != nil {
		return nil, "", nil, err
	}

	totalStart := time.Now()
	metrics := &BuildMetrics{}
	trace := newTraceRecorder(cfg.DebugTrace != "")

	diskCache, err := d.effectiveDiskCacheForConfig(cfg)
	if err != nil {
		return nil, "", metrics, err
	}
	diskWriter := newAsyncDiskWriter(defaultAsyncDiskWorkers, defaultAsyncDiskQueueCap)
	defer diskWriter.Close()
	sched := d.newSessionScheduler(cfg.Jobs)
	prep, err := d.prepareFrontendAndIPAWithGraph(ctx, cfg, patterns, nil, diskCache, diskWriter, sched, metrics, trace)
	if err != nil {
		return nil, "", metrics, err
	}
	if prep.pgoUnbind != nil {
		defer prep.pgoUnbind()
	}
	diskWriter.Flush()

	summaries := make([]*goir.RawSummary, len(prep.topo))
	tasks := make([]func(context.Context) error, len(prep.topo))
	for i, node := range prep.topo {
		idx := i
		p := prep.pkgPathByID[node.ID]
		tasks[idx] = func(tCtx context.Context) error {
			rs, serr := d.loadRawSummary(tCtx, cfg, prep, p, diskCache)
			if serr != nil {
				return fmt.Errorf("dag: load raw summary %s: %w", p, serr)
			}
			summaries[idx] = rs
			return nil
		}
	}
	if err := runBoundedTasks(ctx, sched.maxWorkers, tasks); err != nil {
		return nil, "", metrics, err
	}

	report := ipa.ExplainFuncAttrs(summaries, prep.planOpts)
	metrics.StageDurations.Total = time.Since(totalStart)
	return report, prep.entryPkgPath, metrics, nil
}

func buildPackageRawSummary(
	gpkg *goir.Package,
	pkgPath string,
	node *packages.GraphNode,
	overlay map[string][]byte,
	asmSymAliases map[string]string,
) *goir.RawSummary {
	if gpkg == nil {
		return nil
	}
	rawSum := gpkg.Summary()
	if rawSum == nil {
		return nil
	}
	if node != nil && len(node.AsmFiles) > 0 && rawSum.Reach != nil {
		rawSum.Reach.AsmRefs = extractNodeAsmRefs(pkgPath, node, overlay, asmSymAliases)
		if pkgPath == "reflect" {
			attachReflectAsmStubEdges(rawSum)
		}
	}
	return rawSum
}

func (d *Driver) loadRawSummary(ctx context.Context, cfg build.Config, prep *preparedBuild, pkgPath string, diskCache *DiskCache) (*goir.RawSummary, error) {
	l2 := prep.l2ByPkg[pkgPath]
	if l2 == nil {
		return nil, fmt.Errorf("dag: missing l2Entry for %s", pkgPath)
	}
	l2.pkgMu.Lock()
	rs := l2.rawSummary
	if rs != nil && diskCache != nil && l2.summarySaved.Load() {
		l2.rawSummary = nil
	}
	l2.pkgMu.Unlock()
	if rs != nil {
		return rs, nil
	}
	if decoded, ok, err := decodeDiskL2Summary(diskCache, l2.l2Key); ok {
		if err != nil {
			return nil, fmt.Errorf("dag: decode raw summary %s: %w", pkgPath, err)
		}
		return decoded, nil
	}
	gpkg, err := d.materializeGoIR(ctx, cfg, prep, pkgPath, diskCache)
	if err != nil {
		return nil, err
	}
	l2.pkgMu.Lock()
	rs = l2.rawSummary
	if rs != nil && diskCache != nil && l2.summarySaved.Load() {
		l2.rawSummary = nil
	}
	var asmSymAliases map[string]string
	if rs == nil && len(l2.asmSymAliases) > 0 {
		asmSymAliases = maps.Clone(l2.asmSymAliases)
	}
	l2.pkgMu.Unlock()
	if rs != nil {
		return rs, nil
	}
	if gpkg != nil {
		rs = buildPackageRawSummary(gpkg, pkgPath, prep.nodeByPkg[pkgPath], prep.effectiveOverlay, asmSymAliases)
		if rs != nil {
			if diskCache != nil {
				if rawSumBytes, encErr := goir.EncodeRawSummary(rs); encErr == nil {
					enqueueSaveDiskL2Summary(prep.diskWriter, diskCache, l2.l2Key, rawSumBytes, l2)
				}
			}
			l2.pkgMu.Lock()
			if l2.rawSummary == nil && (diskCache == nil || !l2.summarySaved.Load()) {
				l2.rawSummary = rs
			}
			l2.pkgMu.Unlock()
			return rs, nil
		}
	}
	return nil, fmt.Errorf("dag: missing raw summary for %s", pkgPath)
}
