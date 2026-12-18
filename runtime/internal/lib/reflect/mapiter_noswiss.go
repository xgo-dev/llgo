//go:build go1.24 && !go1.26 && !goexperiment.swissmap

package reflect

import "github.com/xgo-dev/llgo/runtime/internal/runtime/goarch"

// Go 1.24 and 1.25 added a uint64 clear generation to the old iterator.
const mapIterCursorSize = 12*goarch.PtrSize + 8
