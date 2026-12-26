package compiler

import (
	"context"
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
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

// LowerOptions contains only semantic options. In particular, SSA scratch
// arenas are local to the compiler executing the operation.
type LowerOptions struct {
	Target              *target.Spec
	GoVersion           string
	GCCaps              gc.GCModeCaps
	CoroMode            coro.Mode
	OptimizeSize        bool
	DebugInfo           bool
	LineTablesOnly      bool
	StringOverrides     map[string]string
	HideInternalSymbols bool
	InlineRuntimeHooks  bool
}

// BodySource supplies imported definitions lazily, once per requested package.
// Paths are in longest-prefix-first order, including for method receivers.
type BodySource struct {
	Paths []string
	Load  func(path string) (*goir.Package, error)
}

// GenerateCode has two scheduling points. Lower a package to verified LIR,
// then emit only the shards that missed the driver's object cache. A direct IR
// input supports the existing Plan 9 assembly path.
type CodegenRequest struct {
	Package *goir.Package
	Facts   *ipa.ProgramFacts
	Options LowerOptions
	Bodies  *BodySource

	Emit *EmitRequest
}

type EmitRequest struct {
	CGU         *lir.CGU
	IR          string
	Options     backend.Options
	BackendID   string
	Fingerprint [32]byte
}

type CodegenResult struct {
	CGU           *lir.CGU
	Output        *backend.CompileOutput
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
	opts := opt.Options{Target: o.Target}
	lookup := bodyLookup{source: r.Bodies}
	if r.Bodies != nil {
		opts.ReadBody = lookup.read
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
	if err := coro.LowerInto(work, r.Facts, coro.Options{Mode: o.CoroMode, OptimizeSize: o.OptimizeSize}); err != nil {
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
	})
	if err != nil {
		return nil, fmt.Errorf("stage 6 lower %s: %w", path, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &CodegenResult{CGU: unit, MidEnd: midEnd.Sub(start), Lower: time.Since(midEnd)}, nil
}

func (c *Local) emit(ctx context.Context, req *EmitRequest) (*CodegenResult, error) {
	if c.Backend == nil || c.Backend.ID() != req.BackendID || c.Backend.Fingerprint() != req.Fingerprint {
		return nil, fmt.Errorf("compiler: backend mismatch for %q", req.BackendID)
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
	source *BodySource
	mu     sync.Mutex
	loaded map[string]*goir.Package
	err    error
}

func (b *bodyLookup) read(sym string) (goir.Func, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return goir.Func{}, false
	}
	for _, p := range b.source.Paths {
		if !strings.HasPrefix(sym, p+".") && !strings.HasPrefix(sym, "(*"+p+".") && !strings.HasPrefix(sym, "("+p+".") {
			continue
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
	return goir.Func{}, false
}

// CoroMode and the registration symbols are part of the driver/compiler ABI.
// Their implementation stays with the passes that consume or produce them.
type CoroMode = coro.Mode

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
	case "stackful":
		return coro.ModeStackful, nil
	case "pthread":
		return coro.ModePthread, nil
	default:
		return coro.ModeStackless, fmt.Errorf("unsupported coro mode %q", m)
	}
}
