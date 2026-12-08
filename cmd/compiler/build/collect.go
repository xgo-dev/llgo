/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package build

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/goescape"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/meta"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	gopackages "golang.org/x/tools/go/packages"
)

// collectFingerprint collects all inputs and generates fingerprint for a package.
func (c *context) collectFingerprint(pkg *aPackage) error {
	if pkg.Manifest != "" && pkg.Fingerprint != "" {
		return nil
	}
	if c.fingerprinting == nil {
		c.fingerprinting = make(map[string]bool)
	}
	if c.fingerprinting[pkg.ID] {
		// Alternate runtime replacements can close a cycle after the complete
		// SSA graph is registered. Such a cycle has no stable per-package key,
		// so rebuild its members instead of reporting a false cache hit.
		c.disablePackageCache(c.fingerprinting)
		return nil
	}
	c.fingerprinting[pkg.ID] = true
	defer delete(c.fingerprinting, pkg.ID)

	m := newManifestBuilder()

	// Env section
	if c.fingerprintPrefix == "" {
		c.collectEnvInputs(m)
		c.collectCommonInputs(m)
	}

	// Package section
	if err := c.collectPackageInputs(m, pkg); err != nil {
		return err
	}

	// Dependency section
	if err := c.collectDependencyInputs(m, pkg); err != nil {
		return err
	}

	if c.fingerprintPrefix != "" {
		tail, err := buildManifestYAML(manifestData{Package: &m.pkg, Deps: sortDeps(m.deps)})
		if err != nil {
			return err
		}
		pkg.Manifest = c.fingerprintPrefix + tail
	} else {
		pkg.Manifest = m.Build()
	}
	pkg.Fingerprint = digestBytes([]byte(pkg.Manifest))
	return nil
}

func (c *context) disablePackageCache(pkgs map[string]bool) {
	if c.cacheDisabled == nil {
		c.cacheDisabled = make(map[string]none, len(pkgs))
	}
	for id := range pkgs {
		c.cacheDisabled[id] = none{}
	}
}

func (c *context) packageCacheDisabled(id string) bool {
	_, disabled := c.cacheDisabled[id]
	return disabled
}

// collectEnvInputs collects environment-related inputs.
func (c *context) collectEnvInputs(m *manifestBuilder) {
	m.env.Goos = c.buildConf.Goos
	m.env.Goarch = c.buildConf.Goarch
	m.env.Go386 = c.buildConf.GO386
	m.env.Goamd64 = c.buildConf.GOAMD64
	m.env.Goarm = c.buildConf.GOARM
	m.env.Goarm64 = c.buildConf.GOARM64
	m.env.Goexperiment = c.buildConf.GOEXPERIMENT
	m.env.SourceGoVersion = c.buildConf.sourceGoVersion
	m.env.ToolTags = slices.Clone(c.buildConf.toolTags)
	m.env.LlvmTriple = c.crossCompile.LLVMTarget
	m.env.LlgoVersion = env.Version()
	m.env.LlgoCompilerHash = c.buildConf.CompilerHash
	m.env.GoVersion = c.sourceGoVersion()
	m.env.LlvmVersion = c.getLLVMVersion()

	// Environment variables that affect build
	envVars := []string{
		llgoTrace,
		llgoOptimize,
		llgoWasmRuntime,
		llgoWasiThreads,
		llgoWasmWorkers,
		llgoStdioNobuf,
		llgoFullRpath,
	}
	nativeVars := []string{"CCFLAGS", "CFLAGS"}
	if c.buildConf.Goos == "js" && c.buildConf.Goarch == "wasm" {
		// emcc consumes this for both LLVM IR codegen and linking. In
		// particular, native Wasm SjLj objects cannot reuse JS SjLj objects.
		nativeVars = append(nativeVars, "EMCC_CFLAGS")
	}
	for _, name := range nativeVars {
		if v := commandEnvLookup(c.commands, name); v != "" {
			m.env.Vars = m.env.Vars.Add(name, v)
		}
	}
	for _, envVar := range envVars {
		if v := os.Getenv(envVar); v != "" {
			m.env.Vars = m.env.Vars.Add(envVar, v)
		}
	}
	if effectivePCLNMode(c.buildConf) != PCLNNone {
		// Record the effective value so equivalent spellings (unset, 1,
		// true, on) share a cache entry.
		m.env.Vars = m.env.Vars.Add(llgoFuncInfoSites, strconv.FormatBool(IsFuncInfoSitesEnabled()))
	}
}

