//go:build llgo && baremetal && esp32c3flash

package ble

import _ "github.com/xgo-dev/llgo/pkg/esp/internal/nimble"

func bleEnsureBoot() {}

func bleTaskDelay(ticks uint32) { cVTaskDelay(ticks) }
