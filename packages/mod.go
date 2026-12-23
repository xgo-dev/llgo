package packages

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

type moduleEntry struct {
	path      string // Canonical module path (e.g. "example.com/app")
	dir       string // Cleaned absolute root directory of this module
	goVersion string // Normalized "go1.XX" (e.g. "go1.27")
}

type replaceTarget struct {
	localDir string // Non-empty when replacing with a local directory
	modPath  string // Non-empty when replacing with a module@version in GOMODCACHE
	version  string
}

type workspace struct {
	dir        string // Cleaned absolute working directory
	goroot     string // Resolved GOROOT
	goMinor    int    // Resolved Go toolchain minor version
	modMode    string // "" | "readonly" | "vendor" | "mod"
	modCache   string // Resolved GOMODCACHE
	workDir    string // Non-empty when go.work is active
	mainMod    *moduleEntry
	modules    []*moduleEntry             // Workspace / main modules (longest path match first)
	requires   map[string]string          // module path -> selected version (MVS)
	replaces   map[string]replaceTarget   // old module path -> replacement (unversioned)
	verReplace map[string]replaceTarget   // oldPath+"@"+oldVer -> replacement (versioned)
	excludes   map[string]bool            // modPath+"@"+ver -> excluded
	vendorDir  string                     // Non-empty when vendor mode is active
	vendorPkgs map[string]*vendorPkgEntry // importPath -> vendor metadata
	dirExists  func(string) bool          // Optional overlay-aware directory existence check
}

func (ws *workspace) hasDir(dir string) bool {
	if isDir(dir) {
		return true
	}
	return ws != nil && ws.dirExists != nil && ws.dirExists(dir)
}

type vendorPkgEntry struct {
	modPath   string
	goVersion string
	dir       string
}

func loadWorkspace(cfg *Config, goroot string, goMinor int) (*workspace, error) {
	wd := cfg.Dir
	if wd == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("packages: getwd: %w", err)
		}
	}
	absWD, err := filepath.Abs(wd)
	if err != nil {
		return nil, fmt.Errorf("packages: abs dir %q: %w", wd, err)
	}
	absWD = filepath.Clean(absWD)

	ws := &workspace{
		dir:        absWD,
		goroot:     goroot,
		goMinor:    goMinor,
		modMode:    strings.TrimSpace(cfg.ModMode),
		modCache:   resolveGoModCache(),
		requires:   make(map[string]string),
		replaces:   make(map[string]replaceTarget),
		verReplace: make(map[string]replaceTarget),
		excludes:   make(map[string]bool),
	}

	// 1. Discover enclosing go.work unless -modfile is explicitly provided or GOWORK=off.
	var workFile string
	if cfg.ModFile == "" {
		workFile = findGoWork(absWD)
	}

	// 2. Discover go.mod (explicit -modfile or walking upward from absWD).
	if cfg.ModFile != "" {
		modPath := cfg.ModFile
		if !filepath.IsAbs(modPath) {
			modPath = filepath.Join(absWD, modPath)
		}
		modPath = filepath.Clean(modPath)
		m, err := ws.parseAndAddGoMod(filepath.Dir(modPath), modPath, true)
		if err != nil {
			return nil, err
		}
		ws.mainMod = m
	} else {
		if modDir, ok := findEnclosingFile(absWD, "go.mod"); ok {
			m, err := ws.parseAndAddGoMod(modDir, filepath.Join(modDir, "go.mod"), true)
			if err != nil {
				return nil, err
			}
			ws.mainMod = m
		}
	}

	// 3. Parse go.work if active.
	if workFile != "" {
		if err := ws.loadGoWork(workFile); err != nil {
			return nil, err
		}
	}

	// 4. Sort workspace/main modules by descending path length for longest-prefix match.
	slices.SortFunc(ws.modules, func(a, b *moduleEntry) int {
		if len(a.path) != len(b.path) {
			return len(b.path) - len(a.path)
		}
		return strings.Compare(a.path, b.path)
	})

	// 5. Configure vendor mode (-mod=vendor or auto-vendor when vendor/modules.txt exists
	//    on the main module and no go.work workspace is active).
	if err := ws.maybeLoadVendor(); err != nil {
		return nil, err
	}

	// 6. Run pure-Go MVS transitive requirement discovery over GOMODCACHE.
	if ws.vendorDir == "" {
		ws.loadTransitiveMVS()
	}

	return ws, nil
}

