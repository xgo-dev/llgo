package llvm

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/llvmfmv"
)

const (
	backendID       = "llvm-ir"
	adapterVersion  = "v1"
	emitterRevision = "llvm22-textual-ir-v15"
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

	// CacheDir optionally specifies the build cache directory used to persist
	// toolchain probe metadata (clang version, -cc1 templates, and sibling llc).
	CacheDir string
}

// Backend translates verified lir.CGU units into LLVM 22 textual IR, native
// object files (.o), or LLVM bitcode (.bc) with zero CGo dependencies.
type Backend struct {
	clangPath    string
	llcPath      string
	llcStat      clangStatIdentity
	cacheDir     string
	clangVersion string
	clangMajor   int
	clangIsApple bool
	clangID      clangStatIdentity
	clangIDValid bool
	extraArgs    []string
	tempDir      string
	fingerprint  [32]byte
	closed       atomic.Bool

	cc1Mu      sync.Mutex
	cc1Cache   map[string]cc1Template
	cc1Probing map[string]chan struct{}
	probeWG    sync.WaitGroup
}

var (
	_ backend.Backend      = (*Backend)(nil)
	_ backend.IRCompiler   = (*Backend)(nil)
	_ backend.ClangLocator = (*Backend)(nil)
)

// ActionConfig preserves the resolved toolchain and flags for child compilers.
func (b *Backend) ActionConfig() backend.ActionConfig {
	return backend.ActionConfig{ClangPath: b.clangPath, ExtraArgs: slices.Clone(b.extraArgs), TempDir: b.tempDir, CacheDir: b.cacheDir}
}

// IRReplayConfig captures the toolchain identity without its local paths.
func (b *Backend) IRReplayConfig() backend.IRReplayConfig {
	return backend.IRReplayConfig{ClangVersion: b.clangVersion, ExtraArgs: slices.Clone(b.extraArgs)}
}

