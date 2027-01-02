//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package mmio

import (
	"strings"
	"testing"
)

func expectPanic(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Errorf("%s did not panic", name)
			return
		}
		if s, ok := r.(string); !ok || !strings.Contains(s, "no register layer") {
			t.Errorf("%s panic = %v, want no-register-layer message", name, r)
		}
	}()
	fn()
}

func TestHostStubsPanic(t *testing.T) {
	expectPanic(t, "Read32", func() { Read32(0x1000) })
	expectPanic(t, "Write32", func() { Write32(0x1000, 1) })
	expectPanic(t, "Set32", func() { Set32(0x1000, 1) })
	expectPanic(t, "Clear32", func() { Clear32(0x1000, 1) })
	expectPanic(t, "Cycles", func() { Cycles() })
	expectPanic(t, "TicksPerUs", func() { TicksPerUs() })
	expectPanic(t, "SARAcquire", func() { SARAcquire(SAROwnerADC) })
	expectPanic(t, "SARRelease", func() { SARRelease(SAROwnerADC) })
}