func (c *context) sourceGoVersion() string {
	if c.goVersion != "" {
		return c.goVersion
	}
	// Fallback for tests that construct a bare context. Production builds set
	// goVersion from the source GOROOT before packages are fingerprinted.
	return runtime.Version()
}

// collectCommonInputs collects common build configuration inputs.
func (c *context) collectCommonInputs(m *manifestBuilder) {
	// Both frontend body import and native lowering depend on the effective
	// optimization level, including library callers sharing a cache root.
	m.common.OptLevel = effectiveOptLevel(c.buildConf).Name()
	// This decision changes cached LLVM call-site attributes, including when
	// driven by environment or external-linker flags used only at final link.
	m.common.DispatchInlineBudget = c.dispatchInlineBudgetEnabled()
	m.common.EscapeAnalysisVersion = goescape.Version
	if c.buildConf.Tags != "" {
		m.common.BuildTags = strings.Split(c.buildConf.Tags, ",")
	}
	m.common.Target = c.buildConf.Target
	m.common.WasmRuntimeFree = c.wasmRuntimeFree
	m.common.TargetABI = c.crossCompile.TargetABI
	m.common.WasmProfile = string(c.crossCompile.WasmProfile)
	m.common.WasmProvider = string(c.crossCompile.WasmProvider)
	if c.prog != nil && c.prog.Target() != nil {
		m.common.WasmReflectBridges = c.prog.Target().WasmReflectBridges
		m.common.WasmFuncInfoEntries = c.prog.Target().WasmFuncInfoEntries
	}
	m.common.PlatformABI = string(c.crossCompile.Toolchain.ABI)
	m.common.ObjectFormat = string(c.crossCompile.Toolchain.ObjectFormat)
	m.common.DriverFlavor = string(c.crossCompile.Toolchain.Driver)
	m.common.LinkerFlavor = string(c.crossCompile.Toolchain.Linker)
	m.common.TargetTriple = c.crossCompile.Toolchain.TargetTriple
	m.common.CRTFlavor = string(c.crossCompile.Toolchain.CRT)
	m.common.CXXRuntime = string(c.crossCompile.Toolchain.CXXRuntime)
	m.common.SDKVersion = c.crossCompile.Toolchain.SDKVersion
	m.common.CRTVersion = c.crossCompile.Toolchain.CRTVersion
	m.common.ToolsetVersion = c.crossCompile.Toolchain.ToolsetVersion
	m.common.GoGlobalDCE = c.buildConf.goGlobalDCEEnabled()
	// Original DCE inserts interface-visibility predicates into package IR.
	// A non-DCE link cannot resolve those predicates from a cached archive.
	m.common.DeadcodeDrop = c.buildConf.deadcodeDropEnabled()
	m.common.EnableLTOPlugin = c.buildConf.LTOPlugin.Enabled()
	m.common.EmitDWARF = shouldEmitDebugInfo(c.buildConf, &c.crossCompile)
	m.common.EmitCodeView = shouldEmitCodeView(c.buildConf, &c.crossCompile)
	m.common.DarwinSymbolEntries = darwinSymbolEntries(c)
	m.common.PCLNMode = effectivePCLNMode(c.buildConf).String()
	m.common.DisableBoundsChecks = c.buildConf.DisableBoundsChecks
	m.common.SaturatingFloatToInt = c.buildConf.SaturatingFloatToInt
	m.common.LocalContext = c.prog != nil && c.prog.NeedsLocalContext()

	// Compiler configuration
	if c.crossCompile.CC != "" {
		m.common.CC = c.crossCompile.CC
	}
	if len(c.crossCompile.CCArgs) > 0 {
		m.common.CCArgs = slices.Clone(c.crossCompile.CCArgs)
	}
	m.common.CCIdentity = c.crossCompile.CCIdentity
	if c.crossCompile.CXX != "" {
		m.common.CXX = c.crossCompile.CXX
	}
	if len(c.crossCompile.CXXArgs) > 0 {
		m.common.CXXArgs = slices.Clone(c.crossCompile.CXXArgs)
	}
	m.common.CXXIdentity = c.crossCompile.CXXIdentity
	if len(c.crossCompile.CCFLAGS) > 0 {
		m.common.CCFlags = append([]string(nil), c.crossCompile.CCFLAGS...)
	}
	if len(c.crossCompile.CFLAGS) > 0 {
		m.common.CFlags = append([]string(nil), c.crossCompile.CFLAGS...)
	}
	if len(c.crossCompile.LDFLAGS) > 0 {
		m.common.LDFlags = append([]string(nil), c.crossCompile.LDFLAGS...)
	}
	if c.crossCompile.Linker != "" {
		m.common.Linker = c.crossCompile.Linker
	}
	if len(c.crossCompile.LinkerArgs) > 0 {
		m.common.LinkerArgs = slices.Clone(c.crossCompile.LinkerArgs)
	}
	m.common.LinkerIdentity = c.crossCompile.LinkerIdentity

	// Extra files from target configuration
	if len(c.crossCompile.ExtraFiles) > 0 {
		extraList, err := digestFiles(c.crossCompile.ExtraFiles)
		if err == nil && len(extraList) > 0 {
			m.common.ExtraFiles = extraList
		}
	}
}

