// Package inline implements Stage 4.2 unified intra- and cross-package
// cost-model inlining over GoIR (mirroring cmd/compile/internal/inline).
package inline

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// DefaultMaxCost mirrors cmd/compile/internal/inline's default inline budget.
const DefaultMaxCost int32 = 80

// Options configures inline budget, cache reuse, and -m diagnostics.
type Options struct {
	MaxCost int32
	Cache   *ssa.Cache
	Debug   int // -m diagnostic verbosity (0=off)
}

// Package performs single-pass intra- and cross-package inlining followed by
// local SSA cleanup on frozen pkg and returns a newly frozen output package.
func Package(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
	panic("not implemented")
}
