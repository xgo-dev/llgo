// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	gobuild "go/build"
	"go/parser"
	"go/token"
	goversion "go/version"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/goembed"
	"github.com/xgo-dev/llgo/cmd/compiler/internal/cachelock"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/cmd/compiler/quoted"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

const preloadExecutableReceiptVersion = 7

// preloadExecutableHitHook is an optional test hook invoked when a build
// reuses an existing executable before package loading or LLVM initialization.
var preloadExecutableHitHook func(output string)

// preloadExecutableBeforeCaptureHook is an optional test hook invoked right
// before capturePreLoadExecutable snapshots watched inputs after package loading.
var preloadExecutableBeforeCaptureHook func()

// preloadExecutableBeforePublishHook is an optional test hook invoked right
// before publish() re-verifies watched inputs against disk.
var preloadExecutableBeforePublishHook func(output string)

type preloadExternLink struct {
	Spec string   `json:"spec"`
	Args []string `json:"args"`
}

// preloadExecutableReceipt records the complete pre-load validity proof for a
// single Darwin native executable build. Every file hash corresponds to the
// exact bytes read during the certifying build, including IgnoredFiles so
// build-tag edits that preserve file size and mtime still invalidate.
type preloadExecutableReceipt struct {
	Version           int                  `json:"version"`
	InvocationKey     string               `json:"invocation_key"`
	Action            string               `json:"action"`
	OutputPath        string               `json:"output_path"`
	ExcludeOutputPath string               `json:"exclude_output_path,omitempty"`
	OutputHash        string               `json:"output_hash"`
	OutputMode        os.FileMode          `json:"output_mode"`
	DriverJob         string               `json:"driver_job"`
	Args              []string             `json:"args"`
	LinkFiles         []preloadFileHash    `json:"link_files"`
	LinkMissing       []string             `json:"link_missing,omitempty"`
	ExternLinks       []preloadExternLink  `json:"extern_links,omitempty"`
	LocalFiles        []preloadFileHash    `json:"local_files,omitempty"`
	ExternalFiles     []preloadFileHash    `json:"external_files,omitempty"`
	LocalTestFiles    []cachedTestFileMeta `json:"local_test_files,omitempty"`
	ExternalTestFiles []cachedTestFileMeta `json:"external_test_files,omitempty"`
	LocalDirs         []depfileDirStat     `json:"local_dirs,omitempty"`
	ExternalDirs      []depfileDirStat     `json:"external_dirs,omitempty"`
	WatchedMiss       []string             `json:"watched_missing,omitempty"`
}

type preloadExecutableState struct {
	path                string
	invocationKey       string
	outputPath          string
	excludeOutputPath   string
	localRoot           string
	externLinks         []preloadExternLink
	localFiles          []preloadFileHash
	externalFiles       []preloadFileHash
	localTestFiles      []cachedTestFileMeta
	externalTestFiles   []cachedTestFileMeta
	localDirs           []depfileDirStat
	externalDirs        []depfileDirStat
	watchedMiss         []string
	matchCtx            gobuild.Context
	overlay             map[string][]byte
	sourceDigests       *sourceDigests
	deps                *preloadDepTracker
	uncacheable         *atomic.Bool
	verifyModuleContext func() bool
}

type preloadDepTracker struct {
	mu      sync.Mutex
	files   map[string]string
	dirs    map[string]depfileDirStat
	missing map[string]bool
}

func (t *preloadDepTracker) record(df *depfileRecord) {
	if t == nil || df == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.files == nil {
		t.files = make(map[string]string)
		t.dirs = make(map[string]depfileDirStat)
		t.missing = make(map[string]bool)
	}
	for _, f := range df.Files {
		if f.Path != "" && f.Hash != "" {
			t.files[filepath.Clean(f.Path)] = f.Hash
		}
	}
	for _, d := range df.Dirs {
		if d.Path != "" {
			t.dirs[filepath.Clean(d.Path)] = depfileDirStat{
				Path:   filepath.Clean(d.Path),
				Exists: d.Exists,
				Hash:   d.Hash,
			}
		}
	}
	for _, m := range df.Missing {
		if m != "" {
			t.missing[filepath.Clean(m)] = true
		}
	}
}

func (t *preloadDepTracker) recordFile(path, hash string) {
	if t == nil || path == "" || hash == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.files == nil {
		t.files = make(map[string]string)
	}
	t.files[filepath.Clean(path)] = hash
}

func executableOutputReceiptPath(cacheRoot, outputPath string) string {
	return filepath.Join(cacheRoot, "executables", digestBytes([]byte(outputPath))+".json")
}

func executableOutputLockPath(cacheRoot, outputPath string) string {
	return executableOutputReceiptPath(cacheRoot, outputPath) + ".lock"
}

func preloadExecutableReceiptPath(cacheRoot, invKey string) string {
	return filepath.Join(cacheRoot, "executables", "preload-"+invKey+".bin")
}

func preloadExecutablePatternEligible(patterns []string) bool {
	if len(patterns) != 1 {
		return false
	}
	pat := patterns[0]
	if pat == "" || strings.Contains(pat, "...") || strings.Contains(pat, "=") || strings.HasSuffix(pat, ".go") {
		return false
	}
	switch pat {
	case "all", "std", "cmd", "work", "tool":
		return false
	}
	return true
}

func hasExternalPackagesDriver(cmdEnv commandEnv) bool {
	driver := commandEnvLookup(cmdEnv, "GOPACKAGESDRIVER")
	if driver == "off" {
		return false
	}
	if driver != "" {
		return true
	}
	_, found := lookPathInCommandEnv(cmdEnv, "gopackagesdriver")
	return found
}

func preloadExecutableEligible(inv Invocation, conf *Config, cmdEnv commandEnv, patterns []string) bool {
	if !inv.artifactOnly || inv.multipleInitials {
		return false
	}
	if !preloadExecutablePatternEligible(patterns) {
		return false
	}
	if hasExternalPackagesDriver(cmdEnv) {
		return false
	}
	if runtime.GOOS != "darwin" || conf.Goos != "darwin" || conf.Target != "" || conf.Goarch != runtime.GOARCH {
		return false
	}
	if conf.Mode != ModeBuild || conf.BuildMode != BuildModeExe {
		return false
	}
	if !cacheEnabled() || !useInMemoryNativeCodegenConf(conf) || conf.CheckLLFiles || conf.ForceRebuild {
		return false
	}
	if !isEnvOn(llgoEscapeCache, true) {
		return false
	}
	if conf.ModuleHook != nil || conf.TestPythonPackage != nil || conf.Coverage != nil ||
		conf.CollectPackageMeta || conf.DebugArtifactModeSet || conf.SizeReport || conf.PrintPackages ||
		conf.GenLL || conf.CheckLinkArgs || conf.EscapeDiagnostics != 0 || conf.DependencyEscapeDiagnostics != 0 ||
		conf.ltoEnabled() || conf.PCLNMode == PCLNExternal || conf.DebugArtifactMode == DebugArtifactExternal ||
		conf.LinkOptions != (LinkOptions{}) || conf.deadcodeDropEnabled() {
		return false
	}
	return true
}

func preLoadExecutableKey(c *context, cfg *packages.Config, sourceGo sourceGoConfig, llgoFiles map[string][]string, patterns []string) string {
	conf := c.buildConf
	options := *conf
	options.BuildTrace, options.Verbose, options.PrintCommands = "", false, false
	// Random temp file path from prepareSourceOverlay; actual contents are hashed below.
	options.sourceOverlayFile = ""
	options.Overlay = nil
	options.SourceOverlay = nil
	// Hook fields cannot be marshaled even when nil.
	settings := struct {
		*Config
		ModuleHook, TestPythonPackage bool
	}{Config: &options}

	// Filter out the transient -overlay=<sourceOverlayFile> flag while preserving
	// all other flags verbatim.
	var filteredFlags []string
	internalOverlayFlag := ""
	if conf.sourceOverlayFile != "" {
		internalOverlayFlag = "-overlay=" + conf.sourceOverlayFile
	}
	for _, f := range cfg.BuildFlags {
		if internalOverlayFlag != "" && f == internalOverlayFlag {
			continue
		}
		filteredFlags = append(filteredFlags, f)
	}

	h := sha256.New()
	fmt.Fprintf(h, "darwin-preload-exe-v%d\x00", preloadExecutableReceiptVersion)
	settingsJSON, err := json.Marshal([]any{
		settings,
		patterns,
		filteredFlags,
		c.commands.dir,
		c.commands.environ,
		cfg.Dir,
		cfg.Env,
		sourceGo.GOROOT,
		sourceGo.GOVERSION,
		sourceGo.GOEXPERIMENT,
		sourceGo.GOFLAGS,
		sourceGo.GOWORK,
		sourceGo.GO111MODULE,
		sourceGo.GOMOD,
		sourceGo.CGO_ENABLED,
		sourceGo.CGO_CFLAGS,
		sourceGo.CGO_CPPFLAGS,
		sourceGo.CGO_CXXFLAGS,
		sourceGo.toolTags,
		c.crossCompile.Toolchain,
		c.crossCompile.LDFLAGS,
		c.crossCompile.BuildTags,
		c.crossCompile.LLVMTarget,
		c.crossCompile.TargetABI,
		c.getLLVMVersion(),
		env.LLGoRuntimeDir(),
	})
	if err != nil {
		return ""
	}
	h.Write(settingsJSON)
	h.Write([]byte{0})

	// Hash SourceOverlay contents and backing file paths.
	if len(conf.SourceOverlay) > 0 {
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
	// Hash effective conf.Overlay (includes source patches + runtime overlays).
	if len(conf.Overlay) > 0 {
		keys := make([]string, 0, len(conf.Overlay))
		for k := range conf.Overlay {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "ov=%s\x00%s\x00", k, digestBytes(conf.Overlay[k]))
		}
	}
	// Hash appended source-patch llgoFiles map.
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

	// Hash user -overlay, effective go.mod / -modfile (+ derived .sum and main
	// module root vendor), go.work (+ derived .sum and vendor), and GOENV.
	modCtxDir := c.commands.dir
	if modCtxDir == "" {
		modCtxDir = cfg.Dir
	}
	ctxDigest, statDigest, _, _, ok := computePreloadModuleContextDigest(modCtxDir, c.commands, filteredFlags, cfg.BuildFlags, sourceGo, conf.Overlay)
	if !ok {
		return ""
	}
	c.preloadCtxDigest = ctxDigest
	c.preloadCtxStatDigest = statDigest
	fmt.Fprintf(h, "modctx=%s\x00", ctxDigest)
	if goBin, ok := lookPathInCommandEnv(c.commands, "go"); ok {
		if fi, err := os.Stat(goBin); err == nil {
			fmt.Fprintf(h, "gobin=%s:%d:%d\x00", goBin, fi.Size(), fi.ModTime().UnixNano())
		}
	}

	return hex.EncodeToString(h.Sum(nil))
}

func modFileFromFlags(flags []string) (string, bool) {
	var modFile string
	var set bool
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if (f == "-modfile" || f == "--modfile") && i+1 < len(flags) {
			modFile = flags[i+1]
			set = true
			i++
		} else if strings.HasPrefix(f, "-modfile=") {
			modFile = strings.TrimPrefix(f, "-modfile=")
			set = true
		} else if strings.HasPrefix(f, "--modfile=") {
			modFile = strings.TrimPrefix(f, "--modfile=")
			set = true
		}
	}
	return modFile, set
}

func effectiveModFileFlag(dir string, cmdEnv commandEnv, flags []string) string {
	var modFile string
	if goflags := commandEnvLookup(cmdEnv, "GOFLAGS"); goflags != "" {
		if words, err := quoted.Split(goflags); err == nil {
			if mf, set := modFileFromFlags(words); set {
				modFile = mf
			}
		}
	}
	if mf, set := modFileFromFlags(flags); set {
		modFile = mf
	}
	if modFile == "" {
		return ""
	}
	if !filepath.IsAbs(modFile) {
		base := dir
		if base == "" {
			base = cmdEnv.dir
		}
		if base == "" {
			base, _ = os.Getwd()
		}
		if base != "" {
			modFile = filepath.Join(base, modFile)
		}
	}
	return filepath.Clean(modFile)
}

func resolvePackageGoModPath(p *packages.Package, baseDir string) string {
	if p == nil || p.Module == nil || p.Module.GoMod == "" {
		return ""
	}
	goMod := p.Module.GoMod
	if !filepath.IsAbs(goMod) {
		if baseDir != "" {
			goMod = filepath.Join(baseDir, goMod)
		} else if p.Module.Dir != "" {
			goMod = filepath.Join(p.Module.Dir, goMod)
		}
	}
	return filepath.Clean(goMod)
}

func modSumFilePath(modFile string) string {
	if modFile == "" {
		return ""
	}
	modFile = filepath.Clean(modFile)
	if !strings.HasSuffix(modFile, ".mod") {
		return ""
	}
	return strings.TrimSuffix(modFile, ".mod") + ".sum"
}

func recordModuleAndWorkspaceContext(h io.Writer, dir string, cmdEnv commandEnv, filteredFlags, buildFlags []string, sourceGo sourceGoConfig, overlay map[string][]byte) bool {
	_, ok := resolveModuleAndWorkspaceContext(h, nil, dir, cmdEnv, filteredFlags, buildFlags, sourceGo, overlay)
	return ok
}

func effectiveGo111Module(cmdEnv commandEnv, sourceGo sourceGoConfig) string {
	if v := commandEnvLookup(cmdEnv, "GO111MODULE"); v != "" {
		return v
	}
	return sourceGo.GO111MODULE
}

