package dag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// applySanitizerCFlags returns a cloned Target spec with -fsanitize=address,
// -fsanitize=thread, or -fsanitize=memory appended to CFlags when cfg enables
// ASan, Race, or MSan so sibling native sources and CGo preamble C code
// compile with matching sanitizer instrumentation without mutating shared
// *target.Spec values.
func applySanitizerCFlags(spec *target.Spec, cfg build.Config) *target.Spec {
	if spec == nil || !cfg.SanitizerEnabled() {
		return spec
	}
	cp := *spec
	cp.CFlags = slices.Clone(spec.CFlags)
	if cfg.ASan && !slices.Contains(cp.CFlags, "-fsanitize=address") {
		cp.CFlags = append(cp.CFlags, "-fsanitize=address")
	}
	if cfg.Race && !slices.Contains(cp.CFlags, "-fsanitize=thread") {
		cp.CFlags = append(cp.CFlags, "-fsanitize=thread")
	}
	if cfg.MSan && !slices.Contains(cp.CFlags, "-fsanitize=memory") {
		cp.CFlags = append(cp.CFlags, "-fsanitize=memory")
	}
	return &cp
}

func isClangNativeSource(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".c", ".cc", ".cpp", ".cxx", ".s", ".m", ".mm":
		// Preserve case distinction: lowercase .s is Plan 9 Go asm; uppercase .S is preprocessed native asm.
		if filepath.Ext(path) == ".s" {
			return false
		}
		return true
	default:
		return false
	}
}

func isClangCXXSource(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".cc", ".cpp", ".cxx", ".mm":
		return true
	default:
		return false
	}
}

func isClangXXBinary(path string) bool {
	return strings.Contains(strings.ToLower(filepath.Base(path)), "++")
}

func resolveClangXXFromConfig(configuredClang, resolvedClang string, native *toolchain.NativeToolchain) string {
	findSibling := func(base string) string {
		dir := dirWithAnySep(base)
		if dir == "" {
			return ""
		}
		names := []string{"clang++"}
		if runtime.GOOS == "windows" || strings.HasSuffix(strings.ToLower(base), ".exe") {
			names = []string{"clang++.exe", "clang++"}
		}
		for _, name := range names {
			cand := filepath.Join(dir, name)
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand
			}
		}
		return ""
	}
	if configuredClang != "" {
		if sib := findSibling(resolvedClang); sib != "" {
			return sib
		}
	}
	if native != nil && native.ClangXX != "" {
		return native.ClangXX
	}
	if sib := findSibling(resolvedClang); sib != "" {
		return sib
	}
	if env := strings.TrimSpace(os.Getenv("LLGO_CLANGXX")); env != "" {
		if p, err := exec.LookPath(env); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("clang++"); err == nil {
		return p
	}
	return resolvedClang
}

// nativeUnitCgoFlags returns (cppFlags, langFlags) for a sibling native source,
// matching cmd/go (cmd/go/internal/work/exec.go): cm.cppFlags carries both
// #cgo CPPFLAGS and #cgo pkg-config --cflags so both C and C++ (.cc/.cpp/.cxx/.mm)
// compilations receive shared preprocessor/include/pkg-config flags without
// leaking C-only #cgo CFLAGS (such as -std=c11) into C++ units.
func nativeUnitCgoFlags(cm *cgoPkgMeta, isCXX bool, cxxFlags []string) (cppFlags, langFlags []string) {
	if cm == nil {
		return nil, nil
	}
	if isCXX {
		return cm.cppFlags, cxxFlags
	}
	return cm.cppFlags, cm.cFlags
}

