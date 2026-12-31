package packages

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/toolchain"
)

// LoadGraph resolves the workspace/module/file DAG WITHOUT retaining ASTs or types.Info.
// internal/dag consumes LoadGraph to stream Stage 1 -> Stage 2 and free ASTs per package.
// When Config.GoToolchain is supplied (or GOROOT is explicitly configured), it executes
// strictly in-process in pure Go with zero `go` subprocesses and zero LLVM probing.
func (c *Config) LoadGraph(patterns ...string) (*Graph, error) {
	if c == nil {
		c = &Config{}
	}
	goTC := c.GoToolchain
	if goTC == nil {
		var err error
		goTC, err = toolchain.ResolveGo(toolchain.GoOptions{})
		if err != nil {
			return nil, fmt.Errorf("packages: resolve Go toolchain: %w", err)
		}
	}

	ws, err := loadWorkspace(c, goTC.GOROOT, goTC.Minor)
	if err != nil {
		return nil, err
	}
	bc := newBuildContext(c, goTC.Minor)
	ws.dirExists = bc.hasOverlayInDir

	if len(patterns) == 0 {
		patterns = []string{"."}
	}

	loader := &graphLoader{
		cfg:      c,
		ws:       ws,
		bc:       bc,
		stdCache: openStdScanCache(c.CacheDir, goTC, bc),
		nodes:    make(map[string]*GraphNode),
		pending:  make(map[string]*resolvedPkg),
	}
	defer loader.stdCache.flushDisk()

	var roots []*GraphNode
	seenRoot := make(map[string]bool)
	addRoot := func(n *GraphNode) {
		if n != nil && !seenRoot[n.ID] {
			seenRoot[n.ID] = true
			roots = append(roots, n)
		}
	}

	// Ad-hoc .go file list (e.g. `llgo build foo.go bar.go`).
	if allGoFilePatterns(patterns) {
		n, err := loader.loadExplicitGoFiles(patterns)
		if err != nil {
			return nil, err
		}
		addRoot(n)
	} else {
		rootSpecs, err := loader.expandPatterns(patterns)
		if err != nil {
			return nil, err
		}
		for _, rs := range rootSpecs {
			loaded, err := loader.loadRootPkg(rs)
			if err != nil {
				return nil, err
			}
			for _, n := range loaded {
				addRoot(n)
			}
		}
	}

	// Resolve and scan all queued transitive dependencies in parallel using a
	// deadlock-free BFS worker pool (workers never wait on other packages, so
	// cyclic import graphs terminate cleanly and are caught by checkGraphAcyclic).
	if err := loader.drainDeps(); err != nil {
		return nil, err
	}

	g := &Graph{
		Roots: roots,
		Nodes: loader.nodes,
	}
	// Verify graph acyclicity up front so downstream stages receive a strict DAG.
	if err := checkGraphAcyclic(g); err != nil {
		return nil, err
	}
	return g, nil
}

