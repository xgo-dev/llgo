//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package bmperf

import "testing"

// TestHostPanics pins the honest-host contract: without a register window
// the harness refuses to invent numbers.
func TestHostPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Cycles on a host build did not panic")
		}
	}()
	_ = Cycles()
}