func (ws *workspace) parseAndAddGoMod(modDir, modFilePath string, primary bool) (*moduleEntry, error) {
	raw, err := os.ReadFile(modFilePath)
	if err != nil {
		return nil, fmt.Errorf("packages: read %s: %w", modFilePath, err)
	}
	mf, err := modfile.Parse(modFilePath, raw, nil)
	if err != nil {
		return nil, fmt.Errorf("packages: parse %s: %w", modFilePath, err)
	}
	if mf.Module == nil || mf.Module.Mod.Path == "" {
		return nil, fmt.Errorf("packages: %s missing module directive", modFilePath)
	}

	goVer := defaultGoVersion(ws.goMinor)
	if mf.Go != nil && mf.Go.Version != "" {
		goVer = normalizeGoVersion(mf.Go.Version)
	}
	cleanDir := filepath.Clean(modDir)
	entry := &moduleEntry{
		path:      mf.Module.Mod.Path,
		dir:       cleanDir,
		goVersion: goVer,
	}

	// Avoid duplicate registration of the same module path.
	exists := false
	for _, m := range ws.modules {
		if m.path == entry.path && m.dir == entry.dir {
			exists = true
			break
		}
	}
	if !exists {
		ws.modules = append(ws.modules, entry)
	}

	for _, ex := range mf.Exclude {
		ws.excludes[ex.Mod.Path+"@"+ex.Mod.Version] = true
	}
	for _, req := range mf.Require {
		ws.addRequire(req.Mod.Path, req.Mod.Version)
	}
	if primary || ws.workDir != "" {
		for _, rep := range mf.Replace {
			ws.addReplace(cleanDir, rep.Old, rep.New, false)
		}
	}
	return entry, nil
}

func (ws *workspace) loadGoWork(workPath string) error {
	raw, err := os.ReadFile(workPath)
	if err != nil {
		return fmt.Errorf("packages: read %s: %w", workPath, err)
	}
	wf, err := modfile.ParseWork(workPath, raw, nil)
	if err != nil {
		return fmt.Errorf("packages: parse %s: %w", workPath, err)
	}
	ws.workDir = filepath.Clean(filepath.Dir(workPath))
	for _, u := range wf.Use {
		uDir := u.Path
		if !filepath.IsAbs(uDir) {
			uDir = filepath.Join(ws.workDir, uDir)
		}
		uDir = filepath.Clean(uDir)
		m, err := ws.parseAndAddGoMod(uDir, filepath.Join(uDir, "go.mod"), false)
		if err != nil {
			return err
		}
		if ws.mainMod == nil && (ws.dir == uDir || isSubpath(uDir, ws.dir)) {
			ws.mainMod = m
		}
	}
	// go.work replace directives override module-level replaces.
	for _, rep := range wf.Replace {
		ws.addReplace(ws.workDir, rep.Old, rep.New, true)
	}
	return nil
}

func (ws *workspace) addRequire(modPath, ver string) {
	if modPath == "" || ver == "" {
		return
	}
	if ws.excludes[modPath+"@"+ver] {
		return
	}
	cur, ok := ws.requires[modPath]
	if !ok || semver.Compare(ver, cur) > 0 {
		ws.requires[modPath] = ver
	}
}

