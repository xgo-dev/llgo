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
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/internal/cachelock"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"golang.org/x/mod/modfile"
)

const preloadExecutableReceiptVersion = 3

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
	Version       int                 `json:"version"`
	InvocationKey string              `json:"invocation_key"`
	Action        string              `json:"action"`
	OutputPath    string              `json:"output_path"`
	OutputHash    string              `json:"output_hash"`
	OutputMode    os.FileMode         `json:"output_mode"`
	DriverJob     string              `json:"driver_job"`
	Args          []string            `json:"args"`
	LinkFiles     map[string]string   `json:"link_files"`
	LinkMissing   []string            `json:"link_missing,omitempty"`
	ExternLinks   []preloadExternLink `json:"extern_links,omitempty"`
	WatchedFiles  map[string]string   `json:"watched_files"`
	WatchedDirs   []depfileDirStat    `json:"watched_dirs,omitempty"`
	WatchedMiss   []string            `json:"watched_missing,omitempty"`
}

type preloadExecutableState struct {
	path          string
	invocationKey string
	outputPath    string
	externLinks   []preloadExternLink
	watchedFiles  map[string]string
	watchedDirs   []depfileDirStat
	watchedMiss   []string
	overlay       map[string][]byte
	sourceDigests *sourceDigests
	deps          *preloadDepTracker
	uncacheable   *atomic.Bool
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

func executableOutputReceiptPath(cacheRoot, outputPath string) string {
	return filepath.Join(cacheRoot, "executables", digestBytes([]byte(outputPath))+".json")
}

func executableOutputLockPath(cacheRoot, outputPath string) string {
	return executableOutputReceiptPath(cacheRoot, outputPath) + ".lock"
}

func preloadExecutableReceiptPath(cacheRoot, invKey string) string {
	return filepath.Join(cacheRoot, "executables", "preload-"+invKey+".json")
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
	if !isEnvOn(llgoEscapeCache, true) || conf.frontendSourceOnly {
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
	// Hash any user-supplied -overlay JSON and its referenced replacement targets.
	if hasUserOverlayFlag(filteredFlags) {
		userOverlay, err := cgoGoOverlay(&packages.Config{Dir: cfg.Dir, BuildFlags: filteredFlags})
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

	// Hash effective go.mod (+ sibling go.sum and vendor/modules.txt),
	// go.work (+ sibling go.work.sum and vendor/modules.txt), GOENV, and go binary stat.
	modFile := effectiveModFileFlag(c.commands.dir, filteredFlags)
	recordEffectiveGoMod(h, c.commands.dir, modFile, conf.Overlay)
	effectiveGoMod := modFile
	if effectiveGoMod == "" {
		effectiveGoMod = findUpwardFilePath(c.commands.dir, "go.mod")
	}
	recordSiblingFileHash(h, "modsum", effectiveGoMod, "go.sum", conf.Overlay)
	recordSiblingDirExists(h, "modvendor", effectiveGoMod, "vendor")
	recordSiblingFileHash(h, "vendormodules", effectiveGoMod, filepath.Join("vendor", "modules.txt"), conf.Overlay)
	recordEffectiveGoWork(h, c.commands.dir, c.commands, cfg.BuildFlags, conf.Overlay)
	if work := effectiveGoWork(c.commands.dir, c.commands, cfg.BuildFlags); work != "" && work != "off" {
		if !filepath.IsAbs(work) {
			work = filepath.Join(c.commands.dir, work)
		}
		workClean := filepath.Clean(work)
		recordSiblingFileHash(h, "worksum", workClean, "go.work.sum", conf.Overlay)
		recordSiblingDirExists(h, "workvendor", workClean, "vendor")
		recordSiblingFileHash(h, "workvendormodules", workClean, filepath.Join("vendor", "modules.txt"), conf.Overlay)
		if !recordGoWorkMemberModules(h, workClean, conf.Overlay) {
			return ""
		}
	}
	recordEffectiveGoEnv(h, c.commands, conf.Overlay)
	if goBin, ok := lookPathInCommandEnv(c.commands, "go"); ok {
		if fi, err := os.Stat(goBin); err == nil {
			fmt.Fprintf(h, "gobin=%s:%d:%d\x00", goBin, fi.Size(), fi.ModTime().UnixNano())
		}
	}

	return hex.EncodeToString(h.Sum(nil))
}

func effectiveModFileFlag(dir string, flags []string) string {
	var modFile string
	for i := 0; i < len(flags); i++ {
		if flags[i] == "-modfile" && i+1 < len(flags) {
			modFile = flags[i+1]
			i++
		} else if strings.HasPrefix(flags[i], "-modfile=") {
			modFile = strings.TrimPrefix(flags[i], "-modfile=")
		}
	}
	if modFile == "" {
		return ""
	}
	if !filepath.IsAbs(modFile) && dir != "" {
		modFile = filepath.Join(dir, modFile)
	}
	return filepath.Clean(modFile)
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
func recordGoWorkMemberModules(h io.Writer, workPath string, overlay map[string][]byte) bool {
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
			return false
		}
	}
	wf, err := modfile.ParseWork(workPath, data, nil)
	if err != nil {
		return false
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
	for _, dir := range members {
		goMod := filepath.Join(dir, "go.mod")
		fmt.Fprintf(h, "workmember=%s\x00", dir)
		recordEffectiveGoMod(h, dir, goMod, overlay)
		recordSiblingFileHash(h, "workmodsum", goMod, "go.sum", overlay)
		recordSiblingDirExists(h, "workmodvendor", goMod, "vendor")
		recordSiblingFileHash(h, "workmodvendormodules", goMod, filepath.Join("vendor", "modules.txt"), overlay)
	}
	return true
}

func isGoBuildCandidateFile(name string) bool {
	if name == "" || name[0] == '.' || name[0] == '_' {
		return false
	}
	if strings.HasSuffix(name, "_test.go") {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".go", ".s", ".c", ".cc", ".cpp", ".cxx", ".h", ".hh", ".hpp", ".m", ".mm", ".sx", ".syso":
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

func hasUserOverlayFlag(flags []string) bool {
	for i := 0; i < len(flags); i++ {
		if flags[i] == "-overlay" && i+1 < len(flags) {
			return true
		}
		if strings.HasPrefix(flags[i], "-overlay=") {
			return true
		}
	}
	return false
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

func recordSiblingFileHash(h io.Writer, tag, anchorFile, siblingName string, overlay map[string][]byte) {
	if anchorFile == "" {
		fmt.Fprintf(h, "%s=none\x00", tag)
		return
	}
	cand := filepath.Join(filepath.Dir(anchorFile), siblingName)
	if overlay != nil {
		if data, ok := overlay[cand]; ok {
			fmt.Fprintf(h, "%s=%s:%s\x00", tag, cand, digestBytes(data))
			return
		}
	}
	if sum, err := digestFile(cand); err == nil {
		fmt.Fprintf(h, "%s=%s:%s\x00", tag, cand, sum)
		return
	}
	fmt.Fprintf(h, "%s=missing:%s\x00", tag, cand)
}

func tryPreLoadExecutableHit(c *context, invKey string) (output string, ok bool) {
	if invKey == "" {
		return "", false
	}
	cacheRoot := c.ensureCacheManager().root
	receiptPath := preloadExecutableReceiptPath(cacheRoot, invKey)

	// Quick unlocked peek to learn OutputPath so we can acquire the exact
	// per-output-path lock shared with executableAction.publish().
	peekRaw, err := os.ReadFile(receiptPath)
	if err != nil {
		return "", false
	}
	var peek preloadExecutableReceipt
	if json.Unmarshal(peekRaw, &peek) != nil || peek.Version != preloadExecutableReceiptVersion ||
		peek.InvocationKey != invKey || peek.OutputPath == "" {
		return "", false
	}

	lockPath := executableOutputLockPath(cacheRoot, peek.OutputPath)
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
	if json.Unmarshal(raw, &r) != nil || r.Version != preloadExecutableReceiptVersion ||
		r.InvocationKey != invKey || r.OutputPath != peek.OutputPath ||
		r.Action == "" || r.OutputHash == "" || len(r.LinkFiles) == 0 || len(r.WatchedFiles) == 0 {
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

	// Verify output binary and absence of stale sidecars.
	if !executableMatches(r.OutputPath, r.OutputHash, r.OutputMode) {
		return "", false
	}
	if (&executableAction{output: r.OutputPath}).hasSidecars() {
		return "", false
	}

	// Verify watched directories, missing paths, and all watched files (incl. IgnoredFiles).
	workers := max(1, c.buildConf.parallelism())
	excludeDir, excludeName := preloadOutputExclusion(r.OutputPath, r.WatchedFiles)
	if !verifyWatchedDirs(r.WatchedDirs, excludeDir, excludeName, workers) {
		return "", false
	}
	if !verifyMissingPaths(r.WatchedMiss) {
		return "", false
	}
	if !verifyWatchedFileHashes(r.WatchedFiles, workers) {
		return "", false
	}

	// Re-evaluate pkg-config / extern link directives.
	for _, ext := range r.ExternLinks {
		args, _, _ := externalLinkArgs(c.commands, ext.Spec)
		if len(args) == 0 || !slices.Equal(args, ext.Args) {
			return "", false
		}
	}

	// Verify linker driver job, missing link candidates, and all linked inputs.
	cmd := c.linker()
	job, _, ok := executableDriverJob(c, cmd, r.Args)
	if !ok || job != r.DriverJob {
		return "", false
	}
	if !verifyMissingPaths(r.LinkMissing) {
		return "", false
	}
	if !verifyWatchedFileHashes(r.LinkFiles, workers) {
		return "", false
	}

	if preloadExecutableHitHook != nil {
		preloadExecutableHitHook(r.OutputPath)
	}
	return r.OutputPath, true
}

func verifyMissingPaths(paths []string) bool {
	for _, p := range paths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			return false
		}
	}
	return true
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

func hashDirEntriesExcluding(entries []os.DirEntry, excludeName string) string {
	if excludeName == "" {
		return hashDirEntries(entries)
	}
	h := sha256.New()
	for _, e := range entries {
		if e.Name() == excludeName {
			continue
		}
		h.Write([]byte(e.Name()))
		if e.IsDir() {
			h.Write([]byte{0, 'd', '\n'})
		} else {
			h.Write([]byte{0, 'f', '\n'})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func statWatchedDirsExcludingWithPreRead(dirs []string, preRead map[string][]os.DirEntry, excludeDir, excludeName string) ([]depfileDirStat, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(dirs))
	stats := make([]depfileDirStat, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		d = filepath.Clean(d)
		if seen[d] {
			continue
		}
		seen[d] = true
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
				stats = append(stats, depfileDirStat{Path: d, Exists: false})
				continue
			}
			return nil, err
		}
		skip := ""
		if d == excludeDir {
			skip = excludeName
		}
		stats = append(stats, depfileDirStat{
			Path:   d,
			Exists: true,
			Hash:   hashDirEntriesExcluding(entries, skip),
		})
	}
	sort.Slice(stats, func(i, j int) bool { return stats[i].Path < stats[j].Path })
	return stats, nil
}

func verifyWatchedDirs(dirs []depfileDirStat, excludeDir, excludeName string, workers int) bool {
	if len(dirs) == 0 {
		return true
	}
	checkOne := func(d depfileDirStat) bool {
		entries, err := os.ReadDir(d.Path)
		if err != nil {
			return os.IsNotExist(err) && !d.Exists
		}
		skip := ""
		if d.Path == excludeDir {
			skip = excludeName
		}
		return d.Exists && hashDirEntriesExcluding(entries, skip) == d.Hash
	}
	if workers <= 1 || len(dirs) < 8 {
		for _, d := range dirs {
			if !checkOne(d) {
				return false
			}
		}
		return true
	}
	var failed atomic.Bool
	jobs := make(chan depfileDirStat, len(dirs))
	for _, d := range dirs {
		jobs <- d
	}
	close(jobs)
	n := min(workers, len(dirs))
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			for d := range jobs {
				if failed.Load() {
					return
				}
				if !checkOne(d) {
					failed.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	return !failed.Load()
}

func verifyWatchedFileHashes(files map[string]string, workers int) bool {
	if len(files) == 0 {
		return true
	}
	type item struct {
		path string
		want string
	}
	list := make([]item, 0, len(files))
	for p, want := range files {
		list = append(list, item{path: p, want: want})
	}
	if workers <= 1 || len(list) < 8 {
		for _, it := range list {
			if got, err := digestFile(it.path); err != nil || got != it.want {
				return false
			}
		}
		return true
	}
	var failed atomic.Bool
	jobs := make(chan item, len(list))
	for _, it := range list {
		jobs <- it
	}
	close(jobs)
	n := min(workers, len(list))
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			for it := range jobs {
				if failed.Load() {
					return
				}
				if got, err := digestFile(it.path); err != nil || got != it.want {
					failed.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	return !failed.Load()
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
		if imp.Path != nil && imp.Path.Value == `"C"` {
			return true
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
	var userOverlay map[string]string
	if c.conf != nil {
		internalFlag := ""
		if c.buildConf != nil && c.buildConf.sourceOverlayFile != "" {
			internalFlag = "-overlay=" + c.buildConf.sourceOverlayFile
		}
		var filtered []string
		for _, f := range c.conf.BuildFlags {
			if internalFlag != "" && f == internalFlag {
				continue
			}
			filtered = append(filtered, f)
		}
		if hasUserOverlayFlag(filtered) {
			var err error
			userOverlay, err = cgoGoOverlay(&packages.Config{Dir: c.conf.Dir, BuildFlags: filtered})
			if err != nil {
				return nil
			}
		}
	}

	overlay := c.buildConf.Overlay
	watchedFiles := make(map[string]string)
	dirSet := make(map[string]bool)
	pkgDirEntries := make(map[string][]os.DirEntry)
	missingSet := make(map[string]bool)

	addFile := func(path string) bool {
		if path == "" {
			return true
		}
		path = filepath.Clean(path)
		if overlay != nil {
			if _, overlaid := overlay[path]; overlaid {
				return true
			}
		}
		if _, exists := watchedFiles[path]; exists {
			return true
		}
		sum, err := c.sourceDigests.hash(path, nil)
		if err != nil {
			return false
		}
		watchedFiles[path] = sum
		return true
	}

	// addAndCheckSelection reads the exact file bytes, checks consistency with
	// any digest already observed during compilation, and proves that go/build's
	// current file-selection decision still matches go list's classification.
	// This closes the TOCTOU window between go list returning and receipt capture.
	addAndCheckSelection := func(path string, expectedSelected, hasCgo bool) bool {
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
		if diskPath == path {
			if prevSum, err := c.sourceDigests.hash(path, nil); err != nil || prevSum != sum {
				return false
			}
			watchedFiles[path] = sum
		}
		if expectedSelected {
			match, err := matchFileBytes(matchCtx, path, data)
			if err != nil || !match {
				return false
			}
			return true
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
		// MatchFile does not apply go/build.Import's package-documentation or
		// CGO_ENABLED=0 import "C" exclusions; allow only those exact cases.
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

	visitPkg := func(p *packages.Package) bool {
		if p == nil {
			return true
		}
		if p.Dir != "" {
			cleanDir := filepath.Clean(p.Dir)
			dirSet[cleanDir] = true
			entries, err := os.ReadDir(cleanDir)
			if err != nil {
				return false
			}
			if !verifyPackageDirDiscoveredFiles(p, entries, c.patchFiles[p.PkgPath], userOverlay) {
				return false
			}
			pkgDirEntries[cleanDir] = entries
		}
		hasCgo := !slices.Equal(p.GoFiles, p.CompiledGoFiles)
		for _, f := range p.GoFiles {
			if !addAndCheckSelection(f, true, hasCgo) {
				return false
			}
		}
		for _, f := range p.CompiledGoFiles {
			if !addFile(f) {
				return false
			}
		}
		for _, f := range p.OtherFiles {
			if !addFile(f) {
				return false
			}
		}
		for _, f := range p.EmbedFiles {
			if !addFile(f) {
				return false
			}
		}
		// Include IgnoredFiles by content hash and verify each still fails
		// build constraints so mid-build or post-build tag flips invalidate.
		for _, f := range p.IgnoredFiles {
			if !addAndCheckSelection(f, false, hasCgo) {
				return false
			}
		}
		for _, f := range c.patchFiles[p.PkgPath] {
			if !addFile(f) {
				return false
			}
		}
		sfiles, err := pkgSFiles(c, p)
		if err != nil {
			return false
		}
		for _, f := range sfiles {
			if !addFile(f) {
				return false
			}
		}
		if p.Dir != "" && (len(p.EmbedPatterns) > 0 || len(p.EmbedFiles) > 0) {
			embedDirs, ok := collectEmbedWatchedDirs(p.Dir, p.EmbedPatterns, p.EmbedFiles)
			if !ok {
				return false
			}
			for _, d := range embedDirs {
				dirSet[d] = true
			}
		}
		if p.Module != nil && p.Module.GoMod != "" {
			goMod := filepath.Clean(p.Module.GoMod)
			if !addFile(goMod) {
				return false
			}
			for _, rel := range []string{"go.sum", filepath.Join("vendor", "modules.txt")} {
				cand := filepath.Join(filepath.Dir(goMod), rel)
				if _, err := os.Stat(cand); err == nil {
					if !addFile(cand) {
						return false
					}
				} else if os.IsNotExist(err) {
					missingSet[cand] = true
				} else {
					return false
				}
			}
		}
		return true
	}

	visitOK := true
	seenPkgs := make(map[*packages.Package]bool)
	visitAll := func(roots []*packages.Package) {
		packages.Visit(roots, func(p *packages.Package) bool {
			if !visitOK || p == nil || seenPkgs[p] {
				return false
			}
			seenPkgs[p] = true
			if !visitPkg(p) {
				visitOK = false
				return false
			}
			return true
		}, nil)
	}
	visitAll(c.initial)
	visitAll(altPkgs)
	if c.frontend != nil {
		for _, ap := range c.frontend.orderedPackages() {
			if !visitOK {
				break
			}
			if ap.Package != nil && !seenPkgs[ap.Package] {
				seenPkgs[ap.Package] = true
				if !visitPkg(ap.Package) {
					visitOK = false
					break
				}
			}
			if ap.AltPkg != nil && ap.AltPkg.Package != nil && !seenPkgs[ap.AltPkg.Package] {
				seenPkgs[ap.AltPkg.Package] = true
				if !visitPkg(ap.AltPkg.Package) {
					visitOK = false
					break
				}
			}
		}
	}
	if !visitOK || len(watchedFiles) == 0 {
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
	excludeDir, excludeName := preloadOutputExclusion(outputPath, watchedFiles)
	watchedDirs, err := statWatchedDirsExcludingWithPreRead(dirs, pkgDirEntries, excludeDir, excludeName)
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
	sort.Slice(mergedDirs, func(i, j int) bool { return mergedDirs[i].Path < mergedDirs[j].Path })

	watchedMiss := make([]string, 0, len(missingSet))
	for m := range missingSet {
		watchedMiss = append(watchedMiss, m)
	}
	sort.Strings(watchedMiss)

	return &preloadExecutableState{
		path:          preloadExecutableReceiptPath(c.ensureCacheManager().root, invKey),
		invocationKey: invKey,
		outputPath:    outputPath,
		externLinks:   externLinks,
		watchedFiles:  watchedFiles,
		watchedDirs:   mergedDirs,
		watchedMiss:   watchedMiss,
		overlay:       overlay,
		sourceDigests: c.sourceDigests,
		deps:          c.preloadDeps,
		uncacheable:   &c.preloadUncacheable,
	}
}

func (s *preloadExecutableState) mergeLateDeps() {
	if s == nil || s.deps == nil {
		return
	}
	s.deps.mu.Lock()
	defer s.deps.mu.Unlock()
	for p, hash := range s.deps.files {
		if s.overlay != nil {
			if _, overlaid := s.overlay[p]; overlaid {
				continue
			}
		}
		if prev, exists := s.watchedFiles[p]; exists && prev != hash {
			if s.uncacheable != nil {
				s.uncacheable.Store(true)
			}
			return
		}
		s.watchedFiles[p] = hash
	}
	if len(s.deps.dirs) > 0 {
		dirByPath := make(map[string]depfileDirStat, len(s.watchedDirs)+len(s.deps.dirs))
		for _, d := range s.watchedDirs {
			dirByPath[d.Path] = d
		}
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
		}
		merged := make([]depfileDirStat, 0, len(dirByPath))
		for _, d := range dirByPath {
			merged = append(merged, d)
		}
		sort.Slice(merged, func(i, j int) bool { return merged[i].Path < merged[j].Path })
		s.watchedDirs = merged
	}
	if len(s.deps.missing) > 0 {
		missSet := make(map[string]bool, len(s.watchedMiss)+len(s.deps.missing))
		for _, m := range s.watchedMiss {
			missSet[m] = true
		}
		for m := range s.deps.missing {
			missSet[m] = true
		}
		merged := make([]string, 0, len(missSet))
		for m := range missSet {
			merged = append(merged, m)
		}
		sort.Strings(merged)
		s.watchedMiss = merged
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
	excludeDir, excludeName := preloadOutputExclusion(s.outputPath, s.watchedFiles)
	if !verifyWatchedDirs(s.watchedDirs, excludeDir, excludeName, workers) {
		return false
	}
	if !verifyMissingPaths(s.watchedMiss) {
		return false
	}
	return verifyWatchedFileHashes(s.watchedFiles, workers)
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
