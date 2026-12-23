// Package toolchain resolves Go (GOROOT / GOTOOLCHAIN) and native/cross
// toolchains (LLVM, Clang, LLD, platform SDKs, Wasm, and embedded toolchains)
// independently so frontend/IDE consumers never trigger LLVM probing or downloads.
package toolchain

import "github.com/xgo-dev/llgo/target"

// GoOptions configures pure-Go GOROOT / GOTOOLCHAIN discovery (zero LLVM/native probing).
type GoOptions struct {
	GOROOT      string
	GOTOOLCHAIN string // local | auto | go1.X.Y
	CacheDir    string
}

// NativeOptions configures LLVM, Clang, LLD, SDK, Wasm, and embedded toolchain discovery.
type NativeOptions struct {
	Target     *target.Spec
	LLVMConfig string // Explicit llvm-config path (overrides LLGO_LLVM_CONFIG / LLVM_CONFIG)
	CacheDir   string
}

// Options configures combined Go + Native toolchain discovery for full builds.
type Options struct {
	Go     GoOptions
	Native NativeOptions
}

// GoToolchain describes the resolved Go 1.24+ GOROOT and on-demand cgo tool.
type GoToolchain struct {
	GOROOT      string
	Version     string // e.g. "go1.27.4"
	Minor       int    // e.g. 27 (>= 24)
	CgoTool     string // Path to pkg/tool/<os>_<arch>/cgo (located on demand)
	fingerprint [32]byte
}

func (g *GoToolchain) HasCgoTool() bool      { return g.CgoTool != "" }
func (g *GoToolchain) Fingerprint() [32]byte { return g.fingerprint }

// NativeToolchain describes the resolved LLVM/Clang/Linker/SDK binaries.
type NativeToolchain struct {
	LLVMConfig  string
	LLVMVersion string
	Clang       string
	ClangXX     string
	Linker      string // ld64 | ld.lld | lld-link | wasm-ld
	SDKPath     string // Cached macOS SDK / Linux sysroot / Windows SDK
	EspClang    string // Optional Layer-2 Xtensa handoff compiler
	fingerprint [32]byte
}

func (n *NativeToolchain) Fingerprint() [32]byte { return n.fingerprint }

// Set composes a Go toolchain with an optional Native/Cross toolchain.
// Frontend-only consumers (packages, IDE/LSP) use *GoToolchain alone.
type Set struct {
	Go          *GoToolchain
	Native      *NativeToolchain // Nil when only Go frontend resolution was performed
	fingerprint [32]byte
}

func (s *Set) HasNative() bool       { return s.Native != nil }
func (s *Set) Fingerprint() [32]byte { return s.fingerprint }

func (s *Set) GoVersion() string {
	if s.Go == nil {
		return ""
	}
	return s.Go.Version
}

// ResolveGo discovers and fingerprints ONLY the Go toolchain (zero LLVM probing).
func ResolveGo(opts GoOptions) (*GoToolchain, error) {
	panic("not implemented")
}

// ResolveNative discovers and fingerprints ONLY the native/cross LLVM/linker/SDK toolchain.
func ResolveNative(opts NativeOptions) (*NativeToolchain, error) {
	panic("not implemented")
}

// Resolve discovers both Go and Native toolchains for full compilation and linking.
func Resolve(opts Options) (*Set, error) {
	panic("not implemented")
}
