// Package toolchain resolves Go (GOROOT / GOTOOLCHAIN) and native/cross
// toolchains (LLVM, Clang, LLD, platform SDKs, Wasm, and embedded toolchains)
// independently so frontend/IDE consumers never trigger LLVM probing or downloads.
package toolchain

import (
	"crypto/sha256"
	"fmt"

	"github.com/xgo-dev/llgo/target"
)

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
	// Clang optionally anchors discovery on a specific clang executable when
	// neither LLVMConfig nor LLGO_LLVM_CONFIG/LLVM_CONFIG is set. Symlinks on
	// the clang binary itself are dereferenced via anchorDirForClang to locate
	// its bin directory, and clang's upstream LLVM major version (plus Apple
	// clang identity) is probed. Resolution selects that clang binary, accepts
	// anchorDir siblings directly (including a sibling llvm-config without a
	// major comparison, plus clang++ and linkers in anchorDir or the adopted
	// llvm-config's bindir), accepts non-LLD custom Target.Linker names, native
	// macOS ld64, and ELF-host system ld directly, and major-filters broader
	// well-known/PATH fallbacks (llvm-config, clang++, and LLD-named linkers
	// including ld.lld/lld-link/wasm-ld/ld64.lld even when named by
	// Target.Linker) whenever clang reports an upstream LLVM major. Positively
	// detected Apple clang skips llvm-config fallback while allowing unfiltered
	// clang++/LLD fallbacks (recording "apple-clang-<ver> (<build>)" in
	// LLVMVersion for cache fingerprinting); failed/unparseable clang probes
	// stay sibling-only for auto-discovered llvm-config/clang++/LLD fallbacks,
	// while explicit non-LLD Target.Linker, native macOS ld64, and ELF-host
	// system ld still apply.
	Clang    string
	CacheDir string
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

func (g *GoToolchain) HasCgoTool() bool {
	if g == nil {
		return false
	}
	return g.CgoTool != ""
}

func (g *GoToolchain) Fingerprint() [32]byte {
	if g == nil {
		return [32]byte{}
	}
	return g.fingerprint
}

// NativeToolchain describes the resolved LLVM/Clang/Linker/SDK binaries.
type NativeToolchain struct {
	LLVMConfig  string
	LLVMVersion string
	Clang       string
	ClangXX     string
	Linker      string // ld64 | ld.lld | lld-link | wasm-ld | ld | custom Target.Linker
	SDKPath     string // Cached macOS SDK / Linux sysroot / Windows SDK
	EspClang    string // Optional Xtensa handoff compiler
	LibLTO      string // Optional Darwin libLTO.dylib matching Clang for Apple ld64 LTO
	fingerprint [32]byte
}

func (n *NativeToolchain) Fingerprint() [32]byte {
	if n == nil {
		return [32]byte{}
	}
	return n.fingerprint
}

// Set composes a Go toolchain with an optional Native/Cross toolchain.
// Frontend-only consumers (packages, IDE/LSP) use *GoToolchain alone.
type Set struct {
	Go          *GoToolchain
	Native      *NativeToolchain // Nil when only Go frontend resolution was performed
	fingerprint [32]byte
}

func (s *Set) HasNative() bool { return s != nil && s.Native != nil }

func (s *Set) Fingerprint() [32]byte {
	if s == nil {
		return [32]byte{}
	}
	return s.fingerprint
}

func (s *Set) GoVersion() string {
	if s == nil || s.Go == nil {
		return ""
	}
	return s.Go.Version
}

// Resolve discovers both Go and Native toolchains for full compilation and linking.
func Resolve(opts Options) (*Set, error) {
	goTC, err := ResolveGo(opts.Go)
	if err != nil {
		return nil, err
	}
	nativeTC, err := ResolveNative(opts.Native)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write([]byte("llgo-toolchain-set-v1\x00"))
	gf := goTC.Fingerprint()
	nf := nativeTC.Fingerprint()
	h.Write(gf[:])
	h.Write(nf[:])
	var fp [32]byte
	h.Sum(fp[:0])
	return &Set{
		Go:          goTC,
		Native:      nativeTC,
		fingerprint: fp,
	}, nil
}

func writeHashField(h interface{ Write([]byte) (int, error) }, key, val string) {
	fmt.Fprintf(h, "%s=%d:%s\x00", key, len(val), val)
}
