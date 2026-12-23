// Package devirtualize implements Stage 4.1 closed-world RTA, factory-return,
// and guarded bimorphic/monomorphic interface devirtualization over GoIR
// (mirroring cmd/compile/internal/devirtualize).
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

// Package rewrites provably monomorphic/factory interface calls in frozen pkg
// into direct static calls and returns a newly frozen output package.
func Package(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
	panic("not implemented")
}
