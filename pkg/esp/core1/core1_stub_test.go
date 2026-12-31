//go:build !(llgo && baremetal && (esp32s31 || esp32s3))

// Host tests for the stub surface: no second HP core exists, so the entry
// points report failure and the slot is reported idle.
package core1

import "testing"

func TestStubAPI(t *testing.T) {
	if Ensure() {
		t.Fatal("Ensure on host should be false")
	}
	if Run(func() {}) {
		t.Fatal("Run on host should be false")
	}
	if Post(func() {}) {
		t.Fatal("Post on host should be false")
	}
	if !Idle() {
		t.Fatal("Idle on host should be true")
	}
	if !Wait() {
		t.Fatal("Wait on host should be true")
	}
}