func recordControlFileStat(statH io.Writer, tag, path string, overlay map[string][]byte) {
	if statH == nil || path == "" {
		return
	}
	path = filepath.Clean(path)
	if overlay != nil {
		if _, ok := overlay[path]; ok {
			fmt.Fprintf(statH, "%s=overlay:%s\x00", tag, path)
			return
		}
	}
	writeStat := func(prefix, target string, fi os.FileInfo, err error) {
		if err != nil {
			if os.IsNotExist(err) {
				fmt.Fprintf(statH, "%s=missing:%s\x00", prefix, target)
			} else {
				fmt.Fprintf(statH, "%s=err:%s:%v\x00", prefix, target, err)
			}
			return
		}
		dev, ino, csec, cnsec, hasID := statFileIdentity(fi)
		fmt.Fprintf(statH, "%s=%s:%d:%d:%d:%t:%d:%d:%d:%d\x00",
			prefix, target, uint32(fi.Mode()), fi.Size(), fi.ModTime().UnixNano(),
			hasID, dev, ino, csec, cnsec)
	}
	// Record any intermediate symlink ancestors (e.g. -modfile=config/dev.mod
	// where config is a directory symlink repointed and restored mid-build).
	// Regular directories are intentionally skipped so writing build outputs in
	// the module directory does not trigger false publication aborts.
	for anc := filepath.Dir(path); anc != "" && anc != "." && anc != string(filepath.Separator); {
		if afi, aerr := os.Lstat(anc); aerr == nil && afi.Mode()&os.ModeSymlink != 0 {
			writeStat(tag+":anc", anc, afi, nil)
			if linkTarget, lerr := os.Readlink(anc); lerr == nil {
				fmt.Fprintf(statH, "%s:anclink=%s->%s\x00", tag, anc, linkTarget)
			}
		}
		parent := filepath.Dir(anc)
		if parent == anc {
			break
		}
		anc = parent
	}
	lfi, lerr := os.Lstat(path)
	writeStat(tag+":lstat", path, lfi, lerr)
	if lerr == nil && lfi.Mode()&os.ModeSymlink != 0 {
		if linkTarget, err := os.Readlink(path); err == nil {
			fmt.Fprintf(statH, "%s:link=%s->%s\x00", tag, path, linkTarget)
		}
		fi, err := os.Stat(path)
		writeStat(tag+":stat", path, fi, err)
	}
}

func effectiveGoModCache(cmdEnv commandEnv, sourceGo sourceGoConfig) string {
	if v := commandEnvLookup(cmdEnv, "GOMODCACHE"); v != "" {
		return filepath.Clean(v)
	}
	if sourceGo.GOMODCACHE != "" {
		return filepath.Clean(sourceGo.GOMODCACHE)
	}
	gopath := commandEnvLookup(cmdEnv, "GOPATH")
	if gopath == "" {
		gopath = gobuild.Default.GOPATH
	}
	for _, entry := range filepath.SplitList(gopath) {
		if entry != "" {
			return filepath.Clean(filepath.Join(entry, "pkg", "mod"))
		}
	}
	return ""
}

func effectiveGoEnvFilePath(cmdEnv commandEnv) string {
	goenv := commandEnvLookup(cmdEnv, "GOENV")
	if goenv == "off" {
		return ""
	}
	if goenv == "" {
		if cfgDir, err := os.UserConfigDir(); err == nil {
			goenv = filepath.Join(cfgDir, "go", "env")
		}
	}
	if goenv == "" {
		return ""
	}
	if !filepath.IsAbs(goenv) {
		base := cmdEnv.dir
		if base == "" {
			base, _ = os.Getwd()
		}
		if base != "" {
			goenv = filepath.Join(base, goenv)
		}
	}
	return filepath.Clean(goenv)
}

func parseVendorModulesVersions(vendorModulesPath string, overlay map[string][]byte) map[string]string {
	if vendorModulesPath == "" {
		return nil
	}
	vendorModulesPath = filepath.Clean(vendorModulesPath)
	var data []byte
	if overlay != nil {
		if ov, ok := overlay[vendorModulesPath]; ok {
			data = ov
		}
	}
	if data == nil {
		var err error
		data, err = os.ReadFile(vendorModulesPath)
		if err != nil {
			return nil
		}
	}
	var out map[string]string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "# ") {
			continue
		}
		fields := strings.Fields(line[2:])
		if len(fields) < 2 {
			continue
		}
		modPath, modVer := fields[0], fields[1]
		if modPath == "" || !semver.IsValid(modVer) {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[modPath] = modVer
	}
	return out
}

func computePreloadModuleContextDigest(dir string, cmdEnv commandEnv, filteredFlags, buildFlags []string, sourceGo sourceGoConfig, overlay map[string][]byte) (digest string, statDigest string, providers preloadModuleProviders, userOverlay map[string]string, ok bool) {
	if dir == "" {
		dir = cmdEnv.dir
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	h := sha256.New()
	statH := sha256.New()
	userOverlay, ok = loadUserOverlayForPreload(dir, cmdEnv, filteredFlags)
	if !ok {
		return "", "", preloadModuleProviders{}, nil, false
	}
	if len(userOverlay) > 0 {
		activeControlPaths := activeModuleControlPaths(dir, cmdEnv, filteredFlags, buildFlags, sourceGo)
		if userOverlayTouchesModuleControlFile(userOverlay, activeControlPaths) {
			return "", "", preloadModuleProviders{}, nil, false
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
				return "", "", preloadModuleProviders{}, nil, false
			}
			fmt.Fprintf(h, "uov=%s\x00%s\x00%s\x00", k, target, sum)
			recordControlFileStat(statH, "uov", target, nil)
		}
	}
	providers, ok = resolveModuleAndWorkspaceContext(h, statH, dir, cmdEnv, filteredFlags, buildFlags, sourceGo, overlay)
	if !ok {
		return "", "", preloadModuleProviders{}, nil, false
	}
	recordEffectiveGoEnv(h, cmdEnv, overlay)
	recordControlFileStat(statH, "goenv", effectiveGoEnvFilePath(cmdEnv), overlay)
	return hex.EncodeToString(h.Sum(nil)), hex.EncodeToString(statH.Sum(nil)), providers, userOverlay, true
}

