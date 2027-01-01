//go:build !unix && go1.24 && !wasm && !baremetal && !nogc

package runtimehooks

import "time"

func processCPUTime() (time.Duration, bool) {
	return 0, false
}
