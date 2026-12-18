package build

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/version"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/xgo-dev/llgo/internal/build/fmtspecialize"
	llplan9asm "github.com/xgo-dev/llgo/internal/plan9asm"
	llruntime "github.com/xgo-dev/llgo/runtime"
	"golang.org/x/tools/go/ast/astutil"
)

func cloneOverlay(src map[string][]byte) map[string][]byte {
	if len(src) == 0 {
		return nil
	}
	dup := make(map[string][]byte, len(src))
	for k, v := range src {
		dup[k] = slices.Clone(v)
	}
	return dup
}

type sourcePatchBuildContext struct {
	goos           string
	goarch         string
	goversion      string
	toolTags       []string
	buildFlags     []string
	targetTags     []string
	builtinFormats bool
	fsSnapshot     []byte
	verbose        bool
	cgoEnabled     *bool
}

func buildSourcePatchOverlayForGOROOT(base map[string][]byte, runtimeDir, goroot string, ctx sourcePatchBuildContext) (map[string][]byte, map[string][]string, error) {
	var out map[string][]byte
	if ctx.goos == "darwin" && slices.Contains(ctx.targetTags, "llgo.size.native") {
		path := filepath.Join(goroot, "src", "os", "executable_darwin.go")
		if source, err := os.ReadFile(path); err == nil && base[path] == nil {
			if updated := rewriteDarwinExecutableCwd(source); updated != nil {
				out = cloneOverlay(base)
				if out == nil {
					out = make(map[string][]byte)
				}
				out[path] = updated
			}
		}
	}
	pkgFiles := make(map[string][]string)
	for _, pkgPath := range llruntime.SourcePatchPkgPaths() {
		changed, next, files, err := applySourcePatchForPkg(base, out, runtimeDir, goroot, pkgPath, ctx)
		if err != nil {
			return nil, nil, err
		}
		if !changed {
			continue
		}
		out = next
		pkgFiles[pkgPath] = files
	}
	if out == nil {
		return base, nil, nil
	}
	return out, pkgFiles, nil
}

// driverPatchOverlayForRuntime returns driver overlay entries for the
// runtime patch files marked `//llgo:driver`. The metadata driver builds
// export data of every loaded package with the source toolchain, and user
// code calling a patch-added runtime API only type-checks if that view
// carries the declaration too - the LLGo parser view alone (conf.Overlay)
// is not enough. Each marked file joins the GOROOT runtime package under
// its z_llgo_patch_ name, exactly where the parser patch puts it, so both
// views stay consistent. The second return lists the patch source files
// now delivered through the driver, so the caller can drop them from the
// LLGo-only llgoFiles list - a second copy would redeclare the decls.
func driverPatchOverlayForRuntime(runtimeDir, goroot string, ctx sourcePatchBuildContext) (map[string]SourceOverlayFile, []string, error) {
	patchDir := filepath.Join(runtimeDir, "_patch", "runtime")
	entries, err := os.ReadDir(patchDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("read runtime source patch dir: %w", err)
	}
	buildCtx, err := newSourcePatchMatchContext(goroot, ctx)
	if err != nil {
		return nil, nil, err
	}
	var out map[string]SourceOverlayFile
	var delivered []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		match, err := buildCtx.MatchFile(patchDir, name)
		if err != nil {
			return nil, nil, fmt.Errorf("match runtime source patch file %s: %w", name, err)
		}
		if !match {
			continue
		}
		filename := filepath.Join(patchDir, name)
		src, err := os.ReadFile(filename)
		if err != nil {
			return nil, nil, fmt.Errorf("read runtime source patch file %s: %w", filename, err)
		}
		directives, err := collectSourcePatchDirectives(src)
		if err != nil {
			return nil, nil, fmt.Errorf("parse runtime source patch directives %s: %w", filename, err)
		}
		if !directives.driver {
			continue
		}
		if out == nil {
			out = make(map[string]SourceOverlayFile)
		}
		out[filepath.Join(goroot, "src", "runtime", "z_llgo_patch_"+name)] = SourceOverlayFile{
			BackingFile: filename,
			Contents:    buildInjectedSourcePatchFile(filename, src),
		}
		delivered = append(delivered, filename)
	}
	return out, delivered, nil
}