// Appended source-patch files are selected after go list and therefore are not
// present in GoFiles. Their source bodies must participate in cache keys too.
func packageGoSourceInputs(p *packages.Package, sourcePatches []string) []string {
	if slices.Equal(p.GoFiles, p.CompiledGoFiles) && len(sourcePatches) == 0 {
		return p.GoFiles
	}
	seen := make(map[string]bool, len(p.GoFiles))
	var files []string
	for _, group := range [][]string{p.GoFiles, p.CompiledGoFiles, sourcePatches} {
		for _, file := range group {
			if !seen[file] {
				seen[file] = true
				files = append(files, file)
			}
		}
	}
	return files
}

// collectPackageInputs collects package-specific inputs.
func (c *context) collectPackageInputs(m *manifestBuilder, pkg *aPackage) error {
	p := pkg.Package

	// Reuse memoized static file digests computed once per package (e.g. during
	// parallel frontendCache.precomputeLocals) and only refresh dynamic fields.
	var cached *packageSection
	if c.frontend != nil {
		c.pkgInputsMu.RLock()
		cached = pkg.cachedPkgInputs
		c.pkgInputsMu.RUnlock()
	}
	if cached == nil {
		var sec packageSection
		sec.PkgPath = p.PkgPath
		sec.PkgID = p.ID
		sec.GoVersion = c.buildConf.GoVersion
		if sec.GoVersion == "" && p.Module != nil {
			sec.GoVersion = p.Module.GoVersion
		}
		if p.PkgPath == llvmgen.PkgRuntime {
			// Only the runtime embeds this setting; goroutine callers have a
			// configuration-independent ABI. Match SetPthreadStackSize in Build.
			sec.PthreadStackSize = max(0, c.buildConf.PthreadStackSize)
		}

		// Go source files
		goFilesList, err := c.sourceDigests.files(packageGoSourceInputs(p, c.patchFiles[p.PkgPath]), c.buildConf.Overlay)
		if err != nil {
			return fmt.Errorf("digest go files: %w", err)
		}
		sec.GoFiles = goFilesList

		embedFiles, err := c.sourceDigests.files(p.EmbedFiles, nil)
		if err != nil {
			return fmt.Errorf("digest embed files: %w", err)
		}
		sec.EmbedFiles = embedFiles

		// Alt package files (if any)
		if pkg.AltPkg != nil {
			altPath := pkg.AltPkg.Package.PkgPath
			altList, err := c.sourceDigests.files(packageGoSourceInputs(pkg.AltPkg.Package, c.patchFiles[altPath]), c.buildConf.Overlay)
			if err != nil {
				return fmt.Errorf("digest alt go files: %w", err)
			}
			sec.AltGoFiles = altList
			altEmbedFiles, err := c.sourceDigests.files(pkg.AltPkg.Package.EmbedFiles, nil)
			if err != nil {
				return fmt.Errorf("digest alt embed files: %w", err)
			}
			sec.AltEmbedFiles = altEmbedFiles
		}

		// Other files (C, assembly, etc.)
		otherFiles := append([]string{}, p.OtherFiles...)
		sfiles, err := pkgSFiles(c, p)
		if err != nil {
			return fmt.Errorf("list sfiles: %w", err)
		}
		otherFiles = append(otherFiles, sfiles...)
		if len(otherFiles) > 0 {
			otherList, err := c.sourceDigests.files(otherFiles, c.buildConf.Overlay)
			if err != nil {
				return fmt.Errorf("digest other files: %w", err)
			}
			sec.OtherFiles = otherList
		}

		// ModeGen returns the in-memory Go LLVM module before C/C++/assembly
		// LLGoFiles are compiled or archived, so it must not require the target
		// native compiler merely to fingerprint unused link inputs.
		if c.mode != ModeGen {
			var llgoInputs []llgoFileInput
			sources := []*packages.Package{p}
			if pkg.AltPkg != nil {
				sources = append(sources, pkg.AltPkg.Package)
			}
			for _, source := range sources {
				plan, err := pkg.planCgo(c, source)
				if err != nil {
					return fmt.Errorf("prepare cgo inputs: %w", err)
				}
				sec.CgoLDFlags = append(sec.CgoLDFlags, plan.ldflags...)
				llgoInputs = append(llgoInputs, plan.declared...)
				llgoInputs = append(llgoInputs, plan.files...)
				for _, pre := range plan.preambles {
					input, cleanup, err := c.cgoSourceInput(cgoHeader+"\n\n"+pre.src, plan.cflags)
					if err != nil {
						return err
					}
					defer cleanup()
					llgoInputs = append(llgoInputs, input)
				}
			}
			llgoFiles, err := digestLLGoFileInputs(c, llgoInputs, c.buildConf.Overlay)
			if err != nil {
				return fmt.Errorf("digest LLGoFiles: %w", err)
			}
			sec.LLGoFiles = llgoFiles
		}

		// Rewrite vars
		if len(pkg.rewriteVars) > 0 {
			rewrites := make(map[string]string, len(pkg.rewriteVars))
			for k, v := range pkg.rewriteVars {
				rewrites[k] = v
			}
			sec.RewriteVars = sec.RewriteVars.AddMap(rewrites)
		}

		cached = &sec
		if c.frontend != nil {
			c.pkgInputsMu.Lock()
			if pkg.cachedPkgInputs == nil {
				pkg.cachedPkgInputs = cached
			} else {
				cached = pkg.cachedPkgInputs
			}
			c.pkgInputsMu.Unlock()
		}
	}

	m.pkg = *cached
	if c.frontend != nil {
		m.pkg.FrontendInputs = c.frontend.keys[p.ID]
	}
	m.pkg.BinaryCodecAccessor = c.binaryCodecLibrary == p.Types
	m.pkg.SpecializeBinary = c.binaryCodecPackages[p.Types]
	m.pkg.SpecializeJSON = c.jsonCodecPackages[p.Types]
	for _, groups := range pkg.guardedInitializers {
		for _, group := range groups {
			m.pkg.InitializerGuards = append(m.pkg.InitializerGuards, cl.InitializerGuardName(group.Global))
		}
	}
	slices.Sort(m.pkg.InitializerGuards)
	if m.pkg.SpecializeBinary || m.pkg.SpecializeJSON {
		m.pkg.CodecInitDrops = slices.Sorted(maps.Keys(c.codecInitDrops))
	}
	if plan := c.stdout; plan != nil && plan.selected != nil && plan.entry.Pkg == p.Types {
		m.pkg.StdoutWriter = plan.selected.Name()
	}
	m.pkg.GeneratedValueFormat = c.valueFormatFunctions[p.Types] != nil
	m.pkg.SpecializeValueFormat = c.valueFormatPackages[p.Types] || pkg.AltPkg != nil && c.valueFormatPackages[pkg.AltPkg.Types]
	m.pkg.EmscriptenRuntimeFree = isEmscriptenRuntimeFreeEntry(c, p)
	m.pkg.DeadInits = slices.Clone(c.frontendOptions.UnusedGlobalInits.CacheKeys(pkg.SSA))
	if pkg.AltPkg != nil && c.progSSA != nil {
		m.pkg.DeadInits = append(m.pkg.DeadInits, c.frontendOptions.UnusedGlobalInits.CacheKeys(c.progSSA.Package(pkg.AltPkg.Types))...)
		slices.Sort(m.pkg.DeadInits)
	}

	// Add metadata fields if available (for cache saving)
	// (LINK_ARGS/NEED_RT/NEED_PY_INIT are appended later in saveToCache)

	return nil
}

