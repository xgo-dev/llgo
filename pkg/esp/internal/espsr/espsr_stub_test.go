//go:build !(llgo && baremetal && ((esp32s31 && esp32s31.f) || esp32s3))

package espsr

import "testing"

func TestEnsureLinkedStub(t *testing.T) {
	if got := EnsureLinked(); got != 0 {
		t.Errorf("EnsureLinked() = %d, want 0", got)
	}
}