func applySourcePatchForPkg(base, current map[string][]byte, runtimeDir, goroot, pkgPath string, ctx sourcePatchBuildContext) (bool, map[string][]byte, []string, error) {
	patchPath := pkgPath
	// Go 1.23 moved these packages out of runtime without changing the
	// interfaces used by the bare-metal source patches.
	switch pkgPath {
	case "runtime/internal/atomic":
		patchPath = "internal/runtime/atomic"
	case "runtime/internal/syscall":
		patchPath = "internal/runtime/syscall"
	}
	patchDir := filepath.Join(runtimeDir, "_patch", filepath.FromSlash(patchPath))
	entries, err := os.ReadDir(patchDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, current, nil, nil
		}
		return false, nil, nil, fmt.Errorf("read source patch dir %s: %w", pkgPath, err)
	}

	srcDir := filepath.Join(goroot, "src", filepath.FromSlash(pkgPath))
	srcEntries, err := os.ReadDir(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, current, nil, nil
		}
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			return false, current, nil, nil
		}
		return false, nil, nil, fmt.Errorf("read stdlib dir %s: %w", pkgPath, err)
	}

	var (
		out       = current
		changed   bool
		patchSrcs = make(map[string]struct {
			filename string
			data     []byte
		})
		skipAll bool
		skips   = make(map[string]struct{})
	)
	readOverlay := func(filename string) ([]byte, error) {
		if out != nil {
			if src, ok := out[filename]; ok {
				return src, nil
			}
		}
		if src, ok := base[filename]; ok {
			return src, nil
		}
		return os.ReadFile(filename)
	}
	buildCtx, err := newSourcePatchMatchContext(goroot, ctx)
	if err != nil {
		return false, nil, nil, err
	}
	// LLGo may be built with a different Go toolchain from the GOROOT it is
	// compiling. Keep GOOS/GOARCH filename filtering, but do not use the host
	// toolchain's goexperiment and architecture feature tags to discard source
	// files whose declarations still need to be replaced.
	filenameCtx := buildCtx
	filenameCtx.OpenFile = func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("package sourcepatch\n")), nil
	}

	var fsSnapshot []byte
	fsSource := filepath.Join(srcDir, "fs_js.go")
	if pkgPath == "syscall" && base[fsSource] == nil {
		fsSnapshot = ctx.fsSnapshot
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == wasmFSSnapshotPatch && fsSnapshot == nil {
			continue
		}
		match, err := buildCtx.MatchFile(patchDir, name)
		if err != nil {
			return false, nil, nil, fmt.Errorf("match source patch file %s: %w", filepath.Join(patchDir, name), err)
		}
		if !match {
			continue
		}
		filename := filepath.Join(patchDir, name)
		src, err := readOverlay(filename)
		if err != nil {
			return false, nil, nil, fmt.Errorf("read source patch file %s: %w", filename, err)
		}
		directives, err := collectSourcePatchDirectives(src)
		if err != nil {
			return false, nil, nil, fmt.Errorf("parse source patch directives %s: %w", filename, err)
		}
		patchSrcs[name] = struct {
			filename string
			data     []byte
		}{
			filename,
			buildInjectedSourcePatchFile(filename, src),
		}
		if directives.skipAll {
			skipAll = true
		}
		for name := range directives.skips {
			skips[name] = struct{}{}
		}
	}
	if len(patchSrcs) == 0 {
		return false, current, nil, nil
	}

	ensureOverlay := func() {
		if out == nil {
			out = cloneOverlay(base)
			if out == nil {
				out = make(map[string][]byte)
			}
		}
	}

	// The version-specific SHA-256 patch owns the active block assembly.
	if llruntime.SourcePatchReplacesAsm(pkgPath, buildCtx.GOARCH, buildCtx.BuildTags) || pkgPath == "crypto/sha256" {
		for _, entry := range srcEntries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".s") || strings.HasSuffix(name, "_test.s") {
				continue
			}
			match, err := matchSourcePatchTargetFile(buildCtx, filenameCtx, srcDir, name)
			if err != nil {
				return false, nil, nil, fmt.Errorf("match stdlib assembly file %s: %w", filepath.Join(srcDir, name), err)
			}
			if !match {
				continue
			}
			ensureOverlay()
			out[filepath.Join(srcDir, name)] = []byte("// replaced by LLGo source patch\n")
			changed = true
		}
	} else if pkgPath == "internal/bytealg" && (buildCtx.GOARCH == "386" || buildCtx.GOARCH == "amd64" || buildCtx.GOARCH == "arm64") {
		// The native equality bridge owns exactly one complete selected source,
		// never the whole bytealg package and never an instruction-failure fallback.
		if skipAll {
			return false, nil, nil, fmt.Errorf("runtime equality source patch must not replace all bytealg Go declarations")
		}
		filename := filepath.Join(srcDir, "equal_"+buildCtx.GOARCH+".s")
		assembly, err := readOverlay(filename)
		if err != nil {
			return false, nil, nil, fmt.Errorf("read runtime equality assembly owner: %w", err)
		}
		if string(assembly) == "// replaced by LLGo source patch\n" {
			// A reused Config contains our previous generated source view.
			// Require that complete selection, then read/validate the physical
			// SDK source afresh instead of reusing an earlier validation result.
			for name := range patchSrcs {
				generated := filepath.Join(srcDir, "z_llgo_patch_"+name)
				if _, ok := base[generated]; !ok {
					return false, nil, nil, fmt.Errorf("runtime equality replacement marker lacks its generated Go owner")
				}
			}
			assembly, err = os.ReadFile(filename)
			if err != nil {
				return false, nil, nil, fmt.Errorf("reread runtime equality assembly owner: %w", err)
			}
		}
		var bodies [][]byte
		for _, source := range patchSrcs {
			bodies = append(bodies, source.data)
		}
		if err := validateEqualitySourcePatchOwners(assembly, bodies); err != nil {
			return false, nil, nil, fmt.Errorf("runtime equality source owner %s: %w", filename, err)
		}
		ensureOverlay()
		out[filename] = []byte("// replaced by LLGo source patch\n")
		changed = true
	} else if (pkgPath == "internal/runtime/atomic" || pkgPath == "runtime/internal/atomic") &&
		(buildCtx.GOARCH == "arm64" || buildCtx.GOARCH == "386") {
		arch, entries := "ARM64", 42
		if buildCtx.GOARCH == "386" {
			arch, entries = "386", 42
		} else if slices.Contains(buildCtx.ReleaseTags, "go1.24") {
			entries = 49
		} else if slices.Contains(buildCtx.ReleaseTags, "go1.22") {
			entries = 48
		}
		if skipAll {
			return false, nil, nil, fmt.Errorf("%s atomic owner must retain the other package Go declarations", arch)
		}
		filename := filepath.Join(srcDir, "atomic_"+buildCtx.GOARCH+".s")
		assembly, err := readOverlay(filename)
		if err != nil {
			return false, nil, nil, fmt.Errorf("read %s atomic assembly owner: %w", arch, err)
		}
		reused := string(assembly) == "// replaced by LLGo source patch\n"
		var bodies, declarations [][]byte
		for name, source := range patchSrcs {
			if reused && !bytes.Equal(base[filepath.Join(srcDir, "z_llgo_patch_"+name)], source.data) {
				return false, nil, nil, fmt.Errorf("%s atomic marker lacks its exact generated owner", arch)
			}
			bodies = append(bodies, source.data)
		}
		if reused {
			assembly, err = os.ReadFile(filename)
			if err != nil {
				return false, nil, nil, err
			}
		}
		for _, name := range []string{"stubs.go", "atomic_" + buildCtx.GOARCH + ".go"} {
			path := filepath.Join(srcDir, name)
			source, err := readOverlay(path)
			if err != nil {
				return false, nil, nil, err
			}
			if reused {
				original, err := os.ReadFile(path)
				if err != nil {
					return false, nil, nil, err
				}
				filtered, _, err := filterSourcePatchFile(original, skips)
				if err != nil || !bytes.Equal(source, filtered) {
					return false, nil, nil, fmt.Errorf("%s atomic generated declaration view changed: %s", arch, name)
				}
				source = original
			}
			declarations = append(declarations, source)
		}
		if err := validateAtomicSourcePatchOwners(assembly, declarations, bodies, arch, entries); err != nil {
			return false, nil, nil, fmt.Errorf("%s atomic complete source owner: %w", arch, err)
		}
		ensureOverlay()
		out[filename] = []byte("// replaced by LLGo source patch\n")
		changed = true
	} else if pkgPath == "internal/runtime/syscall/windows" && buildCtx.GOOS == "windows" {
		if skipAll || len(patchSrcs) != 1 {
			return false, nil, nil, fmt.Errorf("Windows syscall owner must retain the other SDK sources")
		}
		var patchName string
		var patchData []byte
		for name, src := range patchSrcs {
			patchName, patchData = name, src.data
		}
		if _, ok := windowsStdCallReviewedSourcesByPatch[patchName]; !ok {
			return false, nil, nil, fmt.Errorf("missing complete Windows syscall owner for %s", patchName)
		}
		view, err := windowsStdCallSourcePatchView(srcDir, srcEntries, buildCtx, readOverlay, base, patchName, patchData, skips)
		if err != nil {
			return false, nil, nil, fmt.Errorf("Windows syscall complete source owner: %w", err)
		}
		ensureOverlay()
		for filename, source := range view {
			out[filename] = source
		}
		changed = true
	} else if pkgPath == "internal/runtime/gc/scan" && buildCtx.GOARCH == "amd64" {
		if skipAll || len(patchSrcs) != 1 {
			return false, nil, nil, fmt.Errorf("AMD64 gc scan owner must retain the other SDK Go sources")
		}
		if _, ok := patchSrcs["scan_size_amd64.go"]; ok && buildCtx.GOOS == "linux" &&
			slices.Contains(buildCtx.BuildTags, "llgo") && slices.Contains(buildCtx.BuildTags, "llgo.size.native") {
			for _, entry := range srcEntries {
				if entry.IsDir() {
					continue
				}
				name := entry.Name()
				if !strings.HasSuffix(name, ".s") || strings.HasSuffix(name, "_test.s") {
					continue
				}
				match, err := matchSourcePatchTargetFile(buildCtx, filenameCtx, srcDir, name)
				if err != nil {
					return false, nil, nil, fmt.Errorf("match stdlib assembly file %s: %w", filepath.Join(srcDir, name), err)
				}
				if !match {
					continue
				}
				ensureOverlay()
				out[filepath.Join(srcDir, name)] = []byte("// replaced by LLGo source patch\n")
				changed = true
			}
		} else {
			patch, ok := patchSrcs["scan_amd64.go"]
			if !ok {
				return false, nil, nil, fmt.Errorf("AMD64 gc scan owner lacks its complete Go body source")
			}
			view, err := gcScanSourcePatchView(srcDir, srcEntries, buildCtx, readOverlay, base, patch.data, skips)
			if err != nil {
				return false, nil, nil, fmt.Errorf("AMD64 gc scan complete source owner: %w", err)
			}
			ensureOverlay()
			for filename, source := range view {
				out[filename] = source
			}
			changed = true
		}
	}

	var files []string
	if skipAll {
		for _, entry := range srcEntries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			match, err := matchSourcePatchTargetFile(buildCtx, filenameCtx, srcDir, name)
			if err != nil {
				return false, nil, nil, fmt.Errorf("match stdlib source file %s: %w", filepath.Join(srcDir, name), err)
			}
			if !match {
				continue
			}
			filename := filepath.Join(srcDir, name)
			src, err := readOverlay(filename)
			if err != nil {
				return false, nil, nil, fmt.Errorf("read stdlib source file %s: %w", filename, err)
			}
			stub, err := packageStubSource(src)
			if err != nil {
				return false, nil, nil, fmt.Errorf("build stdlib stub %s: %w", filename, err)
			}
			ensureOverlay()
			out[filename] = stub
			changed = true
		}
	} else if len(skips) != 0 {
		for _, entry := range srcEntries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			match, err := matchSourcePatchTargetFile(buildCtx, filenameCtx, srcDir, name)
			if err != nil {
				return false, nil, nil, fmt.Errorf("match stdlib source file %s: %w", filepath.Join(srcDir, name), err)
			}
			if !match {
				continue
			}
			filename := filepath.Join(srcDir, name)
			src, err := readOverlay(filename)
			if err != nil {
				return false, nil, nil, fmt.Errorf("read stdlib source file %s: %w", filename, err)
			}
			if !sourcePatchMayContainSkip(src, skips) {
				continue
			}
			filtered, changedFile, err := filterSourcePatchFile(src, skips)
			if err != nil {
				return false, nil, nil, fmt.Errorf("filter stdlib source file %s: %w", filename, err)
			}
			if !changedFile {
				continue
			}
			ensureOverlay()
			out[filename] = filtered
			changed = true
		}
	}

	if _, selected := patchSrcs[environmentSizePatch]; pkgPath == "syscall" && selected {
		file := filepath.Join(srcDir, "env_unix.go")
		var patched []byte
		if base[file] == nil {
			if source, err := readOverlay(file); err == nil {
				patched = rewriteEnvironmentLookup(source)
			}
		}
		if patched == nil {
			delete(patchSrcs, environmentSizePatch)
			if ctx.verbose {
				fmt.Fprintln(os.Stderr, "llgo: retain standard environment initialization (unsupported or overlaid syscall/env_unix.go)")
			}
		} else {
			ensureOverlay()
			out[file] = patched
		}
	}
	if pkgPath == "syscall" && slices.Contains(ctx.targetTags, "llgo.size.wasi") {
		file := filepath.Join(srcDir, "fs_wasip1.go")
		var patched []byte
		if source, err := readOverlay(file); err == nil && base[file] == nil {
			patched = rewriteWASIPathState(source)
		}
		if patched != nil {
			ensureOverlay()
			out[file] = patched
			changed = true
		} else if ctx.verbose {
			fmt.Fprintln(os.Stderr, "llgo: retain WASI path state (unsupported or overlaid syscall/fs_wasip1.go)")
		}
	}
	for name, src := range patchSrcs {
		target := filepath.Join(srcDir, "z_llgo_patch_"+name)
		ensureOverlay()
		out[target] = src.data
		files = append(files, src.filename)
		changed = true
	}
	if fsSnapshot != nil {
		if _, ok := patchSrcs[wasmFSSnapshotPatch]; ok {
			out[fsSource] = fsSnapshot
		}
	}
	if pkgPath == "fmt" && ctx.builtinFormats {
		printFile := filepath.Join(srcDir, "print.go")
		if source, err := os.ReadFile(printFile); err == nil && base[printFile] == nil {
			baremetal := slices.Contains(sourcePatchBuildTags(ctx.buildFlags, ctx.targetTags), "baremetal")
			if generated := fmtspecialize.BuiltinFormatSource(source, baremetal); len(generated) != 0 {
				ensureOverlay()
				target := filepath.Join(srcDir, "z_llgo_patch_builtin_format.go")
				out[target] = generated
				files = append(files, target)
			}
		}
	}
	return changed, out, files, nil
}