// collectDependencyInputs adds dependency fingerprints/versions into manifest.
func (c *context) collectDependencyInputs(m *manifestBuilder, pkg *aPackage) error {
	for _, dep := range effectiveDependencies(pkg) {
		depEntry, err := c.dependencyFingerprint(dep)
		if err != nil {
			return err
		}
		m.deps = append(m.deps, depEntry)
	}

	return nil
}

func (c *context) dependencyFingerprint(dep *packages.Package) (depEntry, error) {
	entry := depEntry{ID: dep.ID}
	if c.frontend != nil {
		loaded := c.pkgByID[dep.ID]
		if loaded == nil {
			loaded = &aPackage{Package: dep}
		}
		// Source closure + this dependency's context-specific initializer plan is
		// complete without recursively hashing archive keys through replacement
		// cycles. The common target/feature policy is in every parent manifest.
		plans := append([]string{}, c.frontendOptions.UnusedGlobalInits.CacheKeys(loaded.SSA)...)
		if loaded.AltPkg != nil {
			plans = append(plans, c.frontendOptions.UnusedGlobalInits.CacheKeys(c.progSSA.Package(loaded.AltPkg.Types))...)
		}
		if v := moduleVersion(dep.Module); v != "" && loaded.AltPkg == nil && len(plans) == 0 && !packageHasOverlay(dep, c.buildConf) && !c.frontend.hasLocalDep[dep.ID] {
			entry.Version = v
			return entry, nil
		}
		_, err := c.frontend.inputKey(loaded)
		if err != nil {
			return entry, err
		}
		slices.Sort(plans)
		entry.Fingerprint = frontendDigest([]byte(c.frontend.consumerKey(loaded.ID) + fmt.Sprint(plans)))
		return entry, nil
	}
	if v := moduleVersion(dep.Module); v != "" {
		entry.Version = v
		return entry, nil
	}

	if c.pkgByID != nil {
		if aDep, ok := c.pkgByID[dep.ID]; ok {
			if aDep.Fingerprint == "" {
				if err := c.collectFingerprint(aDep); err != nil {
					return entry, fmt.Errorf("collect fingerprint for %s: %w", dep.ID, err)
				}
			}
			entry.Fingerprint = aDep.Fingerprint
			return entry, nil
		}
	}

	temp := &aPackage{Package: dep}
	if err := c.collectFingerprint(temp); err != nil {
		return entry, fmt.Errorf("collect fingerprint for %s: %w", dep.ID, err)
	}
	entry.Fingerprint = temp.Fingerprint
	return entry, nil
}

