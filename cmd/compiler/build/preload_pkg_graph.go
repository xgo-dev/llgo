// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	gobuild "go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/crosscompile"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
)

const preloadPkgGraphVersion = 6

// preloadPkgGraphHitHook is an optional test hook invoked when either the app
// or runtime metadata graph cache hits.
var preloadPkgGraphHitHook func(kind string)

// preloadPkgGraphBeforeLoadHook is an optional test hook invoked right after
// the app pkggraph miss check and right before packages.Load runs.
var preloadPkgGraphBeforeLoadHook func()

// preloadPkgGraphBeforeSaveHook is an optional test hook invoked right before
// saveCachedPkgGraph snapshots watched inputs after package loading.
var preloadPkgGraphBeforeSaveHook func(prefix string)

type cachedGoFileMeta struct {
	Path        string
	ContentHash string
	HeaderSig   string
	Sensitive   bool
}

type cachedTestFileMeta struct {
	Path        string
	ContentHash string
	Matched     bool
	HeaderSig   string
}

type cachedPkgGraph struct {
	Version             int
	Key                 string
	GraphJSON           []byte
	PatchImports        []string
	ExcludeOutputPath   string
	LocalGoFiles        []cachedGoFileMeta
	ExternalGoFiles     []cachedGoFileMeta
	LocalTestFiles      []cachedTestFileMeta
	ExternalTestFiles   []cachedTestFileMeta
	LocalStrictFiles    []preloadFileHash
	ExternalStrictFiles []preloadFileHash
	LocalDirs           []depfileDirStat
	ExternalDirs        []depfileDirStat
	WatchedMiss         []string
}

func preloadAppPkgGraphEligible(conf *Config, cfg *packages.Config, patterns []string) bool {
	if conf == nil || cfg == nil || !cacheEnabled() || conf.ForceRebuild || cfg.Tests || conf.coverage != nil {
		return false
	}
	if !preloadExecutablePatternEligible(patterns) {
		return false
	}
	if hasExternalPackagesDriver(commandEnv{dir: cfg.Dir, environ: cfg.Env}) {
		return false
	}
	return true
}

func preloadAltPkgGraphEligible(conf *Config, altCfg *packages.Config, patterns []string) bool {
	if conf == nil || altCfg == nil || !cacheEnabled() || conf.ForceRebuild || len(patterns) == 0 {
		return false
	}
	if hasExternalPackagesDriver(commandEnv{dir: altCfg.Dir, environ: altCfg.Env}) {
		return false
	}
	return true
}

func preloadPkgGraphCachePath(cacheRoot, prefix, key string) string {
	return filepath.Join(cacheRoot, "meta", prefix+"-"+key+".bin")
}

type preloadPkgGraphGuard struct {
	ctxDigest  string
	statDigest string
}