// NewForAction binds the LLVM implementation at the executable entry point.
func NewForAction(cfg backend.ActionConfig) (backend.Backend, error) {
	if replay := cfg.Replay; replay != nil {
		// Textual IR needs no clang. Recompute the fingerprint with this
		// emitter's revision and the recorded version and arguments.
		if replay.ClangVersion == "" {
			return nil, errors.New("llvm: missing recorded clang version")
		}
		return &Backend{
			clangVersion: replay.ClangVersion,
			extraArgs:    slices.Clone(replay.ExtraArgs),
			fingerprint:  computeFingerprint(replay.ClangVersion, replay.ExtraArgs),
		}, nil
	}
	return New(Config{
		ClangPath: cfg.ClangPath, ExtraArgs: cfg.ExtraArgs,
		TempDir: cfg.TempDir, CacheDir: cfg.CacheDir,
	})
}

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
	var clangID clangStatIdentity
	var clangIDValid bool
	var cachedCC1 map[string]cc1Template
	var llcPath string
	var llcStat clangStatIdentity
	cacheDir := strings.TrimSpace(cfg.CacheDir)
	if clangPath != "" {
		clangVersion, clangID, clangIDValid, cachedCC1, llcPath, llcStat = resolveClangProbeInfo(clangPath, cacheDir)
		clangMajor, clangIsApple = parseClangMajorVersion(clangVersion)
	}

	extra := slices.Clone(cfg.ExtraArgs)
	b := &Backend{
		clangPath:    clangPath,
		llcPath:      llcPath,
		llcStat:      llcStat,
		cacheDir:     cacheDir,
		clangVersion: clangVersion,
		clangMajor:   clangMajor,
		clangIsApple: clangIsApple,
		clangID:      clangID,
		clangIDValid: clangIDValid,
		extraArgs:    extra,
		tempDir:      cfg.TempDir,
		fingerprint:  computeFingerprint(clangVersion, extra),
		cc1Cache:     cachedCC1,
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

const (
	clangProbeCacheName    = "clang-probe-v1.json"
	minCacheableClangBytes = 64 * 1024 // Skip tiny wrapper scripts in tests/dev
)

type clangStatIdentity struct {
	ClangPath   string `json:"clang_path"`
	RealPath    string `json:"real_path"`
	Size        int64  `json:"size"`
	ModTimeNano int64  `json:"mtime_ns"`
	LinkModNano int64  `json:"link_mtime_ns,omitempty"`
}

type cc1Template struct {
	Exe         string   `json:"exe"`
	Args        []string `json:"args"`
	OutIdx      int      `json:"out_idx"`
	DebugDirIdx int      `json:"debug_dir_idx"`
	CovDirIdx   int      `json:"cov_dir_idx"`
	Valid       bool     `json:"valid"`
}

type clangProbeRecord struct {
	Identity   clangStatIdentity      `json:"id"`
	Version    string                 `json:"version"`
	CC1        map[string]cc1Template `json:"cc1,omitempty"`
	LLCPath    string                 `json:"llc_path,omitempty"`
	LLCStat    clangStatIdentity      `json:"llc_stat,omitempty"`
	LLCChecked bool                   `json:"llc_checked,omitempty"`
}

var (
	memClangProbeMu sync.RWMutex
	memClangProbes  = make(map[clangStatIdentity]clangProbeRecord)
)

func statClangIdentity(clangPath string) (clangStatIdentity, bool) {
	linfo, err := os.Lstat(clangPath)
	if err != nil {
		return clangStatIdentity{}, false
	}
	realPath, err := filepath.EvalSymlinks(clangPath)
	if err != nil {
		realPath = clangPath
	}
	rinfo, err := os.Stat(realPath)
	if err != nil || !rinfo.Mode().IsRegular() || rinfo.Size() < minCacheableClangBytes {
		return clangStatIdentity{}, false
	}
	id := clangStatIdentity{
		ClangPath:   clangPath,
		RealPath:    realPath,
		Size:        rinfo.Size(),
		ModTimeNano: rinfo.ModTime().UnixNano(),
	}
	if realPath != clangPath {
		id.LinkModNano = linfo.ModTime().UnixNano()
	}
	return id, true
}

func clangProbeCachePathFor(cacheDir string) string {
	if dir := strings.TrimSpace(cacheDir); dir != "" {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return filepath.Join(dir, clangProbeCacheName)
		}
	}
	return clangProbeCachePath()
}

func clangProbeCachePath() string {
	if dir := strings.TrimSpace(os.Getenv("LLGO_CACHE")); dir != "" {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return filepath.Join(dir, clangProbeCacheName)
		}
		return ""
	}
	ucd, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(ucd) == "" {
		return ""
	}
	dir := filepath.Join(ucd, "llgo-cache")
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		return filepath.Join(dir, clangProbeCacheName)
	}
	return ""
}

func loadDiskClangProbe(id clangStatIdentity, cacheDir string) (clangProbeRecord, bool) {
	p := clangProbeCachePathFor(cacheDir)
	if p == "" {
		return clangProbeRecord{}, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return clangProbeRecord{}, false
	}
	var rec clangProbeRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Identity != id || rec.Version == "" || rec.Version == "unknown" {
		return clangProbeRecord{}, false
	}
	return rec, true
}