func matchSourcePatchTargetFile(buildCtx, filenameCtx build.Context, dir, name string) (bool, error) {
	match, err := buildCtx.MatchFile(dir, name)
	if err != nil || match {
		return match, err
	}
	return filenameCtx.MatchFile(dir, name)
}

func sourcePatchMayContainSkip(src []byte, skips map[string]struct{}) bool {
	for key := range skips {
		if i := strings.LastIndexByte(key, '.'); i >= 0 {
			key = key[i+1:]
		}
		if bytes.Contains(src, []byte(key)) {
			return true
		}
	}
	return false
}

func newSourcePatchMatchContext(goroot string, ctx sourcePatchBuildContext) (build.Context, error) {
	buildCtx := build.Default
	if goroot != "" {
		buildCtx.GOROOT = goroot
	}
	if ctx.goos != "" {
		buildCtx.GOOS = ctx.goos
	}
	if ctx.goarch != "" {
		buildCtx.GOARCH = ctx.goarch
	}
	buildCtx.BuildTags = sourcePatchBuildTags(ctx.buildFlags, ctx.targetTags)
	if ctx.cgoEnabled != nil {
		buildCtx.CgoEnabled = *ctx.cgoEnabled
	}
	if ctx.toolTags != nil {
		buildCtx.ToolTags = slices.Clone(ctx.toolTags)
	}
	if ctx.goversion != "" {
		releaseTags, err := releaseTagsForGoVersion(ctx.goversion)
		if err != nil {
			return build.Context{}, err
		}
		buildCtx.ReleaseTags = releaseTags
	}
	return buildCtx, nil
}