func resolveModuleAndWorkspaceContext(h, statH io.Writer, dir string, cmdEnv commandEnv, filteredFlags, buildFlags []string, sourceGo sourceGoConfig, overlay map[string][]byte) (preloadModuleProviders, bool) {
	if dir == "" {
		dir = cmdEnv.dir
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	explicitGo111Mod := commandEnvLookup(cmdEnv, "GO111MODULE")
	go111mod := effectiveGo111Module(cmdEnv, sourceGo)
	if go111mod == "off" {
		// Bypass preload caches in GOPATH mode where multi-entry GOPATH
		// shadowing can change import resolution without touching go.mod.
		return preloadModuleProviders{}, false
	}
	modFile := effectiveModFileFlag(dir, cmdEnv, filteredFlags)
	if modFile != "" && !strings.HasSuffix(modFile, ".mod") {
		return preloadModuleProviders{}, false
	}
	mainGoMod := findUpwardFilePath(dir, "go.mod")
	if modFile != "" && mainGoMod == "" {
		return preloadModuleProviders{}, false
	}
	effectiveGoMod := modFile
	if effectiveGoMod == "" {
		effectiveGoMod = mainGoMod
	}
	modRootDir := ""
	if mainGoMod != "" {
		modRootDir = filepath.Clean(filepath.Dir(mainGoMod))
	}
	fmt.Fprintf(h, "modroot=%s\x00", modRootDir)
	recordEffectiveGoMod(h, dir, effectiveGoMod, overlay)
	recordControlFileStat(statH, "mod", effectiveGoMod, overlay)
	modSum := modSumFilePath(effectiveGoMod)
	recordOptionalFileHash(h, "modsum", modSum, overlay)
	recordControlFileStat(statH, "modsum", modSum, overlay)
	var mainVendorModulesPath string
	if mainGoMod != "" {
		mainVendorModulesPath = filepath.Join(modRootDir, "vendor", "modules.txt")
		recordSiblingDirExists(h, "modvendor", mainGoMod, "vendor")
		recordOptionalFileHash(h, "vendormodules", mainVendorModulesPath, overlay)
		recordControlFileStat(statH, "vendormodules", mainVendorModulesPath, overlay)
	} else {
		fmt.Fprintf(h, "modvendor=none\x00vendormodules=none\x00")
	}
	recordEffectiveGoWorkWithSourceGo(h, dir, cmdEnv, buildFlags, sourceGo, overlay)
	if work := effectiveGoWorkWithSourceGo(dir, cmdEnv, buildFlags, sourceGo); work != "" && work != "off" {
		if modFile != "" {
			// Go disallows -modfile in workspace mode; fall back to go list.
			return preloadModuleProviders{}, false
		}
		if !filepath.IsAbs(work) {
			work = filepath.Join(dir, work)
		}
		workClean := filepath.Clean(work)
		recordControlFileStat(statH, "work", workClean, overlay)
		recordOptionalFileHash(h, "worksum", workClean+".sum", overlay)
		recordControlFileStat(statH, "worksum", workClean+".sum", overlay)
		recordSiblingDirExists(h, "workvendor", workClean, "vendor")
		workVendorModules := filepath.Join(filepath.Dir(workClean), "vendor", "modules.txt")
		recordOptionalFileHash(h, "workvendormodules", workVendorModules, overlay)
		recordControlFileStat(statH, "workvendormodules", workVendorModules, overlay)
		providers, ok := recordGoWorkMemberModules(h, statH, workClean, overlay)
		if ok {
			providers.vendorVersions = parseVendorModulesVersions(workVendorModules, overlay)
			providers.modCacheDir = effectiveGoModCache(cmdEnv, sourceGo)
		}
		return providers, ok
	}
	// Not in workspace mode. When Go resolved module state (sourceGo.GOROOT != "")
	// and the caller did not explicitly force GO111MODULE=on (as runtimePackageConfig
	// does for LLGO_ROOT), trust Go's actual GOMOD decision (which handles cases like
	// GO111MODULE=auto ignoring go.mod in os.TempDir() root and entering GOPATH mode).
	if sourceGo.GOROOT != "" && explicitGo111Mod != "on" {
		if sourceGo.GOMOD == "" {
			return preloadModuleProviders{}, false
		}
		if sourceGo.GOMOD == os.DevNull {
			if mainGoMod != "" && modFile == "" {
				return preloadModuleProviders{}, false
			}
		} else {
			if effectiveGoMod == "" {
				return preloadModuleProviders{}, false
			}
			gotMod := canonicalOverlayPath(sourceGo.GOMOD)
			if gotMod != canonicalOverlayPath(mainGoMod) && gotMod != canonicalOverlayPath(effectiveGoMod) {
				return preloadModuleProviders{}, false
			}
		}
	}
	if effectiveGoMod != "" {
		if go111mod == "auto" && sourceGo.GOROOT == "" && mainGoMod != "" &&
			canonicalOverlayPath(filepath.Dir(mainGoMod)) == canonicalOverlayPath(os.TempDir()) {
			return preloadModuleProviders{}, false
		}
		providers, ok := checkEffectiveGoModNoOverlapWithProviders(h, statH, modRootDir, effectiveGoMod, overlay)
		if ok {
			providers.vendorVersions = parseVendorModulesVersions(mainVendorModulesPath, overlay)
			providers.modCacheDir = effectiveGoModCache(cmdEnv, sourceGo)
		}
		return providers, ok
	} else if go111mod == "auto" {
		// GO111MODULE=auto with no go.mod or go.work runs in GOPATH mode.
		return preloadModuleProviders{}, false
	}
	return preloadModuleProviders{}, true
}

func activeModuleControlPaths(dir string, cmdEnv commandEnv, filteredFlags, buildFlags []string, sourceGo sourceGoConfig) []string {
	if dir == "" {
		dir = cmdEnv.dir
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	var paths []string
	modFile := effectiveModFileFlag(dir, cmdEnv, filteredFlags)
	mainGoMod := findUpwardFilePath(dir, "go.mod")
	effectiveGoMod := modFile
	if effectiveGoMod == "" {
		effectiveGoMod = mainGoMod
	}
	if effectiveGoMod != "" {
		paths = append(paths, effectiveGoMod)
		if sumPath := modSumFilePath(effectiveGoMod); sumPath != "" {
			paths = append(paths, sumPath)
		}
	}
	if mainGoMod != "" {
		paths = append(paths, mainGoMod, filepath.Join(filepath.Dir(mainGoMod), "vendor", "modules.txt"))
	}
	if work := effectiveGoWorkWithSourceGo(dir, cmdEnv, buildFlags, sourceGo); work != "" && work != "off" {
		if !filepath.IsAbs(work) {
			work = filepath.Join(dir, work)
		}
		workClean := filepath.Clean(work)
		paths = append(paths, workClean, workClean+".sum", filepath.Join(filepath.Dir(workClean), "vendor", "modules.txt"))
	}
	return paths
}

func recordSiblingDirExists(h io.Writer, tag, anchorFile, siblingDir string) {
	if anchorFile == "" {
		fmt.Fprintf(h, "%s=none\x00", tag)
		return
	}
	cand := filepath.Join(filepath.Dir(anchorFile), siblingDir)
	if fi, err := os.Stat(cand); err == nil {
		fmt.Fprintf(h, "%s=%s:dir=%t\x00", tag, cand, fi.IsDir())
		return
	}
	fmt.Fprintf(h, "%s=missing:%s\x00", tag, cand)
}

// recordGoWorkMemberModules parses the active go.work file and hashes every
// use member's go.mod (plus sibling go.sum and vendor/modules.txt), even when
// no package from that member enters the import graph (its replace directives
// still participate in workspace MVS).
func recordGoWorkMemberModules(h, statH io.Writer, workPath string, overlay map[string][]byte) (preloadModuleProviders, bool) {
	var data []byte
	if overlay != nil {
		if ov, ok := overlay[workPath]; ok {
			data = ov
		}
	}
	if data == nil {
		var err error
		data, err = os.ReadFile(workPath)
		if err != nil {
			return preloadModuleProviders{}, false
		}
	}
	wf, err := modfile.ParseWork(workPath, data, nil)
	if err != nil {
		return preloadModuleProviders{}, false
	}
	workDir := filepath.Dir(workPath)
	seen := make(map[string]bool, len(wf.Use))
	members := make([]string, 0, len(wf.Use))
	for _, u := range wf.Use {
		if u == nil || u.Path == "" {
			continue
		}
		dir := u.Path
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(workDir, dir)
		}
		dir = filepath.Clean(dir)
		if !seen[dir] {
			seen[dir] = true
			members = append(members, dir)
		}
	}
	sort.Strings(members)
	providers := preloadModuleProviders{
		inWorkspace: true,
	}
	workReplaces := make(map[modReplaceKey]modReplaceRule, len(wf.Replace))
	seenWorkRep := make(map[string]bool)
	var requires []string
	for _, rep := range wf.Replace {
		if rep == nil || rep.Old.Path == "" || rep.New.Path == "" {
			continue
		}
		key := modReplaceKey{oldPath: rep.Old.Path, oldVersion: rep.Old.Version}
		var rule modReplaceRule
		if rep.New.Version != "" {
			rule = modReplaceRule{
				oldPath:    rep.Old.Path,
				oldVersion: rep.Old.Version,
				isLocal:    false,
				newPath:    rep.New.Path,
				newVersion: rep.New.Version,
			}
		} else {
			targetDir := rep.New.Path
			if !filepath.IsAbs(targetDir) {
				targetDir = filepath.Join(workDir, targetDir)
			}
			targetDir = filepath.Clean(targetDir)
			rule = modReplaceRule{
				oldPath:    rep.Old.Path,
				oldVersion: rep.Old.Version,
				isLocal:    true,
				dir:        targetDir,
			}
		}
		if prev, exists := workReplaces[key]; exists && !sameReplaceRule(prev, rule) {
			return preloadModuleProviders{}, false
		}
		workReplaces[key] = rule
	}
	providers.workReplaces = workReplaces
	for _, dir := range members {
		goMod := filepath.Join(dir, "go.mod")
		if !collectGoModProviders(h, statH, dir, goMod, overlay, workReplaces, &providers, &requires) {
			return preloadModuleProviders{}, false
		}
		fmt.Fprintf(h, "workmember=%s\x00", dir)
		recordEffectiveGoMod(h, dir, goMod, overlay)
		recordControlFileStat(statH, "workmembermod", goMod, overlay)
		workModSum := modSumFilePath(goMod)
		recordOptionalFileHash(h, "workmodsum", workModSum, overlay)
		recordControlFileStat(statH, "workmodsum", workModSum, overlay)
		recordSiblingDirExists(h, "workmodvendor", goMod, "vendor")
		workModVendor := filepath.Join(dir, "vendor", "modules.txt")
		recordOptionalFileHash(h, "workmodvendormodules", workModVendor, overlay)
		recordControlFileStat(statH, "workmodvendormodules", workModVendor, overlay)
	}
	for _, rep := range wf.Replace {
		if rep == nil || rep.Old.Path == "" || rep.New.Version != "" || rep.New.Path == "" {
			continue
		}
		targetDir := rep.New.Path
		if !filepath.IsAbs(targetDir) {
			targetDir = filepath.Join(workDir, targetDir)
		}
		targetDir = filepath.Clean(targetDir)
		if fi, err := os.Stat(targetDir); err == nil && fi.IsDir() {
			providers.local = append(providers.local, localModProvider{
				modPath:    rep.Old.Path,
				oldVersion: rep.Old.Version,
				dir:        targetDir,
			})
			if !seenWorkRep[targetDir] {
				seenWorkRep[targetDir] = true
				if !recordLocalReplaceTargetGoMod(h, statH, "workrepmod", targetDir, overlay, &providers, &requires) {
					return preloadModuleProviders{}, false
				}
			}
		} else if os.IsNotExist(err) {
			fmt.Fprintf(h, "workrepmiss=%s\x00", targetDir)
			recordControlFileStat(statH, "workrepmiss", targetDir, overlay)
		} else {
			return preloadModuleProviders{}, false
		}
	}
	// When multiple local module providers (go.work use members or local
	// replace targets) or required modules have overlapping module paths,
	// adding a package in an unseen module tree can introduce an ambiguous
	// import without changing go.mod/go.work. Fall back to go list.
	if hasOverlappingModuleProviders(providers.local, requires) {
		return preloadModuleProviders{}, false
	}
	return providers, true
}

type localModProvider struct {
	modPath    string
	oldVersion string
	dir        string
}

type modReplaceKey struct {
	oldPath    string
	oldVersion string
}

type modReplaceRule struct {
	oldPath    string
	oldVersion string
	isLocal    bool
	dir        string
	newPath    string
	newVersion string
}

func sameReplaceRule(a, b modReplaceRule) bool {
	if a.isLocal != b.isLocal {
		return false
	}
	if a.isLocal {
		return canonicalOverlayPath(a.dir) == canonicalOverlayPath(b.dir)
	}
	return a.newPath == b.newPath && a.newVersion == b.newVersion
}

type modVersion struct {
	path    string
	version string
}

type rootModSummary struct {
	modPath  string
	pruned   bool
	requires []modVersion
}

type preloadModuleProviders struct {
	inWorkspace          bool
	prunedSingleModule   bool
	modCacheDir          string
	mainModules          map[string]string
	local                []localModProvider
	workReplaces         map[modReplaceKey]modReplaceRule
	memberReplaces       []map[modReplaceKey]modReplaceRule
	rootSummaries        []rootModSummary
	rootLowerBounds      map[string]string
	rootExplained        map[string]map[string]bool
	mainRequiredVersions map[string]string
	excludedVersions     map[string]map[string]bool
	vendorVersions       map[string]string
}

func mergeMaxModuleVersion(dst *map[string]string, modPath, ver string) bool {
	if modPath == "" || ver == "" {
		return false
	}
	if *dst == nil {
		*dst = make(map[string]string)
	}
	if prev, ok := (*dst)[modPath]; !ok || semver.Compare(ver, prev) > 0 {
		(*dst)[modPath] = ver
		return true
	}
	return false
}

func addExplainedModuleVersion(dst *map[string]map[string]bool, modPath, ver string) bool {
	if modPath == "" || ver == "" {
		return false
	}
	if *dst == nil {
		*dst = make(map[string]map[string]bool)
	}
	vers := (*dst)[modPath]
	if vers == nil {
		vers = make(map[string]bool)
		(*dst)[modPath] = vers
	}
	if vers[ver] {
		return false
	}
	vers[ver] = true
	return true
}

func lookupReplaceRuleMap(m map[modReplaceKey]modReplaceRule, modPath, modVersion string) (modReplaceRule, bool) {
	if len(m) == 0 {
		return modReplaceRule{}, false
	}
	if modVersion != "" {
		if r, ok := m[modReplaceKey{oldPath: modPath, oldVersion: modVersion}]; ok {
			return r, true
		}
	}
	if r, ok := m[modReplaceKey{oldPath: modPath}]; ok {
		return r, true
	}
	return modReplaceRule{}, false
}

// effectiveReplacement resolves the unique active replace rule for (modPath, modVersion)
// following Go's cmd/go/internal/modload/modfile.go:replacementFrom precedence:
//  1. Main modules (with empty version) are never replaced.
//  2. go.work replaces take precedence over all member go.mod replaces
//     (exact version before wildcard).
//  3. Member go.mod replaces (exact version before wildcard); conflicting
//     replacements across workspace members report conflict=true.
func (p preloadModuleProviders) effectiveReplacement(modPath, modVersion string) (rule modReplaceRule, found bool, conflict bool) {
	if _, isMain := p.mainModules[modPath]; isMain && modVersion == "" {
		return modReplaceRule{}, false, false
	}
	if r, ok := lookupReplaceRuleMap(p.workReplaces, modPath, modVersion); ok {
		return r, true, false
	}
	for _, mr := range p.memberReplaces {
		r, ok := lookupReplaceRuleMap(mr, modPath, modVersion)
		if !ok {
			continue
		}
		if found {
			if !sameReplaceRule(rule, r) {
				return modReplaceRule{}, false, true
			}
			continue
		}
		rule = r
		found = true
	}
	return rule, found, false
}

func isGoModPrunedVersion(mf *modfile.File) bool {
	if mf == nil || mf.Go == nil || mf.Go.Version == "" {
		return false
	}
	v := "go" + mf.Go.Version
	return goversion.IsValid(v) && goversion.Compare(v, "go1.17") >= 0
}

func collectGoModProviders(h, statH io.Writer, modRootDir, modFilePath string, overlay map[string][]byte, workReplaces map[modReplaceKey]modReplaceRule, providers *preloadModuleProviders, requires *[]string) bool {
	modFilePath = filepath.Clean(modFilePath)
	if modRootDir == "" {
		modRootDir = filepath.Dir(modFilePath)
	}
	modRootDir = filepath.Clean(modRootDir)
	var modData []byte
	if overlay != nil {
		if ov, ok := overlay[modFilePath]; ok {
			modData = ov
		}
	}
	if modData == nil {
		var err error
		modData, err = os.ReadFile(modFilePath)
		if err != nil {
			return false
		}
	}
	// Use modfile.Parse (not ParseLax) so replace directives are parsed.
	mf, err := modfile.Parse(modFilePath, modData, nil)
	if err != nil || mf == nil || mf.Module == nil || mf.Module.Mod.Path == "" {
		return false
	}
	if providers.mainModules == nil {
		providers.mainModules = make(map[string]string)
	}
	providers.mainModules[mf.Module.Mod.Path] = canonicalOverlayPath(modRootDir)
	providers.local = append(providers.local, localModProvider{
		modPath: mf.Module.Mod.Path,
		dir:     modRootDir,
	})
	if !providers.inWorkspace && isGoModPrunedVersion(mf) {
		providers.prunedSingleModule = true
	}
	var memberRepMap map[modReplaceKey]modReplaceRule
	if len(mf.Replace) > 0 {
		memberRepMap = make(map[modReplaceKey]modReplaceRule, len(mf.Replace))
	}
	seenRepDir := make(map[string]bool)
	for _, rep := range mf.Replace {
		if rep == nil || rep.Old.Path == "" || rep.New.Path == "" {
			continue
		}
		key := modReplaceKey{oldPath: rep.Old.Path, oldVersion: rep.Old.Version}
		var rule modReplaceRule
		if rep.New.Version != "" {
			rule = modReplaceRule{
				oldPath:    rep.Old.Path,
				oldVersion: rep.Old.Version,
				isLocal:    false,
				newPath:    rep.New.Path,
				newVersion: rep.New.Version,
			}
		} else {
			// Go resolves relative replace targets against the main module root
			// directory (containing go.mod), not filepath.Dir(-modfile).
			targetDir := rep.New.Path
			if !filepath.IsAbs(targetDir) {
				targetDir = filepath.Join(modRootDir, targetDir)
			}
			targetDir = filepath.Clean(targetDir)
			rule = modReplaceRule{
				oldPath:    rep.Old.Path,
				oldVersion: rep.Old.Version,
				isLocal:    true,
				dir:        targetDir,
			}
		}
		if prev, exists := memberRepMap[key]; exists && !sameReplaceRule(prev, rule) {
			return false
		}
		memberRepMap[key] = rule
		if !rule.isLocal {
			continue
		}
		// Skip adding shadowed member local replaces to providers.local when
		// go.work explicitly overrides the same module.
		if _, shadowed := lookupReplaceRuleMap(workReplaces, rep.Old.Path, rep.Old.Version); shadowed {
			continue
		}
		targetDir := rule.dir
		if fi, err := os.Stat(targetDir); err == nil && fi.IsDir() {
			providers.local = append(providers.local, localModProvider{
				modPath:    rep.Old.Path,
				oldVersion: rep.Old.Version,
				dir:        targetDir,
			})
			if !seenRepDir[targetDir] {
				seenRepDir[targetDir] = true
				if !recordLocalReplaceTargetGoMod(h, statH, "modrepmod", targetDir, overlay, providers, requires) {
					return false
				}
			}
		} else if os.IsNotExist(err) {
			// Sentinel nonexistent replace targets (e.g. ./FORBIDDEN_DEPENDENCY)
			// cannot currently provide packages; hash their absence so creating
			// the directory later invalidates the key.
			fmt.Fprintf(h, "modrepmiss=%s\x00", targetDir)
			recordControlFileStat(statH, "modrepmiss", targetDir, overlay)
		} else {
			return false
		}
	}
	if len(memberRepMap) > 0 {
		providers.memberReplaces = append(providers.memberReplaces, memberRepMap)
	}
	rootSummary := rootModSummary{
		modPath:  mf.Module.Mod.Path,
		pruned:   isGoModPrunedVersion(mf),
		requires: make([]modVersion, 0, len(mf.Require)),
	}
	for _, req := range mf.Require {
		if req != nil && req.Mod.Path != "" {
			*requires = append(*requires, req.Mod.Path)
			mergeMaxModuleVersion(&providers.rootLowerBounds, req.Mod.Path, req.Mod.Version)
			addExplainedModuleVersion(&providers.rootExplained, req.Mod.Path, req.Mod.Version)
			if req.Mod.Version != "" {
				rootSummary.requires = append(rootSummary.requires, modVersion{
					path:    req.Mod.Path,
					version: req.Mod.Version,
				})
			}
			if !providers.inWorkspace {
				mergeMaxModuleVersion(&providers.mainRequiredVersions, req.Mod.Path, req.Mod.Version)
			}
		}
	}
	providers.rootSummaries = append(providers.rootSummaries, rootSummary)
	for _, exc := range mf.Exclude {
		if exc != nil && exc.Mod.Path != "" && exc.Mod.Version != "" {
			addExplainedModuleVersion(&providers.excludedVersions, exc.Mod.Path, exc.Mod.Version)
		}
	}
	return true
}

// recordLocalReplaceTargetGoMod hashes a local replace target's go.mod and
// records its required module paths, even when no package from the replaced
// module enters the import graph (its requirements still participate in MVS).
func recordLocalReplaceTargetGoMod(h, statH io.Writer, tag, targetDir string, overlay map[string][]byte, providers *preloadModuleProviders, requires *[]string) bool {
	targetGoMod := filepath.Join(filepath.Clean(targetDir), "go.mod")
	recordOptionalFileHash(h, tag, targetGoMod, overlay)
	recordControlFileStat(statH, tag, targetGoMod, overlay)
	var data []byte
	if overlay != nil {
		if ov, ok := overlay[targetGoMod]; ok {
			data = ov
		}
	}
	if data == nil {
		var err error
		data, err = os.ReadFile(targetGoMod)
		if err != nil {
			return os.IsNotExist(err)
		}
	}
	mf, err := modfile.ParseLax(targetGoMod, data, nil)
	if err != nil || mf == nil {
		return false
	}
	for _, req := range mf.Require {
		if req != nil && req.Mod.Path != "" {
			*requires = append(*requires, req.Mod.Path)
			if providers != nil {
				addExplainedModuleVersion(&providers.rootExplained, req.Mod.Path, req.Mod.Version)
			}
		}
	}
	return true
}

func checkEffectiveGoModNoOverlap(h io.Writer, modRootDir, modFilePath string, overlay map[string][]byte) bool {
	_, ok := checkEffectiveGoModNoOverlapWithProviders(h, nil, modRootDir, modFilePath, overlay)
	return ok
}

func checkEffectiveGoModNoOverlapWithProviders(h, statH io.Writer, modRootDir, modFilePath string, overlay map[string][]byte) (preloadModuleProviders, bool) {
	var providers preloadModuleProviders
	var requires []string
	if !collectGoModProviders(h, statH, modRootDir, modFilePath, overlay, nil, &providers, &requires) {
		return preloadModuleProviders{}, false
	}
	if hasOverlappingModuleProviders(providers.local, requires) {
		return preloadModuleProviders{}, false
	}
	return providers, true
}

func loadedPackageModuleDir(p *packages.Package) string {
	if p == nil || p.Module == nil {
		return ""
	}
	if p.Module.Replace != nil && p.Module.Replace.Dir != "" {
		return filepath.Clean(p.Module.Replace.Dir)
	}
	if p.Module.Dir != "" {
		return filepath.Clean(p.Module.Dir)
	}
	if p.Module.Replace != nil && p.Module.Replace.GoMod != "" {
		return filepath.Clean(filepath.Dir(p.Module.Replace.GoMod))
	}
	if p.Module.GoMod != "" {
		return filepath.Clean(filepath.Dir(p.Module.GoMod))
	}
	return ""
}

func loadedModuleGoModPath(m *packages.Module) string {
	if m == nil {
		return ""
	}
	if m.Replace != nil && m.Replace.GoMod != "" {
		return filepath.Clean(m.Replace.GoMod)
	}
	if m.GoMod != "" {
		return filepath.Clean(m.GoMod)
	}
	return ""
}

func isPureVendoredModule(m *packages.Module) bool {
	if m == nil || m.Main {
		return false
	}
	return m.Dir == "" && m.GoMod == "" && (m.Replace == nil || (m.Replace.Dir == "" && m.Replace.GoMod == ""))
}

// loadedPackagesMatchLocalProviders verifies that the discovered package graph
// is consistent with the active module and workspace context:
//   - No loaded module package may have a prefix-overlapping module path with a
//     different local provider (e.g. a transitive dependency in go 1.16 mode).
//   - No loaded stdlib package (p.Module == nil) may fall under an active local
//     provider's module path (e.g. `module text` importing `text/scanner`).
//   - Main modules (including go.work use members) must match active mainModules
//     directories, and non-main modules must not collide with active mainModules.
//   - Each non-main module's Replace field must match the unique effective
//     replace rule selected with Go's exact precedence (go.work exact/wildcard
//     before member go.mod exact/wildcard).
//   - Each non-main module's selected Version must satisfy MVS against the
//     active go.mod/go.work requirements (exact in pruned Go 1.17+ single-module
//     mode; lower-bounded by roots and explained by root/reachable loaded
//     module go.mod requirements in unpruned/workspace mode).
func loadedPackagesMatchLocalProviders(providers preloadModuleProviders, roots []*packages.Package) bool {
	if len(roots) == 0 {
		return true
	}
	localModPaths := make([]string, 0, len(providers.local))
	seenLocalMod := make(map[string]bool, len(providers.local))
	for _, prov := range providers.local {
		if prov.modPath == "" || seenLocalMod[prov.modPath] {
			continue
		}
		seenLocalMod[prov.modPath] = true
		localModPaths = append(localModPaths, prov.modPath)
	}
	seenPkgs := make(map[*packages.Package]bool)
	loadedMods := make(map[string]*packages.Module)
	matched := true
	packages.Visit(roots, func(p *packages.Package) bool {
		if !matched || p == nil || seenPkgs[p] {
			return false
		}
		seenPkgs[p] = true
		if p.Module != nil && p.Module.Path != "" {
			pm := p.Module.Path
			for _, a := range localModPaths {
				if a == pm {
					continue
				}
				if strings.HasPrefix(pm, a+"/") || strings.HasPrefix(a, pm+"/") {
					matched = false
					return false
				}
			}
			actualDir := loadedPackageModuleDir(p)
			canonActualDir := ""
			if actualDir != "" {
				canonActualDir = canonicalOverlayPath(actualDir)
			}
			if p.Module.Main {
				mainDir, ok := providers.mainModules[pm]
				if !ok || p.Module.Replace != nil || canonActualDir == "" || canonActualDir != mainDir {
					matched = false
					return false
				}
				return true
			}
			if _, isMain := providers.mainModules[pm]; isMain {
				matched = false
				return false
			}
			rule, hasRule, conflict := providers.effectiveReplacement(pm, p.Module.Version)
			if conflict {
				matched = false
				return false
			}
			if hasRule {
				if p.Module.Replace == nil {
					matched = false
					return false
				}
				if rule.isLocal {
					if p.Module.Replace.Version != "" || canonActualDir == "" || canonActualDir != canonicalOverlayPath(rule.dir) {
						matched = false
						return false
					}
				} else {
					if p.Module.Replace.Version == "" || p.Module.Replace.Path != rule.newPath || p.Module.Replace.Version != rule.newVersion {
						matched = false
						return false
					}
				}
			} else if p.Module.Replace != nil {
				matched = false
				return false
			}
			if prev, exists := loadedMods[pm]; exists {
				if prev.Version != p.Module.Version {
					matched = false
					return false
				}
			} else {
				loadedMods[pm] = p.Module
			}
			return true
		}
		pkgPath := p.PkgPath
		if pkgPath == "" {
			return true
		}
		for _, a := range localModPaths {
			if pkgPath == a || strings.HasPrefix(pkgPath, a+"/") {
				matched = false
				return false
			}
		}
		return true
	}, nil)
	if !matched || len(loadedMods) == 0 {
		return matched
	}
	return loadedModuleVersionsMatchMVS(providers, loadedMods)
}

func inferModCacheDirFromLoadedMods(loadedMods map[string]*packages.Module) string {
	marker := string(filepath.Separator) + filepath.Join("cache", "download") + string(filepath.Separator)
	for _, m := range loadedMods {
		goMod := loadedModuleGoModPath(m)
		if idx := strings.Index(goMod, marker); idx > 0 {
			return filepath.Clean(goMod[:idx])
		}
	}
	return ""
}

func resolveModCacheGoModPath(modCacheDir string, providers preloadModuleProviders, loadedMods map[string]*packages.Module, modPath, modVersion string) (path string, found bool, conflict bool) {
	if _, isMain := providers.mainModules[modPath]; isMain {
		return "", true, false
	}
	rule, hasRule, repConflict := providers.effectiveReplacement(modPath, modVersion)
	if repConflict {
		return "", false, true
	}
	targetPath, targetVer := modPath, modVersion
	if hasRule {
		if rule.isLocal {
			cand := filepath.Join(rule.dir, "go.mod")
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				return cand, true, false
			}
			return "", false, false
		}
		targetPath, targetVer = rule.newPath, rule.newVersion
	} else if m := loadedMods[modPath]; m != nil && m.Version == modVersion {
		if goMod := loadedModuleGoModPath(m); goMod != "" {
			if fi, err := os.Stat(goMod); err == nil && !fi.IsDir() {
				return goMod, true, false
			}
		}
	}
	if modCacheDir == "" || targetPath == "" || targetVer == "" {
		return "", false, false
	}
	escPath, err := module.EscapePath(targetPath)
	if err != nil {
		return "", false, false
	}
	escVer, err := module.EscapeVersion(targetVer)
	if err != nil {
		return "", false, false
	}
	dlMod := filepath.Join(modCacheDir, "cache", "download", filepath.FromSlash(escPath), "@v", escVer+".mod")
	if fi, err := os.Stat(dlMod); err == nil && !fi.IsDir() {
		return dlMod, true, false
	}
	srcMod := filepath.Join(modCacheDir, filepath.FromSlash(escPath)+"@"+escVer, "go.mod")
	if fi, err := os.Stat(srcMod); err == nil && !fi.IsDir() {
		return srcMod, true, false
	}
	return "", false, false
}

