// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/clang"
	"github.com/xgo-dev/llgo/cmd/compiler/internal/cachelock"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/cmd/compiler/quoted"
	"github.com/xgo-dev/llgo/ssa"
)

// The output remains in place. A receipt describes one complete, successful
// build, including the native linker's positive and negative file lookups.
type executableReceipt struct {
	Action, OutputHash, DriverJob string
	OutputMode                    os.FileMode
	Args                          []string
	Files                         map[string]string
	Missing                       []string
}

type executableAction struct {
	key, path, output, staged, stageDir string
	lock                                *os.File
	record                              *executableReceipt
	preload                             *preloadExecutableState
	preloadPath                         string
	preloadWorkers                      int
	sourceDigests                       *sourceDigests
	buildTrace                          *buildTracer
}

func (c *context) newExecutableAction(mode ssa.BuilderMode, preloadKey string, altPkgs []*packages.Package) *executableAction {
	cfg := c.buildConf
	if runtime.GOOS != "darwin" || cfg.Goos != "darwin" || cfg.Target != "" || cfg.Goarch != runtime.GOARCH ||
		c.mode != ModeBuild || cfg.BuildMode != BuildModeExe || len(c.initial) != 1 || c.initial[0].Name != "main" ||
		!c.cacheNativeLinkInputs() || cfg.ModuleHook != nil || cfg.TestPythonPackage != nil ||
		cfg.Coverage != nil || cfg.CollectPackageMeta || cfg.DebugArtifactModeSet || cfg.SizeReport || cfg.PrintPackages || cfg.GenLL || cfg.CheckLinkArgs ||
		cfg.EscapeDiagnostics != 0 || cfg.DependencyEscapeDiagnostics != 0 || cfg.ltoEnabled() ||
		cfg.PCLNMode == PCLNExternal || cfg.DebugArtifactMode == DebugArtifactExternal || cfg.LinkOptions != (LinkOptions{}) {
		return nil
	}
	out, err := buildOutFmts(defaultExecutableName(c.initial[0].PkgPath), cfg, false, &c.crossCompile)
	if err != nil || out.DSYM != "" || out.DWARF != "" || out.PCLN != "" {
		return nil
	}
	resolveOutputs(c.commands.dir, out)
	f := c.frontend
	f.precomputeLocals(f.orderedPackages(), cfg.parallelism())
	graph := f.programKey(mode)
	if graph == "" {
		return nil
	}

	// Re-evaluate link directives whose pkg-config expansion may change
	// independently of source, flags, and the previous linker's input files.
	var libs []string
	var externLinks []preloadExternLink
	for _, pkg := range f.orderedPackages() {
		if kind, spec := cl.PkgKindOf(pkg.Types); kind == cl.PkgLinkExtern {
			args, _, _ := externalLinkArgs(c.commands, spec)
			if len(args) == 0 {
				return nil
			}
			libs = append(libs, pkg.ID)
			libs = append(libs, args...)
			externLinks = append(externLinks, preloadExternLink{Spec: spec, Args: args})
		}
	}
	options := *cfg
	options.BuildTrace, options.Verbose, options.PrintCommands = "", false, false
	env := c.commands.environ
	// Hook fields cannot be marshaled even when nil. Only the hook-free CLI
	// path reaches this point.
	settings := struct {
		*Config
		ModuleHook, TestPythonPackage bool
	}{Config: &options}
	buf, err := json.Marshal([]any{"darwin-exe-v2", graph, settings, libs, env, c.commands.dir, c.defaultGODEBUG, c.crossCompile.Toolchain})
	if err != nil {
		return nil
	}
	cacheRoot := c.ensureCacheManager().root
	if c.sourceDigests.mutated() {
		if lock, lockErr := cachelock.Acquire(executableOutputLockPath(cacheRoot, out.Out)); lockErr == nil {
			_ = os.Remove(executableOutputReceiptPath(cacheRoot, out.Out))
			if preloadKey != "" {
				_ = os.Remove(preloadExecutableReceiptPath(cacheRoot, preloadKey))
			}
			_ = cachelock.Release(lock)
		}
		return nil
	}
	action := &executableAction{
		key:            digestBytes(buf),
		output:         out.Out,
		path:           executableOutputReceiptPath(cacheRoot, out.Out),
		preloadWorkers: max(1, cfg.parallelism()),
		sourceDigests:  c.sourceDigests,
		buildTrace:     c.buildTrace,
	}
	action.lock, err = cachelock.Acquire(executableOutputLockPath(cacheRoot, out.Out))
	if err != nil {
		return nil
	}
	if preloadKey != "" {
		action.preloadPath = preloadExecutableReceiptPath(cacheRoot, preloadKey)
		capSpan := c.buildTrace.startCoordinator("capture preload executable", nil)
		action.preload = c.capturePreLoadExecutable(preloadKey, out.Out, altPkgs, externLinks)
		capSpan.setArg("captured", action.preload != nil)
		if action.preload != nil {
			capSpan.setArg("files", len(action.preload.localFiles)+len(action.preload.externalFiles))
			capSpan.setArg("dirs", len(action.preload.localDirs)+len(action.preload.externalDirs))
		}
		capSpan.done()
	}
	return action
}

