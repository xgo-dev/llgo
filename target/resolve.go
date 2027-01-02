package target

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Resolve builds a canonical Spec from GOOS/GOARCH or a named target/JSON path.
// When namedTarget is empty, goos and goarch default to runtime.GOOS/GOARCH.
// When namedTarget is non-empty, it is resolved as a JSON file path or as
// <targetsDir>/<namedTarget>.json with full multi-inheritance expansion.
func Resolve(goos, goarch, namedTarget string) (*Spec, error) {
	return ResolveWithTargetsDir(goos, goarch, namedTarget, "")
}

// ResolveWithTargetsDir resolves a target Spec using an explicit targets
// directory (or auto-discovers the repository's targets/ directory when empty).
func ResolveWithTargetsDir(goos, goarch, namedTarget, targetsDir string) (*Spec, error) {
	if strings.TrimSpace(namedTarget) != "" {
		return resolveNamed(strings.TrimSpace(namedTarget), targetsDir)
	}
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	spec := &Spec{
		Name:   goos + "/" + goarch,
		GOOS:   goos,
		GOARCH: goarch,
		Triple: defaultTriple(goos, goarch),
	}
	if spec.Triple == "" {
		return nil, fmt.Errorf("target: unsupported GOOS/GOARCH %s/%s", goos, goarch)
	}
	finalizeSpec(spec)
	return spec, nil
}