type modGraphPruning uint8

const (
	modPruningPruned modGraphPruning = iota
	modPruningUnpruned
	modPruningWorkspace
)

// evaluateMVSModGraph computes the MVS selected module versions matching Go's
// cmd/go/internal/modload/buildlist.go:readModGraph:
//   - Nodes in the traversal are keyed by (module path, version, pruning) so
//     multiple reachable versions of the same module (e.g. bridge@v1.0.0 and
//     bridge@v1.1.0) are each expanded and contribute their transitive requires.
//   - Final selected versions are aggregated per module path via semver max.
//   - In workspace mode, each member go.mod uses its own pruning (go >= 1.17
//     pruned vs go < 1.17 unpruned), followed by reloading any dependency whose
//     selected version exceeds what a workspace member/dependency required.
//   - Any excluded version reached in the active graph or any missing/unreadable
//     required .mod file causes ok=false so A and B conservatively abandon cache.
func evaluateMVSModGraph(providers preloadModuleProviders, loadedMods map[string]*packages.Module, modCacheDir string) (selected map[string]string, ok bool) {
	rootSummaries := providers.rootSummaries
	if len(rootSummaries) == 0 && len(providers.rootLowerBounds) > 0 {
		reqs := make([]modVersion, 0, len(providers.rootLowerBounds))
		for pm, v := range providers.rootLowerBounds {
			if pm != "" && v != "" {
				reqs = append(reqs, modVersion{path: pm, version: v})
			}
		}
		sort.Slice(reqs, func(i, j int) bool {
			if reqs[i].path != reqs[j].path {
				return reqs[i].path < reqs[j].path
			}
			return reqs[i].version < reqs[j].version
		})
		rootSummaries = []rootModSummary{{
			modPath:  "",
			pruned:   providers.prunedSingleModule,
			requires: reqs,
		}}
	}

	type loadedSummary struct {
		pruned   bool
		requires []modVersion
	}
	type visitKey struct {
		mv      modVersion
		pruning modGraphPruning
	}

	selected = make(map[string]string)
	requiredBy := make(map[modVersion][]modVersion)
	loadedCache := make(map[modVersion]*loadedSummary)
	visited := make(map[visitKey]bool)
	var queue []visitKey
	const maxVisitNodes = 8192

	enqueue := func(mv modVersion, pruning modGraphPruning) bool {
		if mv.path == "" || mv.version == "" {
			return true
		}
		if _, isMain := providers.mainModules[mv.path]; isMain {
			// A versioned dependency referencing a main/workspace member can pull
			// in requirements from that published version's go.mod in Go's MVS
			// graph. Conservatively abandon A/B cache publication.
			return false
		}
		vk := visitKey{mv: mv, pruning: pruning}
		if visited[vk] {
			return true
		}
		if len(visited) >= maxVisitNodes {
			return false
		}
		visited[vk] = true
		queue = append(queue, vk)
		return true
	}

	loadOne := func(mv modVersion) (*loadedSummary, bool) {
		if sum, ok := loadedCache[mv]; ok {
			return sum, true
		}
		if providers.excludedVersions[mv.path][mv.version] {
			return nil, false
		}
		goModPath, found, conflict := resolveModCacheGoModPath(modCacheDir, providers, loadedMods, mv.path, mv.version)
		if conflict || !found || goModPath == "" {
			return nil, false
		}
		data, err := os.ReadFile(goModPath)
		if err != nil {
			return nil, false
		}
		mf, err := modfile.ParseLax(goModPath, data, nil)
		if err != nil || mf == nil {
			return nil, false
		}
		reqs := make([]modVersion, 0, len(mf.Require))
		for _, req := range mf.Require {
			if req == nil || req.Mod.Path == "" || req.Mod.Version == "" {
				continue
			}
			if _, isMain := providers.mainModules[req.Mod.Path]; isMain {
				return nil, false
			}
			r := modVersion{path: req.Mod.Path, version: req.Mod.Version}
			reqs = append(reqs, r)
			mergeMaxModuleVersion(&selected, r.path, r.version)
		}
		sum := &loadedSummary{
			pruned:   isGoModPrunedVersion(mf),
			requires: reqs,
		}
		loadedCache[mv] = sum
		requiredBy[mv] = reqs
		return sum, true
	}

	drainQueue := func() bool {
		for len(queue) > 0 {
			item := queue[0]
			queue = queue[1:]
			sum, ok := loadOne(item.mv)
			if !ok {
				return false
			}
			nextPruning := modPruningUnpruned
			if sum.pruned {
				nextPruning = modPruningPruned
			}
			if item.pruning == modPruningUnpruned {
				nextPruning = modPruningUnpruned
			}
			if item.pruning != modPruningPruned || !sum.pruned {
				for _, r := range sum.requires {
					if !enqueue(r, nextPruning) {
						return false
					}
				}
			}
		}
		return true
	}

	for _, rs := range rootSummaries {
		rootMV := modVersion{path: rs.modPath}
		rootReqs := make([]modVersion, 0, len(rs.requires))
		nextPruning := modPruningUnpruned
		if providers.inWorkspace && rs.pruned {
			nextPruning = modPruningPruned
		}
		for _, r := range rs.requires {
			if r.path == "" || r.version == "" {
				continue
			}
			if _, isMain := providers.mainModules[r.path]; isMain {
				return nil, false
			}
			rootReqs = append(rootReqs, r)
			mergeMaxModuleVersion(&selected, r.path, r.version)
			if !enqueue(r, nextPruning) {
				return nil, false
			}
		}
		requiredBy[rootMV] = rootReqs
	}
	if !drainQueue() {
		return nil, false
	}

	if providers.inWorkspace {
		hasDepsInAll := make(map[string]bool, len(rootSummaries))
		seen := make(map[modVersion]bool, len(rootSummaries))
		for _, rs := range rootSummaries {
			hasDepsInAll[rs.modPath] = true
			seen[modVersion{path: rs.modPath}] = true
		}
		for {
			paths := make([]string, 0, len(hasDepsInAll))
			for p := range hasDepsInAll {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			var needsEnqueue []modVersion
			needSet := make(map[modVersion]bool)
			for _, p := range paths {
				var m modVersion
				if _, isMain := providers.mainModules[p]; isMain || p == "" {
					m = modVersion{path: p}
				} else {
					m = modVersion{path: p, version: selected[p]}
				}
				if !seen[m] {
					if m.version != "" && !needSet[m] {
						needSet[m] = true
						needsEnqueue = append(needsEnqueue, m)
					}
					continue
				}
				for _, r := range requiredBy[m] {
					if _, isMain := providers.mainModules[r.path]; isMain {
						return nil, false
					}
					s := modVersion{path: r.path, version: selected[r.path]}
					if s.version != "" && semver.Compare(s.version, r.version) > 0 && !seen[s] && !needSet[s] {
						needSet[s] = true
						needsEnqueue = append(needsEnqueue, s)
					}
				}
			}
			if len(needsEnqueue) == 0 {
				break
			}
			for _, q := range needsEnqueue {
				if !enqueue(q, modPruningWorkspace) {
					return nil, false
				}
				seen[q] = true
				hasDepsInAll[q.path] = true
			}
			if !drainQueue() {
				return nil, false
			}
		}
	}

	for pm, ver := range selected {
		if ver != "" && providers.excludedVersions[pm][ver] {
			return nil, false
		}
	}
	return selected, true
}

func loadedModuleVersionsMatchMVS(providers preloadModuleProviders, loadedMods map[string]*packages.Module) bool {
	// No excluded (module, version) pair can ever be selected.
	for pm, m := range loadedMods {
		if m.Version != "" && providers.excludedVersions[pm][m.Version] {
			return false
		}
	}

	if providers.prunedSingleModule {
		for pm, m := range loadedMods {
			if m.Version == "" {
				continue
			}
			if isPureVendoredModule(m) && len(providers.vendorVersions) > 0 {
				if providers.vendorVersions[pm] != m.Version {
					return false
				}
				if reqV := providers.mainRequiredVersions[pm]; reqV != "" {
					if providers.excludedVersions[pm][reqV] || semver.Compare(m.Version, reqV) < 0 {
						return false
					}
				}
				continue
			}
			reqV, hasReq := providers.mainRequiredVersions[pm]
			if !hasReq {
				return false
			}
			// If the required version itself is excluded, Go may upgrade past it
			// via the module proxy; conservatively abandon publication.
			if providers.excludedVersions[pm][reqV] {
				return false
			}
			if m.Version != reqV {
				return false
			}
		}
		return true
	}

	allPureVendored := len(providers.vendorVersions) > 0
	for _, m := range loadedMods {
		if m.Version != "" && !isPureVendoredModule(m) {
			allPureVendored = false
			break
		}
	}
	if allPureVendored {
		for pm, m := range loadedMods {
			if m.Version == "" {
				continue
			}
			if providers.vendorVersions[pm] != m.Version {
				return false
			}
			if lb := providers.rootLowerBounds[pm]; lb != "" {
				if providers.excludedVersions[pm][lb] || semver.Compare(m.Version, lb) < 0 {
					return false
				}
			}
		}
		return true
	}

	modCacheDir := providers.modCacheDir
	if modCacheDir == "" {
		modCacheDir = inferModCacheDirFromLoadedMods(loadedMods)
	}
	selected, ok := evaluateMVSModGraph(providers, loadedMods, modCacheDir)
	if !ok {
		return false
	}
	for pm, m := range loadedMods {
		if m.Version == "" {
			continue
		}
		wantV, exists := selected[pm]
		if !exists || m.Version != wantV {
			return false
		}
	}
	return true
}

func hasOverlappingModuleProviders(providers []localModProvider, requires []string) bool {
	seen := make(map[localModProvider]bool, len(providers))
	unique := make([]localModProvider, 0, len(providers))
	for _, p := range providers {
		if p.modPath == "" || seen[p] {
			continue
		}
		seen[p] = true
		unique = append(unique, p)
	}
	for i := 0; i < len(unique); i++ {
		a := unique[i].modPath
		for j := i + 1; j < len(unique); j++ {
			b := unique[j].modPath
			if a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/") {
				return true
			}
		}
	}
	for _, p := range unique {
		a := p.modPath
		for _, req := range requires {
			if strings.HasPrefix(req, a+"/") || strings.HasPrefix(a, req+"/") {
				return true
			}
		}
	}
	return false
}

