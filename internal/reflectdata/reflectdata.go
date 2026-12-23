// Package reflectdata emits target- and Go-version-accurate RTTI type
// descriptors, compiler-synthesized per-struct Eq/Hash routines, and interface
// itables/vtables during Stage 6 lowering (mirroring cmd/compile/internal/reflectdata).
package reflectdata

import (
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// Options configures RTTI descriptor ABI layout for Go 1.24+ targets.
type Options struct {
	// Set only when IPA proves that the reachable program can omit full tables.
	PruneMethodTables bool
	Target            *target.Spec
	GoVersion         string
	CallConv          directive.CallConv
}

// Lower populates RTTI globals, synthesized Eq/Hash functions, and itable
// descriptors in cgu for all reachable types in pkg.
func Lower(pkg *goir.Package, cgu *lir.CGU, opts Options) error {
	panic("not implemented")
}
