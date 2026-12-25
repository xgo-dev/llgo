package llvm

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

const (
	backendID       = "llvm-ir"
	adapterVersion  = "v1"
	emitterRevision = "llvm22-textual-ir-v4"
)

// Config configures the pure-Go textual LLVM IR backend adapter.
type Config struct {
	// ClangPath optionally specifies the clang executable used for EmitObject
	// and EmitBitcode. When empty, New checks LLGO_CLANG and then searches PATH.
	// EmitIR requires no external binary and succeeds even when clang is absent.
	ClangPath string

	// ExtraArgs specifies additional flags appended to clang invocations.
	ExtraArgs []string

	// TempDir optionally overrides the directory used for short-lived compiler
	// output files (defaults to os.TempDir()).
	TempDir string
}

// Backend translates verified lir.CGU units into LLVM 22 textual IR, native
// object files (.o), or LLVM bitcode (.bc) with zero CGo dependencies.
type Backend struct {
	clangPath    string
	clangVersion string
	clangMajor   int
	clangIsApple bool
	extraArgs    []string
	tempDir      string
	fingerprint  [32]byte
	closed       atomic.Bool
}

var (
	_ backend.Backend    = (*Backend)(nil)
	_ backend.IRCompiler = (*Backend)(nil)
)

// New creates a pure-Go textual LLVM IR backend adapter.
// If cfg.ClangPath is explicitly set and cannot be located, New returns an error.
// If cfg.ClangPath is empty and clang is not on PATH, New still succeeds so
// EmitIR works everywhere without an installed LLVM toolchain.
func New(cfg Config) (*Backend, error) {
	clangPath, err := discoverClang(cfg.ClangPath)
	if err != nil {
		return nil, err
	}

	clangVersion := "none"
	var clangMajor int
	var clangIsApple bool
	if clangPath != "" {
		clangVersion = probeClangVersion(clangPath)
		clangMajor, clangIsApple = parseClangMajorVersion(clangVersion)
	}

	extra := slices.Clone(cfg.ExtraArgs)
	b := &Backend{
		clangPath:    clangPath,
		clangVersion: clangVersion,
		clangMajor:   clangMajor,
		clangIsApple: clangIsApple,
		extraArgs:    extra,
		tempDir:      cfg.TempDir,
		fingerprint:  computeFingerprint(clangVersion, extra),
	}
	return b, nil
}

// probeWellKnownWindowsClang controls whether discoverClang falls back to
// well-known Windows LLVM installation directories when clang is absent from
// PATH. Tests may temporarily disable it via SetProbeWellKnownWindowsClangForTest.
var probeWellKnownWindowsClang = true

func discoverClang(explicit string) (string, error) {
	if explicit != "" {
		resolved, err := exec.LookPath(explicit)
		if err != nil {
			return "", fmt.Errorf("llvm: configured clang %q not found: %w", explicit, err)
		}
		return resolved, nil
	}
	if env := strings.TrimSpace(os.Getenv("LLGO_CLANG")); env != "" {
		resolved, err := exec.LookPath(env)
		if err != nil {
			return "", fmt.Errorf("llvm: LLGO_CLANG %q not found: %w", env, err)
		}
		return resolved, nil
	}
	if resolved, err := exec.LookPath("clang"); err == nil {
		return resolved, nil
	}
	if runtime.GOOS == "windows" && probeWellKnownWindowsClang {
		for _, cand := range wellKnownWindowsClangPaths(os.Getenv) {
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand, nil
			}
		}
	}
	return "", nil
}