// sourcePatchBuildTags is shared by the overlay and the assembly planner.
func sourcePatchBuildTags(buildFlags, targetTags []string) []string {
	return append(parseSourcePatchBuildTags(buildFlags), targetTags...)
}

func parseSourcePatchBuildTags(buildFlags []string) []string {
	var tags []string
	for i := 0; i < len(buildFlags); i++ {
		flag := buildFlags[i]
		if flag == "-tags" && i+1 < len(buildFlags) {
			tags = append(tags, splitSourcePatchBuildTags(buildFlags[i+1])...)
			i++
			continue
		}
		if strings.HasPrefix(flag, "-tags=") {
			tags = append(tags, splitSourcePatchBuildTags(strings.TrimPrefix(flag, "-tags="))...)
		}
	}
	return slices.Compact(tags)
}

func splitSourcePatchBuildTags(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' '
	})
}

func releaseTagsForGoVersion(goVersion string) ([]string, error) {
	if rel := llplan9asm.SDKReleaseVersion(goVersion); rel != "" {
		goVersion = rel
	}
	goVersion = strings.TrimPrefix(version.Lang(goVersion), "go")
	parts := strings.Split(goVersion, ".")
	if len(parts) < 2 {
		return nil, fmt.Errorf("unsupported Go version %q", goVersion)
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return nil, fmt.Errorf("parse Go major version %q: %w", goVersion, err)
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, fmt.Errorf("parse Go minor version %q: %w", goVersion, err)
	}
	if major != 1 || minor < 1 {
		return nil, fmt.Errorf("unsupported Go version %q", goVersion)
	}
	tags := make([]string, 0, minor)
	for v := 1; v <= minor; v++ {
		tags = append(tags, fmt.Sprintf("go1.%d", v))
	}
	return tags, nil
}

