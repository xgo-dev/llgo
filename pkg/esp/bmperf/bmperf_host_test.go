//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package bmperf

import "testing"

func TestHostElapsedSpinPanics(t *testing.T) {
	expect := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic on host", name)
			}
		}()
		fn()
	}
	expect("Elapsed", func() { Elapsed(1) })
	expect("SpinCycles", func() { SpinCycles(10) })
}