func computeNativeUnitCacheKey(
	compilerPath string,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	pkgPath string,
	pkgDir string,
	srcBase string,
	srcData []byte,
	hdrDigest [32]byte,
	cm *cgoPkgMeta,
	cxxFlags []string,
	isCXX bool,
	debugInfo bool,
	trimPath bool,
	libcFlags []string,
) [32]byte {
	h := sha256.New()
	writeLenStr(h, "llgo-native-unit-v6")
	writeLenStr(h, compilerPath)
	h.Write([]byte{boolByte(isCXX), boolByte(debugInfo), boolByte(trimPath)})
	if trimPath {
		writeLenStr(h, pkgPath)
	}
	if native != nil {
		fp := native.Fingerprint()
		h.Write(fp[:])
	}
	if spec != nil {
		writeLenStr(h, spec.Triple)
		writeLenStr(h, spec.GOOS)
		writeLenStr(h, spec.GOARCH)
		writeLenStr(h, spec.CPU)
		writeLenStr(h, spec.Features)
		writeLenStr(h, spec.TargetABI)
		for _, f := range spec.CFlags {
			writeLenStr(h, f)
		}
	}
	// libc/rtlib include flags resolved from internal/crosscompile: changing
	// the target's libc configuration must recompile native units.
	if len(libcFlags) > 0 {
		writeLenStr(h, "libc-flags")
		for _, f := range libcFlags {
			writeLenStr(h, f)
		}
	}
	writeLenStr(h, pkgDir)
	writeLenStr(h, srcBase)
	srcSum := sha256.Sum256(srcData)
	h.Write(srcSum[:])
	h.Write(hdrDigest[:])
	if cm != nil {
		cppFlags, langFlags := nativeUnitCgoFlags(cm, isCXX, cxxFlags)
		writeLenStr(h, "cpp")
		for _, f := range cppFlags {
			writeLenStr(h, f)
		}
		if isCXX {
			writeLenStr(h, "cxx")
		} else {
			writeLenStr(h, "c")
		}
		for _, f := range langFlags {
			writeLenStr(h, f)
		}
		hSum := sha256.Sum256(cm.exportHeader)
		h.Write(hSum[:])
	}
	var key [32]byte
	h.Sum(key[:0])
	return key
}

func isClangHeaderFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".h", ".hh", ".hpp", ".hxx":
		return true
	default:
		return false
	}
}

