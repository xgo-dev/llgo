// Package dwarfgen attaches DWARF variable, coroutine frame (DW_OP_plus_uconst),
// and inlined-call debug metadata to Layer-2 LIR units
// (mirroring cmd/compile/internal/dwarfgen).
package dwarfgen

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// Options configures DWARF debug generation for native, Wasm, and embedded targets.
type Options struct {
	Target     *target.Spec
	SplitDWARF bool
}

// Emit annotates cgu with target DWARF metadata prior to Stage 7 backend emission.
func Emit(cgu *lir.CGU, opts Options) error {
	panic("not implemented")
}