func hasPathSeparator(p string) bool {
	return filepath.IsAbs(p) || strings.ContainsAny(p, `/\`)
}

func resolveNamed(name, targetsDir string) (*Spec, error) {
	isFile := strings.HasSuffix(name, ".json") || hasPathSeparator(name)
	var baseDir string
	var resolvedTargetsDir string
	if targetsDir != "" {
		baseDir = targetsDir
		resolvedTargetsDir = targetsDir
	} else if isFile {
		baseDir = filepath.Dir(name)
	} else {
		var err error
		baseDir, err = findTargetsDir()
		if err != nil {
			if preset, ok := BuiltinPreset(name); ok {
				return preset, nil
			}
			return nil, err
		}
		resolvedTargetsDir = baseDir
	}

	if !isFile {
		cand := filepath.Join(baseDir, name+".json")
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			if preset, ok := BuiltinPreset(name); ok {
				return preset, nil
			}
		}
	}

	spec := &Spec{Name: strings.TrimSuffix(filepath.Base(name), ".json")}
	visiting := make(map[string]bool)
	applied := make(map[string]bool)
	var load func(ref, fromDir string) error
	load = func(ref, fromDir string) error {
		path := ref
		if !strings.HasSuffix(path, ".json") && !hasPathSeparator(path) {
			var cand string
			if fromDir != "" {
				sibling := filepath.Join(fromDir, ref+".json")
				if _, err := os.Stat(sibling); err == nil {
					cand = sibling
				}
			}
			if cand == "" {
				cand = filepath.Join(baseDir, ref+".json")
				if _, err := os.Stat(cand); err != nil && isFile && targetsDir == "" {
					if fallbackDir, ferr := findTargetsDir(); ferr == nil {
						alt := filepath.Join(fallbackDir, ref+".json")
						if _, aerr := os.Stat(alt); aerr == nil {
							cand = alt
							if resolvedTargetsDir == "" {
								resolvedTargetsDir = fallbackDir
							}
						}
					}
				}
			}
			path = cand
		} else if !filepath.IsAbs(path) {
			if _, err := os.Stat(path); err != nil {
				if fromDir != "" {
					alt := filepath.Join(fromDir, path)
					if _, aerr := os.Stat(alt); aerr == nil {
						path = alt
					}
				}
				if _, err := os.Stat(path); err != nil {
					alt := filepath.Join(baseDir, path)
					if _, aerr := os.Stat(alt); aerr == nil {
						path = alt
					}
				}
			}
		}
		absPath, err := filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("target: resolve %q: %w", ref, err)
		}
		if visiting[absPath] {
			return fmt.Errorf("target: cyclic target inheritance at %s", absPath)
		}
		if applied[absPath] {
			return nil
		}
		visiting[absPath] = true
		defer delete(visiting, absPath)

		raw, err := os.ReadFile(absPath)
		if err != nil {
			return fmt.Errorf("target: read %q (%s): %w", ref, absPath, err)
		}
		j, err := DecodeJSON(raw)
		if err != nil {
			return fmt.Errorf("target: decode %s: %w", absPath, err)
		}
		parentFromDir := filepath.Dir(absPath)
		for _, parent := range j.Inherits {
			if err := load(parent, parentFromDir); err != nil {
				return err
			}
		}
		j.ApplyTo(spec)
		applied[absPath] = true
		return nil
	}
	if err := load(name, ""); err != nil {
		return nil, err
	}
	if resolvedTargetsDir != "" {
		if absTargets, err := filepath.Abs(resolvedTargetsDir); err == nil {
			rootCand := filepath.Dir(filepath.Clean(absTargets))
			if IsValidLLGORoot(rootCand) {
				spec.rootDir = rootCand
			}
		}
	}
	if spec.Triple == "" && spec.GOOS != "" && spec.GOARCH != "" {
		spec.Triple = defaultTriple(spec.GOOS, spec.GOARCH)
	}
	finalizeSpec(spec)
	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("target: invalid target %q: %w", spec.Name, err)
	}
	return spec, nil
}

// ListNamedTargets returns the sorted list of named JSON targets available in
// targetsDir (or in the auto-discovered targets/ directory when targetsDir is empty).
func ListNamedTargets(targetsDir string) ([]string, error) {
	dir := strings.TrimSpace(targetsDir)
	if dir == "" {
		var err error
		dir, err = findTargetsDir()
		if err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("target: read targets directory %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		names = append(names, strings.TrimSuffix(entry.Name(), ".json"))
	}
	slices.Sort(names)
	return names, nil
}

var executablePath = os.Executable

// IsValidLLGORoot reports whether dir is a valid LLGo root containing a
// targets/wasi.json file.
func IsValidLLGORoot(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	return hasTargetsMarker(filepath.Join(dir, "targets"))
}

func hasTargetsMarker(dir string) bool {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return false
	}
	wasi, err := os.Stat(filepath.Join(dir, "wasi.json"))
	return err == nil && !wasi.IsDir()
}

func findLLGORootFromExecutable(exe string) string {
	exe = strings.TrimSpace(exe)
	if exe == "" {
		return ""
	}
	candidates := []string{exe}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" && resolved != exe {
		candidates = append(candidates, resolved)
	}
	for _, path := range candidates {
		exeDir := filepath.Dir(path)
		for _, root := range []string{filepath.Dir(exeDir), exeDir} {
			if IsValidLLGORoot(root) {
				return root
			}
		}
	}
	return ""
}

// ResolveLLGORoot locates the LLGo root directory (containing targets/wasi.json)
// by checking LLGO_ROOT, the current executable's installation layout (following
// symlinks), walking upward from the current working directory, and finally
// falling back to the embedded targets/ cache.
// Invalid LLGO_ROOT values are ignored so callers and target resolution agree.
func ResolveLLGORoot() string {
	return ResolveLLGORootWith(executablePath)
}

// ResolveLLGORootWith behaves like ResolveLLGORoot using exePath to locate the
// running executable (defaulting to os.Executable when nil).
func ResolveLLGORootWith(exePath func() (string, error)) string {
	if root := strings.TrimSpace(os.Getenv("LLGO_ROOT")); IsValidLLGORoot(root) {
		return root
	}
	if exePath == nil {
		exePath = os.Executable
	}
	if exe, err := exePath(); err == nil {
		if root := findLLGORootFromExecutable(exe); root != "" {
			return root
		}
	}
	if wd, err := os.Getwd(); err == nil {
		cur := wd
		for {
			if IsValidLLGORoot(cur) {
				return cur
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return ResolveEmbeddedLLGORoot()
}

func findTargetsDir() (string, error) {
	if root := ResolveLLGORoot(); root != "" {
		return filepath.Join(root, "targets"), nil
	}
	return "", fmt.Errorf("target: could not locate targets/ directory (set LLGO_ROOT or pass explicit JSON path)")
}

// EffectiveTriple returns the canonical LLVM target triple for s.
// If s.Triple is explicitly populated, it is returned trimmed; otherwise a
// canonical triple is synthesized from GOOS, GOARCH, WasmProfile, WasmProvider,
// and BuildTags.
func (s *Spec) EffectiveTriple() string {
	if s == nil {
		return ""
	}
	if t := strings.TrimSpace(s.Triple); t != "" {
		return t
	}
	goos := strings.ToLower(strings.TrimSpace(s.GOOS))
	goarch := strings.ToLower(strings.TrimSpace(s.GOARCH))
	wasmProfile := strings.ToLower(strings.TrimSpace(s.WasmProfile))
	isWasm64 := wasmProfile == "j64" || wasmProfile == "w64" || goarch == "wasm64" ||
		slices.Contains(s.BuildTags, "llgo.wasm.emscripten.memory64")
	isEmsc := strings.EqualFold(strings.TrimSpace(s.WasmProvider), "emscripten") ||
		slices.Contains(s.BuildTags, "llgo.wasm.emscripten") ||
		slices.Contains(s.BuildTags, "llgo.wasm.emscripten.memory64")

	switch goos {
	case "wasip1", "wasi":
		if goarch == "" || goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" {
			if isWasm64 {
				return "wasm64-unknown-wasip1"
			}
			return "wasm32-unknown-wasip1"
		}
	case "js", "wasm":
		if goarch == "" || goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" {
			arch := "wasm32"
			if isWasm64 {
				arch = "wasm64"
			}
			if isEmsc {
				return arch + "-unknown-emscripten"
			}
			return arch + "-unknown-unknown"
		}
	case "ios":
		switch goarch {
		case "arm64", "aarch64":
			return "arm64-apple-ios15.0.0"
		case "amd64", "x86_64":
			return "x86_64-apple-ios15.0.0-simulator"
		}
	case "linux":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-unknown-linux-gnu"
		case "arm64", "aarch64":
			return "aarch64-unknown-linux-gnu"
		case "386", "x86":
			return "i686-unknown-linux-gnu"
		case "arm":
			return "armv7-unknown-linux-gnueabihf"
		case "riscv64":
			return "riscv64-unknown-linux-gnu"
		case "riscv32":
			return "riscv32-unknown-linux-gnu"
		}
	case "darwin":
		switch goarch {
		case "arm64", "aarch64":
			return "aarch64-apple-macosx"
		case "amd64", "x86_64":
			return "x86_64-apple-macosx"
		}
	case "windows":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-pc-windows-msvc"
		case "arm64", "aarch64":
			return "aarch64-pc-windows-msvc"
		case "386", "x86":
			return "i686-pc-windows-msvc"
		}
	case "freebsd":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-unknown-freebsd"
		case "arm64", "aarch64":
			return "aarch64-unknown-freebsd"
		case "386", "x86":
			return "i386-unknown-freebsd"
		}
	case "netbsd", "openbsd":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-unknown-" + goos
		case "arm64", "aarch64":
			return "aarch64-unknown-" + goos
		}
	case "android":
		switch goarch {
		case "arm64", "aarch64":
			return "aarch64-linux-android"
		case "amd64", "x86_64":
			return "x86_64-linux-android"
		case "arm":
			return "armv7a-linux-androideabi"
		case "386", "x86":
			return "i686-linux-android"
		}
	case "none", "baremetal":
		switch goarch {
		case "arm":
			return "arm-none-eabi"
		case "thumb":
			return "thumbv7em-none-eabihf"
		case "arm64", "aarch64":
			return "aarch64-unknown-none-elf"
		case "riscv32":
			return "riscv32-unknown-none-elf"
		case "riscv64":
			return "riscv64-unknown-none-elf"
		case "avr":
			return "avr-unknown-unknown"
		case "xtensa":
			return "xtensa-esp32-elf"
		}
	}
	if goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" {
		if isWasm64 {
			return "wasm64-unknown-unknown"
		}
		return "wasm32-unknown-unknown"
	}
	return ""
}

func defaultTriple(goos, goarch string) string {
	switch goos {
	case "darwin":
		switch goarch {
		case "arm64":
			return "aarch64-apple-macosx"
		case "amd64":
			return "x86_64-apple-macosx"
		}
	case "linux":
		switch goarch {
		case "amd64":
			return "x86_64-unknown-linux-gnu"
		case "arm64":
			return "aarch64-unknown-linux-gnu"
		case "386":
			return "i686-unknown-linux-gnu"
		case "arm":
			return "armv7-unknown-linux-gnueabihf"
		case "riscv64":
			return "riscv64-unknown-linux-gnu"
		}
	case "windows":
		switch goarch {
		case "amd64":
			return "x86_64-pc-windows-msvc"
		case "arm64":
			return "aarch64-pc-windows-msvc"
		case "386":
			return "i686-pc-windows-msvc"
		}
	case "wasip1":
		if goarch == "wasm" {
			return "wasm32-unknown-wasip1"
		}
	case "js":
		if goarch == "wasm" {
			return "wasm32-unknown-emscripten"
		}
	case "freebsd":
		switch goarch {
		case "amd64":
			return "x86_64-unknown-freebsd"
		case "arm64":
			return "aarch64-unknown-freebsd"
		}
	case "none", "baremetal":
		switch goarch {
		case "arm":
			return "arm-none-eabi"
		case "thumb":
			return "thumbv7em-none-eabihf"
		case "arm64", "aarch64":
			return "aarch64-unknown-none-elf"
		case "riscv32":
			return "riscv32-unknown-none-elf"
		case "riscv64":
			return "riscv64-unknown-none-elf"
		case "avr":
			return "avr-unknown-unknown"
		case "xtensa":
			return "xtensa-esp32-elf"
		}
	}
	return ""
}

func finalizeSpec(spec *Spec) {
	var caps Caps
	tripleLower := strings.ToLower(spec.Triple)
	goosLower := strings.ToLower(spec.GOOS)
	goarchLower := strings.ToLower(spec.GOARCH)

	// OS / platform classification.
	switch goosLower {
	case "darwin", "ios":
		caps |= CapDarwin | CapMachO | CapDwarfEH | CapNativeGoGC
	case "linux":
		caps |= CapLinux | CapELF | CapDwarfEH | CapNativeGoGC
	case "freebsd", "netbsd", "openbsd":
		caps |= CapELF | CapDwarfEH | CapNativeGoGC
	case "windows":
		caps |= CapWindows | CapCOFF | CapNativeGoGC
	case "wasip1", "js":
		caps |= CapWasm
	case "none", "baremetal":
		caps |= CapEmbedded | CapELF
	case "":
		switch {
		case strings.Contains(tripleLower, "darwin") || strings.Contains(tripleLower, "macosx") || strings.Contains(tripleLower, "ios"):
			caps |= CapDarwin | CapMachO | CapDwarfEH | CapNativeGoGC
		case strings.Contains(tripleLower, "windows") || strings.Contains(tripleLower, "mingw"):
			caps |= CapWindows | CapCOFF | CapNativeGoGC
		case strings.Contains(tripleLower, "linux"):
			caps |= CapLinux | CapELF | CapDwarfEH | CapNativeGoGC
		case strings.Contains(tripleLower, "freebsd") || strings.Contains(tripleLower, "netbsd") || strings.Contains(tripleLower, "openbsd"):
			caps |= CapELF | CapDwarfEH | CapNativeGoGC
		}
	}
	if goarchLower == "wasm" || goarchLower == "wasm32" || goarchLower == "wasm64" || strings.HasPrefix(tripleLower, "wasm") {
		caps |= CapWasm
	}
	if !caps.Has(CapWasm) && isBareMetalSpec(spec.Triple, spec.GOOS, spec.Libc, spec.BuildTags) {
		caps |= CapEmbedded | CapELF
	}
	// Bare-metal embedded targets never use host OS syscalls or DWARF libunwind EH,
	// even when legacy TinyGo board JSONs carry "goos": "linux" alongside "baremetal".
	if caps.Has(CapEmbedded) && !caps.Has(CapWasm) {
		caps &^= CapLinux | CapDarwin | CapWindows | CapMachO | CapCOFF | CapDwarfEH | CapNativeGoGC
	}

	// Architecture classification.
	switch {
	case goarchLower == "arm64" || goarchLower == "aarch64" || strings.HasPrefix(tripleLower, "aarch64") || strings.HasPrefix(tripleLower, "arm64"):
		caps |= CapAArch64
		if !caps.Has(CapEmbedded) {
			caps |= CapPreserveMostCC
		}
	case goarchLower == "amd64" || goarchLower == "x86_64" || strings.HasPrefix(tripleLower, "x86_64"):
		caps |= CapX86_64
		if !caps.Has(CapEmbedded) {
			caps |= CapPreserveMostCC
		}
		if !caps.Has(CapWindows) {
			caps |= CapSysVAmd64
		}
	case goarchLower == "386" || goarchLower == "x86" || strings.HasPrefix(tripleLower, "i386") || strings.HasPrefix(tripleLower, "i686"):
		caps |= CapX86_32
	case goarchLower == "riscv32" || strings.HasPrefix(tripleLower, "riscv32"):
		caps |= CapRISCV32
	case goarchLower == "thumb" || strings.HasPrefix(tripleLower, "thumb"):
		caps |= CapThumb
	case goarchLower == "xtensa" || strings.HasPrefix(tripleLower, "xtensa"):
		caps |= CapXtensa
	}

	// Canonical ABI widths.
	var ptrSize, wordSize, i64Align int64 = 8, 8, 8
	switch {
	case caps.Has(CapWasm):
		// Wasm32 (W32/J32) uses 4-byte physical pointers with 8-byte Go pointer
		// storage words; Wasm64 (J64) uses 8-byte physical pointers and words.
		if strings.HasPrefix(tripleLower, "wasm64") ||
			slices.Contains(spec.BuildTags, "llgo.wasm.emscripten.memory64") ||
			spec.WasmProfile == "j64" {
			ptrSize, wordSize, i64Align = 8, 8, 8
		} else {
			ptrSize, wordSize, i64Align = 4, 8, 8
		}
	case goarchLower == "avr" || strings.HasPrefix(tripleLower, "avr"):
		// Go spec mandates int/uint to be 32 or 64 bits (WordSize=4), while AVR
		// uses 16-bit physical pointers (PtrSize=2) and 1-byte scalar alignment.
		ptrSize, wordSize, i64Align = 2, 4, 1
	case strings.HasPrefix(tripleLower, "riscv64") ||
		strings.HasPrefix(tripleLower, "aarch64") ||
		strings.HasPrefix(tripleLower, "arm64") ||
		strings.HasPrefix(tripleLower, "x86_64"):
		ptrSize, wordSize, i64Align = 8, 8, 8
	case caps.Has(CapX86_32) || caps.Has(CapRISCV32) || caps.Has(CapThumb) || caps.Has(CapXtensa) || goarchLower == "arm":
		ptrSize, wordSize, i64Align = 4, 4, 4
	}

	if spec.GC == "" {
		switch {
		case caps.Has(CapEmbedded) && !caps.Has(CapWasm):
			spec.GC = "none"
		case caps.Has(CapWasm):
			spec.GC = "linear"
		default:
			spec.GC = "precise"
		}
	} else if ptrSize == 2 && caps.Has(CapEmbedded) && strings.EqualFold(strings.TrimSpace(spec.GC), "conservative") {
		// 16-bit bare-metal MCUs (AVR) cannot host the multi-P M:N scheduler
		// tables (>64 KiB) pulled in by conservative/compact GC; normalize
		// legacy board JSONs to the bump-allocator bare-metal runtime.
		spec.GC = "none"
	}
	if strings.EqualFold(strings.TrimSpace(spec.GC), "bdwgc") && !slices.Contains(spec.BuildTags, "llgo_bdwgc") {
		spec.BuildTags = append(spec.BuildTags, "llgo_bdwgc")
	}
	if spec.Scheduler == "" {
		if caps.Has(CapEmbedded) && !caps.Has(CapWasm) {
			gcLower := strings.ToLower(strings.TrimSpace(spec.GC))
			if gcLower == "" || gcLower == "none" || gcLower == "nogc" || gcLower == "bump" || gcLower == "leaking" {
				spec.Scheduler = "none"
			} else {
				spec.Scheduler = "cooperative"
			}
		} else {
			spec.Scheduler = "stackless"
		}
	}

	// LLVM DataLayout ABI alignment for i64/f64 (differs from Go's I64Align on
	// 32-bit targets whose LLVM DataLayout specifies i64:64 / f64:64:64, such as
	// ARM32, Windows 386, Thumb, RISC-V 32, and Xtensa).
	llvmI64Align := int64(8)
	switch {
	case ptrSize == 2:
		llvmI64Align = 1
	case caps.Has(CapX86_32) && !caps.Has(CapWindows):
		llvmI64Align = 4
	}

	spec.info = Info{
		PtrSize:      ptrSize,
		WordSize:     wordSize,
		I64Align:     i64Align,
		LLVMI64Align: llvmI64Align,
		Caps:         caps,
	}
}