func (d *Driver) getOrBuildSiblingNativeObjects(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	node *packages.GraphNode,
	cm *cgoPkgMeta,
	overlay map[string][]byte,
	debugInfo bool,
	trimPath bool,
	disableShrinkWrap bool,
	forceNoLTO bool,
	libcFlags []string,
) ([]ArtifactRef, error) {
	if node == nil || node.IsStd() || node.Scope() != directive.ScopeUser {
		return nil, nil
	}
	siblings := collectSiblingNativeFiles(node, overlay)
	var srcs, hdrs []string
	for _, p := range siblings {
		if isClangNativeSource(p) {
			srcs = append(srcs, p)
		} else if isClangHeaderFile(p) {
			hdrs = append(hdrs, p)
		}
	}
	if len(srcs) == 0 {
		return nil, nil
	}
	slices.Sort(srcs)
	slices.Sort(hdrs)

	clangPath, err := d.resolveClangPath(native)
	if err != nil {
		return nil, err
	}
	if diskCache == nil {
		diskCache = d.diskCache
	}
	var cxxFlags []string
	if cm != nil {
		cxxFlags = cm.cxxFlags
		if len(cxxFlags) == 0 && cm.cgoHash != ([32]byte{}) {
			cxxFlags = loadCachedCgoCXXFlags(diskCache, cm.cgoHash)
		}
	}
	var clangXXPath string
	for _, p := range srcs {
		if isClangCXXSource(p) {
			clangXXPath = resolveClangXXFromConfig(d.clangPath, clangPath, native)
			break
		}
	}

	// Digest sibling header files once (honoring node.SourceOverlay and overlay
	// via readSourceBytes) and track overlay-supplied headers so they are
	// materialized into workDir (ahead of -I node.Dir) before invoking clang.
	type stagedHeader struct {
		name string
		data []byte
	}
	hdrHash := sha256.New()
	var overlayHeaders []stagedHeader
	for _, hp := range hdrs {
		data, rerr := readSourceBytes(hp, node, overlay)
		if rerr != nil {
			continue
		}
		writeLenStr(hdrHash, filepath.Base(hp))
		s := sha256.Sum256(data)
		hdrHash.Write(s[:])
		if _, isOv := lookupOverlay(hp, node, overlay); isOv {
			overlayHeaders = append(overlayHeaders, stagedHeader{name: filepath.Base(hp), data: data})
		}
	}
	var hdrDigest [32]byte
	hdrHash.Sum(hdrDigest[:0])

	refs := make([]ArtifactRef, 0, len(srcs))
	for _, srcPath := range srcs {
		srcData, err := readSourceBytes(srcPath, node, overlay)
		if err != nil {
			return nil, fmt.Errorf("dag: read native source %s: %w", srcPath, err)
		}
		isCXX := isClangCXXSource(srcPath)
		compilerPath := clangPath
		if isCXX {
			compilerPath = clangXXPath
		}
		key := mixNativeShrinkWrapAndNoLTO(computeNativeUnitCacheKey(
			compilerPath, spec, native, node.PkgPath, node.Dir, filepath.Base(srcPath),
			srcData, hdrDigest, cm, cxxFlags, isCXX, debugInfo, trimPath, libcFlags,
		), disableShrinkWrap, forceNoLTO)

		ref, _, err := diskCache.GetOrBuildShared(key, func(workDir string, out io.Writer) error {
			localSrc := filepath.Join(workDir, filepath.Base(srcPath))
			if err := os.WriteFile(localSrc, srcData, 0o644); err != nil {
				return fmt.Errorf("dag: stage native source %s: %w", srcPath, err)
			}
			for _, oh := range overlayHeaders {
				if err := os.WriteFile(filepath.Join(workDir, oh.name), oh.data, 0o644); err != nil {
					return fmt.Errorf("dag: stage overlay header %s: %w", oh.name, err)
				}
			}
			extra := make([]string, 0, 14+len(libcFlags))
			extra = append(extra, "-I", workDir)
			if node.Dir != "" {
				extra = append(extra, "-I", node.Dir)
			}
			// libc headers come after the package's own include dirs so a
			// local header with the same name still wins.
			extra = append(extra, libcFlags...)
			extra = append(extra, d.clangFilePrefixMapFlags(trimPath, node.PkgPath, workDir, node.Dir)...)
			if cm != nil {
				if len(cm.exportHeader) > 0 {
					if err := os.WriteFile(filepath.Join(workDir, "_cgo_export.h"), cm.exportHeader, 0o644); err != nil {
						return fmt.Errorf("dag: write _cgo_export.h: %w", err)
					}
				}
				cppFlags, langFlags := nativeUnitCgoFlags(cm, isCXX, cxxFlags)
				extra = append(extra, cppFlags...)
				extra = append(extra, langFlags...)
			}
			extra = append(extra, nativeDisableShrinkWrapFlags(srcPath, disableShrinkWrap, forceNoLTO)...)
			return compileNativeUnitToObject(ctx, compilerPath, spec, native, localSrc, extra, debugInfo, workDir, out)
		})
		if err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func avrMMCUFlag(spec *target.Spec) string {
	if spec == nil {
		return ""
	}
	cpu := strings.TrimSpace(spec.CPU)
	if cpu == "" || strings.EqualFold(cpu, "generic") {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(spec.Triple)), "avr") {
		return "-mmcu=" + cpu
	}
	return ""
}

// xtensaCPUFlag returns the -mcpu flag an Xtensa target needs for native C
// and assembly units. Xtensa codegen selects the chip (and thus its
// instruction set and ABI) from -mcpu; without it esp32s3.S fails on
// instructions such as `wsr a2, EPC1` / `rsr a0, EXCSAVE1`.
//
// Target features are deliberately not forwarded here: esp-clang rejects
// -mattr=... (and -mllvm -mattr=...) for compile steps; the chip's feature set
// comes from -mcpu, and the linker path adds -mllvm -mattr=... separately.
func xtensaCPUFlag(spec *target.Spec) string {
	if spec == nil {
		return ""
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(spec.Triple)), "xtensa") {
		return ""
	}
	cpu := strings.TrimSpace(spec.CPU)
	if cpu == "" || strings.EqualFold(cpu, "generic") {
		return ""
	}
	return "-mcpu=" + cpu
}

