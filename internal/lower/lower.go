// Package lower orchestrates Stage 6 strictly monotonic lowering from post-coro
// GoIR to frozen Layer-2 LIR (composing reflectdata, staticdata, C-ABI/CFence,
// defer/EH, liveness/GC shadow stack, dwarfgen, and the final cgu.Verify gate).
package lower

import (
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
type Options struct {
	Target    *target.Spec
	GoVersion string
	GCCaps    gc.GCModeCaps
	CallConv  directive.CallConv
	Cache     *ssa.Cache
	DebugInfo bool
}

// Keep typed references to subpackage contracts explicit for arch_test boundary verification.
var (
	_ func(*goir.Package, *lir.CGU, reflectdata.Options) error                   = reflectdata.Lower
	_ func(*goir.Package, *lir.CGU) error                                        = staticdata.Lower
	_ func(*lir.Func, liveness.RootInput, gc.GCModeCaps) (*liveness.Plan, error) = liveness.Analyze
	_ func(*lir.CGU, dwarfgen.Options) error                                     = dwarfgen.Emit
	_ bitvec.BitVec
)

// Run lowers frozen post-coro pkg into a verified, frozen Layer-2 lir.CGU.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*lir.CGU, error) {
	panic("not implemented")
}
