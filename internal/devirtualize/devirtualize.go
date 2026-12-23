// Package devirtualize implements Stage 4.1 closed-world RTA, factory-return,
// and guarded bimorphic/monomorphic interface devirtualization over a mutable
// working GoIR package (mirroring cmd/compile/internal/devirtualize).
package devirtualize

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// Options configures devirtualization diagnostics and guarded WPD tagging.
type Options struct {
	GuardedWPD bool // Tag 1-2 target interface sites with goir.FlagGuardedWPD
	Debug      int  // -m diagnostic verbosity (0=off)
}

// Run rewrites provably monomorphic/factory interface calls inside the mutable
// working package pkg (cloning only modified functions via fn.CloneInto(pkg)
// and pkg.ReplaceFunc). Ownership of Derive/Freeze belongs to opt.Run.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	panic("not implemented")
}