func preloadPkgGraphKey(prefix string, conf *Config, cfg *packages.Config, dedup packages.Deduper, sourceGo sourceGoConfig, llgoFiles map[string][]string, patterns []string) (key string, guard preloadPkgGraphGuard) {
	driverCfg := packages.MetadataConfig(dedup, cfg)
	internalOverlayFlag := ""
	if conf != nil && conf.sourceOverlayFile != "" {
		internalOverlayFlag = "-overlay=" + conf.sourceOverlayFile
	}
	var filteredFlags []string
	for _, f := range driverCfg.BuildFlags {
		if internalOverlayFlag != "" && f == internalOverlayFlag {
			continue
		}
		filteredFlags = append(filteredFlags, f)
	}

	h := sha256.New()
	fmt.Fprintf(h, "%s-v%d\x00dir=%s\x00mode=%d\x00tests=%t\x00", prefix, preloadPkgGraphVersion, driverCfg.Dir, driverCfg.Mode, driverCfg.Tests)
	for _, pat := range patterns {
		fmt.Fprintf(h, "pat=%s\x00", pat)
	}
	for _, flag := range filteredFlags {
		fmt.Fprintf(h, "flag=%s\x00", flag)
	}
	cmdEnv := commandEnv{dir: driverCfg.Dir, environ: driverCfg.Env}
	for _, name := range []string{
		"GOROOT", "GOOS", "GOARCH", "GO386", "GOAMD64", "GOARM", "GOARM64",
		"GOMIPS", "GOMIPS64", "GOPPC64", "GORISCV64", "GOWASM", "GOFIPS140",
		"GOEXPERIMENT", "GOFLAGS", "GOWORK", "GOENV", "GOPATH", "GOMODCACHE",
		"GOPROXY", "GONOPROXY", "GONOSUMDB", "GOPRIVATE", "GO111MODULE", "GOTOOLCHAIN",
		"CGO_ENABLED", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS",
		"CC", "CXX", "CFLAGS", "CPPFLAGS", "CXXFLAGS", "LDFLAGS",
	} {
		fmt.Fprintf(h, "%s=%s\x00", name, commandEnvLookup(cmdEnv, name))
	}
	fmt.Fprintf(h, "sg=%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%v\x00",
		sourceGo.GOROOT, sourceGo.GOVERSION, sourceGo.GOEXPERIMENT, sourceGo.GOFLAGS, sourceGo.GOWORK, sourceGo.GO111MODULE, sourceGo.GOMOD, sourceGo.CGO_ENABLED, sourceGo.toolTags)

	if conf != nil && len(conf.SourceOverlay) > 0 {
		keys := make([]string, 0, len(conf.SourceOverlay))
		for k := range conf.SourceOverlay {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			entry := conf.SourceOverlay[k]
			fmt.Fprintf(h, "so=%s\x00%s\x00%s\x00", k, entry.BackingFile, digestBytes(entry.Contents))
		}
	}
	if conf != nil && len(conf.Overlay) > 0 {
		keys := make([]string, 0, len(conf.Overlay))
		for k := range conf.Overlay {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "ov=%s\x00%s\x00", k, digestBytes(conf.Overlay[k]))
		}
	}
	if len(llgoFiles) > 0 {
		pkgs := make([]string, 0, len(llgoFiles))
		for pkg := range llgoFiles {
			pkgs = append(pkgs, pkg)
		}
		sort.Strings(pkgs)
		for _, pkg := range pkgs {
			fmt.Fprintf(h, "llgofiles=%s\x00", pkg)
			for _, f := range llgoFiles[pkg] {
				fmt.Fprintf(h, "%s\x00", f)
			}
		}
	}

	var overlay map[string][]byte
	if conf != nil {
		overlay = conf.Overlay
	}
	var ok bool
	ctxDigest, statDigest, _, _, ok := computePreloadModuleContextDigest(driverCfg.Dir, cmdEnv, filteredFlags, driverCfg.BuildFlags, sourceGo, overlay)
	if !ok {
		return "", preloadPkgGraphGuard{}
	}
	guard = preloadPkgGraphGuard{ctxDigest: ctxDigest, statDigest: statDigest}
	fmt.Fprintf(h, "modctx=%s\x00", ctxDigest)
	if goBin, ok := lookPathInCommandEnv(cmdEnv, "go"); ok {
		if fi, err := os.Stat(goBin); err == nil {
			fmt.Fprintf(h, "gobin=%s:%d:%d\x00", goBin, fi.Size(), fi.ModTime().UnixNano())
		}
	}

	return hex.EncodeToString(h.Sum(nil)), guard
}

// isGraphSensitiveGoSource reports whether a Go source file contains any
// directive or identifier that can affect package-graph metadata beyond the
// package clause, build tags, and import block.
func isGraphSensitiveGoSource(data []byte) bool {
	for _, needle := range [][]byte{
		[]byte("go:embed"),
		[]byte("go:debug"),
		[]byte("LLGoFiles"),
		[]byte("LLGoPackage"),
		[]byte("#cgo"),
		[]byte("go:cgo_"),
	} {
		if bytes.Contains(data, needle) {
			return true
		}
	}
	return false
}

