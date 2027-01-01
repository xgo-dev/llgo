package testrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/cover"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const (
	testMainVirtualDirName = "__llgo_testmain__.test"
	testMainFallbackPkg    = "_llgo_test_main"
	defaultTestTimeout     = "10m0s"
)

type testTarget struct {
	pkgPath      string
	dir          string
	goVersion    string
	isStd        bool
	baseNode     *packages.GraphNode
	internalNode *packages.GraphNode
	externalNode *packages.GraphNode
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.buf.Bytes())
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Host supplies the compiler driver callbacks needed by Run without creating an
// import cycle back into internal/dag.
type Host interface {
	ValidateConfig(cfg build.Config) error
	ResolveTarget(explicit *target.Spec) (*target.Spec, error)
	ResolveGoToolchain(cfg build.Config) (*toolchain.GoToolchain, error)
	EffectiveOverlayMap(spec *target.Spec, goTC *toolchain.GoToolchain, cfg build.Config) (map[string][]byte, error)
	BuildWithGraph(ctx context.Context, cfg build.Config, preloaded *packages.Graph) (*build.Result, error)
}

// Run discovers, synthesizes _testmain.go for, builds, and executes Go package
// tests matching patterns.
func Run(ctx context.Context, host Host, cfg build.Config, patterns ...string) (retResults []*build.TestResult, retErr error) {
	if host == nil {
		return nil, errors.New("testrun: host is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := host.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateTestOptions(cfg.Test); err != nil {
		return nil, err
	}
	if isLibraryTestBuildMode(cfg.Mode) && !cfg.Test.CompileOnly {
		return nil, fmt.Errorf("dag: test -buildmode=%s requires -c", testBuildModeName(cfg.Mode))
	}
	ctx, finishTrace := beginTestTrace(ctx, host, &cfg)
	defer finishTrace(&retErr)

	spec, err := host.ResolveTarget(cfg.Target)
	if err != nil {
		return nil, err
	}
	goTC, err := host.ResolveGoToolchain(cfg)
	if err != nil {
		return nil, err
	}
	effectiveOverlay, err := host.EffectiveOverlayMap(spec, goTC, cfg)
	if err != nil {
		return nil, err
	}

	effectiveTags := effectiveTestBuildTags(cfg.BuildTags, cfg.GCProfile, spec)
	cacheDir := strings.TrimSpace(cfg.CacheDir)
	if ch, ok := host.(interface{ CacheDir(build.Config) string }); ok {
		if c := strings.TrimSpace(ch.CacheDir(cfg)); c != "" {
			cacheDir = c
		}
	}
	if len(patterns) == 0 {
		patterns = []string{"."}
	}
	pkgCfg := packages.Config{
		Dir:         cfg.Dir,
		Target:      spec,
		GoToolchain: goTC,
		BuildTags:   effectiveTags,
		ModMode:     cfg.ModMode,
		ModFile:     cfg.ModFile,
		ModCacheRW:  cfg.ModCacheRW,
		Overlay:     effectiveOverlay,
		CacheDir:    cacheDir,
		Tests:       true,
	}
	testsGraph, err := pkgCfg.LoadGraph(patterns...)
	if err != nil {
		return nil, fmt.Errorf("dag: load test packages: %w", err)
	}
	targets := groupTestTargets(testsGraph)
	if len(targets) == 0 {
		return nil, errors.New("dag: pattern matched zero packages")
	}

	// Share the complete command-line selected package set across every test
	// binary so unscoped -gcflags (e.g. `llgo test -gcflags=-d=converthash=qy ./...`)
	// apply consistently when one tested package imports another tested package.
	allCmdPkgs := slices.Clone(cfg.CmdLinePkgs)
	addCmdPkg := func(p string) {
		if p != "" && !slices.Contains(allCmdPkgs, p) {
			allCmdPkgs = append(allCmdPkgs, p)
		}
	}
	for _, tgt := range targets {
		addCmdPkg(tgt.pkgPath)
		if tgt.internalNode != nil {
			addCmdPkg(tgt.internalNode.PkgPath)
		}
		if tgt.externalNode != nil {
			addCmdPkg(tgt.externalNode.PkgPath)
		}
	}
	cfg.CmdLinePkgs = allCmdPkgs

	covState, err := prepareTestCoverState(cfg, spec, goTC, effectiveOverlay, effectiveTags)
	if err != nil {
		return nil, err
	}
	var coverTmpDir string
	finalCoverProfile := resolveCoverProfileOutputPath(cfg.Test.CoverProfile, cfg.Test.OutputDir, cfg.Dir)
	if covState.enabled && finalCoverProfile != "" && !cfg.Test.CompileOnly {
		coverTmpDir, err = os.MkdirTemp("", "llgo-cover-*")
		if err != nil {
			return nil, fmt.Errorf("dag: create temp coverprofile dir: %w", err)
		}
		defer os.RemoveAll(coverTmpDir)
	}
	perPkgProfiles := make([]string, len(targets))
	if coverTmpDir != "" {
		for i, tgt := range targets {
			if tgt.internalNode != nil || tgt.externalNode != nil {
				perPkgProfiles[i] = filepath.Join(coverTmpDir, fmt.Sprintf("cov-%d.out", i))
			}
		}
	}

	testableCount := 0
	for _, tgt := range targets {
		if tgt.internalNode != nil || tgt.externalNode != nil {
			testableCount++
		}
	}
	multiPkg := testableCount > 1
	harness := newTestHarnessCache()
	if workers, perPkgJobs, totalJobs := testPackageConcurrency(host, cfg, testableCount); workers > 1 {
		results, runErr := runTargetsParallel(ctx, host, cfg, spec, goTC, effectiveOverlay, testsGraph, targets, multiPkg, harness, covState, perPkgProfiles, workers, perPkgJobs, totalJobs)
		if finalCoverProfile != "" && !cfg.Test.CompileOnly && runErr == nil {
			if merr := cover.MergeProfiles(covState.mode, perPkgProfiles, finalCoverProfile); merr != nil {
				return results, merr
			}
		}
		return results, runErr
	}

	results := make([]*build.TestResult, 0, len(targets))
	for i, tgt := range targets {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		if tgt.internalNode == nil && tgt.externalNode == nil {
			results = append(results, &build.TestResult{
				PkgPath:     tgt.pkgPath,
				Passed:      true,
				NoTestFiles: true,
			})
			emitNoTestFilesOutput(cfg.Test.Stdout, tgt.pkgPath, cfg.Test.JSON)
			continue
		}

		res, err := runSinglePackageTest(ctx, host, cfg, spec, goTC, effectiveOverlay, testsGraph, tgt, multiPkg, harness, covState, perPkgProfiles[i])
		if res != nil {
			results = append(results, res)
		}
		if err != nil {
			return results, err
		}
		if cfg.Test.FailFast && res != nil && !res.Passed {
			break
		}
	}
	if finalCoverProfile != "" && !cfg.Test.CompileOnly {
		if merr := cover.MergeProfiles(covState.mode, perPkgProfiles, finalCoverProfile); merr != nil {
			return results, merr
		}
	}
	return results, nil
}

func runSinglePackageTest(
	ctx context.Context,
	host Host,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveOverlay map[string][]byte,
	testsGraph *packages.Graph,
	tgt *testTarget,
	multiPkg bool,
	harness *testHarnessCache,
	covState *testCoverState,
	perPkgCoverProfile string,
) (*build.TestResult, error) {
	built, res, err := buildSinglePackageTest(
		ctx, host, cfg, spec, goTC, effectiveOverlay, testsGraph, tgt, multiPkg, harness, covState, perPkgCoverProfile,
	)
	if err != nil || built == nil {
		return res, err
	}
	return execBuiltPackageTest(ctx, host, cfg, built)
}

func withTestBinaryLDFlags(ldflags []string) []string {
	out := make([]string, 0, len(ldflags)+2)
	out = append(out, "-X", "testing.testBinary=1")
	out = append(out, ldflags...)
	return out
}

func validateTestOptions(opts build.TestOptions) error {
	if opts.Count < 0 {
		return fmt.Errorf("dag: invalid test -count %d (must be >= 0)", opts.Count)
	}
	if err := validateTestCPUOption(opts.CPU); err != nil {
		return err
	}
	if opts.Parallel < 0 {
		return fmt.Errorf("dag: invalid test -parallel %d (must be >= 0)", opts.Parallel)
	}
	if s := strings.TrimSpace(opts.Timeout); s != "" {
		if _, err := time.ParseDuration(s); err != nil {
			return fmt.Errorf("dag: invalid test -timeout %q: %w", opts.Timeout, err)
		}
	}
	if err := validateShuffleOption(opts.Shuffle); err != nil {
		return err
	}
	if strings.TrimSpace(opts.Exec) != "" {
		if _, err := build.SplitFlagString(opts.Exec); err != nil {
			return fmt.Errorf("dag: invalid test -exec %q: %w", opts.Exec, err)
		}
	}
	return nil
}

func groupTestTargets(graph *packages.Graph) []*testTarget {
	if graph == nil {
		return nil
	}
	var order []*testTarget
	byPkg := make(map[string]*testTarget, len(graph.Roots))
	getOrCreate := func(pkgPath, dir, goVer string, isStd bool) *testTarget {
		if t, ok := byPkg[pkgPath]; ok {
			return t
		}
		t := &testTarget{
			pkgPath:   pkgPath,
			dir:       dir,
			goVersion: goVer,
			isStd:     isStd,
			baseNode:  graph.Node(pkgPath),
		}
		byPkg[pkgPath] = t
		order = append(order, t)
		return t
	}

	for _, root := range graph.Roots {
		if root == nil {
			continue
		}
		if !root.IsTest() {
			t := getOrCreate(root.PkgPath, root.Dir, root.GoVersion, root.IsStd())
			if root.ID == "command-line-arguments" && hasAnyTestGoFile(root.GoFiles) {
				t.internalNode = root
			} else {
				t.baseNode = root
			}
			continue
		}
		basePkg, isExternal := splitTestNodeID(root)
		t := getOrCreate(basePkg, root.Dir, root.GoVersion, root.IsStd())
		if isExternal {
			t.externalNode = root
		} else {
			t.internalNode = root
		}
	}
	return order
}

func splitTestNodeID(n *packages.GraphNode) (basePkg string, isExternal bool) {
	if idx := strings.LastIndex(n.ID, " ["); idx > 0 && strings.HasSuffix(n.ID, ".test]") {
		basePkg = n.ID[idx+2 : len(n.ID)-len(".test]")]
		return basePkg, n.PkgPath != basePkg
	}
	if strings.HasSuffix(n.PkgPath, "_test") {
		return strings.TrimSuffix(n.PkgPath, "_test"), true
	}
	return n.PkgPath, false
}

func hasAnyTestGoFile(files []string) bool {
	for _, f := range files {
		if strings.HasSuffix(filepath.Base(f), "_test.go") {
			return true
		}
	}
	return false
}

func loadTestHarnessGraph(
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveOverlay map[string][]byte,
	virtualDir string,
	needReflect bool,
) (*packages.Graph, error) {
	return loadTestHarnessGraphWithCover(cfg, spec, goTC, effectiveOverlay, virtualDir, needReflect, false, false)
}

func loadTestHarnessGraphWithCover(
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveOverlay map[string][]byte,
	virtualDir string,
	needReflect bool,
	needCover bool,
	needAtomic bool,
) (*packages.Graph, error) {
	var stub strings.Builder
	stub.WriteString("package main\n\nimport (\n")
	if needCover {
		stub.WriteString("\t_ \"fmt\"\n")
		stub.WriteString("\t_ \"io\"\n")
	}
	stub.WriteString("\t_ \"os\"\n")
	if needReflect {
		stub.WriteString("\t_ \"reflect\"\n")
	}
	if needAtomic {
		stub.WriteString("\t_ \"sync/atomic\"\n")
	}
	stub.WriteString("\t_ \"testing\"\n")
	stub.WriteString("\t_ \"testing/internal/testdeps\"\n")
	stub.WriteString(")\n\nfunc main() {}\n")

	ov := make(map[string][]byte, len(effectiveOverlay)+1)
	maps.Copy(ov, effectiveOverlay)
	ov[filepath.Join(virtualDir, "testmain.go")] = []byte(stub.String())

	pkgCfg := packages.Config{
		Dir:         cfg.Dir,
		Target:      spec,
		GoToolchain: goTC,
		BuildTags:   effectiveTestBuildTags(cfg.BuildTags, cfg.GCProfile, spec),
		ModMode:     cfg.ModMode,
		ModFile:     cfg.ModFile,
		ModCacheRW:  cfg.ModCacheRW,
		Overlay:     ov,
		CacheDir:    cfg.CacheDir,
	}
	return pkgCfg.LoadGraph(virtualDir)
}

func effectiveTestBuildTags(tags []string, gcProfile string, spec *target.Spec) []string {
	effGC := strings.TrimSpace(gcProfile)
	if effGC == "" && spec != nil {
		effGC = strings.TrimSpace(spec.GC)
	}
	if !strings.EqualFold(effGC, "bdwgc") || slices.Contains(tags, "llgo_bdwgc") ||
		(spec != nil && slices.Contains(spec.BuildTags, "llgo_bdwgc")) {
		return tags
	}
	out := make([]string, len(tags)+1)
	copy(out, tags)
	out[len(tags)] = "llgo_bdwgc"
	return out
}

func cloneGraphNodeCopy(n *packages.GraphNode) *packages.GraphNode {
	if n == nil {
		return nil
	}
	cp := *n
	cp.GoFiles = slices.Clone(n.GoFiles)
	cp.AsmFiles = slices.Clone(n.AsmFiles)
	cp.NativeFiles = slices.Clone(n.NativeFiles)
	cp.HeaderFiles = slices.Clone(n.HeaderFiles)
	cp.EmbedFiles = slices.Clone(n.EmbedFiles)
	cp.AsmGlobalDefs = slices.Clone(n.AsmGlobalDefs)
	cp.DarwinFramework = slices.Clone(n.DarwinFramework)
	cp.Imports = slices.Clone(n.Imports)
	if n.SourceOverlay != nil {
		cp.SourceOverlay = make(map[string][]byte, len(n.SourceOverlay))
		for k, v := range n.SourceOverlay {
			cp.SourceOverlay[k] = slices.Clone(v)
		}
	}
	return &cp
}

func assembleTestGraph(
	tgt *testTarget,
	testsGraph *packages.Graph,
	harnessGraph *packages.Graph,
	dt *discoveredTests,
	virtualDir string,
	testMainSrc []byte,
) (*packages.Graph, error) {
	if harnessGraph == nil || len(harnessGraph.Roots) == 0 {
		return nil, errors.New("missing harness graph root")
	}
	harnessRoot := harnessGraph.Roots[0]
	merged := make(map[string]*packages.GraphNode, len(harnessGraph.Nodes)+len(testsGraph.Nodes))

	copySubgraph := func(src *packages.Graph, startIDs []string) {
		queue := slices.Clone(startIDs)
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			if id == "" || merged[id] != nil {
				continue
			}
			node := src.Node(id)
			if node == nil {
				continue
			}
			merged[id] = cloneGraphNodeCopy(node)
			queue = append(queue, node.Imports...)
		}
	}

	copySubgraph(harnessGraph, harnessRoot.Imports)

	if tgt.internalNode != nil {
		inNode := cloneGraphNodeCopy(tgt.internalNode)
		inNode.ID = dt.InternalImportPath
		inNode.PkgPath = dt.InternalImportPath
		merged[inNode.ID] = inNode
		copySubgraph(testsGraph, inNode.Imports)
	}

	if tgt.externalNode != nil {
		exNode := cloneGraphNodeCopy(tgt.externalNode)
		exNode.ID = dt.ExternalImportPath
		exNode.PkgPath = dt.ExternalImportPath
		if tgt.pkgPath != dt.InternalImportPath {
			for i, imp := range exNode.Imports {
				if imp == tgt.pkgPath {
					exNode.Imports[i] = dt.InternalImportPath
				}
			}
		}
		merged[exNode.ID] = exNode
		copySubgraph(testsGraph, exNode.Imports)
	}

	testMainPath := filepath.Join(virtualDir, "_testmain.go")
	mainNode := cloneGraphNodeCopy(harnessRoot)
	mainNode.ID = tgt.pkgPath + ".test"
	mainNode.PkgPath = tgt.pkgPath + ".test"
	mainNode.Name = "main"
	mainNode.Dir = virtualDir
	mainNode.GoFiles = []string{testMainPath}
	mainNode.SourceOverlay = map[string][]byte{testMainPath: slices.Clone(testMainSrc)}
	mainImports := slices.Clone(harnessRoot.Imports)
	if dt.ImportTest {
		mainImports = append(mainImports, dt.InternalImportPath)
	}
	if dt.ImportXtest {
		mainImports = append(mainImports, dt.ExternalImportPath)
	}
	slices.Sort(mainImports)
	mainNode.Imports = slices.Compact(mainImports)
	merged[mainNode.ID] = mainNode

	g := &packages.Graph{
		Roots: []*packages.GraphNode{mainNode},
		Nodes: merged,
	}
	if err := checkTestGraphAcyclic(g); err != nil {
		return nil, err
	}
	return g, nil
}