// Load resolves and populates packages according to c.Mode for external tooling
// (IDEs, LSPs, xgo, llcppg) with zero LLVM probing and zero `go` subprocesses
// whenever Config.GoToolchain (or GOROOT) is supplied (when Config.GoToolchain
// is nil and GOROOT is unset, toolchain.ResolveGo may fall back to `go env GOROOT`
// once).
func (c *Config) Load(patterns ...string) ([]*Package, error) {
	if c == nil {
		c = &Config{}
	}
	if c.Mode&(NeedDirectives|NeedTypes|NeedEmbed) != 0 {
		return nil, fmt.Errorf("packages: LoadMode NeedDirectives/NeedTypes/NeedEmbed requires Stage 1 directive/types/embed assembly")
	}

	g, err := c.LoadGraph(patterns...)
	if err != nil {
		return nil, err
	}

	var goMinor int = 24
	if c.GoToolchain != nil && c.GoToolchain.Minor >= 24 {
		goMinor = c.GoToolchain.Minor
	}
	bc := newBuildContext(c, goMinor)

	fset := token.NewFileSet()
	pkgs := make([]*Package, 0, len(g.Roots))
	for _, root := range g.Roots {
		p := &Package{
			GraphNode: cloneGraphNode(root),
		}
		if c.Mode&NeedSyntax != 0 {
			p.Fset = fset
			p.Syntax = make([]*ast.File, 0, len(root.GoFiles))
			for _, gf := range root.GoFiles {
				src, err := readNodeSource(root, bc, gf)
				if err != nil {
					return nil, fmt.Errorf("packages: read %s: %w", gf, err)
				}
				af, err := parser.ParseFile(fset, gf, src, parser.ParseComments)
				if err != nil {
					return nil, fmt.Errorf("packages: parse %s: %w", gf, err)
				}
				p.Syntax = append(p.Syntax, af)
			}
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

func readNodeSource(n *GraphNode, bc *buildContext, filePath string) ([]byte, error) {
	if n != nil && n.SourceOverlay != nil {
		if data, ok := n.SourceOverlay[filePath]; ok {
			return data, nil
		}
		if data, ok := n.SourceOverlay[filepath.Clean(filePath)]; ok {
			return data, nil
		}
	}
	return bc.readFile(filePath)
}

func cloneGraphNode(n *GraphNode) GraphNode {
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
	return cp
}

type graphLoader struct {
	cfg      *Config
	ws       *workspace
	bc       *buildContext
	stdCache *stdScanCache
	nodes    map[string]*GraphNode
	pending  map[string]*resolvedPkg
	queue    []*resolvedPkg
}

func (l *graphLoader) scanDepDir(rp *resolvedPkg) (*scannedDir, error) {
	if rp.isStd && l.stdCache != nil {
		if sd, hit := l.stdCache.lookup(rp.dir, l.bc); hit {
			return sd, nil
		}
	}
	sd, err := l.bc.scanDir(rp.dir, false)
	if err != nil {
		return nil, err
	}
	if rp.isStd && l.stdCache != nil {
		l.stdCache.store(rp.dir, l.bc, sd)
	}
	return sd, nil
}

func trimRecursivePattern(pat string) (string, bool) {
	if pat == "..." {
		return ".", true
	}
	if strings.HasSuffix(pat, "/...") {
		base := strings.TrimSuffix(pat, "/...")
		if base == "" {
			return "/", true
		}
		return base, true
	}
	if strings.HasSuffix(pat, `\...`) {
		base := strings.TrimSuffix(pat, `\...`)
		if base == "" {
			return `\`, true
		}
		if len(base) == 2 && base[1] == ':' {
			base += `\`
		}
		return base, true
	}
	return pat, false
}

func (l *graphLoader) expandPatterns(patterns []string) ([]*resolvedPkg, error) {
	var out []*resolvedPkg
	seenDir := make(map[string]bool)
	add := func(rp *resolvedPkg) {
		if rp != nil && !seenDir[rp.dir] {
			seenDir[rp.dir] = true
			out = append(out, rp)
		}
	}

	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		switch basePat, recursive := trimRecursivePattern(pat); {
		case recursive:
			var baseDir string
			var modRoot string
			if strings.HasPrefix(basePat, ".") || filepath.IsAbs(basePat) {
				if filepath.IsAbs(basePat) {
					baseDir = filepath.Clean(basePat)
				} else {
					baseDir = filepath.Clean(filepath.Join(l.ws.dir, basePat))
				}
				if l.ws.mainMod != nil && (baseDir == l.ws.mainMod.dir || isSubpath(l.ws.mainMod.dir, baseDir)) {
					modRoot = l.ws.mainMod.dir
				}
			} else {
				rp, err := l.ws.resolveImport(basePat, "", false)
				if err != nil {
					return nil, err
				}
				baseDir = rp.dir
				modRoot = rp.dir
			}
			dirs, err := l.walkPackageDirs(baseDir, modRoot)
			if err != nil {
				return nil, err
			}
			if len(dirs) == 0 {
				return nil, fmt.Errorf("packages: pattern %q matched no packages", pat)
			}
			for _, d := range dirs {
				rp, err := l.ws.resolveLocalDir(d)
				if err != nil {
					return nil, err
				}
				add(rp)
			}

		case strings.HasPrefix(pat, ".") || filepath.IsAbs(pat):
			var targetDir string
			if filepath.IsAbs(pat) {
				targetDir = filepath.Clean(pat)
			} else {
				targetDir = filepath.Clean(filepath.Join(l.ws.dir, pat))
			}
			if !isDir(targetDir) && !l.bc.hasOverlayInDir(targetDir) {
				return nil, fmt.Errorf("packages: directory %s does not exist", targetDir)
			}
			rp, err := l.ws.resolveLocalDir(targetDir)
			if err != nil {
				return nil, err
			}
			add(rp)

		default:
			rp, err := l.ws.resolveImport(pat, "", false)
			if err != nil {
				return nil, err
			}
			add(rp)
		}
	}
	return out, nil
}

func (l *graphLoader) walkPackageDirs(baseDir, modRoot string) ([]string, error) {
	var dirs []string
	cleanBase := filepath.Clean(baseDir)
	err := filepath.WalkDir(cleanBase, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() {
			return nil
		}
		if p != cleanBase {
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" {
				return fs.SkipDir
			}
			// Do not cross into a nested submodule with its own go.mod.
			if p != modRoot {
				if _, merr := os.Stat(filepath.Join(p, "go.mod")); merr == nil {
					return fs.SkipDir
				}
			}
		}
		sd, serr := l.bc.scanDir(p, l.cfg.Tests)
		if serr != nil {
			return serr
		}
		if len(sd.goFiles) > 0 || (l.cfg.Tests && (len(sd.testGoFiles) > 0 || len(sd.xTestGoFiles) > 0)) {
			dirs = append(dirs, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(dirs)
	return dirs, nil
}

func (l *graphLoader) loadRootPkg(rp *resolvedPkg) ([]*GraphNode, error) {
	sd, err := l.bc.scanDir(rp.dir, l.cfg.Tests)
	if err != nil {
		return nil, err
	}
	if len(sd.goFiles) == 0 && (!l.cfg.Tests || (len(sd.testGoFiles) == 0 && len(sd.xTestGoFiles) == 0)) {
		return nil, fmt.Errorf("packages: no buildable Go source files in %s", rp.dir)
	}

	var roots []*GraphNode
	if !l.cfg.Tests {
		n, err := l.registerBaseNode(rp, sd)
		if err != nil {
			return nil, err
		}
		return []*GraphNode{n}, nil
	}

	// Tests == true:
	// 1. Register base non-test package if it has non-test files (so external _test
	//    packages or dependents can import it without colliding with test files).
	var baseNode *GraphNode
	if len(sd.goFiles) > 0 {
		baseNode, err = l.registerBaseNode(rp, sd)
		if err != nil {
			return nil, err
		}
	}

	// 2. Internal test variant (merges non-test GoFiles + internal *_test.go).
	if len(sd.testGoFiles) > 0 {
		testID := rp.pkgPath + " [" + rp.pkgPath + ".test]"
		allGo := append(slices.Clone(sd.goFiles), sd.testGoFiles...)
		slices.Sort(allGo)
		allImps := mergeSorted(sd.imports, sd.testImports)
		depIDs, err := l.loadImports(allImps, rp.pkgPath, rp.isStd)
		if err != nil {
			return nil, err
		}
		testEmbeds := mergeSorted(sd.embedFiles, sd.testEmbedFiles)
		tn := &GraphNode{
			ID:              testID,
			PkgPath:         rp.pkgPath,
			Name:            sd.pkgName,
			Dir:             rp.dir,
			GoVersion:       rp.goVersion,
			GoFiles:         allGo,
			SourceOverlay:   l.bc.nodeSourceOverlay(rp.dir, [][]string{allGo, sd.asmFiles, sd.nativeFiles, sd.headerFiles}, testEmbeds),
			AsmFiles:        slices.Clone(sd.asmFiles),
			NativeFiles:     slices.Clone(sd.nativeFiles),
			HeaderFiles:     slices.Clone(sd.headerFiles),
			EmbedFiles:      testEmbeds,
			AsmGlobalDefs:   slices.Clone(sd.asmGlobalDefs),
			DarwinFramework: slices.Clone(sd.darwinFwks),
			Imports:         depIDs,
			scope:           classifyPackageScope(rp.pkgPath, rp.isStd),
			hasImportC:      sd.hasImportC || sd.testHasImportC,
			isTestPkg:       true,
			isStd:           rp.isStd,
		}
		l.nodes[tn.ID] = tn
		roots = append(roots, tn)
	} else if baseNode != nil && len(sd.xTestGoFiles) == 0 {
		roots = append(roots, baseNode)
	}

	// 3. External test package (`package foo_test`).
	if len(sd.xTestGoFiles) > 0 {
		xPkgPath := rp.pkgPath + "_test"
		xID := xPkgPath + " [" + rp.pkgPath + ".test]"
		depIDs, err := l.loadImports(sd.xTestImports, xPkgPath, rp.isStd)
		if err != nil {
			return nil, err
		}
		xGo := slices.Clone(sd.xTestGoFiles)
		xEmbeds := slices.Clone(sd.xTestEmbedFiles)
		xn := &GraphNode{
			ID:            xID,
			PkgPath:       xPkgPath,
			Name:          sd.xTestName,
			Dir:           rp.dir,
			GoVersion:     rp.goVersion,
			GoFiles:       xGo,
			SourceOverlay: l.bc.nodeSourceOverlay(rp.dir, [][]string{xGo}, xEmbeds),
			EmbedFiles:    xEmbeds,
			Imports:       depIDs,
			scope:         classifyPackageScope(xPkgPath, rp.isStd),
			hasImportC:    sd.xHasImportC,
			isTestPkg:     true,
			isStd:         rp.isStd,
		}
		l.nodes[xn.ID] = xn
		roots = append(roots, xn)
	}

	return roots, nil
}

func (l *graphLoader) enqueueDep(rp *resolvedPkg) {
	if rp == nil || l.nodes[rp.pkgPath] != nil || l.pending[rp.pkgPath] != nil {
		return
	}
	l.pending[rp.pkgPath] = rp
	l.queue = append(l.queue, rp)
}

func (l *graphLoader) registerBaseNode(rp *resolvedPkg, sd *scannedDir) (*GraphNode, error) {
	if existing := l.nodes[rp.pkgPath]; existing != nil {
		return existing, nil
	}
	depIDs, err := l.loadImports(sd.imports, rp.pkgPath, rp.isStd)
	if err != nil {
		return nil, err
	}
	goFiles := slices.Clone(sd.goFiles)
	embeds := slices.Clone(sd.embedFiles)
	n := &GraphNode{
		ID:              rp.pkgPath,
		PkgPath:         rp.pkgPath,
		Name:            sd.pkgName,
		Dir:             rp.dir,
		GoVersion:       rp.goVersion,
		GoFiles:         goFiles,
		SourceOverlay:   l.bc.nodeSourceOverlay(rp.dir, [][]string{goFiles, sd.asmFiles, sd.nativeFiles, sd.headerFiles}, embeds),
		AsmFiles:        slices.Clone(sd.asmFiles),
		NativeFiles:     slices.Clone(sd.nativeFiles),
		HeaderFiles:     slices.Clone(sd.headerFiles),
		EmbedFiles:      embeds,
		AsmGlobalDefs:   slices.Clone(sd.asmGlobalDefs),
		DarwinFramework: slices.Clone(sd.darwinFwks),
		Imports:         depIDs,
		scope:           classifyPackageScope(rp.pkgPath, rp.isStd),
		hasImportC:      sd.hasImportC,
		isStd:           rp.isStd,
	}
	l.nodes[n.ID] = n
	return n, nil
}

func (l *graphLoader) loadImports(imports []string, fromPkgPath string, fromIsStd bool) ([]string, error) {
	if len(imports) == 0 {
		return nil, nil
	}
	depIDs := make([]string, 0, len(imports))
	seen := make(map[string]bool, len(imports))
	for _, imp := range imports {
		rp, err := l.ws.resolveImport(imp, fromPkgPath, fromIsStd)
		if err != nil {
			return nil, err
		}
		if !seen[rp.pkgPath] {
			seen[rp.pkgPath] = true
			depIDs = append(depIDs, rp.pkgPath)
		}
		l.enqueueDep(rp)
	}
	slices.Sort(depIDs)
	return depIDs, nil
}

// drainDeps scans queued transitive dependency directories concurrently in BFS
// waves. Each worker performs pure directory scanning with zero inter-package
// waiting, preventing deadlock on cyclic imports while saturating host cores.
func (l *graphLoader) drainDeps() error {
	workers := runtime.GOMAXPROCS(0)
	if workers > 6 {
		workers = 6 // Cap filesystem scan fan-out to avoid VFS lock contention
	}
	if workers < 1 {
		workers = 1
	}
	type scanResult struct {
		rp  *resolvedPkg
		sd  *scannedDir
		err error
	}
	for len(l.queue) > 0 {
		wave := l.queue
		l.queue = nil
		results := make([]scanResult, len(wave))
		if len(wave) == 1 || workers == 1 {
			for i, rp := range wave {
				sd, err := l.scanDepDir(rp)
				results[i] = scanResult{rp: rp, sd: sd, err: err}
			}
		} else {
			nWorkers := workers
			if nWorkers > len(wave) {
				nWorkers = len(wave)
			}
			jobs := make(chan int, len(wave))
			for i := range wave {
				jobs <- i
			}
			close(jobs)
			var wg sync.WaitGroup
			wg.Add(nWorkers)
			for range nWorkers {
				go func() {
					defer wg.Done()
					for idx := range jobs {
						rp := wave[idx]
						sd, err := l.scanDepDir(rp)
						results[idx] = scanResult{rp: rp, sd: sd, err: err}
					}
				}()
			}
			wg.Wait()
		}
		for _, res := range results {
			delete(l.pending, res.rp.pkgPath)
			if res.err != nil {
				return res.err
			}
			if len(res.sd.goFiles) == 0 {
				return fmt.Errorf("packages: no buildable Go source files in %s (package %q)", res.rp.dir, res.rp.pkgPath)
			}
			if _, err := l.registerBaseNode(res.rp, res.sd); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l *graphLoader) loadExplicitGoFiles(files []string) (*GraphNode, error) {
	fset := token.NewFileSet()
	goFiles := make([]string, 0, len(files))
	impSet := make(map[string]bool)
	pkgName := ""
	hasImportC := false
	var dir string

	for _, f := range files {
		abs := f
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(l.ws.dir, abs)
		}
		abs = filepath.Clean(abs)
		if dir == "" {
			dir = filepath.Dir(abs)
		}
		src, err := l.bc.readFile(abs)
		if err != nil {
			return nil, fmt.Errorf("packages: read %s: %w", abs, err)
		}
		af, err := parser.ParseFile(fset, abs, src, parser.ImportsOnly)
		if err != nil {
			return nil, fmt.Errorf("packages: parse %s: %w", abs, err)
		}
		if af.Name != nil {
			if pkgName == "" {
				pkgName = af.Name.Name
			} else if pkgName != af.Name.Name {
				return nil, fmt.Errorf("packages: conflicting packages %s and %s in file list", pkgName, af.Name.Name)
			}
		}
		for _, ispec := range af.Imports {
			ip := strings.Trim(ispec.Path.Value, `"`)
			if ip == "C" {
				hasImportC = true
			} else if ip != "" {
				impSet[ip] = true
			}
		}
		goFiles = append(goFiles, abs)
	}
	slices.Sort(goFiles)
	depIDs, err := l.loadImports(sortedKeys(impSet), "command-line-arguments", false)
	if err != nil {
		return nil, err
	}
	n := &GraphNode{
		ID:            "command-line-arguments",
		PkgPath:       "command-line-arguments",
		Name:          pkgName,
		Dir:           dir,
		GoVersion:     defaultGoVersion(l.ws.goMinor),
		GoFiles:       goFiles,
		Imports:       depIDs,
		SourceOverlay: l.bc.nodeSourceOverlay(dir, [][]string{goFiles}, nil),
		scope:         directive.ScopeUser,
		hasImportC:    hasImportC,
	}
	l.nodes[n.ID] = n
	return n, nil
}

func allGoFilePatterns(patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	for _, p := range patterns {
		if !strings.HasSuffix(p, ".go") {
			return false
		}
	}
	return true
}

func mergeSorted(a, b []string) []string {
	if len(a) == 0 {
		return slices.Clone(b)
	}
	if len(b) == 0 {
		return slices.Clone(a)
	}
	out := make([]string, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	slices.Sort(out)
	return slices.Compact(out)
}

func checkGraphAcyclic(g *Graph) error {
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
			return fmt.Errorf("packages: import cycle detected: %s -> %s", strings.Join(stack, " -> "), id)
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