func isAsmAllowedTargetCFlag(f string) bool {
	if f == "" {
		return false
	}
	if strings.HasPrefix(f, "-f") || strings.HasPrefix(f, "-std=") || strings.HasPrefix(f, "-O") {
		return false
	}
	if strings.HasPrefix(f, "-W") && !strings.HasPrefix(f, "-Wa,") {
		return false
	}
	return true
}

func buildNativeUnitClangArgs(
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	srcPath string,
	objPath string,
	extraFlags []string,
	debugInfo bool,
) []string {
	isAsm := strings.EqualFold(filepath.Ext(srcPath), ".s")
	args := make([]string, 0, 16+len(extraFlags))
	if !isAsm {
		args = append(args, "-O2")
	}
	args = append(args, "-c", "-o", objPath)
	if debugInfo {
		args = append(args, "-g")
	}
	if !isAsm && spec != nil && spec.UsesDwarfEH() {
		// Emit unwind tables so Go panics raised in C callbacks cleanly unwind
		// through native C frames back to outer Go recover() handlers.
		args = append(args, "-funwind-tables")
	}
	if spec != nil && spec.Triple != "" {
		triple := spec.Triple
		if strings.EqualFold(triple, "xtensa") {
			cpu := strings.ToLower(strings.TrimSpace(spec.CPU))
			if strings.HasPrefix(cpu, "esp") {
				triple = "xtensa-" + cpu + "-elf"
			} else {
				triple = "xtensa-esp32-elf"
			}
		}
		args = append(args, "--target="+triple)
	}
	if mmcu := avrMMCUFlag(spec); mmcu != "" {
		args = append(args, mmcu)
	} else if spec != nil && spec.IsBareMetal() {
		if cpu := strings.TrimSpace(spec.CPU); cpu != "" && !strings.EqualFold(cpu, "generic") &&
			!strings.HasPrefix(strings.ToLower(spec.Triple), "i386") &&
			!strings.HasPrefix(strings.ToLower(spec.Triple), "x86_64") {
			args = append(args, "-mcpu="+cpu)
		}
	}
	if mcpu := xtensaCPUFlag(spec); mcpu != "" {
		args = append(args, mcpu)
	}
	if spec != nil && spec.IsBareMetal() {
		if !isAsm {
			args = append(args, "-ffreestanding", "-ffunction-sections", "-fdata-sections")
		}
		if abi := strings.TrimSpace(spec.TargetABI); abi != "" {
			args = append(args, "-mabi="+abi)
		}
	}
	if spec != nil && len(spec.CFlags) > 0 {
		for _, f := range spec.CFlags {
			if isAsm && !isAsmAllowedTargetCFlag(f) {
				continue
			}
			args = append(args, f)
		}
	}
	if native != nil && native.SDKPath != "" {
		if spec != nil && spec.IsDarwin() {
			args = append(args, "-isysroot", native.SDKPath)
		} else {
			args = append(args, "--sysroot="+native.SDKPath)
		}
	}
	args = append(args, extraFlags...)
	args = append(args, srcPath)
	return args
}

func compileNativeUnitToObject(
	ctx context.Context,
	compilerPath string,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	srcPath string,
	extraFlags []string,
	debugInfo bool,
	workDir string,
	out io.Writer,
) error {
	objPath := filepath.Join(workDir, filepath.Base(srcPath)+".o")
	args := buildNativeUnitClangArgs(spec, native, srcPath, objPath, extraFlags, debugInfo)
	if isClangCXXSource(srcPath) && !isClangXXBinary(compilerPath) {
		args = append([]string{"--driver-mode=g++"}, args...)
	}

	cmd := exec.CommandContext(ctx, compilerPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("dag: compile native source %s (%s) failed: %w\n%s", filepath.Base(srcPath), compilerPath, err, msg)
		}
		return fmt.Errorf("dag: compile native source %s (%s) failed: %w", filepath.Base(srcPath), compilerPath, err)
	}
	f, err := os.Open(objPath)
	if err != nil {
		return fmt.Errorf("dag: open compiled native object: %w", err)
	}
	defer f.Close()
	if _, err := io.Copy(out, f); err != nil {
		return fmt.Errorf("dag: stream compiled native object: %w", err)
	}
	return nil
}
