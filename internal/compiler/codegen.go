package compiler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

const maxPooledSSACacheCap = 65536

var ssaCachePool = sync.Pool{
	New: func() any { return new(ssa.Cache) },
}

func acquireSSACache() *ssa.Cache {
	c := ssaCachePool.Get().(*ssa.Cache)
	c.Reset()
	return c
}

func releaseSSACache(c *ssa.Cache) {
	if c == nil || c.Oversized(maxPooledSSACacheCap) {
		return
	}
	c.Reset()
	ssaCachePool.Put(c)
}

// LowerOptions contains only semantic options. In particular, SSA scratch
// arenas are local to the compiler executing the operation.
type LowerOptions struct {
	Target                          *target.Spec
	GoVersion                       string
	GCCaps                          gc.GCModeCaps
	CoroMode                        coro.Mode
	OptimizeSize                    bool
	FastO0                          bool
	Race                            bool
	Sanitizer                       bool
	DebugInfo                       bool
	LineTablesOnly                  bool
	EmitPCLN                        bool
	StringOverrides                 map[string]string
	HideInternalSymbols             bool
	InlineRuntimeHooks              bool
	DisableInline                   bool
	DisableOpt                      bool
	MinSize                         bool
	DisableMemProfile               bool
	DisableSingleThreadCCallElision bool
	SaturatingFloatToInt            bool
	DisableDStack                   bool
	ReadRuntimeBody                 bool
	BlockedInlinePkgs               map[string]bool
	PGO                             *pgo.Profile
}

// BodySource supplies imported definitions lazily, once per requested package.
// Paths are in longest-prefix-first order, including for method receivers.
type BodySource struct {
	Paths []string
	Load  func(path string) (*goir.Package, error)
}

// CodegenRequest selects one of two actions. Lower a package to verified LIR,
// then emit only the shards that missed the driver's object cache. A direct IR
// input supports the existing Plan 9 assembly path.
type CodegenRequest struct {
	Package       *goir.Package
	Facts         *ipa.ProgramFacts
	FactsEncoding *FactsEncoding // Optional shared read-only encoding for one build.
	Options       LowerOptions
	// Effective backend settings at the lowering site. Used only when
	// recording a package, before its shards are selected for emission.
	BackendOptions backend.Options
	Bodies         *BodySource

	Emit *EmitRequest
}

// FactsEncoding shares the immutable IPA snapshot across concurrent package
// actions. Release it before linking to keep it out of the persistent plan cache.
type FactsEncoding struct {
	source     *ipa.ProgramFacts
	encode     func() ([]byte, error)
	digestOnce sync.Once
	digest     [sha256.Size]byte

	fileMu     sync.Mutex
	filePath   string
	fileDigest [sha256.Size]byte
	fileOwned  bool
	fileReady  bool
	fileErr    error
}

// NewFactsEncoding defers serialization until the first transport or recording.
func NewFactsEncoding(facts *ipa.ProgramFacts) *FactsEncoding {
	return &FactsEncoding{source: facts, encode: sync.OnceValues(facts.MarshalBinary)}
}

// NewFactsEncodingWithFile binds an existing immutable on-disk plan artifact
// (such as a DiskCache plan hit) so subprocess actions read the shared file
// directly instead of re-encoding and piping ProgramFacts for every package.
func NewFactsEncodingWithFile(facts *ipa.ProgramFacts, path string, digest [sha256.Size]byte) *FactsEncoding {
	fe := &FactsEncoding{
		source:     facts,
		filePath:   path,
		fileDigest: digest,
		fileReady:  path != "",
	}
	fe.encode = sync.OnceValues(func() ([]byte, error) {
		if path != "" {
			if data, err := os.ReadFile(path); err == nil && sha256.Sum256(data) == digest {
				return data, nil
			}
		}
		return facts.MarshalBinary()
	})
	return fe
}

// Close removes any temporary shared facts file created by this build.
// Borrowed cache files (from NewFactsEncodingWithFile) are never removed.
func (f *FactsEncoding) Close() error {
	if f == nil {
		return nil
	}
	f.fileMu.Lock()
	path := f.filePath
	owned := f.fileOwned
	if owned {
		f.filePath = ""
		f.fileOwned = false
		f.fileReady = false
	}
	f.fileMu.Unlock()
	if owned && path != "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// FactsFile materializes (at most once per build) a shared immutable file
// containing the serialized ProgramFacts and returns its path and SHA-256
// digest for zero-copy subprocess transport. Returns empty path when no shared
// FactsEncoding is attached to r.
func (r *CodegenRequest) FactsFile() (string, [sha256.Size]byte, error) {
	c := r.FactsEncoding
	if c == nil || c.source != r.Facts {
		return "", [sha256.Size]byte{}, nil
	}
	c.fileMu.Lock()
	defer c.fileMu.Unlock()
	if c.fileReady {
		return c.filePath, c.fileDigest, c.fileErr
	}
	data, digest, err := r.FactsSnapshot()
	if err != nil {
		c.fileErr = err
		c.fileReady = true
		return "", [sha256.Size]byte{}, err
	}
	f, err := os.CreateTemp("", "llgo-facts-*")
	if err != nil {
		c.fileErr = err
		c.fileReady = true
		return "", [sha256.Size]byte{}, err
	}
	path := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		c.fileErr = err
		c.fileReady = true
		return "", [sha256.Size]byte{}, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		c.fileErr = err
		c.fileReady = true
		return "", [sha256.Size]byte{}, err
	}
	c.filePath = path
	c.fileDigest = digest
	c.fileOwned = true
	c.fileReady = true
	return path, digest, nil
}