func (ws *workspace) addReplace(baseDir string, oldMod, newMod module.Version, override bool) {
	var rt replaceTarget
	if newMod.Version == "" {
		dir := newMod.Path
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(baseDir, dir)
		}
		rt.localDir = filepath.Clean(dir)
	} else {
		rt.modPath = newMod.Path
		rt.version = newMod.Version
	}
	if oldMod.Version != "" {
		key := oldMod.Path + "@" + oldMod.Version
		if override || ws.verReplace[key] == (replaceTarget{}) {
			ws.verReplace[key] = rt
		}
	} else {
		if override || ws.replaces[oldMod.Path] == (replaceTarget{}) {
			ws.replaces[oldMod.Path] = rt
		}
	}
}

func (ws *workspace) maybeLoadVendor() error {
	if ws.modMode == "readonly" || ws.modMode == "mod" {
		return nil
	}
	if ws.workDir != "" && ws.modMode != "vendor" {
		return nil
	}
	var vendorRoot string
	if ws.workDir != "" {
		vendorRoot = filepath.Join(ws.workDir, "vendor")
	} else if ws.mainMod != nil {
		vendorRoot = filepath.Join(ws.mainMod.dir, "vendor")
	}
	if vendorRoot == "" {
		if ws.modMode == "vendor" {
			return fmt.Errorf("packages: -mod=vendor requested but no go.mod or go.work found")
		}
		return nil
	}
	modTxt := filepath.Join(vendorRoot, "modules.txt")
	f, err := os.Open(modTxt)
	if err != nil {
		if ws.modMode == "vendor" {
			return fmt.Errorf("packages: -mod=vendor requested but %s not found: %w", modTxt, err)
		}
		return nil
	}
	defer f.Close()

	ws.vendorDir = vendorRoot
	ws.vendorPkgs = make(map[string]*vendorPkgEntry)
	var curMod string
	curGoVer := defaultGoVersion(ws.goMinor)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			for _, tok := range strings.Split(strings.TrimPrefix(line, "## "), ";") {
				tok = strings.TrimSpace(tok)
				if strings.HasPrefix(tok, "go ") {
					curGoVer = normalizeGoVersion(strings.TrimSpace(strings.TrimPrefix(tok, "go ")))
				}
			}
			continue
		}
		if strings.HasPrefix(line, "# ") {
			fields := strings.Fields(strings.TrimPrefix(line, "# "))
			if len(fields) >= 1 {
				curMod = fields[0]
				curGoVer = defaultGoVersion(ws.goMinor)
			}
			continue
		}
		if !strings.HasPrefix(line, "#") && curMod != "" {
			if err := validateImportPath(line); err != nil {
				return fmt.Errorf("packages: invalid vendor/modules.txt package path %q: %w", line, err)
			}
			pkgDir := filepath.Join(vendorRoot, filepath.FromSlash(line))
			if !isSubpath(vendorRoot, pkgDir) {
				return fmt.Errorf("packages: vendor/modules.txt path %q escapes vendor directory", line)
			}
			ws.vendorPkgs[line] = &vendorPkgEntry{
				modPath:   curMod,
				goVersion: curGoVer,
				dir:       pkgDir,
			}
		}
	}
	return sc.Err()
}