func packageHasOverlay(pkg *packages.Package, conf *Config) bool {
	if pkg == nil || conf == nil || len(conf.Overlay) == 0 {
		return false
	}
	for _, f := range pkg.GoFiles {
		if _, ok := conf.Overlay[f]; ok {
			return true
		}
	}
	for _, f := range pkg.OtherFiles {
		if _, ok := conf.Overlay[f]; ok {
			return true
		}
	}
	for _, f := range pkg.EmbedFiles {
		if _, ok := conf.Overlay[f]; ok {
			return true
		}
	}
	return false
}

func moduleVersion(mod *gopackages.Module) string {
	if mod == nil {
		return ""
	}
	if mod.Replace != nil {
		// replace to local path (Version empty) should not use version for fingerprint
		if mod.Replace.Version != "" {
			return mod.Replace.Version
		}
		return ""
	}
	return mod.Version
}

// getLLVMVersion returns the cached LLVM version or detects it.
func (c *context) getLLVMVersion() string {
	if c.llvmVersion != "" {
		return c.llvmVersion
	}
	c.llvmVersion = detectLLVMVersion(c)
	return c.llvmVersion
}

// detectLLVMVersion detects LLVM version from clang --version, caching the
// single-line banner on disk keyed by the resolved compiler binary stat.
func detectLLVMVersion(ctx *context) string {
	// Get compiler path from cross compile config
	cc := ctx.crossCompile.CC
	if cc == "" {
		cc = "clang"
	}
	var cachePath string
	if cacheEnabled() {
		if ccBin, ok := lookPathInCommandEnv(ctx.commands, cc); ok {
			if fi, err := os.Stat(ccBin); err == nil {
				key := digestBytes([]byte(fmt.Sprintf("ccver1\x00%s\x00%d\x00%d", ccBin, fi.Size(), fi.ModTime().UnixNano())))
				cachePath = filepath.Join(ctx.ensureCacheManager().root, "meta", "ccver-"+key+".txt")
				if raw, err := os.ReadFile(cachePath); err == nil && len(raw) > 0 {
					return strings.TrimSpace(string(raw))
				}
			}
		}
	}
	versionCmd := exec.Command(cc, "--version")
	ctx.commands.configure(versionCmd)
	output, err := versionCmd.Output()
	if err != nil {
		return ""
	}
	line := string(output)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	line = strings.TrimSpace(line)
	if cachePath != "" && line != "" {
		_ = writeFileAtomicBytes(cachePath, []byte(line))
	}
	return line
}

