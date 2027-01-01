package compiler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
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
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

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
	DebugInfo                       bool
	LineTablesOnly                  bool
	StringOverrides                 map[string]string
	HideInternalSymbols             bool
	InlineRuntimeHooks              bool
	DisableInline                   bool
	DisableOpt                      bool
	MinSize                         bool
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
}

// NewFactsEncoding defers serialization until the first transport or recording.
func NewFactsEncoding(facts *ipa.ProgramFacts) *FactsEncoding {
	return &FactsEncoding{source: facts, encode: sync.OnceValues(facts.MarshalBinary)}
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
	// PGO bindings are keyed by target pointer. Scope the binding to this
	// action so local calls can run concurrently and replay and exec do not
	// rely on the driver's in-memory registry.
	if o.PGO != nil {
		spec := *o.Target
		o.Target = &spec
		defer BindPGO(o.Target, o.PGO.WithIndexes())()
	}
	opts := opt.Options{
		Target:        o.Target,
		DisableInline: o.DisableInline || o.DisableOpt,
		OptimizeSize:  o.OptimizeSize,
		FastO0:        o.FastO0,
		Race:          o.Race,
	}
	lookup := bodyLookup{source: r.Bodies, blocked: o.BlockedInlinePkgs}
	if r.Bodies != nil && !opts.DisableInline {
		opts.ReadBody = lookup.read
		if o.ReadRuntimeBody {
			opts.ReadRuntimeBody = lookup.readRuntime
		}
	}
	if err := opt.RunOn(work, r.Facts, opts); err != nil {
		return nil, fmt.Errorf("stage 4 opt %s: %w", path, err)
	}
	if lookup.err != nil {
		return nil, lookup.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := coro.LowerInto(work, r.Facts, coro.Options{
		Mode:          o.CoroMode,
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
	unit, err := lower.Run(work, r.Facts, lower.Options{
		Target: o.Target, GoVersion: o.GoVersion, GCCaps: o.GCCaps, DebugInfo: o.DebugInfo,
		LineTablesOnly: o.LineTablesOnly, StringOverrides: o.StringOverrides,
		HideInternalSymbols: o.HideInternalSymbols, InlineRuntimeHooks: o.InlineRuntimeHooks,
		DisableInline: o.DisableInline, DisableOpt: o.DisableOpt,
		OptimizeSize: o.OptimizeSize, MinSize: o.MinSize,
		SaturatingFloatToInt:            o.SaturatingFloatToInt,
		DisableSingleThreadCCallElision: o.DisableSingleThreadCCallElision,
	})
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

const CoroStackless = coro.ModeStackless

func BindPGO(spec *target.Spec, prof *pgo.Profile) func() {
	return inline.BindPGO(spec, prof)
}

func PGOInlineCostLimit(spec *target.Spec, pkgPath string) int32 {
	return inline.PGOInlineCostLimit(spec, pkgPath)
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
	m := strings.ToLower(strings.TrimSpace(explicit))
	if m == "" && spec != nil {
		m = strings.ToLower(strings.TrimSpace(spec.Scheduler))
	}
	if m == "" && spec != nil && spec.IsBareMetal() {
		return coro.ModeNone, nil
	}
	switch m {
	case "", "stackless", "cooperative", "tasks", "cores":
		return coro.ModeStackless, nil
	case "none", "single":
		return coro.ModeNone, nil
	case "stackful", "pthread":
		return coro.ModeStackless, fmt.Errorf("coroutine mode %q is not yet implemented by the runtime (supported: stackless, none)", m)
	default:
		return coro.ModeStackless, fmt.Errorf("unsupported coro mode %q", m)
	}
}