func packageStubSource(src []byte) ([]byte, error) {
	lines := strings.SplitAfter(string(src), "\n")
	var buf strings.Builder
	for _, line := range lines {
		buf.WriteString(line)
		if strings.HasPrefix(strings.TrimSpace(line), "package ") {
			return []byte(buf.String()), nil
		}
	}
	return nil, fmt.Errorf("package clause not found")
}

type sourcePatchDirectives struct {
	skipAll bool
	skips   map[string]struct{}
	// driver marks a patch file for delivery into the metadata driver's
	// GOROOT runtime view as well, so user code can type-check APIs the
	// patch adds. The driver view carries no skip processing: a marked
	// file must be additive-only declarations (no //llgo:skip, no edits
	// to existing stdlib symbols), or the source toolchain's export build
	// fails on the redeclaration.
	driver bool
}

func collectSourcePatchDirectives(src []byte) (sourcePatchDirectives, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return sourcePatchDirectives{}, err
	}
	d := sourcePatchDirectives{skips: make(map[string]struct{})}
	for _, group := range file.Comments {
		for _, comment := range group.List {
			line := strings.TrimSpace(comment.Text)
			if line == "//llgo:driver" || line == "// llgo:driver" {
				d.driver = true
				continue
			}
			skipAll, names, ok := parseSourcePatchDirective(line)
			if !ok {
				continue
			}
			if skipAll {
				d.skipAll = true
			}
			for _, name := range names {
				d.skips[name] = struct{}{}
			}
		}
	}
	for _, decl := range file.Decls {
		for _, name := range declPatchKeys(decl) {
			d.skips[name] = struct{}{}
		}
	}
	return d, nil
}