func isGoBuildCandidateFile(name string) bool {
	if name == "" || name[0] == '.' || name[0] == '_' {
		return false
	}
	if strings.HasSuffix(name, "_test.go") {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".go", ".s", ".sx",
		".c", ".cc", ".cpp", ".cxx",
		".h", ".hh", ".hpp", ".hxx",
		".m", ".mm",
		".f", ".for", ".f90",
		".swig", ".swigcxx",
		".syso":
		return true
	default:
		return false
	}
}

// verifyPackageDirDiscoveredFiles proves that every Go/C/asm candidate file
// currently in p.Dir was already classified by go list into GoFiles,
// OtherFiles, IgnoredFiles, or appended patch files. This catches files added
// between go list returning and receipt capture.
func verifyPackageDirDiscoveredFiles(p *packages.Package, entries []os.DirEntry, extraFiles []string, userOverlay map[string]string) bool {
	if p == nil || p.Dir == "" {
		return true
	}
	cleanDir := filepath.Clean(p.Dir)
	known := make(map[string]bool, len(p.GoFiles)+len(p.OtherFiles)+len(p.IgnoredFiles)+len(extraFiles))
	addKnown := func(files []string) {
		for _, f := range files {
			clean := filepath.Clean(f)
			if filepath.Dir(clean) == cleanDir {
				known[filepath.Base(clean)] = true
			}
		}
	}
	addKnown(p.GoFiles)
	addKnown(p.OtherFiles)
	addKnown(p.IgnoredFiles)
	addKnown(extraFiles)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !isGoBuildCandidateFile(name) || known[name] {
			continue
		}
		if userOverlay != nil {
			if repl, ok := userOverlay[filepath.Join(cleanDir, name)]; ok && repl == "" {
				continue
			}
		}
		return false
	}
	return true
}

func overlayFileFromFlags(flags []string) (string, bool) {
	var file string
	var set bool
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if (f == "-overlay" || f == "--overlay") && i+1 < len(flags) {
			file = flags[i+1]
			set = true
			i++
		} else if strings.HasPrefix(f, "-overlay=") {
			file = strings.TrimPrefix(f, "-overlay=")
			set = true
		} else if strings.HasPrefix(f, "--overlay=") {
			file = strings.TrimPrefix(f, "--overlay=")
			set = true
		}
	}
	return file, set
}

func effectiveUserOverlayFlag(cmdEnv commandEnv, flags []string) string {
	var file string
	if goflags := commandEnvLookup(cmdEnv, "GOFLAGS"); goflags != "" {
		if words, err := quoted.Split(goflags); err == nil {
			if f, set := overlayFileFromFlags(words); set {
				file = f
			}
		}
	}
	if f, set := overlayFileFromFlags(flags); set {
		file = f
	}
	return file
}

func loadUserOverlayForPreload(dir string, cmdEnv commandEnv, flags []string) (map[string]string, bool) {
	file := effectiveUserOverlayFlag(cmdEnv, flags)
	if file == "" {
		return nil, true
	}
	baseDir := dir
	if baseDir == "" {
		baseDir = cmdEnv.dir
	}
	userOverlay, err := cgoGoOverlay(&packages.Config{
		Dir:        baseDir,
		BuildFlags: []string{"-overlay=" + file},
	})
	if err != nil {
		return nil, false
	}
	return userOverlay, true
}

func canonicalOverlayPath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	dir := filepath.Dir(clean)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(filepath.Join(resolvedDir, filepath.Base(clean)))
	}
	return clean
}

func userOverlayTouchesModuleControlFile(userOverlay map[string]string, activeControlPaths []string) bool {
	if len(userOverlay) == 0 {
		return false
	}
	var activeSet map[string]bool
	if len(activeControlPaths) > 0 {
		activeSet = make(map[string]bool, len(activeControlPaths)*2)
		for _, p := range activeControlPaths {
			if p == "" {
				continue
			}
			activeSet[filepath.Clean(p)] = true
			activeSet[canonicalOverlayPath(p)] = true
		}
	}
	for logicalPath := range userOverlay {
		cleanNative := filepath.Clean(logicalPath)
		if activeSet != nil && (activeSet[cleanNative] || activeSet[canonicalOverlayPath(cleanNative)]) {
			return true
		}
		clean := filepath.ToSlash(cleanNative)
		base := path.Base(clean)
		if strings.HasSuffix(base, ".mod") ||
			strings.HasSuffix(base, ".sum") ||
			strings.HasSuffix(base, ".work") ||
			base == "go.work" ||
			strings.HasSuffix(clean, "/vendor/modules.txt") ||
			clean == "vendor/modules.txt" {
			return true
		}
	}
	return false
}

func hasUserOverlayFlag(flags []string) bool {
	file, _ := overlayFileFromFlags(flags)
	return file != ""
}

func findUpwardFilePath(dir, filename string) string {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	cur := filepath.Clean(dir)
	for {
		cand := filepath.Join(cur, filename)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func recordOptionalFileHash(h io.Writer, tag, path string, overlay map[string][]byte) {
	if path == "" {
		fmt.Fprintf(h, "%s=none\x00", tag)
		return
	}
	cand := filepath.Clean(path)
	if overlay != nil {
		if data, ok := overlay[cand]; ok {
			fmt.Fprintf(h, "%s=overlay:%s:%s\x00", tag, cand, digestBytes(data))
			return
		}
	}
	sum, err := digestFile(cand)
	if err == nil {
		fmt.Fprintf(h, "%s=file:%s:%s\x00", tag, cand, sum)
		return
	}
	if os.IsNotExist(err) {
		fmt.Fprintf(h, "%s=missing:%s\x00", tag, cand)
		return
	}
	fmt.Fprintf(h, "%s=err:%s:%s\x00", tag, cand, err.Error())
}

func executableStatMatches(path string, mode os.FileMode) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0 && st.Mode().Perm() == mode
}

func tryPreLoadExecutableHit(c *context, invKey string, scanCache *preloadScanCache) (output string, ok bool) {
	if invKey == "" {
		return "", false
	}
	cacheRoot := c.ensureCacheManager().root
	receiptPath := preloadExecutableReceiptPath(cacheRoot, invKey)

	// Quick unlocked header peek to learn OutputPath without decoding the full
	// receipt, so we can acquire the exact per-output-path lock shared with
	// executableAction.publish().
	peekRaw, err := os.ReadFile(receiptPath)
	if err != nil {
		return "", false
	}
	peekVer, peekInvKey, peekOutputPath, ok := peekPreloadExecutableHeader(peekRaw)
	if !ok || peekVer != preloadExecutableReceiptVersion || peekInvKey != invKey || peekOutputPath == "" {
		return "", false
	}

	lockPath := executableOutputLockPath(cacheRoot, peekOutputPath)
	lock, err := cachelock.Acquire(lockPath)
	if err != nil {
		return "", false
	}
	defer func() { _ = cachelock.Release(lock) }()

	// Re-read under the output lock so concurrent writers are serialized.
	raw, err := os.ReadFile(receiptPath)
	if err != nil {
		return "", false
	}
	var r preloadExecutableReceipt
	if unmarshalPreloadExecutableReceipt(raw, &r) != nil || r.Version != preloadExecutableReceiptVersion ||
		r.InvocationKey != invKey || r.OutputPath != peekOutputPath ||
		r.Action == "" || r.OutputHash == "" || len(r.LinkFiles) == 0 ||
		(len(r.LocalFiles) == 0 && len(r.ExternalFiles) == 0) {
		return "", false
	}

	// Cross-check the per-output receipt owned by executableAction so another
	// invocation with different flags writing to the same -o invalidates this hit.
	outRaw, err := os.ReadFile(executableOutputReceiptPath(cacheRoot, r.OutputPath))
	if err != nil {
		return "", false
	}
	var outReceipt executableReceipt
	if json.Unmarshal(outRaw, &outReceipt) != nil || outReceipt.Action != r.Action ||
		outReceipt.OutputHash != r.OutputHash || outReceipt.OutputMode != r.OutputMode {
		return "", false
	}

	// Fast metadata checks on the output binary and absence of stale sidecars.
	// Defer hashing the full output binary until local watched inputs match so
	// edit builds fail fast without hashing a multi-megabyte executable.
	if !executableStatMatches(r.OutputPath, r.OutputMode) {
		return "", false
	}
	if (&executableAction{output: r.OutputPath}).hasSidecars() {
		return "", false
	}

	fsWorkers := preloadFSWorkers(c.buildConf.parallelism())
	excludeDir, excludeName := preloadOutputExclusionSlices(r.ExcludeOutputPath, r.LocalFiles, r.ExternalFiles)
	var matchCtx gobuild.Context
	if len(r.LocalTestFiles) > 0 || len(r.ExternalTestFiles) > 0 {
		var matchOK bool
		matchCtx, matchOK = c.newPreloadMatchContext()
		if !matchOK {
			return "", false
		}
	}

	// Tier 1: verify workspace/local dirs, files, and *_test.go headers first
	// so any local edit aborts in a couple of milliseconds without touching
	// GOROOT/GOMODCACHE.
	if !verifyWatchedDirsWithCache(r.LocalDirs, excludeDir, excludeName, fsWorkers, scanCache) {
		return "", false
	}
	if !verifyWatchedFileListWithCache(r.LocalFiles, fsWorkers, scanCache) {
		return "", false
	}
	if _, ok := verifyCachedTestFilesWithContext(r.LocalTestFiles, matchCtx, fsWorkers, scanCache); !ok {
		return "", false
	}

	// Tier 2: verify external dirs, missing paths, external files, and external
	// *_test.go headers using bounded filesystem concurrency.
	if !verifyWatchedDirsWithCache(r.ExternalDirs, excludeDir, excludeName, fsWorkers, scanCache) {
		return "", false
	}
	if !verifyMissingPathsParallel(r.WatchedMiss, fsWorkers) {
		return "", false
	}
	if !verifyWatchedFileListWithCache(r.ExternalFiles, fsWorkers, scanCache) {
		return "", false
	}
	if _, ok := verifyCachedTestFilesWithContext(r.ExternalTestFiles, matchCtx, fsWorkers, scanCache); !ok {
		return "", false
	}

	// Re-evaluate pkg-config / extern link directives and negative link paths.
	for _, ext := range r.ExternLinks {
		args, _, _ := externalLinkArgs(c.commands, ext.Spec)
		if len(args) == 0 || !slices.Equal(args, ext.Args) {
			return "", false
		}
	}
	if !verifyMissingPathsParallel(r.LinkMissing, fsWorkers) {
		return "", false
	}

	// Verify output binary hash, linker driver job, and all linked inputs concurrently.
	cmd := c.linker()
	var outHashOK, jobOK, linkFilesOK bool
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		got, err := digestFile(r.OutputPath)
		outHashOK = err == nil && got == r.OutputHash
	}()
	go func() {
		defer wg.Done()
		job, _, ok := executableDriverJob(c, cmd, r.Args)
		jobOK = ok && job == r.DriverJob
	}()
	go func() {
		defer wg.Done()
		linkFilesOK = verifyWatchedFileListWithCache(r.LinkFiles, fsWorkers, nil)
	}()
	wg.Wait()
	if !outHashOK || !jobOK || !linkFilesOK {
		return "", false
	}

	if preloadExecutableHitHook != nil {
		preloadExecutableHitHook(r.OutputPath)
	}
	return r.OutputPath, true
}

