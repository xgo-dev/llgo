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
	if targetsDir != "" {
		baseDir = targetsDir
	} else if isFile {
		baseDir = filepath.Dir(name)
	} else {
		var err error
		baseDir, err = findTargetsDir()
		if err != nil {
			return nil, err
		}
	}

	spec := &Spec{Name: strings.TrimSuffix(filepath.Base(name), ".json")}
	visiting := make(map[string]bool)
	applied := make(map[string]bool)
	var load func(ref string) error
	load = func(ref string) error {
		path := ref
		if !strings.HasSuffix(path, ".json") && !hasPathSeparator(path) {
			path = filepath.Join(baseDir, ref+".json")
		} else if !filepath.IsAbs(path) {
			if _, err := os.Stat(path); err != nil {
				alt := filepath.Join(baseDir, path)
				if _, aerr := os.Stat(alt); aerr == nil {
					path = alt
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
		for _, parent := range j.Inherits {
			if err := load(parent); err != nil {
				return err
			}
		}
		j.ApplyTo(spec)
		applied[absPath] = true
		return nil
	}
	if err := load(name); err != nil {
		return nil, err
	}
	if spec.Triple == "" && spec.GOOS != "" && spec.GOARCH != "" {
		spec.Triple = defaultTriple(spec.GOOS, spec.GOARCH)
	}
	finalizeSpec(spec)
	return spec, nil
}

func findTargetsDir() (string, error) {
	if root := strings.TrimSpace(os.Getenv("LLGO_ROOT")); root != "" {
		cand := filepath.Join(root, "targets")
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			return cand, nil
		}
	}
	if wd, err := os.Getwd(); err == nil {
		cur := wd
		for {
			cand := filepath.Join(cur, "targets")
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				if _, jerr := os.Stat(filepath.Join(cand, "wasi.json")); jerr == nil {
					return cand, nil
				}
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return "", fmt.Errorf("target: could not locate targets/ directory (set LLGO_ROOT or pass explicit JSON path)")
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
	}
	return ""
}

func finalizeSpec(spec *Spec) {
	var caps Caps
	tripleLower := strings.ToLower(spec.Triple)

	// OS / platform classification.
	switch spec.GOOS {
	case "darwin", "ios":
		caps |= CapDarwin | CapMachO | CapDwarfEH | CapNativeGoGC
	case "linux":
		caps |= CapLinux | CapELF | CapDwarfEH | CapNativeGoGC
	case "windows":
		caps |= CapWindows | CapCOFF | CapNativeGoGC
	case "wasip1", "js":
		caps |= CapWasm
	}
	if spec.GOARCH == "wasm" || strings.HasPrefix(tripleLower, "wasm") {
		caps |= CapWasm
	}
	if strings.Contains(tripleLower, "none") || strings.Contains(tripleLower, "unknown-elf") ||
		slices.Contains(spec.BuildTags, "baremetal") {
		caps |= CapEmbedded | CapELF
	}

	// Architecture classification.
	switch {
	case spec.GOARCH == "arm64" || strings.HasPrefix(tripleLower, "aarch64") || strings.HasPrefix(tripleLower, "arm64"):
		caps |= CapAArch64 | CapPreserveMostCC
	case spec.GOARCH == "amd64" || strings.HasPrefix(tripleLower, "x86_64"):
		caps |= CapX86_64 | CapPreserveMostCC
		if !caps.Has(CapWindows) {
			caps |= CapSysVAmd64
		}
	case spec.GOARCH == "386" || strings.HasPrefix(tripleLower, "i386") || strings.HasPrefix(tripleLower, "i686"):
		caps |= CapX86_32
	case strings.HasPrefix(tripleLower, "riscv32"):
		caps |= CapRISCV32
	case strings.HasPrefix(tripleLower, "thumb"):
		caps |= CapThumb
	case strings.HasPrefix(tripleLower, "xtensa"):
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
	case caps.Has(CapX86_32) || caps.Has(CapRISCV32) || caps.Has(CapThumb) || caps.Has(CapXtensa) || spec.GOARCH == "arm":
		ptrSize, wordSize, i64Align = 4, 4, 4
	case strings.HasPrefix(tripleLower, "avr"):
		ptrSize, wordSize, i64Align = 2, 2, 1
	}

	if spec.GC == "" {
		switch {
		case caps.Has(CapEmbedded):
			spec.GC = "tiny"
		case caps.Has(CapWasm):
			spec.GC = "linear"
		default:
			spec.GC = "precise"
		}
	}
	if spec.Scheduler == "" {
		spec.Scheduler = "stackless"
	}

	spec.info = Info{
		PtrSize:  ptrSize,
		WordSize: wordSize,
		I64Align: i64Align,
		Caps:     caps,
	}
}