// EncodedFacts returns read-only plan bytes for transport or recording.
// Standalone and replay requests need no shared state.
func (r *CodegenRequest) EncodedFacts() ([]byte, error) {
	if cache := r.FactsEncoding; cache != nil && cache.source == r.Facts && cache.encode != nil {
		return cache.encode()
	}
	return r.Facts.MarshalBinary()
}

// FactsSnapshot also caches the content digest for a shared work directory.
func (r *CodegenRequest) FactsSnapshot() ([]byte, [sha256.Size]byte, error) {
	data, err := r.EncodedFacts()
	if err != nil {
		return nil, [sha256.Size]byte{}, err
	}
	if c := r.FactsEncoding; c != nil && c.source == r.Facts {
		c.digestOnce.Do(func() { c.digest = sha256.Sum256(data) })
		return data, c.digest, nil
	}
	return data, sha256.Sum256(data), nil
}

type EmitRequest struct {
	Config      backend.ActionConfig
	CGU         *lir.CGU
	IR          string
	Options     backend.Options
	BackendID   string
	Fingerprint [32]byte
}

type CodegenResult struct {
	CGU           *lir.CGU
	Output        *backend.CompileOutput
	MidStart      time.Time
	MidEnd, Lower time.Duration
}

func (r *CodegenRequest) validate() error {
	if r == nil || (r.Package == nil) == (r.Emit == nil) {
		return errors.New("compiler: expected one package or emission request")
	}
	if r.Emit != nil {
		if (r.Emit.CGU == nil) == (r.Emit.IR == "") {
			return errors.New("compiler: expected one LIR or LLVM IR input")
		}
		return nil
	}
	if !r.Package.IsFrozen() || r.Facts == nil || r.Options.Target == nil {
		return errors.New("compiler: expected frozen GoIR, program facts and target")
	}
	if r.Bodies != nil && r.Bodies.Load == nil {
		return errors.New("compiler: missing imported body loader")
	}
	return nil
}