// computeGoFileHeaderSig parses only the package header (package name, build
// constraints before package, and import specs) and returns a deterministic
// signature. Returns ok=false on parse errors or import "C".
func computeGoFileHeaderSig(path string, data []byte) (sig string, ok bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, data, parser.ImportsOnly|parser.ParseComments)
	if err != nil || f == nil || f.Name == nil {
		return "", false
	}
	var imports []string
	for _, imp := range f.Imports {
		if imp.Path == nil {
			return "", false
		}
		unquoted, err := strconv.Unquote(imp.Path.Value)
		if err != nil || unquoted == "C" || !isValidGoImportPath(unquoted) {
			return "", false
		}
		imports = append(imports, imp.Path.Value)
	}
	sort.Strings(imports)
	imports = slices.Compact(imports)

	var constraints []string
	for _, cg := range f.Comments {
		if cg.Pos() >= f.Package {
			continue
		}
		for _, c := range cg.List {
			text := strings.TrimSpace(c.Text)
			if strings.HasPrefix(text, "//go:build") || strings.HasPrefix(text, "// +build") || strings.HasPrefix(text, "//+build") {
				constraints = append(constraints, text)
			}
		}
	}

	h := sha256.New()
	fmt.Fprintf(h, "pkg=%s\x00", f.Name.Name)
	for _, c := range constraints {
		fmt.Fprintf(h, "tag=%s\x00", c)
	}
	for _, imp := range imports {
		fmt.Fprintf(h, "imp=%s\x00", imp)
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

func tryLoadCachedPkgGraph(c *context, cfg *packages.Config, dedup packages.Deduper, sourceGo sourceGoConfig, llgoFiles map[string][]string, patterns []string, prefix string, allowBodyEdits bool) (roots []*packages.Package, patchImports []string, key string, guard preloadPkgGraphGuard, hit bool) {
	key, guard = preloadPkgGraphKey(prefix, c.buildConf, cfg, dedup, sourceGo, llgoFiles, patterns)
	if key == "" {
		return nil, nil, "", preloadPkgGraphGuard{}, false
	}
	cacheRoot := c.ensureCacheManager().root
	path := preloadPkgGraphCachePath(cacheRoot, prefix, key)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, key, guard, false
	}
	var rec cachedPkgGraph
	if unmarshalCachedPkgGraph(raw, &rec) != nil || rec.Version != preloadPkgGraphVersion || rec.Key != key || len(rec.GraphJSON) == 0 {
		return nil, nil, key, guard, false
	}

	fsWorkers := preloadFSWorkers(c.buildConf.parallelism())
	scanCache := c.preloadScanCache
	excludeDir, excludeName := preloadGraphOutputExclusionSlices(rec.ExcludeOutputPath, rec.LocalStrictFiles, rec.ExternalStrictFiles, rec.LocalGoFiles, rec.ExternalGoFiles)
	var testMatchCtx gobuild.Context
	if len(rec.LocalTestFiles) > 0 || len(rec.ExternalTestFiles) > 0 {
		probeCtx := &context{
			conf:      cfg,
			buildConf: c.buildConf,
			goVersion: sourceGo.GOVERSION,
		}
		var matchOK bool
		testMatchCtx, matchOK = probeCtx.newPreloadMatchContext()
		if !matchOK {
			return nil, nil, key, guard, false
		}
	}

	// Tier 1: check local dirs, local strict files, local Go files, and local
	// *_test.go headers first so structural edits invalidate immediately
	// without scanning GOROOT/GOMODCACHE.
	if !verifyWatchedDirsWithCache(rec.LocalDirs, excludeDir, excludeName, fsWorkers, scanCache) {
		return nil, nil, key, guard, false
	}
	if !verifyWatchedFileListWithCache(rec.LocalStrictFiles, fsWorkers, scanCache) {
		return nil, nil, key, guard, false
	}
	localGoHashes, ok := verifyCachedGoFilesWithContext(rec.LocalGoFiles, allowBodyEdits, c, cfg, sourceGo, fsWorkers, scanCache)
	if !ok {
		return nil, nil, key, guard, false
	}
	resolvedLocalTests, ok := verifyCachedTestFilesWithContext(rec.LocalTestFiles, testMatchCtx, fsWorkers, scanCache)
	if !ok {
		return nil, nil, key, guard, false
	}

	// Tier 2: check external dirs, missing paths, external strict files,
	// external Go files, and external *_test.go headers using bounded
	// filesystem concurrency and the shared scan cache.
	if !verifyWatchedDirsWithCache(rec.ExternalDirs, excludeDir, excludeName, fsWorkers, scanCache) {
		return nil, nil, key, guard, false
	}
	if !verifyMissingPathsParallel(rec.WatchedMiss, fsWorkers) {
		return nil, nil, key, guard, false
	}
	if !verifyWatchedFileListWithCache(rec.ExternalStrictFiles, fsWorkers, scanCache) {
		return nil, nil, key, guard, false
	}
	extGoHashes, ok := verifyCachedGoFilesWithContext(rec.ExternalGoFiles, allowBodyEdits, c, cfg, sourceGo, fsWorkers, scanCache)
	if !ok {
		return nil, nil, key, guard, false
	}
	resolvedExtTests, ok := verifyCachedTestFilesWithContext(rec.ExternalTestFiles, testMatchCtx, fsWorkers, scanCache)
	if !ok {
		return nil, nil, key, guard, false
	}

	decoded, err := packages.UnmarshalMetadataGraph(rec.GraphJSON)
	if err != nil || len(decoded) == 0 {
		return nil, nil, key, guard, false
	}

	// Record T1-verified file digests and directory stats for downstream
	// fingerprinting (sourceDigests) and capturePreLoadExecutable.
	if scanCache != nil {
		for _, f := range rec.LocalStrictFiles {
			scanCache.recordVerifiedFile(f.Path, f.Hash)
		}
		for _, f := range rec.ExternalStrictFiles {
			scanCache.recordVerifiedFile(f.Path, f.Hash)
		}
		for i, gf := range rec.LocalGoFiles {
			scanCache.recordVerifiedFile(gf.Path, localGoHashes[i])
		}
		for i, gf := range rec.ExternalGoFiles {
			scanCache.recordVerifiedFile(gf.Path, extGoHashes[i])
		}
		testsByDir := make(map[string][]cachedTestFileMeta, len(rec.LocalDirs)+len(rec.ExternalDirs))
		for _, tf := range resolvedLocalTests {
			d := filepath.Dir(tf.Path)
			testsByDir[d] = append(testsByDir[d], tf)
		}
		for _, tf := range resolvedExtTests {
			d := filepath.Dir(tf.Path)
			testsByDir[d] = append(testsByDir[d], tf)
		}
		recordDirs := func(dirs []depfileDirStat) {
			for _, d := range dirs {
				skip := ""
				if d.Path == excludeDir {
					skip = excludeName
				}
				scanCache.recordVerifiedDir(d, skip)
				scanCache.recordVerifiedDirTestFiles(d.Path, testsByDir[d.Path])
			}
		}
		recordDirs(rec.LocalDirs)
		recordDirs(rec.ExternalDirs)
		scanCache.markVerifiedPackages(decoded)
	}
	if c.sourceDigests != nil {
		scanCache.seedSourceDigests(c.sourceDigests, rec.LocalStrictFiles)
		scanCache.seedSourceDigests(c.sourceDigests, rec.ExternalStrictFiles)
		for i, gf := range rec.LocalGoFiles {
			c.sourceDigests.verifyOrRecord(gf.Path, localGoHashes[i])
		}
		for i, gf := range rec.ExternalGoFiles {
			c.sourceDigests.verifyOrRecord(gf.Path, extGoHashes[i])
		}
	}

	if preloadPkgGraphHitHook != nil {
		preloadPkgGraphHitHook(prefix)
	}
	return decoded, rec.PatchImports, key, guard, true
}

