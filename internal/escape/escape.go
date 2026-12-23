// Package escape implements Stage 4.3 single-pass post-inline escape analysis
// over a mutable working GoIR package, promoting non-escaping allocations to
// stack, Per-G dstack, or stack-allocated SwissMaps (mirroring cmd/compile/internal/escape).
package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// Stack promotion safety caps (matching Go's MaxImplicitStackVarSize and
// protecting 512 KiB worker stacks from stack overflow).
const (
	MaxStackObjBytes  int64 = 64 << 10
	MaxFuncStackBytes int64 = 128 << 10
)

// Options configures escape analysis diagnostics (-m / -m=2) and cache reuse.
type Options struct {
	Cache *ssa.Cache
	Debug int // -m diagnostic verbosity (0=off, 1=escapes, 2=reasons)
}

// Run computes post-inline allocation placement, FlagNoScan, FlagDStack,
// FlagStackMap, and NoCapture summaries inside the mutable working package pkg
// (cloning only modified functions). Ownership of Derive/Freeze belongs to opt.Run.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	panic("not implemented")
}
