package dag

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"go/ast"
	gobuild "go/build"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

const toolCompileL1CacheDomain = "llgo-tool-compile-l1-v2\x00"

var llgoExportMagic = []byte("LLGOEX01")

type toolCompileImporter struct {
	wd             string
	rootDir        string
	localImportDir string
	includeDirs    []string
	importMap      map[string]string
	packageFiles   map[string]string
	spec           *target.Spec
	goTC           *toolchain.GoToolchain
	gopaths        []string
	modRoot        string
	modPath        string
	diskCache      *DiskCache
	buildCtx       gobuild.Context
	goExperiment   string
	pkgs           map[string]*gotypes.Package
	loading        map[string]bool
	loadingDirs    map[string]bool
}

func newToolCompileImporter(
	wd string,
	opts ToolCompileOptions,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	cacheDir string,
	explicitCacheDir bool,
	gopathEnv string,
	goExperiment string,
) (*toolCompileImporter, error) {
	impMap := make(map[string]string)
	pkgFiles := make(map[string]string)
	if strings.TrimSpace(opts.ImportCfg) != "" {
		if err := parseImportCfg(opts.ImportCfg, impMap, pkgFiles); err != nil {
			return nil, fmt.Errorf("compile: parse -importcfg %s: %w", opts.ImportCfg, err)
		}
	}

	rootDir := wd
	if len(opts.Files) > 0 {
		if abs, err := filepath.Abs(opts.Files[0]); err == nil {
			rootDir = filepath.Dir(abs)
		}
	}
	rootDir = filepath.Clean(rootDir)

	modRoot, modPath := findEnclosingModule(rootDir)
	if modRoot == "" && rootDir != filepath.Clean(wd) {
		modRoot, modPath = findEnclosingModule(wd)
	}

	var gopaths []string
	if strings.TrimSpace(gopathEnv) != "" {
		for _, p := range filepath.SplitList(gopathEnv) {
			if strings.TrimSpace(p) != "" {
				gopaths = append(gopaths, filepath.Clean(p))
			}
		}
	}

	var dc *DiskCache
	if cacheDir != "" {
		opened, err := OpenDiskCache(cacheDir, DiskCacheOptions{})
		if err != nil {
			if explicitCacheDir {
				return nil, fmt.Errorf("compile: open cache dir %s: %w", cacheDir, err)
			}
		} else {
			dc = opened
		}
	}

	bc := gobuild.Default
	bc.GOOS = spec.GOOS
	bc.GOARCH = spec.GOARCH
	bc.GOROOT = goTC.GOROOT
	bc.CgoEnabled = false
	bc.Compiler = "gc"
	bc.ReleaseTags = releaseTagsForGoMinor(goTC.Minor)
	if goexp := strings.TrimSpace(goExperiment); goexp != "" {
		bc.ToolTags = applyGoExperimentTags(bc.ToolTags, goexp)
	}

	loading := make(map[string]bool)
	loadingDirs := make(map[string]bool)
	if rootDir != "" {
		loadingDirs[rootDir] = true
	}
	if explicitPkg := strings.TrimSpace(opts.PkgPath); explicitPkg != "" && explicitPkg != "main" {
		loading[explicitPkg] = true
	}
	if modRoot != "" && modPath != "" {
		if rel, err := filepath.Rel(modRoot, rootDir); err == nil && !strings.HasPrefix(rel, "..") {
			rootModPkg := modPath
			if rel != "." {
				rootModPkg = modPath + "/" + filepath.ToSlash(rel)
			}
			loading[rootModPkg] = true
		}
	}

	return &toolCompileImporter{
		wd:             filepath.Clean(wd),
		rootDir:        rootDir,
		localImportDir: strings.TrimSpace(opts.LocalImportDir),
		includeDirs:    slices.Clone(opts.IncludeDirs),
		importMap:      impMap,
		packageFiles:   pkgFiles,
		spec:           spec,
		goTC:           goTC,
		gopaths:        gopaths,
		modRoot:        modRoot,
		modPath:        modPath,
		diskCache:      dc,
		buildCtx:       bc,
		goExperiment:   strings.TrimSpace(goExperiment),
		pkgs:           make(map[string]*gotypes.Package),
		loading:        loading,
		loadingDirs:    loadingDirs,
	}, nil
}