func wellKnownWindowsClangPaths(getenv func(string) string) []string {
	if getenv == nil {
		getenv = os.Getenv
	}
	joinWin := func(elems ...string) string {
		parts := make([]string, 0, len(elems))
		for i, e := range elems {
			e = strings.ReplaceAll(e, "/", `\`)
			if i == 0 {
				e = strings.TrimRight(e, `\`)
			} else {
				e = strings.Trim(e, `\`)
			}
			if e != "" {
				parts = append(parts, e)
			}
		}
		return strings.Join(parts, `\`)
	}
	var out []string
	add := func(p string) {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	pf := strings.TrimSpace(getenv("ProgramFiles"))
	if pf == "" {
		pf = `C:\Program Files`
	}
	add(joinWin(pf, "LLVM", "bin", "clang.exe"))
	if pf86 := strings.TrimSpace(getenv("ProgramFiles(x86)")); pf86 != "" {
		add(joinWin(pf86, "LLVM", "bin", "clang.exe"))
	}
	if home := strings.TrimSpace(getenv("USERPROFILE")); home != "" {
		add(joinWin(home, "scoop", "apps", "llvm", "current", "bin", "clang.exe"))
		add(joinWin(home, "scoop", "shims", "clang.exe"))
	}
	if pd := strings.TrimSpace(getenv("ProgramData")); pd != "" {
		add(joinWin(pd, "chocolatey", "bin", "clang.exe"))
	}
	if msys := strings.TrimSpace(getenv("MSYS2_ROOT")); msys != "" {
		add(joinWin(msys, "clang64", "bin", "clang.exe"))
		add(joinWin(msys, "clangarm64", "bin", "clang.exe"))
	}
	return out
}

func parseClangMajorVersion(verLine string) (major int, isApple bool) {
	if verLine == "" || verLine == "none" || verLine == "unknown" {
		return 0, false
	}
	lower := strings.ToLower(verLine)
	isApple = strings.Contains(lower, "apple clang")
	idx := strings.Index(lower, "version ")
	if idx < 0 {
		return 0, isApple
	}
	rest := verLine[idx+len("version "):]
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 {
		return 0, isApple
	}
	n, err := strconv.Atoi(rest[:dot])
	if err != nil || n <= 0 {
		return 0, isApple
	}
	return n, isApple
}

func probeClangVersion(clangPath string) string {
	cmd := exec.Command(clangPath, "--version")
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	line, _, _ := bytes.Cut(bytes.TrimSpace(out), []byte{'\n'})
	ver := strings.TrimSpace(string(line))
	if ver == "" {
		return "unknown"
	}
	return ver
}

func computeFingerprint(clangVersion string, extraArgs []string) [32]byte {
	h := sha256.New()
	writeStr := func(s string) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	writeStr(backendID)
	writeStr(adapterVersion)
	writeStr(emitterRevision)
	writeStr(clangVersion)

	var nbuf [8]byte
	binary.LittleEndian.PutUint64(nbuf[:], uint64(len(extraArgs)))
	h.Write(nbuf[:])
	for _, arg := range extraArgs {
		writeStr(arg)
	}
	return [32]byte(h.Sum(nil))
}

// ID returns the stable adapter identifier ("llvm-ir").
func (b *Backend) ID() string { return backendID }

// Fingerprint returns a deterministic SHA-256 digest covering adapter version,
// emitter revision, toolchain version, and configured extra driver flags.
func (b *Backend) Fingerprint() [32]byte { return b.fingerprint }

// ClangPath returns the resolved clang binary path, or "" if unavailable.
func (b *Backend) ClangPath() string { return b.clangPath }

// ClangVersion returns the probed clang version line, "none" when no clang
// binary is configured/found, or "unknown" if probing clang --version failed.
func (b *Backend) ClangVersion() string { return b.clangVersion }

// ClangMajorVersion returns the parsed major version of the resolved clang
// binary, or 0 when clang is unavailable or its version string is unrecognized.
func (b *Backend) ClangMajorVersion() int { return b.clangMajor }

func (b *Backend) useLegacyNoCapture() bool {
	if b == nil || b.clangPath == "" {
		return false
	}
	if b.clangIsApple {
		return true
	}
	return b.clangMajor > 0 && b.clangMajor < 21
}

// CompileCGU validates cgu via cgu.Verify(), emits deterministic LLVM textual
// IR, and compiles to object code (.o) and/or bitcode (.bc) as requested in opts.
func (b *Backend) CompileCGU(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	if b == nil {
		return nil, errors.New("llvm: nil Backend")
	}
	if b.closed.Load() {
		return nil, errors.New("llvm: backend is closed")
	}
	if cgu == nil {
		return nil, errors.New("llvm: nil CGU")
	}
	if err := cgu.Verify(); err != nil {
		return nil, fmt.Errorf("llvm: CGU verification failed: %w", err)
	}

	rt, err := resolveTarget(opts.Target, cgu.AddrSize)
	if err != nil {
		return nil, err
	}

	legacyNoCapture := (opts.EmitObject || opts.EmitBitcode) && b.useLegacyNoCapture()
	irText, err := emitModuleIR(cgu, rt, opts, legacyNoCapture, nil)
	if err != nil {
		return nil, err
	}

	out := &backend.CompileOutput{}
	if opts.EmitIR {
		out.IR = irText
	}

	if opts.EmitObject || opts.EmitBitcode {
		obj, bc, err := b.compileWithClang(irText, rt, opts)
		if err != nil {
			return nil, err
		}
		out.Object = obj
		out.Bitcode = bc
	}

	return out, nil
}

// CompileIR compiles pre-generated LLVM textual IR (such as Stage 7 Plan 9
// assembly translated by github.com/xgo-dev/p9ir) to object code (.o) and/or
// bitcode (.bc) using the backend's configured clang toolchain.
func (b *Backend) CompileIR(irText string, opts backend.Options) (*backend.CompileOutput, error) {
	if b == nil {
		return nil, errors.New("llvm: nil Backend")
	}
	if b.closed.Load() {
		return nil, errors.New("llvm: backend is closed")
	}
	addrSize := int64(8)
	if opts.Target != nil && opts.Target.PtrSize() != 0 {
		addrSize = opts.Target.PtrSize()
	}
	rt, err := resolveTarget(opts.Target, addrSize)
	if err != nil {
		return nil, err
	}

	out := &backend.CompileOutput{}
	if opts.EmitIR {
		out.IR = irText
	}
	if opts.EmitObject || opts.EmitBitcode {
		obj, bc, err := b.compileWithClang(irText, rt, opts)
		if err != nil {
			return nil, err
		}
		out.Object = obj
		out.Bitcode = bc
	}
	return out, nil
}

// Close releases backend resources. Subsequent CompileCGU/CompileIR calls return an error.
func (b *Backend) Close() error {
	if b != nil {
		b.closed.Store(true)
	}
	return nil
}