func (a *executableAction) close() { _ = cachelock.Release(a.lock) }

func (a *executableAction) hit(c *context) bool {
	raw, err := os.ReadFile(a.path)
	if err != nil {
		return false
	}
	var r executableReceipt
	if json.Unmarshal(raw, &r) != nil || r.Action != a.key || len(r.Files) == 0 {
		return false
	}
	if !executableMatches(a.output, r.OutputHash, r.OutputMode) {
		return false
	}
	// Rebuilt outputs also clean up stale optional sidecars.
	if a.hasSidecars() {
		return false
	}
	cmd := c.linker()
	job, _, ok := executableDriverJob(c, cmd, r.Args)
	if !ok || job != r.DriverJob {
		return false
	}
	for _, p := range r.Missing {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			return false
		}
	}
	for p, want := range r.Files {
		if got, err := digestFile(p); err != nil || got != want {
			return false
		}
	}
	// Backfill preload receipt under the output lock if it was missing/stale.
	if a.preload != nil && a.preload.verifyUnchangedOnDisk(a.preloadWorkers) {
		a.writePreloadReceipt(&r)
	}
	return true
}

// Normal finalization handles stale generated DWARF and PCLN beside the real output.
func (a *executableAction) hasSidecars() bool {
	for _, path := range []string{dwarfSidecarPath(a.output), pclnSidecarPath(a.output), nativeDSYMPath(a.output)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

func executableMatches(path, hash string, mode os.FileMode) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 || st.Mode().Perm() != mode {
		return false
	}
	got, err := digestFile(path)
	return err == nil && got == hash
}

// Limit dry runs and receipt generation to ordinary compiler-driven Mach-O
// links. Custom linker scripts, response files and flags producing auxiliary
// outputs require their own input/output discovery.
func executableLinkArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-target", arg == "-o", arg == "-framework", arg == "-rpath", arg == "-isysroot":
			i++
			if i >= len(args) || strings.HasPrefix(args[i], "-") || strings.HasPrefix(args[i], "@") {
				return false
			}
		case arg == "-Xlinker":
			i++
			if i >= len(args) {
				return false
			}
			switch args[i] {
			case "-dead_strip":
			case "-unexported_symbols_list":
				if i+2 >= len(args) || args[i+1] != "-Xlinker" || !filepath.IsAbs(args[i+2]) {
					return false
				}
				i += 2
			default:
				return false
			}
		case filepath.IsAbs(arg), strings.HasPrefix(arg, "-L/"), strings.HasPrefix(arg, "-F/"), strings.HasPrefix(arg, "--sysroot=/"),
			machOLibraryFlag(arg), strings.HasPrefix(arg, "-Wl,-u,_") && strings.Count(arg, ",") == 2:
		case arg == "-fuse-ld=lld", arg == "-Qunused-arguments", arg == "-Wno-unused-command-line-argument", arg == "-Wl,--error-limit=0", arg == "-Wl,--icf=none", arg == "-gdwarf-4", arg == "-g", arg == "-O2":
		default:
			return false
		}
	}
	return true
}

// ld64 has long options beginning with -l that are distinct from -l<name>.
func machOLibraryFlag(arg string) bool {
	return strings.HasPrefix(arg, "-l") && len(arg) > 2 && !strings.ContainsAny(arg, "/,") &&
		!strings.HasPrefix(arg, "-lazy") && !strings.HasPrefix(arg, "-load_") && !strings.HasPrefix(arg, "-lto_")
}

// A clang configuration file may add arguments absent from LinkArguments.
// Only accept linker options for which dependency_info describes all inputs
// and the executable is the sole output.
func ordinaryMachOLink(job []string) bool {
	for i := 1; i < len(job); i++ {
		arg := job[i]
		switch {
		case arg == "-platform_version":
			i += 3
		case arg == "-arch", arg == "-o", arg == "-syslibroot", arg == "-framework", arg == "-rpath", arg == "-u", arg == "-unexported_symbols_list":
			i++
		case arg == "-mllvm":
			i++
			if i >= len(job) || job[i] != "-enable-linkonceodr-outlining" {
				return false
			}
		case arg == "-demangle", arg == "-dynamic", arg == "-dead_strip", arg == "--error-limit=0", arg == "--icf=none":
		case filepath.IsAbs(arg), strings.HasPrefix(arg, "-L/"), strings.HasPrefix(arg, "-F/"), machOLibraryFlag(arg):
		default:
			return false
		}
		if i >= len(job) {
			return false
		}
	}
	return true
}

