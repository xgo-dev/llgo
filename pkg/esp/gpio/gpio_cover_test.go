//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package gpio

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestErrOf(t *testing.T) {
	if errOf(0) != nil {
		t.Errorf("errOf(0) = %v", errOf(0))
	}
	err := errOf(0x55)
	if err == nil || esperr.Code(err) != 0x55 {
		t.Errorf("errOf(0x55) = %v", err)
	}
}

func TestPeekPokePanicOnHost(t *testing.T) {
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Peek did not panic on host")
			}
		}()
		Peek(0x1000)
	}()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Poke did not panic on host")
			}
		}()
		Poke(0x1000, 1)
	}()
}