func applyGoExperimentTags(base []string, goexp string) []string {
	var kept []string
	for _, tag := range base {
		if !strings.HasPrefix(tag, "goexperiment.") {
			kept = append(kept, tag)
		}
	}
	if goexp == "none" {
		return kept
	}
	for _, tok := range strings.Split(goexp, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" || strings.HasPrefix(tok, "no") {
			continue
		}
		kept = append(kept, "goexperiment."+tok)
	}
	return kept
}

func releaseTagsForGoMinor(minor int) []string {
	if minor < 1 {
		minor = 27
	}
	tags := make([]string, 0, minor)
	for m := 1; m <= minor; m++ {
		tags = append(tags, fmt.Sprintf("go1.%d", m))
	}
	return tags
}

func parseImportCfg(path string, importMap, packageFiles map[string]string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		verb, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		switch verb {
		case "importmap":
			oldPath, newPath, ok := strings.Cut(rest, "=")
			if ok && oldPath != "" && newPath != "" {
				importMap[strings.TrimSpace(oldPath)] = strings.TrimSpace(newPath)
			}
		case "packagefile":
			pkgPath, filePath, ok := strings.Cut(rest, "=")
			if ok && pkgPath != "" && filePath != "" {
				packageFiles[strings.TrimSpace(pkgPath)] = strings.TrimSpace(filePath)
			}
		}
	}
	return sc.Err()
}