// parseSourcePatchDirective recognizes build-time source-patch directives.
//
// Supported directives:
//   - //llgo:skipall: clear every stdlib .go file in the patched package to a package stub
//   - //llgo:skip A B: comment the named declarations from the stdlib package view
//
// Unlike cl/import.go directives, these are consumed only while constructing the
// load-time overlay and are rewritten to plain comments before type checking.
func parseSourcePatchDirective(line string) (skipAll bool, names []string, ok bool) {
	const (
		llgo1 = "//llgo:"
		llgo2 = "// llgo:"
		go1   = "//go:"
	)
	if strings.HasPrefix(line, go1) {
		return false, nil, false
	}
	var tail string
	switch {
	case strings.HasPrefix(line, llgo1):
		tail = line[len(llgo1):]
	case strings.HasPrefix(line, llgo2):
		tail = line[len(llgo2):]
	default:
		return false, nil, false
	}
	switch {
	case tail == "skipall":
		return true, nil, true
	case strings.HasPrefix(tail, "skip "):
		return false, strings.Fields(tail[len("skip "):]), true
	default:
		return false, nil, false
	}
}

func sanitizeSourcePatchDirectiveLines(src []byte) []byte {
	out := slices.Clone(src)
	lines := bytes.SplitAfter(out, []byte{'\n'})
	changed := false
	markDirective := func(line []byte, prefix []byte) bool {
		idx := bytes.Index(line, prefix)
		if idx < 0 {
			return false
		}
		line[idx+len(prefix)-1] = '_'
		return true
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(string(line))
		if _, _, ok := parseSourcePatchDirective(trimmed); !ok {
			continue
		}
		switch {
		case markDirective(line, []byte("//llgo:")):
			changed = true
		case markDirective(line, []byte("// llgo:")):
			changed = true
		}
	}
	if !changed {
		return src
	}
	return out
}

func buildInjectedSourcePatchFile(filename string, src []byte) []byte {
	sanitized := sanitizeSourcePatchDirectiveLines(src)
	newline := "\n"
	if first := bytes.IndexByte(src, '\n'); first > 0 && src[first-1] == '\r' {
		newline = "\r\n"
	}
	var out bytes.Buffer
	out.WriteString("//line ")
	out.WriteString(filepath.ToSlash(filename))
	out.WriteString(":1")
	out.WriteString(newline)
	out.Write(sanitized)
	return out.Bytes()
}

func filterSourcePatchFile(src []byte, skips map[string]struct{}) ([]byte, bool, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return nil, false, err
	}
	tokFile := fset.File(file.Pos())
	if tokFile == nil {
		return nil, false, fmt.Errorf("missing file positions")
	}
	changed := false
	var spans []sourcePatchSpan
	decls := file.Decls[:0]
	for _, decl := range file.Decls {
		filteredDecl, removed, rmSpans, err := filterSourcePatchDecl(tokFile, decl, skips)
		if err != nil {
			return nil, false, err
		}
		if removed {
			changed = true
		}
		spans = append(spans, rmSpans...)
		if filteredDecl != nil {
			decls = append(decls, filteredDecl)
		}
	}
	if !changed {
		return src, false, nil
	}
	file.Decls = decls
	spans = append(spans, collectUnusedImportSpans(tokFile, file)...)
	if len(spans) == 0 {
		return src, false, nil
	}
	return commentSourcePatchSpans(src, spans), true, nil
}

type sourcePatchSpan struct {
	start int
	end   int
}

func filterSourcePatchDecl(tokFile *token.File, decl ast.Decl, skips map[string]struct{}) (ast.Decl, bool, []sourcePatchSpan, error) {
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		if _, ok := skips[declPatchKeyFunc(decl)]; ok {
			return nil, true, nodeAndCommentsSpans(tokFile, decl), nil
		}
		return decl, false, nil, nil
	case *ast.GenDecl:
		switch decl.Tok {
		case token.TYPE, token.VAR, token.CONST:
		default:
			return decl, false, nil, nil
		}
		specs := decl.Specs[:0]
		removedAny := false
		var removedSpans []sourcePatchSpan
		for _, spec := range decl.Specs {
			filteredSpec, removed, spans := filterSourcePatchSpec(tokFile, spec, skips)
			if removed {
				removedAny = true
			}
			removedSpans = append(removedSpans, spans...)
			if filteredSpec != nil {
				specs = append(specs, filteredSpec)
			}
		}
		if len(specs) == 0 {
			return nil, removedAny, nodeAndCommentsSpans(tokFile, decl), nil
		}
		if !removedAny {
			return decl, false, nil, nil
		}
		out := *decl
		out.Specs = specs
		return &out, true, removedSpans, nil
	default:
		return decl, false, nil, nil
	}
}

