// Package opt orchestrates Stage 4 single-pass forward optimization over GoIR
// in strict topological order using a cmd/compile/internal/ssa/compile.go-style
// pass table. RunOn mutates a caller-owned mutable working *goir.Package in
// place (supporting the shared Stage 4->5 mid-end workspace owned by
// internal/dag), while Run derives ONE mutable working package at stage entry,
// delegates to RunOn, and freezes ONCE at stage exit.
package opt

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/countred"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
	"github.com/xgo-dev/llgo/internal/opt/ehlocal"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/opt/preempt"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// Options configures Stage 4 optimization passes, cross-package body lookup,
// debug flags, and verification.
type Options struct {
	Target            *target.Spec
	CallConv          directive.CallConv
	Cache             *ssa.Cache
	ReadBody          inline.BodyReader        // L2-cache-backed cross-package callee body lookup for inline/devirtualize
	ReadRuntimeBody   inline.BodyReader        // Optional audited runtime helper body lookup for inline
	DisableInline     bool                     // Honor per-package -gcflags=-l by skipping GoIR inlining
	DisableMemProfile bool                     // Closed-world MemProfile-pruned runtime: prune gcMProf* hooks/funcs/globals in midend
	FastO0            bool                     // Unoptimized (-O0) non-runtime build: skip optional devirtualize and prove passes
	OptimizeSize      bool                     // -Os/-Oz: apply size-conscious GoIR inlining discipline
	Race              bool                     // -race: preserve //go:norace boundaries during GoIR inlining
	PGO               *pgo.Profile             // Optional parsed Go CPU pprof profile for hot-edge inlining
	Passes            []Pass                   // Optional pass list override (defaults to DefaultPasses())
	SSAFuncDump       string                   // LLGOSSAFUNC=<sym>: dump textual IR after each pass
	DumpWriter        io.Writer                // Output sink for SSAFuncDump
	DiagWriter        io.Writer                // Output sink for -m / -d=prove diagnostics
	DebugOpt          int                      // -m verbosity (inline, escape, devirtualize)
	DebugProve        int                      // -d=prove verbosity
	CheckIR           bool                     // -d=checkir: run work.Verify() after every pass
	SpecFacts         map[string]ipa.FuncFacts // Optional overlay populated by devirtualize and consumed by escape
}

// Pass describes one strictly forward Stage 4 optimization pass mutating the
// single stage-owned working *goir.Package (mirroring cmd/compile/internal/ssa.pass).
type Pass struct {
	Name     string
	Required bool
	Disabled bool
	Fn       func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error
}

// DefaultPasses returns the canonical one-way Stage 4 pass pipeline.
func DefaultPasses() []Pass {
	return []Pass{
		{
			Name:     "mprofprune",
			Required: true,
			Fn: func(work *goir.Package, _ *ipa.ProgramFacts, opts Options) error {
				if !opts.DisableMemProfile || work.PkgPath() != "runtime" {
					return nil
				}
				return PruneMemProfile(work)
			},
		},
		{
			Name: "devirtualize",
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				if opts.FastO0 {
					return nil
				}
				return devirtualize.Run(work, facts, devirtualize.Options{
					GuardedWPD: true,
					Debug:      opts.DebugOpt,
					ReadBody:   opts.ReadBody,
					DiagWriter: opts.DiagWriter,
					SpecFacts:  opts.SpecFacts,
				})
			},
		},
		{
			Name: "inline",
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				if opts.DisableInline {
					return nil
				}
				maxCost := inline.DefaultMaxCost
				if opts.OptimizeSize {
					maxCost = inline.DefaultSizeMaxCost
				}
				return inline.Run(work, facts, inline.Options{
					Target:          opts.Target,
					MaxCost:         maxCost,
					OptimizeSize:    opts.OptimizeSize,
					Race:            opts.Race,
					PGO:             opts.PGO,
					ReadBody:        opts.ReadBody,
					ReadRuntimeBody: opts.ReadRuntimeBody,
					Cache:           opts.Cache,
					Debug:           opts.DebugOpt,
					DiagWriter:      opts.DiagWriter,
				})
			},
		},
		{
			Name: "devirtualize-post-inline",
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				if opts.FastO0 {
					return nil
				}
				return devirtualize.Run(work, facts, devirtualize.Options{
					GuardedWPD: true,
					IfaceOnly:  true,
					Debug:      opts.DebugOpt,
					ReadBody:   opts.ReadBody,
					DiagWriter: opts.DiagWriter,
					SpecFacts:  opts.SpecFacts,
				})
			},
		},
		{
			Name: "prove",
			Fn: func(work *goir.Package, _ *ipa.ProgramFacts, opts Options) error {
				if opts.FastO0 {
					return nil
				}
				return prove.Run(work, prove.Options{
					Cache:      opts.Cache,
					Debug:      opts.DebugProve,
					DiagWriter: opts.DiagWriter,
				})
			},
		},
		{
			Name: "preempt",
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				return preempt.Run(work, facts, preempt.Options{
					Debug:      opts.DebugOpt,
					DiagWriter: opts.DiagWriter,
					SpecFacts:  opts.SpecFacts,
				})
			},
		},
		{
			Name: "countred",
			Fn: func(work *goir.Package, _ *ipa.ProgramFacts, opts Options) error {
				if opts.FastO0 || opts.OptimizeSize {
					return nil
				}
				return countred.Run(work, countred.Options{
					Cache: opts.Cache,
				})
			},
		},
		{
			Name: "ehlocal",
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				if opts.FastO0 || opts.DisableInline {
					return nil
				}
				return ehlocal.Run(work, facts, ehlocal.Options{
					OptimizeSize: opts.OptimizeSize,
					Race:         opts.Race,
					ReadBody:     opts.ReadBody,
					Debug:        opts.DebugOpt,
					DiagWriter:   opts.DiagWriter,
					SpecFacts:    opts.SpecFacts,
				})
			},
		},
		{
			Name: "escape",
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				return escape.Run(work, facts, escape.Options{
					Cache:      opts.Cache,
					Debug:      opts.DebugOpt,
					DiagWriter: opts.DiagWriter,
					SpecFacts:  opts.SpecFacts,
				})
			},
		},
		{
			Name: "outline",
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				if opts.FastO0 {
					return nil
				}
				return runOutline(work, facts, opts)
			},
		},
		{
			Name:     "reflect-hooks",
			Required: true,
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				return runReflectHooks(work, facts, opts)
			},
		},
	}
}