// targetTriple returns the target triple for cache directory.
func (c *context) targetTriple() string {
	return targetTriple(
		c.buildConf.Goos,
		c.buildConf.Goarch,
		c.crossCompile.LLVMTarget,
		c.crossCompile.TargetABI,
	)
}

// targetTriple returns the target triple string for cache directory
func targetTriple(goos, goarch, llvmTarget, targetABI string) string {
	triple := llvmTarget
	if triple == "" {
		triple = fmt.Sprintf("%s-%s", goarch, goos)
	}
	if targetABI != "" {
		triple = triple + "-" + targetABI
	}
	return triple
}

// ensureCacheManager creates cacheManager if not exists.
func (c *context) ensureCacheManager() *cacheManager {
	if c.cacheManager == nil {
		c.cacheManager = newCacheManager()
	}
	return c.cacheManager
}

// tryLoadFromCache attempts to load a package from cache.
// Returns true if cache hit, false otherwise.
func (c *context) tryLoadFromCache(pkg *aPackage) bool {
	return c.tryLoadFromCacheEx(pkg, true)
}

func (c *context) tryLoadFromCacheEx(pkg *aPackage, loadLinkSnap bool) bool {
	if pkg.CacheHit {
		if loadLinkSnap && pkg.linkSnapshot == nil {
			c.loadLinkSnapshotSidecar(pkg)
		}
		return true
	}
	if !cacheEnabled() {
		return false
	}
	if c.packageCacheDisabled(pkg.ID) {
		return false
	}

	// Main packages are intentionally not written to the build cache because
	// each executable's entry module is linked against the current main archive.
	// Do not load stale main archives that may exist from older cache layouts.
	if pkg.Name == "main" {
		return false
	}

	// Skip cache when force rebuild is enabled
	if c.buildConf.ForceRebuild {
		return false
	}

	if pkg.Fingerprint == "" {
		return false
	}

	cm := c.ensureCacheManager()
	paths := cm.PackagePaths(c.targetTriple(), pkg.PkgPath, pkg.Fingerprint)

	// Check if archive file exists
	if _, err := os.Stat(paths.Archive); err != nil {
		return false
	}

	// Read metadata from manifest
	content, err := readManifest(paths.Manifest)
	if err != nil {
		return false
	}
	var pkgMeta *meta.PackageMeta
	if c.buildConf.packageMetaEnabled() {
		pkgMeta, err = readMeta(paths.Meta)
		if err != nil {
			return false
		}
	}

	// Parse metadata from manifest [Package] section (INI format)
	var archiveMeta *cacheArchiveMetadata
	if pkg.Manifest != "" && content == pkg.Manifest {
		archiveMeta = &cacheArchiveMetadata{}
	} else {
		archiveMeta, err = parseManifestMetadata(content)
	}
	if err != nil {
		return false
	}

	// Use the .a archive directly for linking (no extraction needed)
	pkg.ArchiveFile = paths.Archive
	pkg.LinkArgs = archiveMeta.LinkArgs
	pkg.NeedRt = archiveMeta.NeedRt
	pkg.NeedPyInit = archiveMeta.NeedPyInit
	pkg.Meta = pkgMeta
	if loadLinkSnap && pkg.linkSnapshot == nil {
		c.loadLinkSnapshotSidecar(pkg)
	}
	pkg.exportMetaMu.Lock()
	pkg.CacheHit = true
	pkg.exportMetaMu.Unlock()

	return true
}