func cachedGoFileContains(sorted []cachedGoFileMeta, target string) bool {
	_, found := slices.BinarySearchFunc(sorted, target, func(e cachedGoFileMeta, t string) int {
		return strings.Compare(e.Path, t)
	})
	return found
}

func preloadGraphOutputExclusionSlices(outputPath string, localStrict, extStrict []preloadFileHash, localGo, extGo []cachedGoFileMeta) (dir, name string) {
	if outputPath == "" {
		return "", ""
	}
	cleanOut := filepath.Clean(outputPath)
	if preloadFileHashContains(localStrict, cleanOut) || preloadFileHashContains(extStrict, cleanOut) ||
		cachedGoFileContains(localGo, cleanOut) || cachedGoFileContains(extGo, cleanOut) {
		return "", ""
	}
	return filepath.Dir(cleanOut), filepath.Base(cleanOut)
}

func preloadGraphOutputExclusion(outputPath string, strictFiles map[string]string, goFiles []cachedGoFileMeta) (dir, name string) {
	if outputPath == "" {
		return "", ""
	}
	cleanOut := filepath.Clean(outputPath)
	if _, watched := strictFiles[cleanOut]; watched {
		return "", ""
	}
	for _, gf := range goFiles {
		if gf.Path == cleanOut {
			return "", ""
		}
	}
	return filepath.Dir(cleanOut), filepath.Base(cleanOut)
}