func filterSourcePatchSpec(tokFile *token.File, spec ast.Spec, skips map[string]struct{}) (ast.Spec, bool, []sourcePatchSpan) {
	switch spec := spec.(type) {
	case *ast.TypeSpec:
		if _, ok := skips[spec.Name.Name]; ok {
			return nil, true, nodeAndCommentsSpans(tokFile, spec)
		}
		return spec, false, nil
	case *ast.ValueSpec:
		keep := make([]*ast.Ident, 0, len(spec.Names))
		removed := false
		for _, name := range spec.Names {
			if _, ok := skips[name.Name]; ok {
				removed = true
				continue
			}
			keep = append(keep, name)
		}
		if !removed {
			return spec, false, nil
		}
		if len(keep) == 0 {
			return nil, true, nodeAndCommentsSpans(tokFile, spec)
		}
		if len(keep) != len(spec.Names) {
			// Keep the transformation simple and deterministic. Mixed multi-name specs
			// can be split later if we need them in real patches.
			return nil, true, nodeAndCommentsSpans(tokFile, spec)
		}
		out := *spec
		out.Names = keep
		return &out, true, nil
	default:
		return spec, false, nil
	}
}

func collectUnusedImportSpans(tokFile *token.File, file *ast.File) []sourcePatchSpan {
	var spans []sourcePatchSpan
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.IMPORT {
			continue
		}
		removable := make([]*ast.ImportSpec, 0, len(gen.Specs))
		keptCount := 0
		for _, spec := range gen.Specs {
			imp := spec.(*ast.ImportSpec)
			if imp.Name != nil && (imp.Name.Name == "_" || imp.Name.Name == ".") {
				keptCount++
				continue
			}
			if sourcePatchUsesImport(file, imp) {
				keptCount++
				continue
			}
			removable = append(removable, imp)
		}
		if len(removable) == 0 {
			continue
		}
		if keptCount == 0 || !gen.Lparen.IsValid() || len(gen.Specs) == 1 {
			spans = append(spans, nodeAndCommentsSpans(tokFile, gen)...)
			continue
		}
		for _, imp := range removable {
			spans = append(spans, nodeAndCommentsSpans(tokFile, imp)...)
		}
	}
	return spans
}

func sourcePatchUsesImport(file *ast.File, imp *ast.ImportSpec) bool {
	path := strings.Trim(imp.Path.Value, `"`)
	if imp.Name == nil {
		if altName, ok := versionedImportDefaultName(path); ok && fileUsesPackageIdent(file, altName) {
			return true
		}
	} else if fileUsesPackageIdent(file, imp.Name.Name) {
		return true
	}
	return astutil.UsesImport(file, path)
}

func versionedImportDefaultName(path string) (string, bool) {
	slash := strings.LastIndexByte(path, '/')
	if slash <= 0 || slash+2 > len(path) || path[slash+1] != 'v' {
		return "", false
	}
	for i := slash + 2; i < len(path); i++ {
		if path[i] < '0' || path[i] > '9' {
			return "", false
		}
	}
	prefix := path[:slash]
	if prev := strings.LastIndexByte(prefix, '/'); prev >= 0 {
		prefix = prefix[prev+1:]
	}
	return prefix, prefix != ""
}

