//go:build llgo && baremetal && !llgo.idf && esp32c3flash

package wifi

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
)