func findEnclosingModule(startDir string) (string, string) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", ""
	}
	for {
		goMod := filepath.Join(dir, "go.mod")
		if data, err := os.ReadFile(goMod); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				trimmed := strings.TrimSpace(line)
				if rest, ok := strings.CutPrefix(trimmed, "module "); ok {
					modPath := strings.TrimSpace(rest)
					if idx := strings.Index(modPath, "//"); idx >= 0 {
						modPath = strings.TrimSpace(modPath[:idx])
					}
					modPath = strings.Trim(modPath, `"`)
					if modPath != "" {
						return dir, modPath
					}
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

func (imp *toolCompileImporter) Import(path string) (*gotypes.Package, error) {
	return imp.ImportFrom(path, imp.wd, 0)
}

func (imp *toolCompileImporter) resolveRelativeBase(srcDir, relImport string) string {
	if imp.localImportDir != "" {
		return imp.localImportDir
	}
	cleanSrc := ""
	if srcDir != "" {
		cleanSrc = filepath.Clean(srcDir)
	}
	// Inside an already-imported subpackage (distinct from rootDir), resolve
	// relative imports against the subpackage's own source directory.
	if cleanSrc != "" && cleanSrc != imp.rootDir {
		return cleanSrc
	}
	// For root package files, prefer working directory (matching cmd/compile),
	// falling back to srcDir if the target only exists beside the source file.
	if imp.wd != "" {
		if dirHasGoFiles(filepath.Join(imp.wd, filepath.FromSlash(relImport))) || cleanSrc == "" {
			return imp.wd
		}
	}
	return cleanSrc
}

func (imp *toolCompileImporter) ImportFrom(path, srcDir string, _ gotypes.ImportMode) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if mapped, ok := imp.importMap[path]; ok {
		path = mapped
	}

	if isRelativeImportPath(path) {
		base := imp.resolveRelativeBase(srcDir, path)
		targetDir := filepath.Clean(filepath.Join(base, filepath.FromSlash(path)))
		canonPath := path
		if imp.modRoot != "" && imp.modPath != "" {
			if rel, err := filepath.Rel(imp.modRoot, targetDir); err == nil && !strings.HasPrefix(rel, "..") {
				if rel == "." {
					canonPath = imp.modPath
				} else {
					canonPath = imp.modPath + "/" + filepath.ToSlash(rel)
				}
			}
		}
		if p, ok := imp.pkgs[targetDir]; ok {
			return p, nil
		}
		if p, ok := imp.pkgs[canonPath]; ok {
			return p, nil
		}
		if imp.loadingDirs[targetDir] {
			return nil, fmt.Errorf("import cycle not allowed (importing %q)", path)
		}
		p, err := imp.importFromSourceDir(canonPath, targetDir, directive.ScopeUser)
		if err == nil {
			imp.pkgs[targetDir] = p
			imp.pkgs[canonPath] = p
		}
		return p, err
	}

	if p, ok := imp.pkgs[path]; ok {
		return p, nil
	}
	if imp.loading[path] {
		return nil, fmt.Errorf("import cycle not allowed (importing %q)", path)
	}
	imp.loading[path] = true
	defer delete(imp.loading, path)

	// 1. Explicit -importcfg packagefile mapping.
	if filePath, ok := imp.packageFiles[path]; ok {
		p, err := imp.importFromExportFile(path, filePath)
		if err != nil {
			return nil, err
		}
		imp.pkgs[path] = p
		return p, nil
	}

	// 2. Explicit -I search directories (compiled export blob or source subdir).
	for _, incDir := range imp.includeDirs {
		if p, ok, err := imp.tryImportFromIncludeDir(path, incDir); ok || err != nil {
			if err != nil {
				return nil, err
			}
			imp.pkgs[path] = p
			return p, nil
		}
	}

	// 3. Enclosing go.mod workspace package (e.g. errorcheckandrundir).
	if imp.modRoot != "" && imp.modPath != "" && (path == imp.modPath || strings.HasPrefix(path, imp.modPath+"/")) {
		rel := strings.TrimPrefix(path, imp.modPath)
		rel = strings.TrimPrefix(rel, "/")
		targetDir := filepath.Join(imp.modRoot, filepath.FromSlash(rel))
		if dirHasGoFiles(targetDir) {
			p, err := imp.importFromSourceDir(path, targetDir, directive.ScopeUser)
			if err != nil {
				return nil, err
			}
			imp.pkgs[path] = p
			return p, nil
		}
	}

	// 4. Sibling subdir in working directory (e.g. GOROOT nested .dir cases).
	if imp.wd != "" {
		if p, ok, err := imp.tryImportFromIncludeDir(path, imp.wd); ok || err != nil {
			if err != nil {
				return nil, err
			}
			imp.pkgs[path] = p
			return p, nil
		}
	}

	// 5. GOPATH/src lookup.
	for _, gp := range imp.gopaths {
		cand := filepath.Join(gp, "src", filepath.FromSlash(path))
		if dirHasGoFiles(cand) {
			p, err := imp.importFromSourceDir(path, cand, directive.ScopeUser)
			if err != nil {
				return nil, err
			}
			imp.pkgs[path] = p
			return p, nil
		}
	}

	// 6. GOROOT standard library (with hardened content-addressed L1 DiskCache).
	if stdDir, stdPath, ok := imp.resolveGorootDir(path); ok {
		scope := directive.ScopeStdPatch
		if stdPath == "runtime" || strings.HasPrefix(stdPath, "runtime/internal/") || strings.HasPrefix(stdPath, "internal/runtime/") {
			scope = directive.ScopeRuntime
		}
		p, err := imp.importGorootPkg(stdPath, stdDir, scope)
		if err != nil {
			return nil, err
		}
		imp.pkgs[path] = p
		imp.pkgs[stdPath] = p
		return p, nil
	}

	return nil, fmt.Errorf("cannot find package %q in GOROOT (%s) or search paths", path, imp.goTC.GOROOT)
}

func (imp *toolCompileImporter) tryImportFromIncludeDir(path, dir string) (*gotypes.Package, bool, error) {
	rel := filepath.FromSlash(path)
	for _, ext := range []string{".o", ".a"} {
		cand := filepath.Join(dir, rel+ext)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			p, ierr := imp.importFromExportFile(path, cand)
			return p, true, ierr
		}
	}
	subDir := filepath.Join(dir, rel)
	if dirHasGoFiles(subDir) {
		p, ierr := imp.importFromSourceDir(path, subDir, directive.ScopeUser)
		return p, true, ierr
	}
	return nil, false, nil
}