func executableDriverJob(c *context, cmd *clang.Cmd, args []string) (string, []string, bool) {
	driver, err := exec.LookPath(cmd.Executable())
	if err != nil {
		return "", nil, false
	}
	if !filepath.IsAbs(driver) || (filepath.Base(driver) != "clang++" && filepath.Base(driver) != "clang") || !executableLinkArgs(args) {
		return "", nil, false
	}
	probe := c.commands.configure(exec.Command(driver, append([]string{"-###"}, args...)...))
	raw, err := probe.CombinedOutput()
	if err != nil {
		return "", nil, false
	}
	var tools []string
	var searchDirs []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "\"") {
			continue
		}
		job, err := quoted.Split(line)
		if err != nil || len(job) == 0 || !filepath.IsAbs(job[0]) || filepath.Base(job[0]) != "ld64.lld" || !ordinaryMachOLink(job) {
			return "", nil, false
		}
		tools = append(tools, job[0])
		for i, arg := range job {
			switch {
			case strings.HasPrefix(arg, "-L/"), strings.HasPrefix(arg, "-F/"):
				searchDirs = append(searchDirs, arg[2:])
			case (arg == "-L" || arg == "-F" || arg == "-syslibroot") && i+1 < len(job):
				searchDirs = append(searchDirs, job[i+1])
			}
		}
	}
	if len(tools) != 1 {
		return "", nil, false
	}
	if sign, err := exec.LookPath("codesign"); err == nil {
		tools = append(tools, sign)
	} else {
		return "", nil, false
	}
	// LLD ignores nonexistent -L/-F directories. Their later appearance can
	// change resolution even though none of their candidate files were probed.
	for _, dir := range searchDirs {
		st, err := os.Stat(dir)
		if err != nil && !os.IsNotExist(err) {
			return "", nil, false
		}
		if err == nil && st.IsDir() {
			raw = append(raw, 1)
		} else {
			raw = append(raw, 0)
		}
	}
	tools = append(tools, driver)
	for _, tool := range tools {
		raw = append(raw, tool...)
		raw = append(raw, 0)
	}
	return digestBytes(raw), tools, true
}

func (a *executableAction) track(c *context, cmd *clang.Cmd, args, hidden []string) ([]string, func()) {
	full := cmd.LinkArguments(args...)
	job, tools, ok := executableDriverJob(c, cmd, full)
	if !ok {
		return nil, nil
	}
	temp, err := os.CreateTemp(filepath.Dir(a.path), ".dependencies-*")
	if err != nil {
		return nil, nil
	}
	path := temp.Name()
	temp.Close()
	return []string{"-Xlinker", "-dependency_info", "-Xlinker", path}, func() {
		defer os.Remove(path)
		raw, err := os.ReadFile(path)
		if err != nil {
			return
		}
		skip := ""
		if len(hidden) > 0 {
			skip = hidden[len(hidden)-1]
		}
		files, missing, ok := machOLinkInputs(raw, skip, a.staged)
		if !ok {
			return
		}
		r := &executableReceipt{Action: a.key, Args: full, DriverJob: job, Files: make(map[string]string), Missing: missing}
		members := make(map[string]bool)
		for _, p := range files {
			if !filepath.IsAbs(p) {
				continue
			}
			if filepath.Ext(p) == ".a" {
				err := visitArchiveMembers(p, func(name string, _ *io.SectionReader) error { members[name] = true; return nil })
				if err != nil && !fatRegularArchives(p) {
					return
				}
			}
		}
		for _, p := range append(files, tools...) {
			// LLD also reports extracted object names, without the containing
			// archive path. Prove they came from a recorded regular archive.
			if !filepath.IsAbs(p) {
				if !members[p] || filepath.Base(p) != p {
					return
				}
				candidate := filepath.Join(c.commands.dir, p)
				if _, err := os.Stat(candidate); !os.IsNotExist(err) {
					return
				}
				r.Missing = append(r.Missing, candidate)
				continue
			}
			digest, err := digestFile(p)
			if err != nil {
				return
			}
			r.Files[p] = digest
		}
		a.record = r
	}
}

// ld64 dependency_info uses an opcode byte and a NUL-terminated string per
// record (including opcode zero). Missing search candidates matter when a new
// library starts shadowing a previously selected SDK or third-party library.
func machOLinkInputs(raw []byte, hidden, output string) (files, missing []string, ok bool) {
	var version, sawOutput bool
	for len(raw) > 0 {
		op := raw[0]
		name, tail, found := bytes.Cut(raw[1:], []byte{0})
		if !found || len(name) == 0 {
			return nil, nil, false
		}
		raw = tail
		path := string(name)
		if op != 0 && op != 0x10 && !filepath.IsAbs(path) {
			return nil, nil, false
		}
		switch op {
		case 0:
			version = true
		case 0x10:
			if path != hidden {
				files = append(files, path)
			}
		case 0x11:
			missing = append(missing, path)
		case 0x40:
			if path != output {
				return nil, nil, false
			}
			sawOutput = true
		default:
			return nil, nil, false
		}
	}
	return files, missing, version && sawOutput && len(files) > 0
}