func (c *context) loadLinkSnapshotSidecar(pkg *aPackage) error {
	if pkg == nil || pkg.linkSnapshot != nil || pkg.Fingerprint == "" {
		return nil
	}
	paths := c.ensureCacheManager().PackagePaths(c.targetTriple(), pkg.PkgPath, pkg.Fingerprint)
	snap, err := c.readLinkSnapshotSidecar(paths.LinkSnap)
	if err == nil {
		pkg.linkSnapshot = snap
	}
	return err
}

// parseManifestMetadata extracts metadata from manifest content.
// It supports the new YAML format and falls back to the legacy INI layout for
// backward compatibility with existing cache entries.
func parseManifestMetadata(content string) (*cacheArchiveMetadata, error) {
	// New manifests keep link metadata in a YAML flow mapping on the first
	// line. The potentially large source and dependency inventories are only
	// needed when inspecting the cache, not when linking a validated archive.
	if line, _, ok := strings.Cut(content, "\n"); ok && len(content) <= maxManifestSize && strings.HasPrefix(line, "metadata: {") {
		var meta manifestMetadata
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "metadata: ")), &meta); err == nil {
			return &meta, nil
		}
	}
	meta := &cacheArchiveMetadata{}
	if data, err := decodeManifest(content); err == nil {
		if data.Metadata != nil {
			meta.LinkArgs = append([]string(nil), data.Metadata.LinkArgs...)
			meta.NeedRt = data.Metadata.NeedRt
			meta.NeedPyInit = data.Metadata.NeedPyInit
		}
		return meta, nil
	}

	return parseManifestMetadataLegacy(content, meta)
}

func parseManifestMetadataLegacy(content string, meta *cacheArchiveMetadata) (*cacheArchiveMetadata, error) {
	// Find Package section
	idx := strings.Index(content, "[Package]\n")
	if idx == -1 {
		return meta, nil
	}

	// Extract Package section content (until next section or end)
	pkgSection := content[idx+len("[Package]\n"):]
	if nextIdx := strings.Index(pkgSection, "\n["); nextIdx != -1 {
		pkgSection = pkgSection[:nextIdx]
	}

	// Parse key-value pairs in Package section
	lines := strings.Split(pkgSection, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " = ", 2)
		if len(parts) != 2 {
			continue
		}
		key, value := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])

		switch key {
		case "LINK_ARGS":
			if value != "" {
				meta.LinkArgs = strings.Fields(value)
			}
		case "NEED_RT":
			meta.NeedRt = value == "true"
		case "NEED_PY_INIT":
			meta.NeedPyInit = value == "true"
		}
	}

	return meta, nil
}

// cacheArchiveMetadata holds metadata about a cached archive.
type cacheArchiveMetadata = manifestMetadata

