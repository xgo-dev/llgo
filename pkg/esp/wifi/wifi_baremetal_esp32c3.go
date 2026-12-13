//go:build llgo && baremetal && esp32c3flash

package wifi

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
)
