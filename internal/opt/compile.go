// Package opt orchestrates Stage 4 single-pass forward optimization over GoIR
// in strict topological order using a cmd/compile/internal/ssa/compile.go-style
// pass table, optional post-pass checkir verification, and LLGOSSAFUNC dumps.
package opt

import (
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

// Options configures Stage 4 optimization passes, debug flags, and verification.
type Options struct {
	Target      *target.Spec
	CallConv    directive.CallConv
	Cache       *ssa.Cache
	CheckIR     bool   // -d=checkir: run pkg.Verify() after every pass
	SSAFuncDump string // LLGOSSAFUNC=<sym>: dump textual/HTML IR after each pass
	DebugOpt    int    // -m verbosity (inline, escape, devirtualize)
	DebugProve  int    // -d=prove verbosity
	EnableFMV   bool   // Enable CPU-feature Function Multi-Versioning outlining
}

// Pass describes one strictly forward Stage 4 optimization pass
// (mirroring cmd/compile/internal/ssa.pass).
type Pass struct {
	Name     string
	Required bool
	Disabled bool
	Fn       func(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error)
}

// DefaultPasses returns the canonical one-way Stage 4 pass pipeline.
// Every pass runs at most once; downstream passes never loop back to upstream passes.
func DefaultPasses() []Pass {
	return []Pass{
		{
			Name: "devirtualize",
			Fn: func(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
				return devirtualize.Package(pkg, facts, devirtualize.Options{GuardedWPD: true, Debug: opts.DebugOpt})
			},
		},
		{
			Name: "inline",
			Fn: func(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
				return inline.Package(pkg, facts, inline.Options{MaxCost: inline.DefaultMaxCost, Cache: opts.Cache, Debug: opts.DebugOpt})
			},
		},
		{
			Name: "escape",
			Fn: func(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
				return escape.Package(pkg, facts, escape.Options{Cache: opts.Cache, Debug: opts.DebugOpt})
			},
		},
		{
			Name: "prove",
			Fn: func(pkg *goir.Package, _ *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
				return prove.Package(pkg, prove.Options{Cache: opts.Cache, Debug: opts.DebugProve})
			},
		},
	}
}

// Run executes the Stage 4 forward pass pipeline over frozen pkg and returns
// the newly frozen optimized GoIR package.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
	panic("not implemented")
}