// Build and postprocess the binary under its normal basename in a private
// sibling directory. Even a concurrent writer using a different cache cannot
// cause its bytes to be certified as the result of this invocation.
func (a *executableAction) stage() bool {
	if info, err := os.Lstat(a.output); err != nil && !os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
		return false
	}
	if a.hasSidecars() {
		return false
	}
	dir, err := os.MkdirTemp(filepath.Dir(a.output), ".llgo-output-*")
	if err != nil {
		return false
	}
	a.stageDir = dir
	a.staged = filepath.Join(dir, filepath.Base(a.output))
	return true
}

func (a *executableAction) writePreloadReceipt(r *executableReceipt) {
	if r == nil || r.OutputHash == "" || a.preload == nil {
		return
	}
	pr := preloadExecutableReceipt{
		Version:           preloadExecutableReceiptVersion,
		InvocationKey:     a.preload.invocationKey,
		Action:            r.Action,
		OutputPath:        a.output,
		ExcludeOutputPath: a.preload.excludeOutputPath,
		OutputHash:        r.OutputHash,
		OutputMode:        r.OutputMode,
		DriverJob:         r.DriverJob,
		Args:              r.Args,
		LinkFiles:         fileHashMapToSortedSlice(r.Files),
		LinkMissing:       r.Missing,
		ExternLinks:       a.preload.externLinks,
		LocalFiles:        a.preload.localFiles,
		ExternalFiles:     a.preload.externalFiles,
		LocalTestFiles:    a.preload.localTestFiles,
		ExternalTestFiles: a.preload.externalTestFiles,
		LocalDirs:         a.preload.localDirs,
		ExternalDirs:      a.preload.externalDirs,
		WatchedMiss:       a.preload.watchedMiss,
	}
	_ = writeFileAtomicBytes(a.preload.path, marshalPreloadExecutableReceipt(&pr))
}

func (a *executableAction) publish() error {
	if a.record != nil {
		hash, err := digestFile(a.staged)
		st, statErr := os.Lstat(a.staged)
		if err == nil && statErr == nil && st.Mode().IsRegular() {
			a.record.OutputHash, a.record.OutputMode = hash, st.Mode().Perm()
		}
	}
	if err := os.Rename(a.staged, a.output); err != nil {
		return err
	}
	// Remove our private staging directory before re-verifying watched package
	// directories (which commonly include filepath.Dir(a.output)).
	if a.stageDir != "" {
		_ = os.RemoveAll(a.stageDir)
	}
	if a.record != nil && a.record.OutputHash != "" && !a.sourceDigests.mutated() {
		if raw, err := json.Marshal(a.record); err == nil {
			_ = writeManifest(a.path, string(raw))
		}
	} else if a.sourceDigests.mutated() {
		_ = os.Remove(a.path)
	}
	if preloadExecutableBeforePublishHook != nil {
		preloadExecutableBeforePublishHook(a.output)
	}
	pubVerifySpan := a.buildTrace.startCoordinator("publish preload verify", nil)
	if a.record != nil && a.record.OutputHash != "" && !a.sourceDigests.mutated() && a.preload != nil && a.preload.verifyUnchangedOnDisk(a.preloadWorkers) {
		a.writePreloadReceipt(a.record)
		pubVerifySpan.setArg("published", true)
	} else if a.preloadPath != "" {
		// Sources changed mid-build or build became uncacheable: drop any stale preload receipt.
		_ = os.Remove(a.preloadPath)
		pubVerifySpan.setArg("published", false)
	}
	pubVerifySpan.done()
	return nil
}

// LLVM's Darwin compiler-rt archive is a universal binary containing a
// regular archive for each architecture. A thin archive may reference
// untracked external objects and cannot certify a link.
func fatRegularArchives(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var header [8]byte
	if _, err = io.ReadFull(f, header[:]); err != nil || binary.BigEndian.Uint32(header[:4]) != 0xcafebabe {
		return false
	}
	n := binary.BigEndian.Uint32(header[4:])
	if n == 0 || n > 64 {
		return false
	}
	for range n {
		var arch [20]byte
		if _, err = io.ReadFull(f, arch[:]); err != nil {
			return false
		}
		var magic [8]byte
		if _, err = f.ReadAt(magic[:], int64(binary.BigEndian.Uint32(arch[8:12]))); err != nil || string(magic[:]) != "!<arch>\n" {
			return false
		}
	}
	return true
}
