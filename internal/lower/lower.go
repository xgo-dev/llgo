// Package lower orchestrates Stage 6 strictly monotonic lowering from post-coro
// GoIR to frozen Layer-2 LIR (composing reflectdata, staticdata, C-ABI/CFence,
// defer/EH, liveness/GC shadow stack, dwarfgen, and the final cgu.Verify gate).
package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/dwarfgen"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/liveness"
	"github.com/xgo-dev/llgo/internal/reflectdata"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/internal/staticdata"
	"github.com/xgo-dev/llgo/target"
)

// Options configures Stage 6 monotonic lowering and target ABI/GC/DWARF settings.
// Package-local `-ldflags -X` string overrides are applied here (Stage 6.1
// staticdata) so Stage 2 L2 Canonical goir stays shared across builds with
// different `-X` values.
type Options struct {
	Target          *target.Spec
	GoVersion       string
	GCCaps          gc.GCModeCaps
	CallConv        directive.CallConv
	Cache           *ssa.Cache
	DebugInfo       bool
	StringOverrides map[string]string
}

// MaxScalarAggregateBytes is the Stage 6 scalar-SROA ceiling above which
// aggregate values (`PhysArray` / `PhysStruct`) must be lowered by address
// (`OpGEP`/`OpFieldPtr` + `OpMemcpy`/`OpMemmove`/`OpMemset` + sret/byval) and
// checked via (*lir.CGU).VerifyAggregateLimit(MaxScalarAggregateBytes).
const MaxScalarAggregateBytes int64 = 64

// Keep typed references to subpackage contracts explicit for arch_test boundary verification.
var (
	_ func(*goir.Package, *lir.CGU, reflectdata.Options) error                   = reflectdata.Lower
	_ func(*goir.Package, *lir.CGU, staticdata.Options) error                    = staticdata.Lower
	_ func(*lir.Func, liveness.RootInput, gc.GCModeCaps) (*liveness.Plan, error) = liveness.Analyze
	_ func(*lir.CGU, dwarfgen.Options) error                                     = dwarfgen.Emit
	_ func(*lir.CGU, int64) error                                                = (*lir.CGU).VerifyAggregateLimit
	_ bitvec.BitVec
)

// Run lowers frozen post-coro pkg into a verified package-level Layer-2 lir.CGU
// (treated as read-only after handoff; Stage 7 optionally shards large package CGUs
// into multiple verified shard CGUs before backend codegen).
// Stage 6 lowering owns generating balanced GC shadow-stack frames (gcPush/gcPop)
// and C-call exit transitions (clearing in_c_since and reacquiring P if detached)
// on both normal and exceptional unwind exits; CGU.Verify enforces generic physical
// LIR/CFG/SSA structural invariants.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*lir.CGU, error) {
	if pkg == nil {
		return nil, fmt.Errorf("lower: nil goir.Package")
	}
	addrSize := pkg.AddrSize()
	if addrSize != 4 && addrSize != 8 {
		return nil, fmt.Errorf("lower: unsupported package AddrSize %d (expected 4 or 8)", addrSize)
	}
	if opts.Target != nil {
		if ps := opts.Target.PtrSize(); ps != 0 && ps != addrSize {
			return nil, fmt.Errorf("lower: target PtrSize %d disagrees with package AddrSize %d", ps, addrSize)
		}
		if ws := opts.Target.WordSize(); ws != 0 && ws != pkg.WordSize() {
			return nil, fmt.Errorf("lower: target WordSize %d disagrees with package WordSize %d", ws, pkg.WordSize())
		}
	}

	cgu := lir.NewCGU(pkg.PkgPath(), addrSize)

	// Stage 6.1a: Lower globals, //go:embed payloads, -ldflags -X string overrides,
	// and package init tasks without mutating the frozen Stage 2/5 goir.Package.
	staticOpts := staticdata.Options{
		StringOverrides: opts.StringOverrides,
	}
	if facts != nil {
		if pf, ok := facts.PkgFacts(pkg.PkgPath()); ok {
			staticOpts.SkipInit = !pf.ReachableInit
			staticOpts.PrunedInitStmts = pf.PrunedInitStmts
		}
	}
	if err := staticdata.Lower(pkg, cgu, staticOpts); err != nil {
		return nil, fmt.Errorf("lower staticdata: %w", err)
	}

	// Stage 6.1b: Materialize RTTI type descriptors, synthesized Eq/Hash helpers,
	// and interface itables.
	reflectOpts := reflectdata.Options{
		PruneMethodTables: facts != nil && !facts.NeedsAllMethodTablesForPkg(pkg.PkgPath()),
		Target:            opts.Target,
		GoVersion:         opts.GoVersion,
		CallConv:          opts.CallConv,
	}
	if err := reflectdata.Lower(pkg, cgu, reflectOpts); err != nil {
		return nil, fmt.Errorf("lower reflectdata: %w", err)
	}

	// Stage 6.2 & 6.3: Physical type & function lowering, large-aggregate by-address
	// lowering, write barriers, open-coded defer/EH, and C-call boundary + unwind cleanup.
	tl := newTypeLowerer(pkg, cgu, opts.Target)
	pl := newPkgLowerer(pkg, cgu, facts, opts, tl)
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		fnIdx, meta, err := pl.lowerFunc(fn)
		if err != nil {
			return nil, err
		}
		// Stage 6.4: precise-shadow GC lowering (liveness.Analyze + cold-branch
		// shrink-wrapping) and single-dominating TLS hoisting.
		if fnIdx >= 0 && meta != nil {
			fnCaps := opts.GCCaps
			if pkg.PkgPath() == "runtime" && fn.IsNoSplit() {
				// Low-level //go:nosplit runtime primitives (tlsPtr, gcPush*,
				// gcPop, gcAlloc*) must never recursively push shadow frames.
				fnCaps.NeedsShadowRoots = false
			}
			if err := applyShadowAndTLS(cgu, fnIdx, tl, meta, fnCaps, opts.Cache); err != nil {
				return nil, err
			}
		}
	}

	// Stage 6.4b: Emit static global GC root table and O(1) registration helper
	// for packages with mutable pointer-bearing globals under precise-shadow GC.
	if err := emitGlobalGCRoots(pkg, cgu, pl, tl, opts.GCCaps); err != nil {
		return nil, fmt.Errorf("lower gcroots: %w", err)
	}

	// Stage 6.5a: Target-aware DWARF debug metadata.
	if opts.DebugInfo {
		if err := dwarfgen.Emit(cgu, dwarfgen.Options{Target: opts.Target}); err != nil {
			return nil, fmt.Errorf("lower dwarfgen: %w", err)
		}
	}

	// Stage 6.5b: Final structural & large-aggregate verification gates.
	if err := cgu.Verify(); err != nil {
		return nil, fmt.Errorf("lower verify: %w", err)
	}
	if err := cgu.VerifyAggregateLimit(MaxScalarAggregateBytes); err != nil {
		return nil, fmt.Errorf("lower aggregate limit: %w", err)
	}

	cgu.Hash = cgu.ComputeHash()
	return cgu, nil
}
