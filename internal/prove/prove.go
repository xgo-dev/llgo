// Package prove implements Stage 4.4 poset-based bounds-check and nil-check
// elimination over a mutable working GoIR package (mirroring cmd/compile/internal/ssa/prove.go).
package prove

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// Options configures -d=prove diagnostics and per-worker scratch cache reuse.
type Options struct {
	Cache *ssa.Cache
	Debug int // -d=prove diagnostic verbosity (0=off)
}

// Run proves in-bounds and non-nil facts using dominator trees and loop
// induction variables inside the mutable working package pkg (cloning only
// modified functions). Ownership of Derive/Freeze belongs to opt.Run.
func Run(pkg *goir.Package, opts Options) error {
	panic("not implemented")
}