// VerifyStage4Dialect performs the lightweight Stage 4 op-dialect check over
// pkg, ensuring no invalid ops or Stage 5 coroutine-only ops (OpCoroAllocFrame,
// OpCoroSuspend) appear in Stage 4 GoIR.
func VerifyStage4Dialect(pkg *goir.Package) error {
	if pkg == nil {
		return fmt.Errorf("opt: nil package")
	}
	for fi := range pkg.NumFuncs() {
		if err := verifyFuncStage4Dialect(pkg.FuncAt(fi)); err != nil {
			return err
		}
	}
	return nil
}

func verifyFuncStage4Dialect(fn goir.Func) error {
	if !fn.IsDefined() || !fn.HasFeature(goir.FeatHasCoroOp|goir.FeatHasInvalidOp) {
		return nil
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpInvalid:
				return fmt.Errorf("opt: dialect violation in %s %s: %s has OpInvalid", fn.Sym(), b, v)
			case goir.OpCoroAllocFrame, goir.OpCoroSuspend:
				return fmt.Errorf("opt: dialect violation in %s %s: Stage 5 op %s (%s) disallowed in Stage 4", fn.Sym(), b, v.Op(), v)
			}
		}
	}
	return nil
}

// verifyStage4DialectDelta checks only functions replaced or newly added in
// work since the pre-pass snapshot before, avoiding redundant full-package
// instruction walks over untouched zero-cloned functions.
func verifyStage4DialectDelta(work *goir.Package, before []goir.Func) error {
	for fi := range work.NumFuncs() {
		fn := work.FuncAt(fi)
		if fi < len(before) && fn == before[fi] {
			continue
		}
		if err := verifyFuncStage4Dialect(fn); err != nil {
			return err
		}
	}
	return nil
}

// RunOn executes all enabled Stage 4 passes directly on a caller-owned mutable
// working *goir.Package (supporting the shared Stage 4->5 mid-end workspace
// owned by internal/dag). It validates Stage 4 op-dialect on entry and across
// modified or newly added functions on exit, runs work.Verify() between passes
// whenever opts.CheckIR is set, and leaves work mutable for downstream Stage 5
// coro lowering.
func RunOn(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if work == nil {
		return fmt.Errorf("opt: nil working package")
	}
	if work.IsFrozen() {
		return fmt.Errorf("opt: expected mutable working package")
	}
	if err := VerifyStage4Dialect(work); err != nil {
		return err
	}
	before := make([]goir.Func, work.NumFuncs())
	for i := range before {
		before[i] = work.FuncAt(i)
	}

	if opts.SpecFacts == nil {
		opts.SpecFacts = make(map[string]ipa.FuncFacts)
	}
	passes := opts.Passes
	if passes == nil {
		passes = DefaultPasses()
	}
	for _, p := range passes {
		if p.Disabled {
			continue
		}
		if opts.Cache != nil {
			opts.Cache.Reset()
		}
		if err := p.Fn(work, facts, opts); err != nil {
			return fmt.Errorf("opt: pass %s: %w", p.Name, err)
		}
		if opts.CheckIR {
			if err := work.Verify(); err != nil {
				return fmt.Errorf("opt: checkir after %s: %w", p.Name, err)
			}
			// When goir.VerifyEnabled() is active, prove.Run and escape.Run
			// already execute their post-pass verifiers; only invoke them here
			// under -d=checkir when goir.VerifyEnabled() is off.
			if !goir.VerifyEnabled() {
				switch p.Name {
				case "prove":
					if err := prove.VerifyPackage(work); err != nil {
						return fmt.Errorf("opt: checkir after %s: %w", p.Name, err)
					}
				case "escape":
					if err := escape.VerifySoundness(work, facts, opts.SpecFacts); err != nil {
						return fmt.Errorf("opt: checkir after %s: %w", p.Name, err)
					}
				}
			}
		}
		if opts.SSAFuncDump != "" && opts.DumpWriter != nil {
			if f := work.Func(opts.SSAFuncDump); f.Valid() {
				fmt.Fprintf(opts.DumpWriter, "=== pass %s ===\n%s", p.Name, f.String())
			}
		}
	}
	if err := verifyStage4DialectDelta(work, before); err != nil {
		return err
	}
	return nil
}

// Run derives ONE mutable working package from frozen src, executes all enabled
// passes sequentially via RunOn (cloning only modified functions), verifies
// between passes when opts.CheckIR is set, and freezes the output ONCE on exit.
// Parent src remains frozen and untouched.
func Run(src *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
	if src == nil {
		return nil, fmt.Errorf("opt: nil input package")
	}
	work := src.Derive()
	if err := RunOn(work, facts, opts); err != nil {
		return nil, err
	}
	if err := work.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("opt: final verify: %w", err)
	}
	return work, nil
}
