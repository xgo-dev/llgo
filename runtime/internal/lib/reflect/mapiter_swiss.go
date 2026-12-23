//go:build go1.26 || goexperiment.swissmap

package reflect

import "github.com/xgo-dev/llgo/runtime/internal/runtime/goarch"

// Go's Swiss map iterator has eight word-sized slots and four uint64s.
const mapIterCursorSize = 8*goarch.PtrSize + 4*8
