// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/cmd/compiler/crosscompile"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
)

const preloadPkgGraphVersion = 3

// preloadPkgGraphHitHook is an optional test hook invoked when either the app
// or runtime metadata graph cache hits.
var preloadPkgGraphHitHook func(kind string)

// preloadPkgGraphBeforeSaveHook is an optional test hook invoked right before
// saveCachedPkgGraph snapshots watched inputs after package loading.
var preloadPkgGraphBeforeSaveHook func(prefix string)

type cachedGoFileMeta struct {
	Path        string `json:"path"`
	ContentHash string `json:"content_hash"`
	HeaderSig   string `json:"header_sig"`
	Sensitive   bool   `json:"sensitive,omitempty"`
}

type cachedPkgGraph struct {
	Version           int                `json:"version"`
	Key               string             `json:"key"`
	GraphJSON         json.RawMessage    `json:"graph_json"`
	PatchImports      []string           `json:"patch_imports,omitempty"`
	ExcludeOutputPath string             `json:"exclude_output_path,omitempty"`
	GoFiles           []cachedGoFileMeta `json:"go_files,omitempty"`
	StrictFiles       map[string]string  `json:"strict_files,omitempty"`
	WatchedDirs       []depfileDirStat   `json:"watched_dirs,omitempty"`
	WatchedMiss       []string           `json:"watched_missing,omitempty"`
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
	return filepath.Join(cacheRoot, "meta", prefix+"-"+key+".json")
}

