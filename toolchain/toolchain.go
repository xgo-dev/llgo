// Package toolchain resolves Go (GOROOT / GOTOOLCHAIN) and native/cross
// toolchains (LLVM, Clang, LLD, platform SDKs, Wasm, and embedded toolchains)
// with checksum-verified fetching and deterministic cache fingerprinting.
package toolchain

import "github.com/xgo-dev/llgo/target"

// Options configures toolchain discovery and optional locked downloading.
type Options struct {
	Target      *target.Spec
	GOROOT      string
	GOTOOLCHAIN string // local | auto | go1.X.Y
	LLVMConfig  string // Explicit llvm-config path (overrides LLGO_LLVM_CONFIG / LLVM_CONFIG)
	CacheDir    string
}

// GoToolchain describes the resolved Go 1.24+ GOROOT and on-demand cgo tool.
type GoToolchain struct {
	GOROOT  string
	Version string // e.g. "go1.27.4"
	Minor   int    // e.g. 27 (>= 24)
	CgoTool string // Path to pkg/tool/<os>_<arch>/cgo (located on demand)
}

func (g *GoToolchain) HasCgoTool() bool { return g.CgoTool != "" }

// NativeToolchain describes the resolved LLVM/Clang/Linker/SDK binaries.
type NativeToolchain struct {
	LLVMConfig  string
	LLVMVersion string
	Clang       string
	ClangXX     string
	Linker      string // ld64 | ld.lld | lld-link | wasm-ld
	SDKPath     string // Cached macOS SDK / Linux sysroot / Windows SDK
	EspClang    string // Optional Layer-2 Xtensa handoff compiler
}

// Set is a frozen, fingerprinted toolchain configuration used across all cache keys.
type Set struct {
	Go          GoToolchain
	Native      NativeToolchain
	fingerprint [32]byte
}

func (s *Set) Fingerprint() [32]byte { return s.fingerprint }
func (s *Set) GoVersion() string     { return s.Go.Version }

// Resolve discovers and fingerprints the required Go and native/cross toolchains.
func Resolve(opts Options) (*Set, error) {
	panic("not implemented")
}
