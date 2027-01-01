package toolcompile

import (
	"bufio"
	"bytes"
	"fmt"
	gobuild "go/build"
	gotypes "go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/diskcache"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

const l1CacheDomain = "llgo-tool-compile-l1-v3\x00"

var llgoExportMagic = []byte("LLGOEX01")

type importer struct {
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
	diskCache      *diskcache.DiskCache
	buildCtx       gobuild.Context
	goExperiment   string
	pkgs           map[string]*gotypes.Package
	loading        map[string]bool
	loadingDirs    map[string]bool
	metaImp        *types.MetadataImporter
}

func newImporter(
	wd string,
	opts Options,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	cacheDir string,
	explicitCacheDir bool,
	gopathEnv string,
	goExperiment string,
) (*importer, error) {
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

	var dc *diskcache.DiskCache
	if cacheDir != "" {
		opened, err := diskcache.OpenDiskCache(cacheDir, diskcache.DiskCacheOptions{})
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

	imp := &importer{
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
	}
	imp.metaImp = types.NewMetadataImporter(imp)
	return imp, nil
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

func (imp *importer) Import(path string) (*gotypes.Package, error) {
	return imp.ImportFrom(path, imp.wd, 0)
}

func (imp *importer) resolveRelativeBase(srcDir, relImport string) string {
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

func (imp *importer) ImportFrom(path, srcDir string, _ gotypes.ImportMode) (*gotypes.Package, error) {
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
	// Never let a working-directory subdir shadow GOROOT internal imports.
	if imp.wd != "" && !imp.isGorootSrcDir(srcDir) {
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
		if p, cached := imp.pkgs[stdPath]; cached {
			imp.pkgs[path] = p
			return p, nil
		}
		if stdPath != path {
			if imp.loading[stdPath] {
				return nil, fmt.Errorf("import cycle not allowed (importing %q)", stdPath)
			}
			imp.loading[stdPath] = true
			defer delete(imp.loading, stdPath)
		}
		scope := directive.ScopeStdPatch
		if isStdRuntimePkg(stdPath) {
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

func (imp *importer) tryImportFromIncludeDir(path, dir string) (*gotypes.Package, bool, error) {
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

func (imp *importer) importFromExportFile(pkgPath, filePath string) (*gotypes.Package, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(data, llgoExportMagic) {
		return nil, fmt.Errorf("unsupported object format in %s for %q (expected LLGo export data)", filePath, pkgPath)
	}
	return imp.metaImp.ImportExportData(pkgPath, data)
}

func (imp *importer) isGorootSrcDir(dir string) bool {
	if dir == "" || imp.goTC == nil || imp.goTC.GOROOT == "" {
		return false
	}
	gorootSrc := filepath.Clean(filepath.Join(imp.goTC.GOROOT, "src"))
	cleanDir := filepath.Clean(dir)
	if cleanDir == gorootSrc {
		return true
	}
	rel, err := filepath.Rel(gorootSrc, cleanDir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (imp *importer) resolveGorootDir(path string) (string, string, bool) {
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
