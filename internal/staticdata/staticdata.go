// Package staticdata lowers package globals, //go:embed payloads, static
// string/slice backing tables, and package init tasks into lir.Global entries
// during Stage 6 lowering (mirroring cmd/compile/internal/staticdata).
package staticdata

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

// Options carries package-local init and `-ldflags -X` override decisions from
// Stage 6 lower. Zero retains all initializers with no string overrides.
// Applying `-X` string overrides here (Stage 6.1) instead of Stage 2 keeps L2
// Canonical goir 100% program-independent and shared across all entries/builds.
type Options struct {
	SkipInit        bool
	PrunedInitStmts []uint32
	StringOverrides map[string]string // Package-local `-ldflags -X` overrides (sym -> value)
}

// Lower converts pkg's globals, embed blobs, and init registration tables into
// physical lir.Global records inside cgu.
func Lower(pkg *goir.Package, cgu *lir.CGU, opts Options) error {
	panic("not implemented")
}