// saveToCache saves a built package to cache.
func (c *context) saveToCache(pkg *aPackage) error {
	if !cacheEnabled() {
		return nil
	}
	if c.packageCacheDisabled(pkg.ID) {
		return nil
	}

	if pkg.Fingerprint == "" || pkg.Manifest == "" {
		return nil
	}

	// Don't cache main packages
	if pkg.Name == "main" {
		return nil
	}

	cm := c.ensureCacheManager()
	paths := cm.PackagePaths(c.targetTriple(), pkg.PkgPath, pkg.Fingerprint)

	// Ensure directory exists
	if err := cm.EnsureDir(paths); err != nil {
		return err
	}

	// If ArchiveFile is already set (from normalizeToArchive), copy it to cache
	if pkg.ArchiveFile != "" {
		if err := copyFileImmutable(pkg.ArchiveFile, paths.Archive); err != nil {
			return err
		}
	} else if len(pkg.ObjFiles) > 0 {
		// Otherwise, create archive from object files
		if err := c.createArchiveFile(paths.Archive, pkg.ObjFiles); err != nil {
			return err
		}
	} else {
		return nil
	}

	if c.buildConf.packageMetaEnabled() {
		if err := writeMeta(paths.Meta, pkg.Meta); err != nil {
			return err
		}
	}

	// The first-line mapping is also valid YAML for existing manifest readers.
	meta := &manifestMetadata{LinkArgs: pkg.LinkArgs, NeedRt: pkg.NeedRt, NeedPyInit: pkg.NeedPyInit}
	metaLine, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	manifestWithMeta := pkg.Manifest
	if strings.Contains(string(metaLine), `\ufffd`) {
		// Use YAML binary scalars for non-UTF-8 linker arguments.
		header, err := buildManifestYAML(manifestData{Metadata: meta})
		if err != nil {
			return err
		}
		manifestWithMeta = header + manifestWithMeta
	} else if string(metaLine) != "{}" {
		manifestWithMeta = "metadata: " + string(metaLine) + "\n" + manifestWithMeta
	}

	// Persist binary LinkSnapshot sidecar so warm cache hits skip cl.NewPackageEx
	// and LLVM context allocation completely.
	if pkg.linkSnapshot == nil && pkg.LPkg != nil {
		c.snapshotBackendPackage(pkg)
	}
	if pkg.linkSnapshot != nil {
		_ = c.writeLinkSnapshotSidecar(paths.LinkSnap, pkg)
	}
	// Persist compact binary exportdata.PackageMeta sidecar for pure-Go
	// incremental analysis (callgraph, escape, deadcode, inline).
	if pkg.SSA != nil {
		_ = c.writeExportMetaSidecar(paths.Export, pkg)
	}
	// Persist binary llgo/types exportdata v4 sidecar for AST-free incremental hits.
	if pkg.Types != nil {
		_ = c.writePackageTypesSidecar(paths.Types, pkg)
	}

	// Readers treat the archive and manifest together as a hit. Publish the
	// manifest after its sidecars so concurrent readers can import metadata.
	if err := writeManifestImmutable(paths.Manifest, manifestWithMeta); err != nil {
		return err
	}

	// Link a cache miss from the same stable archive path used by a cache hit.
	// Darwin records this path in its N_OSO debug map.
	pkg.ArchiveFile = paths.Archive
	return nil
}

// copyFileAtomic copies src to dst using a temp file for atomicity.
func copyFileAtomic(src, dst string) error {
	return copyFileWithPublish(src, dst, replaceFile)
}

// copyFileImmutable publishes a content-addressed cache artifact without
// removing an already-published destination file on Windows sharing conflicts.
func copyFileImmutable(src, dst string) error {
	return copyFileWithPublish(src, dst, publishImmutableFile)
}

// Publish cache archives with a single rename. If another compiler holds the
// destination open, leave it in place and let this build use its staged archive.
func copyCacheArchive(src, dst string) error {
	return copyFileWithPublish(src, dst, os.Rename)
}

func copyFileWithPublish(src, dst string, publish func(string, string) error) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	same, err := sameFilePath(src, dst)
	if err != nil {
		return err
	}
	if same {
		return nil
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".tmp-*")
	if err != nil {
		in.Close()
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		in.Close()
		return err
	}
	if err := in.Close(); err != nil {
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := publish(tmpName, dst); err != nil {
		return err
	}

	cleanup = false
	return nil
}

func sameFilePath(a, b string) (bool, error) {
	absA, err := filepath.Abs(a)
	if err != nil {
		return false, err
	}
	absB, err := filepath.Abs(b)
	if err != nil {
		return false, err
	}
	if absA == absB {
		return true, nil
	}
	fa, err := os.Stat(absA)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	fb, err := os.Stat(absB)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return os.SameFile(fa, fb), nil
}

func publishImmutableFile(src, dst string) error {
	err := replaceFile(src, dst)
	if err == nil {
		return nil
	}
	// A reader can prevent replacement on Windows. Reuse the published bytes
	// only when they match the staged artifact, including for forced rebuilds.
	if !sameArtifactContents(src, dst) {
		return err
	}
	return os.Remove(src)
}

func sameArtifactContents(src, dst string) bool {
	staged, err := os.Lstat(src)
	if err != nil || !staged.Mode().IsRegular() {
		return false
	}
	published, err := os.Lstat(dst)
	if err != nil || !published.Mode().IsRegular() || staged.Size() != published.Size() {
		return false
	}
	want, err := digestFile(src)
	if err != nil {
		return false
	}
	got, err := digestFile(dst)
	return err == nil && got == want
}