func preloadPkgGraphKey(prefix string, conf *Config, cfg *packages.Config, dedup packages.Deduper, sourceGo sourceGoConfig, llgoFiles map[string][]string, patterns []string) string {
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
	fmt.Fprintf(h, "sg=%s\x00%s\x00%s\x00%s\x00%s\x00%v\x00",
		sourceGo.GOROOT, sourceGo.GOVERSION, sourceGo.GOEXPERIMENT, sourceGo.GOFLAGS, sourceGo.CGO_ENABLED, sourceGo.toolTags)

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
	if hasUserOverlayFlag(filteredFlags) {
		userOverlay, err := cgoGoOverlay(&packages.Config{Dir: driverCfg.Dir, BuildFlags: filteredFlags})
		if err != nil {
			return ""
		}
		keys := make([]string, 0, len(userOverlay))
		for k := range userOverlay {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			target := userOverlay[k]
			if target == "" {
				fmt.Fprintf(h, "uov-del=%s\x00", k)
				continue
			}
			sum, err := digestFile(target)
			if err != nil {
				return ""
			}
			fmt.Fprintf(h, "uov=%s\x00%s\x00%s\x00", k, target, sum)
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
	modFile := effectiveModFileFlag(driverCfg.Dir, filteredFlags)
	recordEffectiveGoMod(h, driverCfg.Dir, modFile, overlay)
	effectiveGoMod := modFile
	if effectiveGoMod == "" {
		effectiveGoMod = findUpwardFilePath(driverCfg.Dir, "go.mod")
	}
	recordSiblingFileHash(h, "modsum", effectiveGoMod, "go.sum", overlay)
	recordSiblingDirExists(h, "modvendor", effectiveGoMod, "vendor")
	recordSiblingFileHash(h, "vendormodules", effectiveGoMod, filepath.Join("vendor", "modules.txt"), overlay)
	recordEffectiveGoWork(h, driverCfg.Dir, cmdEnv, driverCfg.BuildFlags, overlay)
	if work := effectiveGoWork(driverCfg.Dir, cmdEnv, driverCfg.BuildFlags); work != "" && work != "off" {
		if !filepath.IsAbs(work) {
			work = filepath.Join(driverCfg.Dir, work)
		}
		workClean := filepath.Clean(work)
		recordSiblingFileHash(h, "worksum", workClean, "go.work.sum", overlay)
		recordSiblingDirExists(h, "workvendor", workClean, "vendor")
		recordSiblingFileHash(h, "workvendormodules", workClean, filepath.Join("vendor", "modules.txt"), overlay)
		if !recordGoWorkMemberModules(h, workClean, overlay) {
			return ""
		}
	}
	recordEffectiveGoEnv(h, cmdEnv, overlay)
	if goBin, ok := lookPathInCommandEnv(cmdEnv, "go"); ok {
		if fi, err := os.Stat(goBin); err == nil {
			fmt.Fprintf(h, "gobin=%s:%d:%d\x00", goBin, fi.Size(), fi.ModTime().UnixNano())
		}
	}

	return hex.EncodeToString(h.Sum(nil))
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
		if imp.Path.Value == `"C"` {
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

func tryLoadCachedPkgGraph(c *context, cfg *packages.Config, dedup packages.Deduper, sourceGo sourceGoConfig, llgoFiles map[string][]string, patterns []string, prefix string, allowBodyEdits bool) (roots []*packages.Package, patchImports []string, key string, hit bool) {
	key = preloadPkgGraphKey(prefix, c.buildConf, cfg, dedup, sourceGo, llgoFiles, patterns)
	if key == "" {
		return nil, nil, "", false
	}
	cacheRoot := c.ensureCacheManager().root
	path := preloadPkgGraphCachePath(cacheRoot, prefix, key)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, key, false
	}
	var rec cachedPkgGraph
	if json.Unmarshal(raw, &rec) != nil || rec.Version != preloadPkgGraphVersion || rec.Key != key || len(rec.GraphJSON) == 0 {
		return nil, nil, key, false
	}

	workers := max(1, c.buildConf.parallelism())
	excludeDir, excludeName := preloadGraphOutputExclusion(rec.ExcludeOutputPath, rec.StrictFiles, rec.GoFiles)
	if !verifyWatchedDirs(rec.WatchedDirs, excludeDir, excludeName, workers) {
		return nil, nil, key, false
	}
	if !verifyMissingPaths(rec.WatchedMiss) {
		return nil, nil, key, false
	}
	if !verifyWatchedFileHashes(rec.StrictFiles, workers) {
		return nil, nil, key, false
	}

	if !verifyCachedGoFilesWithContext(rec.GoFiles, allowBodyEdits, c, cfg, sourceGo, workers) {
		return nil, nil, key, false
	}

	decoded, err := packages.UnmarshalMetadataGraph(rec.GraphJSON)
	if err != nil || len(decoded) == 0 {
		return nil, nil, key, false
	}
	if preloadPkgGraphHitHook != nil {
		preloadPkgGraphHitHook(prefix)
	}
	return decoded, rec.PatchImports, key, true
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

func verifyCachedGoFilesWithContext(files []cachedGoFileMeta, allowBodyEdits bool, c *context, cfg *packages.Config, sourceGo sourceGoConfig, workers int) bool {
	if len(files) == 0 {
		return true
	}
	probeCtx := &context{
		conf:      cfg,
		buildConf: c.buildConf,
		goVersion: sourceGo.GOVERSION,
	}
	matchCtx, ok := probeCtx.newPreloadMatchContext()
	if !ok {
		return false
	}
	checkOne := func(gf cachedGoFileMeta) bool {
		data, err := os.ReadFile(gf.Path)
		if err != nil {
			return false
		}
		if digestBytes(data) == gf.ContentHash {
			return true
		}
		if !allowBodyEdits || gf.Sensitive {
			return false
		}
		if isGraphSensitiveGoSource(data) {
			return false
		}
		match, err := matchFileBytes(matchCtx, gf.Path, data)
		if err != nil || !match {
			return false
		}
		sig, ok := computeGoFileHeaderSig(gf.Path, data)
		return ok && sig == gf.HeaderSig
	}
	if workers <= 1 || len(files) < 8 {
		for _, gf := range files {
			if !checkOne(gf) {
				return false
			}
		}
		return true
	}
	var failed atomic.Bool
	jobs := make(chan cachedGoFileMeta, len(files))
	for _, gf := range files {
		jobs <- gf
	}
	close(jobs)
	n := min(workers, len(files))
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			for gf := range jobs {
				if failed.Load() {
					return
				}
				if !checkOne(gf) {
					failed.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	return !failed.Load()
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

func saveCachedPkgGraph(c *context, cfg *packages.Config, sourceGo sourceGoConfig, llgoFiles map[string][]string, prefix, key string, roots []*packages.Package, patchImports []string, excludeOutputPath string, allowBodyEdits bool) {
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
	if cfg != nil {
		internalFlag := ""
		if c.buildConf != nil && c.buildConf.sourceOverlayFile != "" {
			internalFlag = "-overlay=" + c.buildConf.sourceOverlayFile
		}
		var filtered []string
		for _, f := range cfg.BuildFlags {
			if internalFlag != "" && f == internalFlag {
				continue
			}
			filtered = append(filtered, f)
		}
		if hasUserOverlayFlag(filtered) {
			userOverlay, err = cgoGoOverlay(&packages.Config{Dir: cfg.Dir, BuildFlags: filtered})
			if err != nil {
				return
			}
		}
	}

	var overlay map[string][]byte
	if c.buildConf != nil {
		overlay = c.buildConf.Overlay
	}
	goFilesByPath := make(map[string]cachedGoFileMeta)
	strictFiles := make(map[string]string)
	dirSet := make(map[string]bool)
	pkgDirEntries := make(map[string][]os.DirEntry)
	missingSet := make(map[string]bool)

	addStrict := func(path string) bool {
		if path == "" {
			return true
		}
		path = filepath.Clean(path)
		if overlay != nil {
			if _, overlaid := overlay[path]; overlaid {
				return true
			}
		}
		if _, exists := strictFiles[path]; exists {
			return true
		}
		sum, err := digestFile(path)
		if err != nil {
			return false
		}
		if c.sourceDigests != nil {
			if prev, err := c.sourceDigests.hash(path, nil); err != nil || prev != sum {
				return false
			}
		}
		strictFiles[path] = sum
		return true
	}

	checkAndAddFile := func(path string, expectedSelected, hasCgo, canEditBody bool) bool {
		if path == "" {
			return true
		}
		path = filepath.Clean(path)
		if overlay != nil {
			if _, overlaid := overlay[path]; overlaid {
				return true
			}
		}
		diskPath := path
		if userOverlay != nil {
			if repl, ok := userOverlay[path]; ok {
				if repl == "" {
					return true
				}
				diskPath = filepath.Clean(repl)
			}
		}
		data, err := os.ReadFile(diskPath)
		if err != nil {
			return false
		}
		sum := digestBytes(data)
		if diskPath == path && c.sourceDigests != nil {
			if prev, err := c.sourceDigests.hash(path, nil); err != nil || prev != sum {
				return false
			}
		}
		if expectedSelected {
			match, err := matchFileBytes(matchCtx, path, data)
			if err != nil || !match {
				return false
			}
			if diskPath == path {
				if canEditBody && !hasCgo {
					sig, sigOK := computeGoFileHeaderSig(path, data)
					sensitive := isGraphSensitiveGoSource(data) || !sigOK
					if !sigOK && !sensitive {
						return false
					}
					goFilesByPath[path] = cachedGoFileMeta{
						Path:        path,
						ContentHash: sum,
						HeaderSig:   sig,
						Sensitive:   sensitive,
					}
				} else {
					strictFiles[path] = sum
				}
			}
			return true
		}
		if diskPath == path {
			strictFiles[path] = sum
		}
		if !ignoredFileUsesBuildConstraints(path, hasCgo) {
			return true
		}
		match, err := matchFileBytes(matchCtx, path, data)
		if err != nil {
			return false
		}
		if !match {
			return true
		}
		if strings.HasSuffix(path, ".go") {
			if isDocumentationPackage(data) {
				return true
			}
			if !matchCtx.CgoEnabled && fileImportsC(data) {
				return true
			}
		}
		return false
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
			entries, err := os.ReadDir(cleanDir)
			if err != nil {
				visitOK = false
				return false
			}
			if !verifyPackageDirDiscoveredFiles(p, entries, llgoFiles[p.PkgPath], userOverlay) {
				visitOK = false
				return false
			}
			pkgDirEntries[cleanDir] = entries
		}
		compiledWithoutPatches := p.CompiledGoFiles
		if patches := llgoFiles[p.PkgPath]; len(patches) > 0 && len(compiledWithoutPatches) > 0 {
			filtered := make([]string, 0, len(compiledWithoutPatches))
			for _, f := range compiledWithoutPatches {
				if !slices.Contains(patches, f) {
					filtered = append(filtered, f)
				}
			}
			compiledWithoutPatches = filtered
		}
		hasCgo := !slices.Equal(p.GoFiles, compiledWithoutPatches)
		for _, f := range p.GoFiles {
			if !checkAndAddFile(f, true, hasCgo, allowBodyEdits) {
				visitOK = false
				return false
			}
		}
		for _, f := range compiledWithoutPatches {
			if hasCgo {
				if !addStrict(f) {
					visitOK = false
					return false
				}
			}
		}
		for _, f := range p.OtherFiles {
			if !addStrict(f) {
				visitOK = false
				return false
			}
		}
		for _, f := range p.EmbedFiles {
			if !addStrict(f) {
				visitOK = false
				return false
			}
		}
		for _, f := range p.IgnoredFiles {
			if !checkAndAddFile(f, false, hasCgo, false) {
				visitOK = false
				return false
			}
		}
		for _, f := range llgoFiles[p.PkgPath] {
			if !addStrict(f) {
				visitOK = false
				return false
			}
		}
		if p.Dir != "" && (len(p.EmbedPatterns) > 0 || len(p.EmbedFiles) > 0) {
			embedDirs, ok := collectEmbedWatchedDirs(p.Dir, p.EmbedPatterns, p.EmbedFiles)
			if !ok {
				visitOK = false
				return false
			}
			for _, d := range embedDirs {
				dirSet[d] = true
			}
		}
		if p.Module != nil && p.Module.GoMod != "" {
			goMod := filepath.Clean(p.Module.GoMod)
			if !addStrict(goMod) {
				visitOK = false
				return false
			}
			for _, rel := range []string{"go.sum", filepath.Join("vendor", "modules.txt")} {
				cand := filepath.Join(filepath.Dir(goMod), rel)
				if _, err := os.Stat(cand); err == nil {
					if !addStrict(cand) {
						visitOK = false
						return false
					}
				} else if os.IsNotExist(err) {
					missingSet[cand] = true
				} else {
					visitOK = false
					return false
				}
			}
		}
		return true
	}, nil)
	if !visitOK {
		return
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
	sort.Slice(goFiles, func(i, j int) bool { return goFiles[i].Path < goFiles[j].Path })

	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	excludeDir, excludeName := preloadGraphOutputExclusion(excludeOutputPath, strictFiles, goFiles)
	watchedDirs, err := statWatchedDirsExcludingWithPreRead(dirs, pkgDirEntries, excludeDir, excludeName)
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
	sort.Slice(mergedDirs, func(i, j int) bool { return mergedDirs[i].Path < mergedDirs[j].Path })

	watchedMiss := make([]string, 0, len(missingSet))
	for m := range missingSet {
		watchedMiss = append(watchedMiss, m)
	}
	sort.Strings(watchedMiss)

	rec := cachedPkgGraph{
		Version:           preloadPkgGraphVersion,
		Key:               key,
		GraphJSON:         graphJSON,
		PatchImports:      slices.Clone(patchImports),
		ExcludeOutputPath: excludeOutputPath,
		GoFiles:           goFiles,
		StrictFiles:       strictFiles,
		WatchedDirs:       mergedDirs,
		WatchedMiss:       watchedMiss,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	path := preloadPkgGraphCachePath(c.ensureCacheManager().root, prefix, key)
	_ = writeManifest(path, string(raw))
}