func verifyCachedGoFilesWithContext(files []cachedGoFileMeta, allowBodyEdits bool, c *context, cfg *packages.Config, sourceGo sourceGoConfig, workers int, scanCache *preloadScanCache) ([]string, bool) {
	if len(files) == 0 {
		return nil, true
	}
	probeCtx := &context{
		conf:      cfg,
		buildConf: c.buildConf,
		goVersion: sourceGo.GOVERSION,
	}
	matchCtx, ok := probeCtx.newPreloadMatchContext()
	if !ok {
		return nil, false
	}
	resolved := make([]string, len(files))
	ok = parallelCheck(len(files), workers, func(i int) bool {
		gf := files[i]
		got, err := scanCache.digestFile(gf.Path)
		if err != nil {
			return false
		}
		if got == gf.ContentHash {
			resolved[i] = got
			return true
		}
		if !allowBodyEdits || gf.Sensitive {
			return false
		}
		data, err := os.ReadFile(gf.Path)
		if err != nil {
			return false
		}
		if isGraphSensitiveGoSource(data) {
			return false
		}
		match, err := matchFileBytes(matchCtx, gf.Path, data)
		if err != nil || !match {
			return false
		}
		sig, sigOK := computeGoFileHeaderSig(gf.Path, data)
		if !sigOK || sig != gf.HeaderSig {
			return false
		}
		resolved[i] = digestBytes(data)
		return true
	})
	if !ok {
		return nil, false
	}
	return resolved, true
}

func plannedExecutableOutputPath(dir string, conf *Config, initial []*packages.Package, export *crosscompile.Export) string {
	if conf == nil || conf.Mode != ModeBuild || conf.BuildMode != BuildModeExe || len(initial) != 1 || initial[0] == nil || initial[0].Name != "main" {
		return ""
	}
	out, err := buildOutFmts(defaultExecutableName(initial[0].PkgPath), conf, false, export)
	if err != nil || out == nil || out.Out == "" {
		return ""
	}
	resolveOutputs(dir, out)
	return filepath.Clean(out.Out)
}