func (ws *workspace) loadTransitiveMVS() {
	if len(ws.requires) == 0 && len(ws.replaces) == 0 && len(ws.verReplace) == 0 {
		return
	}
	type item struct {
		key string
		dir string
	}
	var queue []item
	enqueueMod := func(mp, ver string) {
		if rep, ok := ws.lookupReplace(mp, ver); ok {
			if rep.localDir != "" {
				queue = append(queue, item{key: "dir:" + filepath.Clean(rep.localDir), dir: filepath.Clean(rep.localDir)})
				return
			}
			mp, ver = rep.modPath, rep.version
		}
		if dir, ok := ws.modCacheDir(mp, ver); ok {
			queue = append(queue, item{key: mp + "@" + ver, dir: dir})
		}
	}

	for mp, ver := range ws.requires {
		enqueueMod(mp, ver)
	}
	// Also inspect replaced modules whose replace target may introduce transitive
	// requirements not declared directly in the main go.mod.
	for _, rep := range ws.replaces {
		if rep.localDir != "" {
			queue = append(queue, item{key: "dir:" + filepath.Clean(rep.localDir), dir: filepath.Clean(rep.localDir)})
		} else if dir, ok := ws.modCacheDir(rep.modPath, rep.version); ok {
			queue = append(queue, item{key: rep.modPath + "@" + rep.version, dir: dir})
		}
	}
	for _, rep := range ws.verReplace {
		if rep.localDir != "" {
			queue = append(queue, item{key: "dir:" + filepath.Clean(rep.localDir), dir: filepath.Clean(rep.localDir)})
		} else if dir, ok := ws.modCacheDir(rep.modPath, rep.version); ok {
			queue = append(queue, item{key: rep.modPath + "@" + rep.version, dir: dir})
		}
	}

	visited := make(map[string]bool, len(queue)*2)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if visited[cur.key] || cur.dir == "" {
			continue
		}
		visited[cur.key] = true
		goModPath := filepath.Join(cur.dir, "go.mod")
		raw, err := os.ReadFile(goModPath)
		if err != nil {
			continue
		}
		mf, err := modfile.Parse(goModPath, raw, nil)
		if err != nil {
			continue
		}
		for _, req := range mf.Require {
			mp, ver := req.Mod.Path, req.Mod.Version
			if ws.excludes[mp+"@"+ver] {
				continue
			}
			curVer, exists := ws.requires[mp]
			if rep, hasRep := ws.lookupReplace(mp, ver); hasRep {
				if !exists || semver.Compare(ver, curVer) > 0 {
					ws.requires[mp] = ver
				}
				if rep.localDir != "" {
					queue = append(queue, item{key: "dir:" + filepath.Clean(rep.localDir), dir: filepath.Clean(rep.localDir)})
				} else if dir, ok := ws.modCacheDir(rep.modPath, rep.version); ok {
					queue = append(queue, item{key: rep.modPath + "@" + rep.version, dir: dir})
				}
				continue
			}
			if !exists || semver.Compare(ver, curVer) > 0 {
				if dir, ok := ws.modCacheDir(mp, ver); ok {
					ws.requires[mp] = ver
					queue = append(queue, item{key: mp + "@" + ver, dir: dir})
				}
			}
		}
	}
}

func (ws *workspace) lookupReplace(modPath, ver string) (replaceTarget, bool) {
	if ver != "" {
		if rep, ok := ws.verReplace[modPath+"@"+ver]; ok {
			return rep, true
		}
	}
	rep, ok := ws.replaces[modPath]
	return rep, ok
}

func (ws *workspace) modCacheDir(modPath, ver string) (string, bool) {
	if ws.modCache == "" || modPath == "" || ver == "" {
		return "", false
	}
	escPath, err := module.EscapePath(modPath)
	if err != nil {
		return "", false
	}
	escVer, err := module.EscapeVersion(ver)
	if err != nil {
		return "", false
	}
	dir := filepath.Join(ws.modCache, filepath.FromSlash(escPath)+"@"+escVer)
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		return dir, true
	}
	return "", false
}

// resolvedPkg describes where an import path lives on disk.
type resolvedPkg struct {
	pkgPath   string
	dir       string
	goVersion string
	isStd     bool
}

// validateImportPath verifies that importPath is a syntactically valid Go
// import path containing no path-traversal (`..`, `.`), backslashes, empty
// segments, or characters rejected by golang.org/x/mod/module.CheckImportPath.
func validateImportPath(importPath string) error {
	if importPath == "" || strings.ContainsRune(importPath, '\\') || strings.HasPrefix(importPath, "/") || strings.HasSuffix(importPath, "/") {
		return fmt.Errorf("packages: invalid import path %q", importPath)
	}
	for _, seg := range strings.Split(importPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("packages: invalid import path %q", importPath)
		}
	}
	if err := module.CheckImportPath(importPath); err != nil {
		return fmt.Errorf("packages: invalid import path %q: %w", importPath, err)
	}
	return nil
}

