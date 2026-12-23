// Package staticdata lowers package globals, //go:embed payloads, static
// string/slice backing tables, and package init tasks into lir.Global entries
// during Stage 6 lowering (mirroring cmd/compile/internal/staticdata).
package staticdata

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

// Options carries package-local init decisions from lower. Zero retains all initializers.
type Options struct {
	SkipInit        bool
	PrunedInitStmts []uint32
}

// Lower converts pkg's globals, embed blobs, and init registration tables into
// physical lir.Global records inside cgu.
func Lower(pkg *goir.Package, cgu *lir.CGU, opts Options) error {
	panic("not implemented")
}
