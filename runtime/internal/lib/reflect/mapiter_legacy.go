//go:build !go1.24

package reflect

import "github.com/xgo-dev/llgo/runtime/internal/runtime/goarch"

// Before Go 1.24 the map iterator occupied twelve words.
const mapIterCursorSize = 12 * goarch.PtrSize