func saveCachedPkgGraph(c *context, cfg *packages.Config, sourceGo sourceGoConfig, llgoFiles map[string][]string, prefix, key string, expectedGuard preloadPkgGraphGuard, roots []*packages.Package, patchImports []string, excludeOutputPath string, allowBodyEdits bool) {
	if preloadPkgGraphBeforeSaveHook != nil {
		preloadPkgGraphBeforeSaveHook(prefix)
	}
	if key == "" || len(roots) == 0 || c.preloadUncacheable.Load() || (c.sourceDigests != nil && c.sourceDigests.mutated()) {
		return
	}
	graphJSON, err := packages.MarshalMetadataGraph(roots, llgoFiles)
	if err != nil {
		return
	}
	probeCtx := &context{
		conf:      cfg,
		buildConf: c.buildConf,
		goVersion: sourceGo.GOVERSION,
	}
	matchCtx, matchOK := probeCtx.newPreloadMatchContext()
	if !matchOK {
		return
	}
	var userOverlay map[string]string
	var filtered []string
	var overlay map[string][]byte
	if c.buildConf != nil {
		overlay = c.buildConf.Overlay
	}
	var verifyModuleContext func() bool
	if cfg != nil {
		internalFlag := ""
		if c.buildConf != nil && c.buildConf.sourceOverlayFile != "" {
			internalFlag = "-overlay=" + c.buildConf.sourceOverlayFile
		}
		for _, f := range cfg.BuildFlags {
			if internalFlag != "" && f == internalFlag {
				continue
			}
			filtered = append(filtered, f)
		}
		cmdEnv := commandEnv{dir: cfg.Dir, environ: cfg.Env}
		currentCtxDigest, currentStatDigest, providers, uov, ok := computePreloadModuleContextDigest(cfg.Dir, cmdEnv, filtered, cfg.BuildFlags, sourceGo, overlay)
		if !ok || currentCtxDigest == "" ||
			(expectedGuard.ctxDigest != "" && currentCtxDigest != expectedGuard.ctxDigest) ||
			(expectedGuard.statDigest != "" && currentStatDigest != expectedGuard.statDigest) {
			return
		}
		if !loadedPackagesMatchLocalProviders(providers, roots) {
			return
		}
		userOverlay = uov
		verifyModuleContext = func() bool {
			gotDigest, gotStatDigest, _, _, gotOK := computePreloadModuleContextDigest(cfg.Dir, cmdEnv, filtered, cfg.BuildFlags, sourceGo, overlay)
			return gotOK && gotDigest == currentCtxDigest && gotStatDigest == currentStatDigest
		}
	}
	workers := max(1, c.buildConf.parallelism())

	type dirJob struct {
		pkg      *packages.Package
		cleanDir string
		extras   []string
	}
	type selJob struct {
		path             string
		diskPath         string
		expectedSelected bool
		hasCgo           bool
		canEditBody      bool
	}

	var dirJobs []dirJob
	seenDirJobs := make(map[string]bool)
	var selJobs []selJob
	seenSel := make(map[string]bool)
	var strictJobs []string
	seenStrict := make(map[string]bool)

	dirSet := make(map[string]bool)
	missingSet := make(map[string]bool)
	seenGoMod := make(map[string]bool)
	seenNestedModDirs := make(map[string]bool)

	queueStrict := func(path string) {
		if path == "" {
			return
		}
		path = filepath.Clean(path)
		if overlay != nil {
			if _, overlaid := overlay[path]; overlaid {
				return
			}
		}
		if seenStrict[path] {
			return
		}
		seenStrict[path] = true
		strictJobs = append(strictJobs, path)
	}

	queueSel := func(path string, expectedSelected, hasCgo, canEditBody bool) {
		if path == "" {
			return
		}
		path = filepath.Clean(path)
		if overlay != nil {
			if _, overlaid := overlay[path]; overlaid {
				return
			}
		}
		diskPath := path
		if userOverlay != nil {
			if repl, ok := userOverlay[path]; ok {
				if repl == "" {
					return
				}
				diskPath = filepath.Clean(repl)
			}
		}
		if seenSel[path] {
			return
		}
		seenSel[path] = true
		selJobs = append(selJobs, selJob{
			path:             path,
			diskPath:         diskPath,
			expectedSelected: expectedSelected,
			hasCgo:           hasCgo,
			canEditBody:      canEditBody,
		})
	}

	visitOK := true
	seenPkgs := make(map[*packages.Package]bool)
	packages.Visit(roots, func(p *packages.Package) bool {
		if !visitOK || p == nil || seenPkgs[p] {
			return false
		}
		seenPkgs[p] = true
		if len(p.Errors) > 0 {
			visitOK = false
			return false
		}
		if p.Dir != "" {
			cleanDir := filepath.Clean(p.Dir)
			dirSet[cleanDir] = true
			if !seenDirJobs[cleanDir] {
				seenDirJobs[cleanDir] = true
				dirJobs = append(dirJobs, dirJob{
					pkg:      p,
					cleanDir: cleanDir,
					extras:   llgoFiles[p.PkgPath],
				})
			}
		}
		compiledWithoutPatches := p.CompiledGoFiles
		if patches := llgoFiles[p.PkgPath]; len(patches) > 0 && len(compiledWithoutPatches) > 0 {
			f := make([]string, 0, len(compiledWithoutPatches))
			for _, file := range compiledWithoutPatches {
				if !slices.Contains(patches, file) {
					f = append(f, file)
				}
			}
			compiledWithoutPatches = f
		}
		hasCgo := !slices.Equal(p.GoFiles, compiledWithoutPatches)
		for _, f := range p.GoFiles {
			queueSel(f, true, hasCgo, allowBodyEdits)
		}
		if hasCgo {
			for _, f := range compiledWithoutPatches {
				queueStrict(f)
			}
		}
		for _, f := range p.OtherFiles {
			queueStrict(f)
		}
		for _, f := range p.EmbedFiles {
			queueStrict(f)
		}
		for _, f := range p.IgnoredFiles {
			queueSel(f, false, hasCgo, false)
		}
		for _, f := range llgoFiles[p.PkgPath] {
			queueStrict(f)
		}
		if p.Dir != "" && (len(p.EmbedPatterns) > 0 || len(p.EmbedFiles) > 0) {
			if !verifyPackageEmbedFiles(p, c.sourceDigests, overlay, userOverlay) {
				visitOK = false
				return false
			}
			embedDirs, ok := collectEmbedWatchedDirs(p.Dir, p.EmbedPatterns, p.EmbedFiles)
			if !ok {
				visitOK = false
				return false
			}
			for _, d := range embedDirs {
				dirSet[d] = true
			}
		}
		if modRoot := packageModuleRoot(p); p.Dir != "" && modRoot != "" {
			if !collectMissingNestedGoMods(p.Dir, modRoot, seenNestedModDirs, missingSet) {
				visitOK = false
				return false
			}
		}
		if goMod := resolvePackageGoModPath(p, cfg.Dir); goMod != "" {
			if !seenGoMod[goMod] {
				seenGoMod[goMod] = true
				queueStrict(goMod)
				var modWatchPaths []string
				if sumPath := modSumFilePath(goMod); sumPath != "" {
					modWatchPaths = append(modWatchPaths, sumPath)
				}
				if modRoot := packageModuleRoot(p); modRoot != "" {
					modWatchPaths = append(modWatchPaths, filepath.Join(modRoot, "vendor", "modules.txt"))
				}
				for _, cand := range modWatchPaths {
					if _, err := os.Stat(cand); err == nil {
						queueStrict(cand)
					} else if os.IsNotExist(err) {
						missingSet[cand] = true
					} else {
						visitOK = false
						return false
					}
				}
			}
		}
		return true
	}, nil)
	if !visitOK {
		return
	}

	pkgDirEntries := make(map[string][]os.DirEntry, len(dirJobs))
	if len(dirJobs) > 0 {
		dirResults := make([][]os.DirEntry, len(dirJobs))
		if !parallelCheck(len(dirJobs), workers, func(i int) bool {
			j := dirJobs[i]
			entries, err := os.ReadDir(j.cleanDir)
			if err != nil {
				return false
			}
			if !verifyPackageDirDiscoveredFiles(j.pkg, entries, j.extras, userOverlay) {
				return false
			}
			dirResults[i] = entries
			return true
		}) {
			return
		}
		for i, j := range dirJobs {
			pkgDirEntries[j.cleanDir] = dirResults[i]
		}
	}

	goFilesByPath := make(map[string]cachedGoFileMeta, len(selJobs))
	strictFiles := make(map[string]string, len(strictJobs)+len(selJobs))

	if len(selJobs) > 0 {
		type selResult struct {
			isGoMeta bool
			goMeta   cachedGoFileMeta
			strict   string
		}
		results := make([]selResult, len(selJobs))
		if !parallelCheck(len(selJobs), workers, func(i int) bool {
			j := selJobs[i]
			data, err := os.ReadFile(j.diskPath)
			if err != nil {
				return false
			}
			sum := digestBytes(data)
			if j.diskPath == j.path && c.sourceDigests != nil {
				if !c.sourceDigests.verifyOrRecord(j.path, sum) {
					return false
				}
			}
			if j.expectedSelected {
				match, err := matchFileBytes(matchCtx, j.path, data)
				if err != nil || !match {
					return false
				}
				if j.diskPath == j.path {
					if j.canEditBody && !j.hasCgo {
						sig, sigOK := computeGoFileHeaderSig(j.path, data)
						sensitive := isGraphSensitiveGoSource(data) || !sigOK
						if !sigOK && !sensitive {
							return false
						}
						results[i] = selResult{
							isGoMeta: true,
							goMeta: cachedGoFileMeta{
								Path:        j.path,
								ContentHash: sum,
								HeaderSig:   sig,
								Sensitive:   sensitive,
							},
						}
					} else {
						results[i] = selResult{strict: sum}
					}
				}
				return true
			}
			if j.diskPath == j.path {
				results[i] = selResult{strict: sum}
			}
			if !ignoredFileUsesBuildConstraints(j.path, j.hasCgo) {
				return true
			}
			match, err := matchFileBytes(matchCtx, j.path, data)
			if err != nil {
				return false
			}
			if !match {
				return true
			}
			if strings.HasSuffix(j.path, ".go") {
				if isDocumentationPackage(data) {
					return true
				}
				if !matchCtx.CgoEnabled && fileImportsC(data) {
					return true
				}
			}
			return false
		}) {
			return
		}
		for i, j := range selJobs {
			if results[i].isGoMeta {
				goFilesByPath[j.path] = results[i].goMeta
			} else if results[i].strict != "" {
				strictFiles[j.path] = results[i].strict
			}
		}
	}

	if len(strictJobs) > 0 {
		strictSums := make([]string, len(strictJobs))
		if !parallelCheck(len(strictJobs), workers, func(i int) bool {
			p := strictJobs[i]
			if _, exists := strictFiles[p]; exists {
				return true
			}
			sum, err := digestFile(p)
			if err != nil {
				return false
			}
			if c.sourceDigests != nil && !c.sourceDigests.verifyOrRecord(p, sum) {
				return false
			}
			strictSums[i] = sum
			return true
		}) {
			return
		}
		for i, p := range strictJobs {
			if strictSums[i] != "" {
				strictFiles[p] = strictSums[i]
			}
		}
	}

	// Merge depfile headers, dirs, and missing paths recorded during cgo metadata refresh.
	var depDirStats []depfileDirStat
	if c.preloadDeps != nil {
		c.preloadDeps.mu.Lock()
		for p, hash := range c.preloadDeps.files {
			if overlay != nil {
				if _, overlaid := overlay[p]; overlaid {
					continue
				}
			}
			strictFiles[p] = hash
		}
		for _, d := range c.preloadDeps.dirs {
			depDirStats = append(depDirStats, d)
		}
		for m := range c.preloadDeps.missing {
			missingSet[m] = true
		}
		c.preloadDeps.mu.Unlock()
	}

	goFiles := make([]cachedGoFileMeta, 0, len(goFilesByPath))
	for _, gf := range goFilesByPath {
		// If a file is also in strictFiles (e.g. depfile/other), keep it strict.
		if _, strict := strictFiles[gf.Path]; strict {
			continue
		}
		goFiles = append(goFiles, gf)
	}

	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	excludeDir, excludeName := preloadGraphOutputExclusion(excludeOutputPath, strictFiles, goFiles)
	watchedDirs, err := statWatchedDirsExcludingWithPreRead(dirs, pkgDirEntries, nil, excludeDir, excludeName, workers)
	if err != nil {
		return
	}
	dirByPath := make(map[string]depfileDirStat, len(watchedDirs)+len(depDirStats))
	for _, d := range watchedDirs {
		dirByPath[d.Path] = d
	}
	for _, d := range depDirStats {
		if _, exists := dirByPath[d.Path]; !exists {
			dirByPath[d.Path] = d
		}
	}
	mergedDirs := make([]depfileDirStat, 0, len(dirByPath))
	for _, d := range dirByPath {
		mergedDirs = append(mergedDirs, d)
	}

	watchedMiss := make([]string, 0, len(missingSet))
	for m := range missingSet {
		watchedMiss = append(watchedMiss, m)
	}
	sort.Strings(watchedMiss)

	allPkgs := make([]*packages.Package, 0, len(seenPkgs))
	for p := range seenPkgs {
		allPkgs = append(allPkgs, p)
	}
	testFiles, testOK := collectPackageTestFiles(allPkgs, pkgDirEntries, nil, matchCtx, overlay, userOverlay, workers)
	if !testOK {
		return
	}

	var localRoot string
	if cfg != nil {
		localRoot = resolvePreloadLocalRoot(cfg.Dir, commandEnv{dir: cfg.Dir, environ: cfg.Env}, filtered, sourceGo)
	}
	localGo, extGo := partitionGoFiles(goFiles, localRoot)
	localTest, extTest := partitionTestFiles(testFiles, localRoot)
	localStrict, extStrict := partitionFileHashMap(strictFiles, localRoot)
	localDirs, extDirs := partitionWatchedDirs(mergedDirs, localRoot)

	rec := cachedPkgGraph{
		Version:             preloadPkgGraphVersion,
		Key:                 key,
		GraphJSON:           graphJSON,
		PatchImports:        slices.Clone(patchImports),
		ExcludeOutputPath:   excludeOutputPath,
		LocalGoFiles:        localGo,
		ExternalGoFiles:     extGo,
		LocalTestFiles:      localTest,
		ExternalTestFiles:   extTest,
		LocalStrictFiles:    localStrict,
		ExternalStrictFiles: extStrict,
		LocalDirs:           localDirs,
		ExternalDirs:        extDirs,
		WatchedMiss:         watchedMiss,
	}
	if verifyModuleContext != nil && !verifyModuleContext() {
		return
	}
	raw := marshalCachedPkgGraph(&rec)
	path := preloadPkgGraphCachePath(c.ensureCacheManager().root, prefix, key)
	_ = writeFileAtomicBytes(path, raw)
}