func saveDiskClangProbe(rec clangProbeRecord, cacheDir string) {
	p := clangProbeCachePathFor(cacheDir)
	if p == "" || rec.Version == "" || rec.Version == "unknown" {
		return
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".llgo-probe-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, p); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func cloneCC1Map(src map[string]cc1Template) map[string]cc1Template {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]cc1Template, len(src))
	for k, v := range src {
		v.Args = slices.Clone(v.Args)
		dst[k] = v
	}
	return dst
}

func resolveClangProbeInfo(clangPath, cacheDir string) (string, clangStatIdentity, bool, map[string]cc1Template, string, clangStatIdentity) {
	id, ok := statClangIdentity(clangPath)
	if !ok {
		return probeClangVersion(clangPath), clangStatIdentity{}, false, nil, "", clangStatIdentity{}
	}
	memClangProbeMu.RLock()
	if rec, hit := memClangProbes[id]; hit {
		memClangProbeMu.RUnlock()
		return rec.Version, id, true, cloneCC1Map(rec.CC1), validateCachedLLC(rec), rec.LLCStat
	}
	memClangProbeMu.RUnlock()

	if rec, hit := loadDiskClangProbe(id, cacheDir); hit {
		updated := false
		if !rec.LLCChecked || validateCachedLLC(rec) == "" {
			major, isApple := parseClangMajorVersion(rec.Version)
			if lp, ls, ok := discoverSiblingLLC(clangPath, id.RealPath, major, isApple); ok {
				rec.LLCPath = lp
				rec.LLCStat = ls
				updated = true
			} else if rec.LLCPath != "" {
				rec.LLCPath = ""
				rec.LLCStat = clangStatIdentity{}
				updated = true
			}
			if !rec.LLCChecked {
				rec.LLCChecked = true
				updated = true
			}
		}
		memClangProbeMu.Lock()
		memClangProbes[id] = clangProbeRecord{
			Identity:   rec.Identity,
			Version:    rec.Version,
			CC1:        cloneCC1Map(rec.CC1),
			LLCPath:    rec.LLCPath,
			LLCStat:    rec.LLCStat,
			LLCChecked: rec.LLCChecked,
		}
		memClangProbeMu.Unlock()
		if updated {
			saveDiskClangProbe(rec, cacheDir)
		}
		return rec.Version, id, true, cloneCC1Map(rec.CC1), validateCachedLLC(rec), rec.LLCStat
	}

	llcCh := make(chan []probedLLCCandidate, 1)
	go func() {
		llcCh <- probeSiblingLLCCandidates(clangPath, id.RealPath)
	}()
	ver := probeClangVersion(clangPath)
	llcCands := <-llcCh
	var llcPath string
	var llcStat clangStatIdentity
	if ver != "" && ver != "unknown" {
		major, isApple := parseClangMajorVersion(ver)
		if lp, ls, found := selectSiblingLLCFromCandidates(llcCands, major, isApple); found {
			llcPath = lp
			llcStat = ls
		}
		rec := clangProbeRecord{
			Identity:   id,
			Version:    ver,
			LLCPath:    llcPath,
			LLCStat:    llcStat,
			LLCChecked: true,
		}
		memClangProbeMu.Lock()
		memClangProbes[id] = rec
		memClangProbeMu.Unlock()
		saveDiskClangProbe(rec, cacheDir)
	}
	return ver, id, true, nil, llcPath, llcStat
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
	return b != nil && b.clangPath != "" && !b.SupportsIR21Clang()
}

// useEnumNoOutline reports whether the resolved clang requires the unquoted
// enum attribute form `nooutline` introduced in upstream LLVM 23 (earlier
// upstream LLVM <= 22 and Apple Clang parse `"nooutline"` as a string
// attribute and reject the unquoted keyword).
func (b *Backend) useEnumNoOutline() bool {
	return b != nil && b.clangPath != "" && !b.clangIsApple && b.clangMajor >= 23
}

type irCompat struct {
	legacyNoCapture bool
	enumNoOutline   bool
}

// CompileCGU validates cgu via cgu.VerifyForRead() (O(1) fast path when
// cgu.IsFrozen() holds; full CGU.Verify() otherwise), emits deterministic LLVM
// textual IR, and compiles to object code (.o) and/or bitcode (.bc) as requested.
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
	fc, err := cgu.VerifyForRead()
	if err != nil {
		return nil, fmt.Errorf("llvm: CGU verification failed: %w", err)
	}

	rt, err := resolveTarget(opts.Target, fc.AddrSize())
	if err != nil {
		return nil, err
	}
	cgu, err = llvmfmv.Run(cgu, opts.Target)
	if err != nil {
		return nil, err
	}

	compat := irCompat{
		legacyNoCapture: (opts.EmitObject || opts.EmitBitcode) && b.useLegacyNoCapture(),
		enumNoOutline:   (opts.EmitObject || opts.EmitBitcode) && b.useEnumNoOutline(),
	}
	wantPCLN := opts.EmitObject && shouldProcessPCLN(rt, cgu, opts.PCLNMode)
	wantWasmLineTables := rt.isWasm && opts.EmitObject && !opts.DebugInfo && opts.PCLNMode == backend.PCLNExternal && cgu.Debug != nil

	if !opts.EmitIR && (opts.EmitObject || opts.EmitBitcode) {
		return b.compileCGUStreaming(cgu, rt, opts, compat, wantPCLN, wantWasmLineTables)
	}

	var irText string
	if opts.EmitIR || opts.EmitBitcode || (opts.EmitObject && (!wantPCLN || opts.DebugInfo || cgu.Debug == nil) && !wantWasmLineTables) {
		irText, err = emitModuleIR(cgu, rt, opts, compat, nil)
		if err != nil {
			return nil, err
		}
	}

	out := &backend.CompileOutput{}
	if opts.EmitIR {
		out.IR = irText
	}

	if wantPCLN {
		objIR := irText
		if !opts.DebugInfo && cgu.Debug != nil {
			objIR, err = emitModuleIRLineTables(cgu, rt, opts, compat)
			if err != nil {
				return nil, err
			}
		}
		obj, pclnUnit, err := b.compileObjectWithPCLN(objIR, cgu, rt, opts)
		if err != nil {
			return nil, err
		}
		out.Object = obj
		out.PCLN = pclnUnit
		if opts.EmitBitcode {
			bcOpts := opts
			bcOpts.EmitObject = false
			bcOpts.EmitBitcode = true
			bcOpts.EmitIR = false
			_, bc, err := b.compileWithClang(irText, rt, bcOpts)
			if err != nil {
				return nil, err
			}
			out.Bitcode = bc
		}
	} else if wantWasmLineTables {
		objIR, err := emitModuleIRLineTables(cgu, rt, opts, compat)
		if err != nil {
			return nil, err
		}
		objOpts := opts
		objOpts.EmitObject = true
		objOpts.EmitBitcode = false
		objOpts.EmitIR = false
		objOpts.DebugInfo = false
		obj, _, err := b.compileWithClang(objIR, rt, objOpts)
		if err != nil {
			return nil, err
		}
		out.Object = obj
		if opts.EmitBitcode {
			bcOpts := opts
			bcOpts.EmitObject = false
			bcOpts.EmitBitcode = true
			bcOpts.EmitIR = false
			_, bc, err := b.compileWithClang(irText, rt, bcOpts)
			if err != nil {
				return nil, err
			}
			out.Bitcode = bc
		}
	} else if opts.EmitObject || opts.EmitBitcode {
		obj, bc, err := b.compileWithClang(irText, rt, opts)
		if err != nil {
			return nil, err
		}
		out.Object = obj
		out.Bitcode = bc
	}

	return out, nil
}

// CompileIR compiles pre-generated LLVM textual IR (such as Plan 9 assembly
// translated by github.com/xgo-dev/p9ir) to object code (.o) and/or bitcode
// (.bc) using the backend's configured clang toolchain.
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
	if opts.AsyncUnwind {
		irText = applyAsyncUnwindToIR(irText, rt)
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

// Close releases backend resources. Subsequent CompileCGU/CompileIR/CompileIRToAsm calls return an error.
func (b *Backend) Close() error {
	if b != nil {
		b.cc1Mu.Lock()
		b.closed.Store(true)
		b.cc1Mu.Unlock()
		b.probeWG.Wait()
	}
	return nil
}