func fileUsesPackageIdent(file *ast.File, name string) bool {
	used := false
	ast.Inspect(file, func(n ast.Node) bool {
		if used {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == name && id.Obj == nil {
			used = true
			return false
		}
		return true
	})
	return used
}

func nodeAndCommentsSpans(tokFile *token.File, node ast.Node) []sourcePatchSpan {
	spans := []sourcePatchSpan{nodeSpan(tokFile, node)}
	switch node := node.(type) {
	case *ast.FuncDecl:
		spans = append(spans, commentGroupsToSpans(tokFile, compactCommentGroups(node.Doc))...)
	case *ast.GenDecl:
		spans = append(spans, commentGroupsToSpans(tokFile, compactCommentGroups(node.Doc))...)
		for _, spec := range node.Specs {
			spans = append(spans, commentGroupsToSpans(tokFile, collectSpecComments(spec))...)
		}
	case *ast.ImportSpec:
		spans = append(spans, commentGroupsToSpans(tokFile, compactCommentGroups(node.Doc, node.Comment))...)
	default:
		if spec, ok := node.(ast.Spec); ok {
			spans = append(spans, commentGroupsToSpans(tokFile, collectSpecComments(spec))...)
		}
	}
	return spans
}

func commentGroupsToSpans(tokFile *token.File, groups []*ast.CommentGroup) []sourcePatchSpan {
	out := make([]sourcePatchSpan, 0, len(groups))
	for _, group := range groups {
		if group == nil {
			continue
		}
		out = append(out, nodeSpan(tokFile, group))
	}
	return out
}

func nodeSpan(tokFile *token.File, node ast.Node) sourcePatchSpan {
	return sourcePatchSpan{
		start: tokFile.Offset(node.Pos()),
		end:   tokFile.Offset(node.End()),
	}
}

func commentSourcePatchSpans(src []byte, spans []sourcePatchSpan) []byte {
	if len(spans) == 0 {
		return slices.Clone(src)
	}
	out := make([]byte, 0, len(src)+len(spans)*4)
	slices.SortFunc(spans, func(a, b sourcePatchSpan) int {
		switch {
		case a.start < b.start:
			return -1
		case a.start > b.start:
			return 1
		case a.end < b.end:
			return -1
		case a.end > b.end:
			return 1
		default:
			return 0
		}
	})
	merged := make([]sourcePatchSpan, 0, len(spans))
	for _, span := range spans {
		if span.start < 0 {
			span.start = 0
		}
		if span.end > len(src) {
			span.end = len(src)
		}
		if span.start >= span.end {
			continue
		}
		if len(merged) == 0 || span.start > merged[len(merged)-1].end {
			merged = append(merged, span)
			continue
		}
		if span.end > merged[len(merged)-1].end {
			merged[len(merged)-1].end = span.end
		}
	}
	cursor := 0
	for _, span := range merged {
		if span.start > cursor {
			out = append(out, src[cursor:span.start]...)
		}
		out = appendCommentedSourcePatchSpan(out, src[span.start:span.end])
		cursor = span.end
	}
	out = append(out, src[cursor:]...)
	return out
}

func appendCommentedSourcePatchSpan(dst, src []byte) []byte {
	lines := bytes.SplitAfter(src, []byte{'\n'})
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		newline := len(line)
		if line[newline-1] == '\n' {
			newline--
		}
		body := line[:newline]
		suffix := line[newline:]
		if len(bytes.TrimSpace(body)) == 0 {
			dst = append(dst, line...)
			continue
		}
		indent := 0
		for indent < len(body) && (body[indent] == ' ' || body[indent] == '\t') {
			indent++
		}
		dst = append(dst, body[:indent]...)
		dst = append(dst, '/', '/')
		if indent < len(body) {
			dst = append(dst, ' ')
			dst = append(dst, body[indent:]...)
		}
		dst = append(dst, suffix...)
	}
	return dst
}

func collectSpecComments(spec ast.Spec) []*ast.CommentGroup {
	switch spec := spec.(type) {
	case *ast.TypeSpec:
		return compactCommentGroups(spec.Doc, spec.Comment)
	case *ast.ValueSpec:
		return compactCommentGroups(spec.Doc, spec.Comment)
	default:
		return nil
	}
}

func compactCommentGroups(groups ...*ast.CommentGroup) []*ast.CommentGroup {
	var out []*ast.CommentGroup
	for _, group := range groups {
		if group != nil {
			out = append(out, group)
		}
	}
	return out
}

func declPatchKeys(decl ast.Decl) []string {
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		return []string{declPatchKeyFunc(decl)}
	case *ast.GenDecl:
		var out []string
		for _, spec := range decl.Specs {
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				out = append(out, spec.Name.Name)
			case *ast.ValueSpec:
				for _, name := range spec.Names {
					out = append(out, name.Name)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func declPatchKeyFunc(decl *ast.FuncDecl) string {
	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return decl.Name.Name
	}
	return recvPatchKey(decl.Recv.List[0].Type) + "." + decl.Name.Name
}

func recvPatchKey(expr ast.Expr) string {
	switch expr := expr.(type) {
	case *ast.Ident:
		return expr.Name
	case *ast.ParenExpr:
		return recvPatchKey(expr.X)
	case *ast.StarExpr:
		return "(*" + recvPatchKey(expr.X) + ")"
	case *ast.IndexExpr:
		return recvPatchKey(expr.X)
	case *ast.IndexListExpr:
		return recvPatchKey(expr.X)
	case *ast.SelectorExpr:
		return expr.Sel.Name
	default:
		// Source patches are expected to use ordinary named receiver types.
		// Treat unsupported receiver forms as a fail-fast patch authoring error
		// instead of silently leaving the original declaration active.
		panic(fmt.Sprintf("unhandled expression type in recvPatchKey: %T", expr))
	}
}