func preloadOutputExclusion(outputPath string, watchedFiles map[string]string) (dir, name string) {
	if outputPath == "" {
		return "", ""
	}
	cleanOut := filepath.Clean(outputPath)
	if _, watched := watchedFiles[cleanOut]; watched {
		return "", ""
	}
	return filepath.Dir(cleanOut), filepath.Base(cleanOut)
}

func preloadFileHashContains(sorted []preloadFileHash, target string) bool {
	_, found := slices.BinarySearchFunc(sorted, target, func(e preloadFileHash, t string) int {
		return strings.Compare(e.Path, t)
	})
	return found
}

func preloadOutputExclusionSlices(outputPath string, local, external []preloadFileHash) (dir, name string) {
	if outputPath == "" {
		return "", ""
	}
	cleanOut := filepath.Clean(outputPath)
	if preloadFileHashContains(local, cleanOut) || preloadFileHashContains(external, cleanOut) {
		return "", ""
	}
	return filepath.Dir(cleanOut), filepath.Base(cleanOut)
}

func hashDirEntriesExcluding(entries []os.DirEntry, excludeName string) string {
	if excludeName == "" {
		return hashDirEntries(entries)
	}
	h := sha256.New()
	for _, e := range entries {
		if e.Name() == excludeName {
			continue
		}
		writeDirEntryDigest(h, e)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func statWatchedDirsExcludingWithPreRead(dirs []string, preRead map[string][]os.DirEntry, preStats map[string]depfileDirStat, excludeDir, excludeName string, workers int) ([]depfileDirStat, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(dirs))
	unique := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		d = filepath.Clean(d)
		if seen[d] {
			continue
		}
		seen[d] = true
		unique = append(unique, d)
	}
	stats := make([]depfileDirStat, len(unique))
	var firstErr error
	var errOnce sync.Once
	ok := parallelCheck(len(unique), workers, func(i int) bool {
		d := unique[i]
		if preStats != nil {
			if st, ok := preStats[d]; ok {
				stats[i] = st
				return true
			}
		}
		var entries []os.DirEntry
		var err error
		if preRead != nil {
			if cached, ok := preRead[d]; ok {
				entries = cached
			} else {
				entries, err = os.ReadDir(d)
			}
		} else {
			entries, err = os.ReadDir(d)
		}
		if err != nil {
			if os.IsNotExist(err) {
				stats[i] = depfileDirStat{Path: d, Exists: false}
				return true
			}
			errOnce.Do(func() { firstErr = err })
			return false
		}
		skip := ""
		if d == excludeDir {
			skip = excludeName
		}
		stats[i] = depfileDirStat{
			Path:   d,
			Exists: true,
			Hash:   hashDirEntriesExcluding(entries, skip),
		}
		return true
	})
	if !ok {
		return nil, firstErr
	}
	sort.Slice(stats, func(i, j int) bool { return stats[i].Path < stats[j].Path })
	return stats, nil
}

func lastBuildTagsFlag(buildFlags []string) []string {
	var last string
	found := false
	for i := 0; i < len(buildFlags); i++ {
		flag := buildFlags[i]
		if flag == "-tags" && i+1 < len(buildFlags) {
			last = buildFlags[i+1]
			found = true
			i++
			continue
		}
		if strings.HasPrefix(flag, "-tags=") {
			last = strings.TrimPrefix(flag, "-tags=")
			found = true
		}
	}
	if !found || last == "" {
		return nil
	}
	return splitSourcePatchBuildTags(last)
}

func (c *context) newPreloadMatchContext() (gobuild.Context, bool) {
	if c.conf == nil || c.buildConf == nil {
		return gobuild.Context{}, false
	}
	cmdEnv := commandEnv{dir: c.conf.Dir, environ: c.conf.Env}
	cgoEnabled := cmdEnv.lookup("CGO_ENABLED") == "1"
	goroot := cmdEnv.lookup("GOROOT")
	matchCtx, err := newSourcePatchMatchContext(goroot, sourcePatchBuildContext{
		goos:       c.buildConf.Goos,
		goarch:     c.buildConf.Goarch,
		goversion:  c.goVersion,
		toolTags:   c.buildConf.toolTags,
		cgoEnabled: &cgoEnabled,
	})
	if err != nil {
		return gobuild.Context{}, false
	}
	matchCtx.BuildTags = lastBuildTagsFlag(c.conf.BuildFlags)
	return matchCtx, true
}

func matchFileBytes(base gobuild.Context, logicalPath string, data []byte) (bool, error) {
	clean := filepath.Clean(logicalPath)
	ctx := base
	ctx.OpenFile = func(p string) (io.ReadCloser, error) {
		if filepath.Clean(p) == clean {
			return io.NopCloser(bytes.NewReader(data)), nil
		}
		return nil, os.ErrNotExist
	}
	return ctx.MatchFile(filepath.Dir(clean), filepath.Base(clean))
}

func isDocumentationPackage(data []byte) bool {
	f, err := parser.ParseFile(token.NewFileSet(), "", data, parser.PackageClauseOnly)
	return err == nil && f.Name != nil && f.Name.Name == "documentation"
}

func fileImportsC(data []byte) bool {
	f, err := parser.ParseFile(token.NewFileSet(), "", data, parser.ImportsOnly)
	if err != nil {
		return false
	}
	for _, imp := range f.Imports {
		if imp.Path != nil {
			if unquoted, err := strconv.Unquote(imp.Path.Value); err == nil && unquoted == "C" {
				return true
			}
		}
	}
	return false
}

func ignoredFileUsesBuildConstraints(path string, hasCgo bool) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go", ".s":
		return true
	case ".c", ".cc", ".cpp", ".cxx", ".m", ".mm", ".h", ".hh", ".hpp":
		return hasCgo
	default:
		return false
	}
}