// resolveImport maps an import path (imported from fromPkgPath, fromIsStd) to
// its physical directory and module Go version without invoking `go`.
func (ws *workspace) resolveImport(importPath, fromPkgPath string, fromIsStd bool) (*resolvedPkg, error) {
	if err := validateImportPath(importPath); err != nil {
		return nil, err
	}

	// Enforce Go's internal/ package visibility rules when an importer is known.
	if fromPkgPath != "" {
		if err := checkInternalVisibility(importPath, fromPkgPath, fromIsStd); err != nil {
			return nil, err
		}
	}

	// 1. Imports from GOROOT standard library check GOROOT/src/vendor first
	//    (e.g. net/http importing golang.org/x/net/http/httpguts), then GOROOT/src.
	if fromIsStd && ws.goroot != "" {
		vendorCand := filepath.Join(ws.goroot, "src", "vendor", filepath.FromSlash(importPath))
		if ws.hasDir(vendorCand) {
			return &resolvedPkg{
				pkgPath:   "vendor/" + importPath,
				dir:       vendorCand,
				goVersion: defaultGoVersion(ws.goMinor),
				isStd:     true,
			}, nil
		}
		stdCand := filepath.Join(ws.goroot, "src", filepath.FromSlash(importPath))
		if ws.hasDir(stdCand) {
			return &resolvedPkg{
				pkgPath:   importPath,
				dir:       stdCand,
				goVersion: defaultGoVersion(ws.goMinor),
				isStd:     true,
			}, nil
		}
	}

	// 2. Active workspace / main modules (longest prefix match).
	for _, m := range ws.modules {
		if sub, ok := matchModulePrefix(importPath, m.path); ok {
			dir := m.dir
			if sub != "" {
				dir = filepath.Join(m.dir, filepath.FromSlash(sub))
			}
			if ws.hasDir(dir) && !crossesSubmodule(m.dir, dir) {
				return &resolvedPkg{
					pkgPath:   importPath,
					dir:       dir,
					goVersion: m.goVersion,
				}, nil
			}
		}
	}

	// 3. Vendor directory when vendor mode is active.
	if ws.vendorDir != "" {
		if vp, ok := ws.vendorPkgs[importPath]; ok && ws.hasDir(vp.dir) {
			return &resolvedPkg{
				pkgPath:   importPath,
				dir:       vp.dir,
				goVersion: vp.goVersion,
			}, nil
		}
		// Fallback for vendored directories listed implicitly under a vendored module.
		cand := filepath.Join(ws.vendorDir, filepath.FromSlash(importPath))
		if ws.hasDir(cand) {
			return &resolvedPkg{
				pkgPath:   importPath,
				dir:       cand,
				goVersion: defaultGoVersion(ws.goMinor),
			}, nil
		}
	}

	// 4. Direct local replace rules (longest prefix match).
	if res := ws.resolveFromLocalReplaces(importPath); res != nil {
		return res, nil
	}

	// 5. External required modules in GOMODCACHE (longest prefix match).
	if ws.vendorDir == "" {
		if res := ws.resolveFromRequires(importPath); res != nil {
			return res, nil
		}
	}

	// 6. Standard library in GOROOT/src (first path element has no dot).
	if ws.goroot != "" && isStdImportPath(importPath) {
		stdCand := filepath.Join(ws.goroot, "src", filepath.FromSlash(importPath))
		if ws.hasDir(stdCand) {
			return &resolvedPkg{
				pkgPath:   importPath,
				dir:       stdCand,
				goVersion: defaultGoVersion(ws.goMinor),
				isStd:     true,
			}, nil
		}
	}

	return nil, fmt.Errorf("packages: cannot find package %q", importPath)
}

