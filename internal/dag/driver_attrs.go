package dag

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/packages"
)

// BuildPackageInfo identifies one package and its owning module from a build
// graph for symbol/package/module size attribution.
type BuildPackageInfo struct {
	Path   string
	Module string
}

// BuildDiagResult bundles a completed build result with package metadata and
// optional lazily-computed IPA causal diagnostics.
type BuildDiagResult struct {
	Result       *build.Result
	EntryPkgPath string
	Packages     []BuildPackageInfo
	Diag         *ipa.ProgramDiag
}

type buildDiagRequest struct {
	withWhy bool
	out     *BuildDiagResult
}

func (d *Driver) loadPreparedSummaries(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	maxWorkers int,
) ([]*goir.RawSummary, error) {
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
	if err := runBoundedTasks(ctx, maxWorkers, tasks); err != nil {
		return nil, err
	}
	return summaries, nil
}

func (d *Driver) prepareProgramSummaries(
	ctx context.Context,
	cfg build.Config,
	patterns ...string,
) (*preparedBuild, []*goir.RawSummary, *BuildMetrics, error) {
	if d == nil || d.closed.Load() {
		return nil, nil, nil, errors.New("dag: driver is nil or closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateBuildConfig(cfg); err != nil {
		return nil, nil, nil, err
	}

	metrics := &BuildMetrics{}
	trace := newTraceRecorder(cfg.DebugTrace != "")

	diskCache, err := d.effectiveDiskCacheForConfig(cfg)
	if err != nil {
		return nil, nil, metrics, err
	}
	if diskCache != d.diskCache {
		defer diskCache.Close()
	}
	diskWriter := newAsyncDiskWriter(defaultAsyncDiskWorkers, defaultAsyncDiskQueueCap)
	defer diskWriter.Close()
	sched := d.newSessionScheduler(cfg.Jobs)
	prep, err := d.prepareFrontendAndIPAWithGraph(ctx, cfg, patterns, nil, diskCache, diskWriter, sched, metrics, trace)
	if err != nil {
		return nil, nil, metrics, err
	}
	diskWriter.Flush()

	summaries, err := d.loadPreparedSummaries(ctx, cfg, prep, diskCache, sched.maxWorkers)
	if err != nil {
		if prep.pgoUnbind != nil {
			prep.pgoUnbind()
		}
		return nil, nil, metrics, err
	}
	return prep, summaries, metrics, nil
}

// InspectPackageAttrs runs package loading, GoIR construction, and whole-program
// IPA with full provenance tracing (skipping LLVM codegen) and returns the
// compiler-proven function attribute report alongside the entry package path.
func (d *Driver) InspectPackageAttrs(
	ctx context.Context,
	cfg build.Config,
	patterns ...string,
) (*ipa.AttrReport, string, *BuildMetrics, error) {
	totalStart := time.Now()
	prep, summaries, metrics, err := d.prepareProgramSummaries(ctx, cfg, patterns...)
	if err != nil {
		return nil, "", metrics, err
	}
	if prep.pgoUnbind != nil {
		defer prep.pgoUnbind()
	}
	report := ipa.ExplainFuncAttrs(summaries, prep.planOpts)
	metrics.StageDurations.Total = time.Since(totalStart)
	return report, prep.entryPkgPath, metrics, nil
}

// InspectProgramDiag runs package loading, GoIR construction, and whole-program
// IPA with full causal provenance (reachability, attributes, interface
// devirtualization, taint hubs, and capability triggers) without LLVM codegen.
func (d *Driver) InspectProgramDiag(
	ctx context.Context,
	cfg build.Config,
	patterns ...string,
) (*ipa.ProgramDiag, string, *BuildMetrics, error) {
	totalStart := time.Now()
	prep, summaries, metrics, err := d.prepareProgramSummaries(ctx, cfg, patterns...)
	if err != nil {
		return nil, "", metrics, err
	}
	if prep.pgoUnbind != nil {
		defer prep.pgoUnbind()
	}
	diag := ipa.ExplainProgram(summaries, prep.planOpts)
	metrics.StageDurations.Total = time.Since(totalStart)
	return diag, prep.entryPkgPath, metrics, nil
}

// BuildWithDiag runs the standard build pipeline and additionally captures
// package/module attribution metadata and (when withWhy is true) whole-program
// IPA causal diagnostics from the exact same prepared build state.
func (d *Driver) BuildWithDiag(
	ctx context.Context,
	cfg build.Config,
	withWhy bool,
	patterns ...string,
) (*BuildDiagResult, *BuildMetrics, error) {
	out := &BuildDiagResult{}
	req := &buildDiagRequest{withWhy: withWhy, out: out}
	res, metrics, err := d.buildWithGraphAndDiag(ctx, cfg, nil, req, patterns...)
	if err != nil {
		return nil, metrics, err
	}
	out.Result = res
	return out, metrics, nil
}

func (d *Driver) populateBuildDiag(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	diskWriter *asyncDiskWriter,
	maxWorkers int,
	req *buildDiagRequest,
) error {
	if req == nil || req.out == nil || prep == nil {
		return nil
	}
	req.out.EntryPkgPath = prep.entryPkgPath
	req.out.Packages = collectBuildPackages(prep)
	if !req.withWhy {
		return nil
	}
	if diskWriter != nil {
		diskWriter.Flush()
	}
	summaries, err := d.loadPreparedSummaries(ctx, cfg, prep, diskCache, maxWorkers)
	if err != nil {
		return err
	}
	req.out.Diag = ipa.ExplainProgram(summaries, prep.planOpts)
	return nil
}

func collectBuildPackages(prep *preparedBuild) []BuildPackageInfo {
	if prep == nil || len(prep.topo) == 0 {
		return nil
	}
	modByDir := make(map[string]string)
	seen := make(map[string]bool, len(prep.topo))
	out := make([]BuildPackageInfo, 0, len(prep.topo))
	for _, node := range prep.topo {
		if node == nil {
			continue
		}
		pkgPath := prep.pkgPathByID[node.ID]
		if pkgPath == "" {
			pkgPath = node.PkgPath
		}
		if pkgPath == "" || seen[pkgPath] {
			continue
		}
		seen[pkgPath] = true
		mod := pkgPath
		if node.IsStd() {
			mod = "std"
		} else if node.Dir != "" {
			if m := resolveModulePathCached(node.Dir, modByDir); m != "" {
				mod = m
			}
		}
		out = append(out, BuildPackageInfo{Path: pkgPath, Module: mod})
	}
	return out
}

func resolveModulePathCached(dir string, cache map[string]string) string {
	dir = filepath.Clean(dir)
	if m, ok := cache[dir]; ok {
		return m
	}
	var visited []string
	cur := dir
	found := ""
	for {
		if m, ok := cache[cur]; ok {
			found = m
			break
		}
		visited = append(visited, cur)
		if m := readModuleDirective(filepath.Join(cur, "go.mod")); m != "" {
			found = m
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for _, d := range visited {
		cache[d] = found
	}
	return found
}

func readModuleDirective(goModPath string) string {
	f, err := os.Open(goModPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			rest = strings.TrimSpace(rest)
			if idx := strings.Index(rest, "//"); idx >= 0 {
				rest = strings.TrimSpace(rest[:idx])
			}
			return strings.Trim(rest, `"`)
		}
	}
	return ""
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
	if node == nil || len(node.AsmFiles) == 0 {
		return gpkg.SummaryView()
	}
	rawSum := gpkg.Summary()
	if rawSum == nil {
		return nil
	}
	if rawSum.Reach != nil {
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
