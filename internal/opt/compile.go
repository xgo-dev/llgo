// Package opt orchestrates Stage 4 single-pass forward optimization over GoIR
// in strict topological order using a cmd/compile/internal/ssa/compile.go-style
// pass table. opt.Run derives ONE mutable working package at stage entry, runs
// all enabled passes sequentially over that single working package (running
// work.Verify() between passes only when -d=checkir is set), and freezes ONCE
// at stage exit.
package opt

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/devirtualize"
	"github.com/xgo-dev/llgo/internal/escape"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/inline"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// Options configures Stage 4 optimization passes, cross-package body lookup,
// debug flags, and verification.
type Options struct {
	Target      *target.Spec
	CallConv    directive.CallConv
	Cache       *ssa.Cache
	ReadBody    inline.BodyReader // L2-cache-backed cross-package callee body lookup for inline
	Passes      []Pass            // Optional pass list override (defaults to DefaultPasses())
	CheckIR     bool              // -d=checkir: run work.Verify() after every pass
	SSAFuncDump string            // LLGOSSAFUNC=<sym>: dump textual IR after each pass
	DumpWriter  io.Writer         // Output sink for SSAFuncDump
	DebugOpt    int               // -m verbosity (inline, escape, devirtualize)
	DebugProve  int               // -d=prove verbosity
	EnableFMV   bool              // Enable CPU-feature Function Multi-Versioning outlining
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
// Passes still in structural-design placeholder state are marked Disabled so
// opt.Run(src, facts, opt.Options{...}) runs directly through implemented passes
// without requiring callers to override Passes.
func DefaultPasses() []Pass {
	return []Pass{
		{
			Name:     "devirtualize",
			Disabled: true, // Phase 0/1 pass body pending
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				return devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true, Debug: opts.DebugOpt})
			},
		},
		{
			Name: "inline",
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				return inline.Run(work, facts, inline.Options{
					MaxCost:  inline.DefaultMaxCost,
					ReadBody: opts.ReadBody,
					Cache:    opts.Cache,
					Debug:    opts.DebugOpt,
				})
			},
		},
		{
			Name:     "escape",
			Disabled: true, // Phase 0/1 pass body pending
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
				return escape.Run(work, facts, escape.Options{Cache: opts.Cache, Debug: opts.DebugOpt})
			},
		},
		{
			Name:     "prove",
			Disabled: true, // Phase 0/1 pass body pending
			Fn: func(work *goir.Package, _ *ipa.ProgramFacts, opts Options) error {
				return prove.Run(work, prove.Options{Cache: opts.Cache, Debug: opts.DebugProve})
			},
		},
	}
}

// Run derives ONE mutable working package from frozen src, executes all enabled
// passes sequentially over that working package (cloning only modified functions),
// verifies between passes when opts.CheckIR is set, and freezes the output ONCE
// on exit. Parent src remains frozen and untouched.
func Run(src *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
	if src == nil {
		return nil, fmt.Errorf("opt: nil input package")
	}
	work := src.Derive()
	passes := opts.Passes
	if passes == nil {
		passes = DefaultPasses()
	}
	for _, p := range passes {
		if p.Disabled {
			continue
		}
		if err := p.Fn(work, facts, opts); err != nil {
			return nil, fmt.Errorf("opt: pass %s: %w", p.Name, err)
		}
		if opts.CheckIR {
			if err := work.Verify(); err != nil {
				return nil, fmt.Errorf("opt: checkir after %s: %w", p.Name, err)
			}
		}
		if opts.SSAFuncDump != "" && opts.DumpWriter != nil {
			if f := work.Func(opts.SSAFuncDump); f.Valid() {
				fmt.Fprintf(opts.DumpWriter, "=== pass %s ===\n%s", p.Name, f.String())
			}
		}
	}
	if err := work.Verify(); err != nil {
		return nil, fmt.Errorf("opt: final verify: %w", err)
	}
	work.Freeze()
	return work, nil
}