func (ws *workspace) resolveFromLocalReplaces(importPath string) *resolvedPkg {
	bestLen := -1
	var best *resolvedPkg
	for oldPath, rep := range ws.replaces {
		if rep.localDir == "" {
			continue
		}
		if sub, ok := matchModulePrefix(importPath, oldPath); ok && len(oldPath) > bestLen {
			dir := rep.localDir
			if sub != "" {
				dir = filepath.Join(rep.localDir, filepath.FromSlash(sub))
			}
			if ws.hasDir(dir) && !crossesSubmodule(rep.localDir, dir) {
				bestLen = len(oldPath)
				best = &resolvedPkg{
					pkgPath:   importPath,
					dir:       dir,
					goVersion: ws.readDirGoVersion(rep.localDir),
				}
			}
		}
	}
	return best
}

func (ws *workspace) resolveFromRequires(importPath string) *resolvedPkg {
	bestLen := -1
	var best *resolvedPkg
	for modPath, ver := range ws.requires {
		sub, ok := matchModulePrefix(importPath, modPath)
		if !ok || len(modPath) <= bestLen {
			continue
		}
		targetMod, targetVer := modPath, ver
		var modRoot string
		if rep, hasRep := ws.lookupReplace(modPath, ver); hasRep {
			if rep.localDir != "" {
				modRoot = rep.localDir
			} else {
				targetMod, targetVer = rep.modPath, rep.version
			}
		}
		if modRoot == "" {
			var found bool
			modRoot, found = ws.modCacheDir(targetMod, targetVer)
			if !found {
				continue
			}
		}
		dir := modRoot
		if sub != "" {
			dir = filepath.Join(modRoot, filepath.FromSlash(sub))
		}
		if ws.hasDir(dir) && !crossesSubmodule(modRoot, dir) {
			bestLen = len(modPath)
			best = &resolvedPkg{
				pkgPath:   importPath,
				dir:       dir,
				goVersion: ws.readDirGoVersion(modRoot),
			}
		}
	}
	return best
}

func (ws *workspace) readDirGoVersion(modRoot string) string {
	raw, err := os.ReadFile(filepath.Join(modRoot, "go.mod"))
	if err != nil {
		return defaultGoVersion(ws.goMinor)
	}
	mf, err := modfile.ParseLax(filepath.Join(modRoot, "go.mod"), raw, nil)
	if err != nil || mf.Go == nil || mf.Go.Version == "" {
		return defaultGoVersion(ws.goMinor)
	}
	return normalizeGoVersion(mf.Go.Version)
}

// resolveLocalDir computes the canonical import path and module Go version for a
// local directory inside the workspace/main module (or GOROOT).
func (ws *workspace) resolveLocalDir(absDir string) (*resolvedPkg, error) {
	cleanDir := filepath.Clean(absDir)
	// Check workspace/main modules (prefer deepest matching module root).
	var bestMod *moduleEntry
	for _, m := range ws.modules {
		if cleanDir == m.dir || isSubpath(m.dir, cleanDir) {
			if bestMod == nil || len(m.dir) > len(bestMod.dir) {
				bestMod = m
			}
		}
	}
	if bestMod != nil {
		rel, err := filepath.Rel(bestMod.dir, cleanDir)
		if err != nil {
			return nil, err
		}
		pkgPath := bestMod.path
		if rel != "." {
			pkgPath = bestMod.path + "/" + filepath.ToSlash(rel)
		}
		return &resolvedPkg{
			pkgPath:   pkgPath,
			dir:       cleanDir,
			goVersion: bestMod.goVersion,
		}, nil
	}
	// Check if directory is inside GOROOT/src.
	if ws.goroot != "" {
		stdRoot := filepath.Join(ws.goroot, "src")
		if isSubpath(stdRoot, cleanDir) {
			rel, err := filepath.Rel(stdRoot, cleanDir)
			if err == nil && rel != "." {
				return &resolvedPkg{
					pkgPath:   filepath.ToSlash(rel),
					dir:       cleanDir,
					goVersion: defaultGoVersion(ws.goMinor),
					isStd:     true,
				}, nil
			}
		}
	}
	// Fallback: directory outside any module.
	return &resolvedPkg{
		pkgPath:   filepath.Base(cleanDir),
		dir:       cleanDir,
		goVersion: defaultGoVersion(ws.goMinor),
	}, nil
}