func checkTestGraphAcyclic(g *packages.Graph) error {
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := make(map[string]int, len(g.Nodes))
	var stack []string
	var dfs func(id string) error
	dfs = func(id string) error {
		switch state[id] {
		case done:
			return nil
		case visiting:
			return fmt.Errorf("import cycle not allowed in test: %s -> %s", strings.Join(stack, " -> "), id)
		}
		n := g.Nodes[id]
		if n == nil {
			return nil
		}
		state[id] = visiting
		stack = append(stack, id)
		for _, dep := range n.Imports {
			if err := dfs(dep); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		state[id] = done
		return nil
	}
	for _, root := range g.Roots {
		if root != nil {
			if err := dfs(root.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveTestOutputPath(cfg build.Config, tgt *testTarget, spec *target.Spec, multiPkg bool) (outPath, tmpDir string, keep bool, err error) {
	base := path.Base(tgt.pkgPath)
	if base == "" || base == "." || base == "/" || base == "command-line-arguments" {
		base = filepath.Base(tgt.dir)
	}
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = "pkg"
	}
	binName := testArtifactFileName(base, cfg.Mode, spec)

	if cfg.OutputPath != "" {
		p := cfg.OutputPath
		endsWithSep := strings.HasSuffix(p, "/") || strings.HasSuffix(p, string(filepath.Separator))
		if !filepath.IsAbs(p) && cfg.Dir != "" {
			p = filepath.Join(cfg.Dir, p)
		}
		isDirTarget := endsWithSep
		if !isDirTarget {
			if st, serr := os.Stat(p); serr == nil && st.IsDir() {
				isDirTarget = true
			}
		}
		if isDirTarget {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return "", "", false, fmt.Errorf("dag: create test output dir %q: %w", p, err)
			}
			p = filepath.Join(p, binName)
		} else if multiPkg {
			return "", "", false, errors.New("dag: cannot use -o flag with multiple packages")
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", "", false, fmt.Errorf("dag: resolve test output path %q: %w", p, err)
		}
		return abs, "", true, nil
	}

	if cfg.Test.CompileOnly {
		dir := cfg.Dir
		if dir == "" {
			dir = "."
		}
		abs, err := filepath.Abs(filepath.Join(dir, binName))
		if err != nil {
			return "", "", false, fmt.Errorf("dag: resolve test binary path: %w", err)
		}
		return abs, "", true, nil
	}

	tmpDir, err = os.MkdirTemp("", "llgo-test-*")
	if err != nil {
		return "", "", false, fmt.Errorf("dag: create temp test dir: %w", err)
	}
	return filepath.Join(tmpDir, binName), tmpDir, false, nil
}

func testBuildModeName(mode build.BuildMode) string {
	switch mode {
	case build.ModeCArchive:
		return "c-archive"
	case build.ModeCShared:
		return "c-shared"
	case build.ModePlugin:
		return "plugin"
	default:
		return "exe"
	}
}

func testArtifactFileName(base string, mode build.BuildMode, spec *target.Spec) string {
	switch mode {
	case build.ModeCArchive:
		return "lib" + base + ".test.a"
	case build.ModeCShared:
		switch {
		case spec != nil && spec.IsDarwin():
			return "lib" + base + ".test.dylib"
		case spec != nil && spec.IsWindows():
			return "lib" + base + ".test.dll"
		default:
			return "lib" + base + ".test.so"
		}
	case build.ModePlugin:
		switch {
		case spec != nil && spec.IsDarwin():
			return base + ".test.dylib"
		case spec != nil && spec.IsWindows():
			return base + ".test.dll"
		default:
			return base + ".test.so"
		}
	default:
		name := base + ".test"
		if spec != nil && spec.IsWindows() {
			name += ".exe"
		}
		return name
	}
}

func buildTestBinaryArgs(opts build.TestOptions) []string {
	return buildTestBinaryArgsForDir(opts, "")
}