func (c *Local) GenerateCode(ctx context.Context, r *CodegenRequest) (*CodegenResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	if r.Emit != nil {
		return c.emit(ctx, r.Emit)
	}
	start := time.Now()
	work := r.Package.Derive()
	path := work.PkgPath()
	o := r.Options
	ssaCache := acquireSSACache()
	defer releaseSSACache(ssaCache)
	opts := opt.Options{
		Target:            o.Target,
		Cache:             ssaCache,
		DisableInline:     o.DisableInline || o.DisableOpt || (o.FastO0 && o.DebugInfo && !o.LineTablesOnly && o.PGO == nil),
		DisableMemProfile: o.DisableMemProfile,
		OptimizeSize:      o.OptimizeSize,
		FastO0:            o.FastO0,
		Race:              o.Race,
		PGO:               o.PGO.WithIndexes(),
	}
	lookup := bodyLookup{source: r.Bodies, blocked: o.BlockedInlinePkgs}
	if r.Bodies != nil && !opts.DisableInline {
		opts.ReadBody = lookup.read
		if o.ReadRuntimeBody {
			opts.ReadRuntimeBody = lookup.readRuntime
		}
	}
	if err := opt.RunOn(work, r.Facts, opts); err != nil {
		lookup.clear()
		return nil, fmt.Errorf("stage 4 opt %s: %w", path, err)
	}
	lookupErr := lookup.err
	lookup.clear()
	opts.ReadBody = nil
	opts.ReadRuntimeBody = nil
	if lookupErr != nil {
		return nil, lookupErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ssaCache.Reset()
	if err := coro.LowerInto(work, r.Facts, coro.Options{
		Mode:          o.CoroMode,
		Cache:         ssaCache,
		OptimizeSize:  o.OptimizeSize,
		DisableOpt:    o.DisableOpt || o.FastO0,
		DisableDStack: o.DisableDStack,
	}); err != nil {
		return nil, fmt.Errorf("stage 5 coro %s: %w", path, err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("midend verify %s: %w", path, err)
	}
	midEnd := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ssaCache.Reset()
	unit, err := lower.Run(work, r.Facts, lower.Options{
		Target: o.Target, GoVersion: o.GoVersion, GCCaps: o.GCCaps, Cache: ssaCache, DebugInfo: o.DebugInfo,
		LineTablesOnly: o.LineTablesOnly, EmitPCLN: o.EmitPCLN, StringOverrides: o.StringOverrides,
		HideInternalSymbols: o.HideInternalSymbols, InlineRuntimeHooks: o.InlineRuntimeHooks,
		DisableInline: o.DisableInline, DisableOpt: o.DisableOpt,
		OptimizeSize: o.OptimizeSize, MinSize: o.MinSize, Sanitizer: o.Sanitizer,
		DisableMemProfile:               o.DisableMemProfile,
		SaturatingFloatToInt:            o.SaturatingFloatToInt,
		DisableSingleThreadCCallElision: o.DisableSingleThreadCCallElision,
	})
	work = nil
	if err != nil {
		return nil, fmt.Errorf("stage 6 lower %s: %w", path, err)
	}
	if err := unit.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("freeze CGU %s: %w", path, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &CodegenResult{CGU: unit, MidStart: start, MidEnd: midEnd.Sub(start), Lower: time.Since(midEnd)}, nil
}

func (c *Local) emit(ctx context.Context, req *EmitRequest) (*CodegenResult, error) {
	if c.Backend == nil {
		return nil, fmt.Errorf("compiler: missing backend for %q (%x)", req.BackendID, req.Fingerprint)
	}
	if id, fp := c.Backend.ID(), c.Backend.Fingerprint(); id != req.BackendID || fp != req.Fingerprint {
		return nil, fmt.Errorf("compiler: backend mismatch: requested %q (%x), local %q (%x)", req.BackendID, req.Fingerprint, id, fp)
	}
	var out *backend.CompileOutput
	var err error
	if req.CGU != nil {
		out, err = c.Backend.CompileCGU(req.CGU, req.Options)
	} else if ic, ok := c.Backend.(backend.IRCompiler); ok {
		out, err = ic.CompileIR(req.IR, req.Options)
	} else {
		return nil, fmt.Errorf("compiler: backend %q cannot compile LLVM IR", req.BackendID)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &CodegenResult{Output: out}, nil
}

// The optimizer uses a lookup signature that cannot return an error. Retain
// the first failed read and reject the action before publishing its output.
type bodyLookup struct {
	source  *BodySource
	blocked map[string]bool
	mu      sync.Mutex
	loaded  map[string]*goir.Package
	err     error
}

func (b *bodyLookup) clear() {
	b.mu.Lock()
	b.loaded = nil
	b.source = nil
	b.blocked = nil
	b.mu.Unlock()
}

func (b *bodyLookup) readRuntime(sym string) (goir.Func, bool) {
	if !goir.IsRuntimeInlineHelper(sym) {
		return goir.Func{}, false
	}
	// Linknamed helpers such as sync.runtime_procPin are defined in the
	// runtime package even though their symbol uses the caller's prefix.
	fn, ok := b.readFrom("runtime", sym)
	return fn, ok && fn.IsDefined()
}

func (b *bodyLookup) read(sym string) (goir.Func, bool) {
	for _, p := range b.source.Paths {
		if strings.HasPrefix(sym, p+".") || strings.HasPrefix(sym, "(*"+p+".") || strings.HasPrefix(sym, "("+p+".") {
			return b.readFrom(p, sym)
		}
	}
	return goir.Func{}, false
}

func (b *bodyLookup) readFrom(p, sym string) (goir.Func, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil || b.blocked[p] {
		return goir.Func{}, false
	}
	pkg, ok := b.loaded[p]
	if !ok {
		var err error
		pkg, err = b.source.Load(p)
		if err != nil {
			b.err = fmt.Errorf("materialize body %s (%s): %w", sym, p, err)
			return goir.Func{}, false
		}
		if b.loaded == nil {
			b.loaded = make(map[string]*goir.Package)
		}
		b.loaded[p] = pkg
	}
	if pkg == nil {
		return goir.Func{}, false
	}
	fn := pkg.Func(sym)
	return fn, fn.Valid()
}

// CoroMode and the registration symbols are part of the driver/compiler ABI.
// Their implementation stays with the passes that consume or produce them.
type CoroMode = coro.Mode

const (
	CoroStackless = coro.ModeStackless
	CoroNone      = coro.ModeNone
)

func PGOInlineCostLimit(prof *pgo.Profile, pkgPath string) int32 {
	return inline.PGOInlineCostLimit(prof, pkgPath)
}

func TargetSupportsSwiftSelfTLS(spec *target.Spec) bool {
	return lower.TargetSupportsSwiftSelfTLS(spec)
}

func CollectWasmCallSigs(cgu *lir.CGU, spec *target.Spec) []string {
	return lower.CollectWasmCallSigs(cgu, spec)
}

func BuildWasmMakeFuncCGU(spec *target.Spec, sigs []string) (*lir.CGU, error) {
	return lower.BuildWasmMakeFuncCGU(spec, sigs)
}

func GCRootRegisterSym(path string) string   { return lower.GCRootRegisterSym(path) }
func TypelinkRegisterSym(path string) string { return lower.TypelinkRegisterSym(path) }

func ParseCoroMode(explicit string, spec *target.Spec) (coro.Mode, error) {
	mode, err := rtcontract.ResolveSchedMode(spec, explicit)
	if err != nil {
		return coro.ModeStackless, err
	}
	if mode.NeedsCoroSplit() {
		return coro.ModeStackless, nil
	}
	return coro.ModeNone, nil
}
