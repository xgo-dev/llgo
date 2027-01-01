//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package vendortask

import "testing"

func TestHostStubs(t *testing.T) {
	if Active() || OnStack() || Yield() || Sleep(1) {
		t.Fatal("host stubs must be inert")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("Run must panic on host")
		}
	}()
	Run(nil, nil, 0)
}