func (c *context) capturePreLoadExecutable(invKey, outputPath string, altPkgs []*packages.Package, externLinks []preloadExternLink) *preloadExecutableState {
	if preloadExecutableBeforeCaptureHook != nil {
		preloadExecutableBeforeCaptureHook()
	}
	if invKey == "" || outputPath == "" || c.sourceDigests == nil || c.preloadUncacheable.Load() || c.sourceDigests.mutated() {
		return nil
	}
	matchCtx, matchOK := c.newPreloadMatchContext()
	if !matchOK {
		return nil
	}
	var filteredFlags []string
	var buildFlags []string
	if c.conf != nil {
		internalFlag := ""
		if c.buildConf != nil && c.buildConf.sourceOverlayFile != "" {
			internalFlag = "-overlay=" + c.buildConf.sourceOverlayFile
		}
		for _, f := range c.conf.BuildFlags {
			if internalFlag != "" && f == internalFlag {
				continue
			}
			filteredFlags = append(filteredFlags, f)
		}
		buildFlags = c.conf.BuildFlags
	}

	overlay := c.buildConf.Overlay
	modCtxDir := c.commands.dir
	if modCtxDir == "" && c.conf != nil {
		modCtxDir = c.conf.Dir
	}
	currentCtxDigest, currentStatDigest, providers, userOverlay, ok := computePreloadModuleContextDigest(modCtxDir, c.commands, filteredFlags, buildFlags, c.sourceGo, overlay)
	if !ok || currentCtxDigest == "" ||
		(c.preloadCtxDigest != "" && currentCtxDigest != c.preloadCtxDigest) ||
		(c.preloadCtxStatDigest != "" && currentStatDigest != c.preloadCtxStatDigest) {
		return nil
	}
	if !loadedPackagesMatchLocalProviders(providers, c.initial) {
		return nil
	}
	verifyModCtxCmdEnv := c.commands
	verifyModCtxFiltered := slices.Clone(filteredFlags)
	verifyModCtxBuildFlags := slices.Clone(buildFlags)
	verifyModCtxSourceGo := c.sourceGo
	verifyModuleContext := func() bool {
		gotDigest, gotStatDigest, _, _, gotOK := computePreloadModuleContextDigest(modCtxDir, verifyModCtxCmdEnv, verifyModCtxFiltered, verifyModCtxBuildFlags, verifyModCtxSourceGo, overlay)
		return gotOK && gotDigest == currentCtxDigest && gotStatDigest == currentStatDigest
	}
	scanCache := c.preloadScanCache
	workers := max(1, c.buildConf.parallelism())

	// Collect all unique packages reachable from initial, altPkgs, and frontend.
	seenPkgs := make(map[*packages.Package]bool)
	var allPkgs []*packages.Package
	addRoot := func(roots []*packages.Package) {
		packages.Visit(roots, func(p *packages.Package) bool {
			if p == nil || seenPkgs[p] {
				return false
			}
			seenPkgs[p] = true
			allPkgs = append(allPkgs, p)
			return true
		}, nil)
	}
	addRoot(c.initial)
	addRoot(altPkgs)
	if c.frontend != nil {
		for _, ap := range c.frontend.orderedPackages() {
			if ap.Package != nil && !seenPkgs[ap.Package] {
				seenPkgs[ap.Package] = true
				allPkgs = append(allPkgs, ap.Package)
			}
			if ap.AltPkg != nil && ap.AltPkg.Package != nil && !seenPkgs[ap.AltPkg.Package] {
				seenPkgs[ap.AltPkg.Package] = true
				allPkgs = append(allPkgs, ap.AltPkg.Package)
			}
		}
	}

	type dirVerifyJob struct {
		pkg      *packages.Package
		cleanDir string
		extras   []string
	}
	type selVerifyJob struct {
		path             string
		diskPath         string
		expectedSelected bool
		hasCgo           bool
	}

	watchedFiles := make(map[string]string, len(allPkgs)*10)
	dirSet := make(map[string]bool, len(allPkgs))
	missingSet := make(map[string]bool)
	seenGoMod := make(map[string]bool)
	seenNestedModDirs := make(map[string]bool)

	var dirJobs []dirVerifyJob
	seenDirJobs := make(map[string]bool)
	var selJobs []selVerifyJob
	seenSel := make(map[string]bool)
	var hashJobs []string
	seenHash := make(map[string]bool)

	queueHash := func(path string) bool {
		if path == "" {
			return true
		}
		path = filepath.Clean(path)
		if overlay != nil {
			if _, overlaid := overlay[path]; overlaid {
				return true
			}
		}
		if _, exists := watchedFiles[path]; exists || seenHash[path] {
			return true
		}
		if scanCache != nil {
			if sum, ok := scanCache.verifiedFile(path); ok {
				if !c.sourceDigests.verifyOrRecord(path, sum) {
					return false
				}
				watchedFiles[path] = sum
				return true
			}
		}
		seenHash[path] = true
		hashJobs = append(hashJobs, path)
		return true
	}

	queueSelection := func(path string, expectedSelected, hasCgo, pkgVerified bool) bool {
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
		hasUserRepl := false
		if userOverlay != nil {
			if repl, ok := userOverlay[path]; ok {
				if repl == "" {
					return true
				}
				diskPath = filepath.Clean(repl)
				hasUserRepl = true
			}
		}
		if pkgVerified && !hasUserRepl && scanCache != nil {
			if sum, ok := scanCache.verifiedFile(path); ok {
				if !c.sourceDigests.verifyOrRecord(path, sum) {
					return false
				}
				watchedFiles[path] = sum
				return true
			}
		}
		if seenSel[path] {
			return true
		}
		seenSel[path] = true
		selJobs = append(selJobs, selVerifyJob{
			path:             path,
			diskPath:         diskPath,
			expectedSelected: expectedSelected,
			hasCgo:           hasCgo,
		})
		return true
	}

	for _, p := range allPkgs {
		pkgVerified := scanCache != nil && scanCache.isVerifiedPkg(p)
		if p.Dir != "" {
			cleanDir := filepath.Clean(p.Dir)
			dirSet[cleanDir] = true
			if !pkgVerified && !seenDirJobs[cleanDir] {
				seenDirJobs[cleanDir] = true
				dirJobs = append(dirJobs, dirVerifyJob{
					pkg:      p,
					cleanDir: cleanDir,
					extras:   c.patchFiles[p.PkgPath],
				})
			}
		}
		hasCgo := !slices.Equal(p.GoFiles, p.CompiledGoFiles)
		for _, f := range p.GoFiles {
			if !queueSelection(f, true, hasCgo, pkgVerified) {
				return nil
			}
		}
		for _, f := range p.CompiledGoFiles {
			if !queueHash(f) {
				return nil
			}
		}
		for _, f := range p.OtherFiles {
			if !queueHash(f) {
				return nil
			}
		}
		for _, f := range p.EmbedFiles {
			if !queueHash(f) {
				return nil
			}
		}
		for _, f := range p.IgnoredFiles {
			if !queueSelection(f, false, hasCgo, pkgVerified) {
				return nil
			}
		}
		for _, f := range c.patchFiles[p.PkgPath] {
			if !queueHash(f) {
				return nil
			}
		}
		sfiles, err := pkgSFiles(c, p)
		if err != nil {
			return nil
		}
		for _, f := range sfiles {
			if !queueHash(f) {
				return nil
			}
		}
		if p.Dir != "" && (len(p.EmbedPatterns) > 0 || len(p.EmbedFiles) > 0) {
			if !verifyPackageEmbedFiles(p, c.sourceDigests, overlay, userOverlay) {
				return nil
			}
			embedDirs, ok := collectEmbedWatchedDirs(p.Dir, p.EmbedPatterns, p.EmbedFiles)
			if !ok {
				return nil
			}
			for _, d := range embedDirs {
				dirSet[d] = true
			}
		}
		if modRoot := packageModuleRoot(p); p.Dir != "" && modRoot != "" {
			if !collectMissingNestedGoMods(p.Dir, modRoot, seenNestedModDirs, missingSet) {
				return nil
			}
		}
		if goMod := resolvePackageGoModPath(p, c.commands.dir); goMod != "" {
			if !seenGoMod[goMod] {
				seenGoMod[goMod] = true
				if !queueHash(goMod) {
					return nil
				}
				var modWatchPaths []string
				if sumPath := modSumFilePath(goMod); sumPath != "" {
					modWatchPaths = append(modWatchPaths, sumPath)
				}
				if modRoot := packageModuleRoot(p); modRoot != "" {
					modWatchPaths = append(modWatchPaths, filepath.Join(modRoot, "vendor", "modules.txt"))
				}
				for _, cand := range modWatchPaths {
					if scanCache != nil {
						if sum, ok := scanCache.verifiedFile(cand); ok {
							if !c.sourceDigests.verifyOrRecord(cand, sum) {
								return nil
							}
							watchedFiles[cand] = sum
							continue
						}
					}
					if _, err := os.Stat(cand); err == nil {
						if !queueHash(cand) {
							return nil
						}
					} else if os.IsNotExist(err) {
						missingSet[cand] = true
					} else {
						return nil
					}
				}
			}
		}
	}

	// Execute disk dir verification, file selection verification, and file hashing in parallel.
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
			return nil
		}
		for i, j := range dirJobs {
			pkgDirEntries[j.cleanDir] = dirResults[i]
		}
	}

	if len(selJobs) > 0 {
		selSums := make([]string, len(selJobs))
		if !parallelCheck(len(selJobs), workers, func(i int) bool {
			j := selJobs[i]
			data, err := os.ReadFile(j.diskPath)
			if err != nil {
				return false
			}
			sum := digestBytes(data)
			if j.diskPath == j.path {
				if !c.sourceDigests.verifyOrRecord(j.path, sum) {
					return false
				}
				selSums[i] = sum
			}
			if j.expectedSelected {
				match, err := matchFileBytes(matchCtx, j.path, data)
				return err == nil && match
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
			return nil
		}
		for i, j := range selJobs {
			if selSums[i] != "" {
				watchedFiles[j.path] = selSums[i]
			}
		}
	}

	if len(hashJobs) > 0 {
		hashSums := make([]string, len(hashJobs))
		if !parallelCheck(len(hashJobs), workers, func(i int) bool {
			p := hashJobs[i]
			if _, exists := watchedFiles[p]; exists {
				return true
			}
			sum, err := c.sourceDigests.hash(p, nil)
			if err != nil {
				return false
			}
			hashSums[i] = sum
			return true
		}) {
			return nil
		}
		for i, p := range hashJobs {
			if hashSums[i] != "" {
				watchedFiles[p] = hashSums[i]
			}
		}
	}

	if len(watchedFiles) == 0 {
		return nil
	}

	// Merge depfile headers, directories, and missing shadow paths from cgo/LLGoFiles.
	var depDirStats []depfileDirStat
	if c.preloadDeps != nil {
		c.preloadDeps.mu.Lock()
		for p, hash := range c.preloadDeps.files {
			if overlay != nil {
				if _, overlaid := overlay[p]; overlaid {
					continue
				}
			}
			watchedFiles[p] = hash
		}
		for _, d := range c.preloadDeps.dirs {
			depDirStats = append(depDirStats, d)
		}
		for m := range c.preloadDeps.missing {
			missingSet[m] = true
		}
		c.preloadDeps.mu.Unlock()
	}

	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	excludeOut := outputPath
	if outputPathMayAffectPackageInputs(outputPath, allPkgs) {
		excludeOut = ""
	}
	excludeDir, excludeName := preloadOutputExclusion(excludeOut, watchedFiles)
	var preStats map[string]depfileDirStat
	if scanCache != nil {
		preStats = make(map[string]depfileDirStat, len(dirs))
		for _, d := range dirs {
			skip := ""
			if d == excludeDir {
				skip = excludeName
			}
			if st, ok := scanCache.verifiedDir(d, skip); ok {
				preStats[d] = st
			}
		}
	}
	watchedDirs, err := statWatchedDirsExcludingWithPreRead(dirs, pkgDirEntries, preStats, excludeDir, excludeName, workers)
	if err != nil {
		return nil
	}
	// Merge depfile dir stats without losing absent-dir observations.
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

	testFiles, testOK := collectPackageTestFiles(allPkgs, pkgDirEntries, scanCache, matchCtx, overlay, userOverlay, workers)
	if !testOK {
		return nil
	}

	localRoot := resolvePreloadLocalRoot(c.commands.dir, c.commands, filteredFlags, c.sourceGo)
	localFiles, externalFiles := partitionFileHashMap(watchedFiles, localRoot)
	localTestFiles, externalTestFiles := partitionTestFiles(testFiles, localRoot)
	localDirs, externalDirs := partitionWatchedDirs(mergedDirs, localRoot)

	return &preloadExecutableState{
		path:                preloadExecutableReceiptPath(c.ensureCacheManager().root, invKey),
		invocationKey:       invKey,
		outputPath:          outputPath,
		excludeOutputPath:   excludeOut,
		localRoot:           localRoot,
		externLinks:         externLinks,
		localFiles:          localFiles,
		externalFiles:       externalFiles,
		localTestFiles:      localTestFiles,
		externalTestFiles:   externalTestFiles,
		localDirs:           localDirs,
		externalDirs:        externalDirs,
		watchedMiss:         watchedMiss,
		matchCtx:            matchCtx,
		overlay:             overlay,
		sourceDigests:       c.sourceDigests,
		deps:                c.preloadDeps,
		uncacheable:         &c.preloadUncacheable,
		verifyModuleContext: verifyModuleContext,
	}
}

func (s *preloadExecutableState) mergeLateDeps() {
	if s == nil || s.deps == nil {
		return
	}
	s.deps.mu.Lock()
	defer s.deps.mu.Unlock()
	if len(s.deps.files) > 0 {
		watchedMap := make(map[string]string, len(s.localFiles)+len(s.externalFiles)+len(s.deps.files))
		for _, f := range s.localFiles {
			watchedMap[f.Path] = f.Hash
		}
		for _, f := range s.externalFiles {
			watchedMap[f.Path] = f.Hash
		}
		changed := false
		for p, hash := range s.deps.files {
			if s.overlay != nil {
				if _, overlaid := s.overlay[p]; overlaid {
					continue
				}
			}
			if prev, exists := watchedMap[p]; exists {
				if prev != hash {
					if s.uncacheable != nil {
						s.uncacheable.Store(true)
					}
					return
				}
				continue
			}
			watchedMap[p] = hash
			changed = true
		}
		if changed {
			s.localFiles, s.externalFiles = partitionFileHashMap(watchedMap, s.localRoot)
		}
	}
	if len(s.deps.dirs) > 0 {
		dirByPath := make(map[string]depfileDirStat, len(s.localDirs)+len(s.externalDirs)+len(s.deps.dirs))
		for _, d := range s.localDirs {
			dirByPath[d.Path] = d
		}
		for _, d := range s.externalDirs {
			dirByPath[d.Path] = d
		}
		changed := false
		for _, d := range s.deps.dirs {
			if prev, exists := dirByPath[d.Path]; exists {
				if prev.Exists != d.Exists || prev.Hash != d.Hash {
					if s.uncacheable != nil {
						s.uncacheable.Store(true)
					}
					return
				}
				continue
			}
			dirByPath[d.Path] = d
			changed = true
		}
		if changed {
			merged := make([]depfileDirStat, 0, len(dirByPath))
			for _, d := range dirByPath {
				merged = append(merged, d)
			}
			s.localDirs, s.externalDirs = partitionWatchedDirs(merged, s.localRoot)
		}
	}
	if len(s.deps.missing) > 0 {
		missSet := make(map[string]bool, len(s.watchedMiss)+len(s.deps.missing))
		for _, m := range s.watchedMiss {
			missSet[m] = true
		}
		changed := false
		for m := range s.deps.missing {
			if !missSet[m] {
				missSet[m] = true
				changed = true
			}
		}
		if changed {
			merged := make([]string, 0, len(missSet))
			for m := range missSet {
				merged = append(merged, m)
			}
			sort.Strings(merged)
			s.watchedMiss = merged
		}
	}
}

func (s *preloadExecutableState) verifyUnchangedOnDisk(workers int) bool {
	if s == nil {
		return false
	}
	s.mergeLateDeps()
	if s.uncacheable != nil && s.uncacheable.Load() {
		return false
	}
	if s.sourceDigests != nil && s.sourceDigests.mutated() {
		return false
	}
	if s.verifyModuleContext != nil && !s.verifyModuleContext() {
		return false
	}
	fsWorkers := preloadFSWorkers(workers)
	excludeDir, excludeName := preloadOutputExclusionSlices(s.excludeOutputPath, s.localFiles, s.externalFiles)
	// Always verify fresh against disk (cache == nil) to detect any mid-build
	// mutation before publishing the preload receipt.
	if !verifyWatchedDirsWithCache(s.localDirs, excludeDir, excludeName, fsWorkers, nil) {
		return false
	}
	if !verifyWatchedFileListWithCache(s.localFiles, fsWorkers, nil) {
		return false
	}
	if _, ok := verifyCachedTestFilesWithContext(s.localTestFiles, s.matchCtx, fsWorkers, nil); !ok {
		return false
	}
	if !verifyWatchedDirsWithCache(s.externalDirs, excludeDir, excludeName, fsWorkers, nil) {
		return false
	}
	if !verifyMissingPathsParallel(s.watchedMiss, fsWorkers) {
		return false
	}
	if !verifyWatchedFileListWithCache(s.externalFiles, fsWorkers, nil) {
		return false
	}
	_, ok := verifyCachedTestFilesWithContext(s.externalTestFiles, s.matchCtx, fsWorkers, nil)
	return ok
}

func collectEmbedWatchedDirs(pkgDir string, patterns, embedFiles []string) ([]string, bool) {
	pkgDir = filepath.Clean(pkgDir)
	dirs := map[string]bool{pkgDir: true}

	addAncestors := func(dir string) {
		cur := filepath.Clean(dir)
		for len(cur) >= len(pkgDir) && strings.HasPrefix(cur, pkgDir) {
			dirs[cur] = true
			if cur == pkgDir {
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}

	for _, f := range embedFiles {
		addAncestors(filepath.Dir(f))
	}

	walkSubdirs := func(root string) bool {
		info, err := os.Stat(root)
		if err != nil {
			return os.IsNotExist(err)
		}
		if !info.IsDir() {
			addAncestors(filepath.Dir(root))
			return true
		}
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				dirs[filepath.Clean(path)] = true
			}
			return nil
		})
		return err == nil
	}

	for _, pat := range patterns {
		relPat := strings.TrimPrefix(pat, "all:")
		if filepath.IsAbs(relPat) {
			rel, err := filepath.Rel(pkgDir, relPat)
			if err != nil {
				return nil, false
			}
			relPat = filepath.ToSlash(rel)
		}
		// go/packages joins p.Dir with raw go:embed patterns, which can produce
		// "<pkgDir>/all:data/*/*.txt" -> relative "all:data/*/*.txt".
		relPat = strings.TrimPrefix(relPat, "all:")
		relPat = strings.TrimPrefix(relPat, "./")
		if relPat == "" || relPat == "." {
			if !walkSubdirs(pkgDir) {
				return nil, false
			}
			continue
		}
		if relPat == ".." || strings.HasPrefix(relPat, "../") {
			return nil, false
		}
		parts := strings.Split(relPat, "/")
		hasGlob := false
		for _, part := range parts {
			if strings.ContainsAny(part, "*?[") {
				hasGlob = true
				break
			}
		}
		if !hasGlob {
			target := filepath.Join(append([]string{pkgDir}, parts...)...)
			if !walkSubdirs(target) {
				return nil, false
			}
			continue
		}
		// Watch every intermediate directory prefix matched along the glob,
		// including existing empty candidate directories that have no match yet,
		// without recursively walking unrelated sibling directories (e.g. .git).
		for i := 1; i < len(parts); i++ {
			prefixGlob := filepath.Join(append([]string{pkgDir}, parts[:i]...)...)
			matches, err := filepath.Glob(prefixGlob)
			if err != nil {
				return nil, false
			}
			for _, m := range matches {
				if info, statErr := os.Stat(m); statErr == nil && info.IsDir() {
					addAncestors(m)
				}
			}
		}
		// Go //go:embed embeds matched directories recursively; walk any directory
		// directly matched by the full pattern.
		fullGlob := filepath.Join(append([]string{pkgDir}, parts...)...)
		matches, err := filepath.Glob(fullGlob)
		if err != nil {
			return nil, false
		}
		for _, m := range matches {
			if info, statErr := os.Stat(m); statErr == nil && info.IsDir() {
				if !walkSubdirs(m) {
					return nil, false
				}
			} else if statErr == nil {
				addAncestors(filepath.Dir(m))
			}
		}
	}

	out := make([]string, 0, len(dirs))
	for d := range dirs {
		out = append(out, d)
	}
	return out, true
}

func packageModuleRoot(p *packages.Package) string {
	if p == nil || p.Module == nil {
		return ""
	}
	if p.Module.Dir != "" {
		return filepath.Clean(p.Module.Dir)
	}
	if p.Module.GoMod != "" {
		return filepath.Clean(filepath.Dir(p.Module.GoMod))
	}
	return ""
}