// checkInternalVisibility enforces Go's internal/ package import restriction.
func checkInternalVisibility(importPath, fromPkgPath string, fromIsStd bool) error {
	// Strip synthetic vendor/ prefix when checking internal visibility (e.g.
	// GOROOT/src/vendor/golang.org/x/net/... importing sibling internal packages).
	imp := strings.TrimPrefix(importPath, "vendor/")
	importer := strings.TrimPrefix(fromPkgPath, "vendor/")

	// Special case: stdlib "internal/..." is visible only to stdlib packages.
	if imp == "internal" || strings.HasPrefix(imp, "internal/") {
		if !fromIsStd {
			return fmt.Errorf("packages: use of internal package %s not allowed from %s", importPath, fromPkgPath)
		}
		return nil
	}
	// Strip test package suffix ("_test") when checking visibility: Go allows
	// package foo_test in dir a/b to import a/b/internal/c.
	importer = strings.TrimSuffix(importer, "_test")

	// Find the rightmost "/internal" path element in imp.
	idx := -1
	if strings.HasSuffix(imp, "/internal") {
		idx = len(imp) - len("/internal")
	}
	if i := strings.LastIndex(imp, "/internal/"); i > idx {
		idx = i
	}
	if idx < 0 {
		return nil
	}
	parent := imp[:idx]
	if importer == parent || strings.HasPrefix(importer, parent+"/") {
		return nil
	}
	return fmt.Errorf("packages: use of internal package %s not allowed from %s", importPath, fromPkgPath)
}

func matchModulePrefix(importPath, modPath string) (sub string, ok bool) {
	if importPath == modPath {
		return "", true
	}
	if strings.HasPrefix(importPath, modPath+"/") {
		return importPath[len(modPath)+1:], true
	}
	return "", false
}

func crossesSubmodule(modRoot, targetDir string) bool {
	cur := filepath.Clean(targetDir)
	root := filepath.Clean(modRoot)
	for cur != root {
		if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

func findGoWork(startDir string) string {
	gowork := strings.TrimSpace(os.Getenv("GOWORK"))
	if gowork == "off" {
		return ""
	}
	if gowork != "" && gowork != "auto" {
		if abs, err := filepath.Abs(gowork); err == nil {
			if _, serr := os.Stat(abs); serr == nil {
				return abs
			}
		}
		return ""
	}
	if dir, ok := findEnclosingFile(startDir, "go.work"); ok {
		return filepath.Join(dir, "go.work")
	}
	return ""
}

func findEnclosingFile(startDir, filename string) (string, bool) {
	cur := filepath.Clean(startDir)
	for {
		if st, err := os.Stat(filepath.Join(cur, filename)); err == nil && !st.IsDir() {
			return cur, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

func resolveGoModCache() string {
	if mc := strings.TrimSpace(os.Getenv("GOMODCACHE")); mc != "" {
		return filepath.Clean(mc)
	}
	if gp := strings.TrimSpace(os.Getenv("GOPATH")); gp != "" {
		parts := filepath.SplitList(gp)
		if len(parts) > 0 && parts[0] != "" {
			return filepath.Join(filepath.Clean(parts[0]), "pkg", "mod")
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "go", "pkg", "mod")
	}
	return ""
}

func isStdImportPath(p string) bool {
	if p == "" || strings.HasPrefix(p, ".") {
		return false
	}
	first, _, _ := strings.Cut(p, "/")
	return !strings.ContainsRune(first, '.')
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func isSubpath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func defaultGoVersion(minor int) string {
	if minor < 24 {
		minor = 24
	}
	return fmt.Sprintf("go1.%d", minor)
}

func normalizeGoVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "go")
	parts := strings.Split(v, ".")
	if len(parts) >= 2 {
		return "go" + parts[0] + "." + parts[1]
	}
	if len(parts) == 1 && parts[0] != "" {
		return "go" + parts[0]
	}
	return "go1.24"
}