func (imp *toolCompileImporter) importFromExportFile(pkgPath, filePath string) (*gotypes.Package, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(data, llgoExportMagic) {
		return nil, fmt.Errorf("unsupported object format in %s for %q (expected LLGo export data)", filePath, pkgPath)
	}
	exImp := types.ImporterFromExportData(map[string][]byte{pkgPath: data}, imp)
	return exImp.Import(pkgPath)
}

func (imp *toolCompileImporter) resolveGorootDir(path string) (string, string, bool) {
	gorootSrc := filepath.Join(imp.goTC.GOROOT, "src")
	direct := filepath.Join(gorootSrc, filepath.FromSlash(path))
	if dirHasGoFiles(direct) {
		return direct, path, true
	}
	if !strings.HasPrefix(path, "vendor/") {
		vendored := filepath.Join(gorootSrc, "vendor", filepath.FromSlash(path))
		if dirHasGoFiles(vendored) {
			return vendored, "vendor/" + path, true
		}
	}
	return "", "", false
}

func computeGorootL1ActionID(
	stdPath string,
	scope directive.PackageScope,
	ptrSize, wordSize, i64Align int64,
	goos, goarch, triple string,
	cgoEnabled bool,
	buildTags, releaseTags []string,
	fileNames []string,
	fileContents [][]byte,
) [32]byte {
	h := sha256.New()
	var nbuf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(nbuf[:], v)
		h.Write(nbuf[:])
	}
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		h.Write([]byte(s))
	}
	writeStrList := func(list []string) {
		sorted := slices.Clone(list)
		slices.Sort(sorted)
		writeU64(uint64(len(sorted)))
		for _, item := range sorted {
			writeStr(item)
		}
	}

	h.Write([]byte(toolCompileL1CacheDomain))
	writeU64(types.ExportVersion())
	writeStr(stdPath)
	writeU64(uint64(scope))
	writeU64(uint64(ptrSize))
	writeU64(uint64(wordSize))
	writeU64(uint64(i64Align))
	writeStr(goos)
	writeStr(goarch)
	writeStr(triple)
	if cgoEnabled {
		writeU64(1)
	} else {
		writeU64(0)
	}
	writeStrList(buildTags)
	writeStrList(releaseTags)
	writeU64(uint64(len(fileNames)))
	for i, name := range fileNames {
		writeStr(name)
		var content []byte
		if i < len(fileContents) {
			content = fileContents[i]
		}
		sum := sha256.Sum256(content)
		h.Write(sum[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func (imp *toolCompileImporter) importGorootPkg(stdPath, stdDir string, scope directive.PackageScope) (*gotypes.Package, error) {
	goFiles, err := imp.matchDirGoFiles(stdDir)
	if err != nil {
		return nil, err
	}
	if len(goFiles) == 0 {
		return nil, fmt.Errorf("no buildable Go source files in %s", stdDir)
	}
	fileNames := make([]string, len(goFiles))
	fileContents := make([][]byte, len(goFiles))
	for i, gf := range goFiles {
		fileNames[i] = filepath.Base(gf)
		data, rerr := os.ReadFile(gf)
		if rerr != nil {
			return nil, rerr
		}
		fileContents[i] = data
	}

	info := imp.spec.Info()
	var effectiveTags []string
	effectiveTags = append(effectiveTags, imp.buildCtx.BuildTags...)
	effectiveTags = append(effectiveTags, imp.buildCtx.ToolTags...)
	if imp.goExperiment != "" {
		effectiveTags = append(effectiveTags, "GOEXPERIMENT="+imp.goExperiment)
	}
	actionID := computeGorootL1ActionID(
		stdPath,
		scope,
		info.PtrSize,
		info.WordSize,
		info.I64Align,
		imp.spec.GOOS,
		imp.spec.GOARCH,
		imp.spec.Triple,
		imp.buildCtx.CgoEnabled,
		effectiveTags,
		imp.buildCtx.ReleaseTags,
		fileNames,
		fileContents,
	)

	if imp.diskCache != nil {
		if ref, hit, gerr := imp.diskCache.Get(actionID); gerr == nil && hit {
			if data, rerr := os.ReadFile(ref.Path); rerr == nil && bytes.HasPrefix(data, llgoExportMagic) {
				exImp := types.ImporterFromExportData(map[string][]byte{stdPath: data}, imp)
				if p, ierr := exImp.Import(stdPath); ierr == nil && p != nil {
					return p, nil
				}
			}
		}
	}

	tpkg, err := imp.checkSourceFiles(stdPath, stdDir, scope, goFiles, fileContents)
	if err != nil {
		return nil, err
	}
	if imp.diskCache != nil {
		_, _ = imp.diskCache.PutBytes(actionID, tpkg.ExportData())
	}
	return tpkg.GoPackage(), nil
}

func (imp *toolCompileImporter) importFromSourceDir(
	pkgPath, dir string,
	scope directive.PackageScope,
) (*gotypes.Package, error) {
	goFiles, err := imp.matchDirGoFiles(dir)
	if err != nil {
		return nil, err
	}
	if len(goFiles) == 0 {
		return nil, fmt.Errorf("no buildable Go source files in %s", dir)
	}
	fileContents := make([][]byte, len(goFiles))
	for i, gf := range goFiles {
		data, rerr := os.ReadFile(gf)
		if rerr != nil {
			return nil, rerr
		}
		fileContents[i] = data
	}
	tpkg, err := imp.checkSourceFiles(pkgPath, dir, scope, goFiles, fileContents)
	if err != nil {
		return nil, err
	}
	return tpkg.GoPackage(), nil
}

func (imp *toolCompileImporter) checkSourceFiles(
	pkgPath, dir string,
	scope directive.PackageScope,
	goFiles []string,
	fileContents [][]byte,
) (*types.Package, error) {
	cleanDir := filepath.Clean(dir)
	if imp.loadingDirs[cleanDir] {
		return nil, fmt.Errorf("import cycle not allowed (importing %q)", pkgPath)
	}
	imp.loadingDirs[cleanDir] = true
	defer delete(imp.loadingDirs, cleanDir)

	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(goFiles))
	fileDirs := make([]*directive.FileDirectives, 0, len(goFiles))
	for i, gf := range goFiles {
		af, perr := goparser.ParseFile(fset, gf, fileContents[i], goparser.ParseComments)
		if perr != nil {
			return nil, perr
		}
		astFiles = append(astFiles, af)
		fileDirs = append(fileDirs, directive.ParseFile(fset, af, imp.spec.GOOS, imp.spec.GOARCH, scope))
	}

	tcfg := &types.Config{
		Target:   imp.spec,
		Scope:    scope,
		Importer: imp,
	}
	return tcfg.Check(fset, pkgPath, astFiles, fileDirs, nil)
}

func (imp *toolCompileImporter) matchDirGoFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var matched []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		ok, merr := imp.buildCtx.MatchFile(dir, name)
		if merr != nil {
			continue
		}
		if ok {
			matched = append(matched, filepath.Join(dir, name))
		}
	}
	slices.Sort(matched)
	return matched, nil
}

func dirHasGoFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") && !strings.HasPrefix(name, ".") {
			return true
		}
	}
	return false
}

func writeFileAtomic(dst string, data []byte) error {
	parent := filepath.Dir(dst)
	if parent != "" && parent != "." {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	return PublishFile(dst, data, 0o644)
}