// collectMissingNestedGoMods walks from pkgDir up to modDir (exclusive) and
// records every absent go.mod path in missingSet. If a nested go.mod already
// exists below modDir, it appeared after package discovery, so returns false.
func collectMissingNestedGoMods(pkgDir, modDir string, seenDirs, missingSet map[string]bool) bool {
	if pkgDir == "" || modDir == "" {
		return true
	}
	cur := filepath.Clean(pkgDir)
	root := filepath.Clean(modDir)
	if !isUnderLocalRoot(cur, root) {
		return true
	}
	for cur != root {
		if seenDirs[cur] {
			break
		}
		seenDirs[cur] = true
		cand := filepath.Join(cur, "go.mod")
		if _, err := os.Stat(cand); err == nil {
			return false
		} else if os.IsNotExist(err) {
			missingSet[cand] = true
		} else {
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return true
}

func normalizePackageEmbedPatterns(pkgDir string, patterns []string) ([]string, bool) {
	pkgDir = filepath.Clean(pkgDir)
	relPatterns := make([]string, 0, len(patterns))
	for _, pat := range patterns {
		hasAll := strings.HasPrefix(pat, "all:")
		raw := strings.TrimPrefix(pat, "all:")
		if filepath.IsAbs(raw) {
			rel, err := filepath.Rel(pkgDir, raw)
			if err != nil {
				return nil, false
			}
			raw = filepath.ToSlash(rel)
		}
		if strings.HasPrefix(raw, "all:") {
			hasAll = true
			raw = strings.TrimPrefix(raw, "all:")
		}
		raw = strings.TrimPrefix(raw, "./")
		if raw == "" || raw == ".." || strings.HasPrefix(raw, "../") {
			return nil, false
		}
		if hasAll {
			relPatterns = append(relPatterns, "all:"+raw)
		} else {
			relPatterns = append(relPatterns, raw)
		}
	}
	return relPatterns, true
}

// verifyPackageEmbedFiles proves that the files currently matched by
// p.EmbedPatterns on disk exactly match p.EmbedFiles reported by go list,
// closing the window where a file matching //go:embed is added after go list
// returns and gets compiled into the binary without being tracked in receipts.
func verifyPackageEmbedFiles(p *packages.Package, sd *sourceDigests, overlay map[string][]byte, userOverlay map[string]string) bool {
	if p == nil || (len(p.EmbedPatterns) == 0 && len(p.EmbedFiles) == 0) {
		return true
	}
	if p.Dir == "" || len(p.EmbedPatterns) == 0 {
		return false
	}
	pkgDir := filepath.Clean(p.Dir)
	relPatterns, ok := normalizePackageEmbedPatterns(pkgDir, p.EmbedPatterns)
	if !ok {
		return false
	}
	resolved, err := goembed.ResolvePatterns(pkgDir, relPatterns)
	if err != nil {
		return false
	}
	expected := make(map[string]bool, len(p.EmbedFiles))
	for _, f := range p.EmbedFiles {
		expected[filepath.Clean(f)] = true
	}
	if len(resolved) != len(expected) {
		return false
	}
	for _, f := range resolved {
		absPath := filepath.Clean(filepath.Join(pkgDir, filepath.FromSlash(f.Name)))
		if !expected[absPath] {
			return false
		}
		if overlay != nil {
			if _, overlaid := overlay[absPath]; overlaid {
				continue
			}
		}
		if userOverlay != nil {
			if _, overlaid := userOverlay[absPath]; overlaid {
				continue
			}
		}
		if sd != nil && !sd.verifyOrRecord(absPath, digestBytes(f.Data)) {
			return false
		}
	}
	return true
}

// recordActualEmbedFiles checks the concrete files and bytes loaded by
// goembed.LoadDirectives during codegen bidirectionally against go list's
// p.EmbedFiles and sourceDigests. Both newly added files absent from
// p.EmbedFiles and previously discovered files omitted from actual codegen
// (e.g. deleted before codegen) mark the build mutated so neither lower-layer
// package/executable caches nor preload receipts can certify mismatched inputs.
func (c *context) recordActualEmbedFiles(p *packages.Package, altPkg *packages.Cached, embedMap goembed.VarMap) {
	if c == nil {
		return
	}
	known := make(map[string]bool)
	if p != nil {
		for _, f := range p.EmbedFiles {
			known[filepath.Clean(f)] = true
		}
	}
	if altPkg != nil && altPkg.Package != nil {
		for _, f := range altPkg.Package.EmbedFiles {
			known[filepath.Clean(f)] = true
		}
	}
	if len(known) == 0 && len(embedMap) == 0 {
		return
	}
	var overlay map[string][]byte
	if c.buildConf != nil {
		overlay = c.buildConf.Overlay
	}
	actual := make(map[string]bool, len(known))
	for _, info := range embedMap {
		dir := info.Dir
		if dir == "" && p != nil {
			dir = p.Dir
		}
		if dir == "" {
			continue
		}
		for _, f := range info.Files {
			absPath := filepath.Clean(filepath.Join(dir, filepath.FromSlash(f.Name)))
			actual[absPath] = true
			sum := digestBytes(f.Data)
			if !known[absPath] {
				c.preloadUncacheable.Store(true)
				c.sourceDigests.markMutated()
			}
			if overlay != nil {
				if _, overlaid := overlay[absPath]; overlaid {
					continue
				}
			}
			if c.sourceDigests != nil {
				c.sourceDigests.verifyOrRecord(absPath, sum)
			}
			if c.preloadDeps != nil {
				c.preloadDeps.recordFile(absPath, sum)
			}
		}
	}
	for expPath := range known {
		if !actual[expPath] {
			c.preloadUncacheable.Store(true)
			c.sourceDigests.markMutated()
			break
		}
	}
}

func embedPatternCanMatchPath(pattern, relSlash string) bool {
	pat := strings.TrimPrefix(pattern, "all:")
	if pat == "." {
		return true
	}
	if matched, err := path.Match(pat, relSlash); err != nil || matched {
		return true
	}
	for cur := path.Dir(relSlash); cur != "." && cur != "/" && cur != ""; cur = path.Dir(cur) {
		if matched, err := path.Match(pat, cur); err != nil || matched {
			return true
		}
	}
	return false
}

// outputPathMayAffectPackageInputs reports whether writing an executable to
// outputPath could become a build input (source candidate or //go:embed match)
// on the next build. Such outputs must not be excluded from WatchedDirs.
func outputPathMayAffectPackageInputs(outputPath string, pkgs []*packages.Package) bool {
	if outputPath == "" || len(pkgs) == 0 {
		return false
	}
	cleanOut := filepath.Clean(outputPath)
	outDir := filepath.Dir(cleanOut)
	outBase := filepath.Base(cleanOut)
	for _, p := range pkgs {
		if p == nil || p.Dir == "" {
			continue
		}
		pkgDir := filepath.Clean(p.Dir)
		if outDir == pkgDir && (isGoBuildCandidateFile(outBase) || isGoTestCandidateFile(outBase)) {
			return true
		}
		if len(p.EmbedPatterns) == 0 || !isUnderLocalRoot(cleanOut, pkgDir) {
			continue
		}
		rel, err := filepath.Rel(pkgDir, cleanOut)
		if err != nil {
			return true
		}
		relSlash := filepath.ToSlash(rel)
		relPatterns, ok := normalizePackageEmbedPatterns(pkgDir, p.EmbedPatterns)
		if !ok {
			return true
		}
		for _, pat := range relPatterns {
			if embedPatternCanMatchPath(pat, relSlash) {
				return true
			}
		}
	}
	return false
}

func outputPathMayAffectPackageGraphInputs(outputPath string, roots []*packages.Package) bool {
	if outputPath == "" || len(roots) == 0 {
		return false
	}
	var all []*packages.Package
	packages.Visit(roots, func(p *packages.Package) bool {
		if p != nil {
			all = append(all, p)
		}
		return true
	}, nil)
	return outputPathMayAffectPackageInputs(outputPath, all)
}

func isGoTestCandidateFile(name string) bool {
	return name != "" && name[0] != '.' && name[0] != '_' && strings.HasSuffix(name, "_test.go")
}

// isValidGoImportPath matches cmd/go/internal/modindex.isValidImport so
// header validation rejects malformed import paths (e.g. spaces or empty
// string) that go/parser accepts in ImportsOnly mode.
func isValidGoImportPath(s string) bool {
	const illegalChars = `!"#$%&'()*,:;<=>?[\]^{|}` + "`\uFFFD"
	for _, r := range s {
		if !unicode.IsGraphic(r) || unicode.IsSpace(r) || strings.ContainsRune(illegalChars, r) {
			return false
		}
	}
	return s != ""
}

// computeTestFileHeaderSig parses only the package clause, leading build
// constraints, and import block of a *_test.go file. Editing test function
// bodies outside the header leaves the signature unchanged so non-test builds
// can continue reusing cached artifacts.
func computeTestFileHeaderSig(path string, data []byte) (pkgName, sig string, importsC bool, ok bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, data, parser.ImportsOnly|parser.ParseComments)
	if err != nil || f == nil || f.Name == nil {
		return "", "", false, false
	}
	var imports []string
	for _, imp := range f.Imports {
		if imp.Path == nil {
			return "", "", false, false
		}
		unquoted, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !isValidGoImportPath(unquoted) {
			return "", "", false, false
		}
		if unquoted == "C" {
			importsC = true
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
	fmt.Fprintf(h, "testpkg=%s\x00", f.Name.Name)
	for _, c := range constraints {
		fmt.Fprintf(h, "tag=%s\x00", c)
	}
	for _, imp := range imports {
		fmt.Fprintf(h, "imp=%s\x00", imp)
	}
	return f.Name.Name, hex.EncodeToString(h.Sum(nil)), importsC, true
}

func testFilePkgValidForPackage(pkgName, expectedPkgName string, importsC bool) bool {
	if pkgName == "documentation" {
		return true
	}
	// Go rejects import "C" in any matched *_test.go file (regardless of CGO_ENABLED).
	if importsC {
		return false
	}
	return pkgName == expectedPkgName || pkgName == expectedPkgName+"_test"
}

func collectPackageTestFiles(pkgs []*packages.Package, pkgDirEntries map[string][]os.DirEntry, scanCache *preloadScanCache, matchCtx gobuild.Context, overlay map[string][]byte, userOverlay map[string]string, workers int) ([]cachedTestFileMeta, bool) {
	type testJob struct {
		path     string
		diskPath string
		pkgName  string
	}
	seenDir := make(map[string]bool, len(pkgs))
	var reused []cachedTestFileMeta
	var jobs []testJob
	seenPath := make(map[string]bool)

	for _, p := range pkgs {
		if p == nil || p.Dir == "" {
			continue
		}
		cleanDir := filepath.Clean(p.Dir)
		if seenDir[cleanDir] {
			continue
		}
		seenDir[cleanDir] = true
		if scanCache != nil && scanCache.isVerifiedPkg(p) {
			if tfs, ok := scanCache.dirTestFiles(cleanDir); ok {
				reused = append(reused, tfs...)
				continue
			}
		}
		entries, ok := pkgDirEntries[cleanDir]
		if !ok {
			var err error
			entries, err = os.ReadDir(cleanDir)
			if err != nil {
				return nil, false
			}
		}
		for _, e := range entries {
			if e.IsDir() || !isGoTestCandidateFile(e.Name()) {
				continue
			}
			full := filepath.Join(cleanDir, e.Name())
			if overlay != nil {
				if _, overlaid := overlay[full]; overlaid {
					continue
				}
			}
			diskPath := full
			if userOverlay != nil {
				if repl, exists := userOverlay[full]; exists {
					if repl == "" {
						continue
					}
					diskPath = filepath.Clean(repl)
				}
			}
			if seenPath[full] {
				continue
			}
			seenPath[full] = true
			jobs = append(jobs, testJob{
				path:     full,
				diskPath: diskPath,
				pkgName:  p.Name,
			})
		}
	}

	var out []cachedTestFileMeta
	if len(reused) > 0 {
		out = append(out, reused...)
	}
	if len(jobs) > 0 {
		results := make([]cachedTestFileMeta, len(jobs))
		if !parallelCheck(len(jobs), workers, func(i int) bool {
			j := jobs[i]
			data, err := os.ReadFile(j.diskPath)
			if err != nil {
				return false
			}
			sum := digestBytes(data)
			match, err := matchFileBytes(matchCtx, j.path, data)
			if err != nil {
				return false
			}
			var sig string
			if match {
				pkgName, headerSig, importsC, ok := computeTestFileHeaderSig(j.path, data)
				if !ok || !testFilePkgValidForPackage(pkgName, j.pkgName, importsC) {
					return false
				}
				sig = headerSig
			}
			if j.diskPath == j.path {
				results[i] = cachedTestFileMeta{
					Path:        j.path,
					ContentHash: sum,
					Matched:     match,
					HeaderSig:   sig,
				}
			}
			return true
		}) {
			return nil, false
		}
		for _, tf := range results {
			if tf.Path != "" {
				out = append(out, tf)
			}
		}
	}
	if len(out) == 0 {
		return nil, true
	}
	byPath := make(map[string]cachedTestFileMeta, len(out))
	for _, tf := range out {
		byPath[tf.Path] = tf
	}
	merged := make([]cachedTestFileMeta, 0, len(byPath))
	for _, tf := range byPath {
		merged = append(merged, tf)
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Path < merged[j].Path })
	return merged, true
}

func verifyCachedTestFilesWithContext(files []cachedTestFileMeta, matchCtx gobuild.Context, workers int, scanCache *preloadScanCache) ([]cachedTestFileMeta, bool) {
	if len(files) == 0 {
		return nil, true
	}
	resolved := make([]cachedTestFileMeta, len(files))
	ok := parallelCheck(len(files), workers, func(i int) bool {
		tf := files[i]
		got, err := scanCache.digestFile(tf.Path)
		if err != nil {
			return false
		}
		if got == tf.ContentHash {
			resolved[i] = tf
			return true
		}
		data, err := os.ReadFile(tf.Path)
		if err != nil {
			return false
		}
		match, err := matchFileBytes(matchCtx, tf.Path, data)
		if err != nil || match != tf.Matched {
			return false
		}
		if !match {
			tf.ContentHash = digestBytes(data)
			resolved[i] = tf
			return true
		}
		pkgName, sig, importsC, sigOK := computeTestFileHeaderSig(tf.Path, data)
		if !sigOK || (importsC && pkgName != "documentation") || sig != tf.HeaderSig {
			return false
		}
		tf.ContentHash = digestBytes(data)
		resolved[i] = tf
		return true
	})
	if !ok {
		return nil, false
	}
	return resolved, true
}
