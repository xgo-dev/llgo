//go:build !(llgo && baremetal && ((esp32s31 && esp32s31.f) || esp32s3))

package wakenet

import (
	"errors"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestStubEntryPoints(t *testing.T) {
	if err := Init(Config{}); !errors.Is(err, errUnsupported) {
		t.Errorf("Init = %v, want errUnsupported", err)
	}
	if ModelName() != "" || ChunkSamples() != 0 || SampleRate() != 0 {
		t.Error("stub accessors returned non-zero")
	}
	if state, err := Detect(nil); state != 0 || !errors.Is(err, errUnsupported) {
		t.Errorf("Detect = %d, %v", state, err)
	}
	if err := Close(); !errors.Is(err, errUnsupported) {
		t.Errorf("Close = %v", err)
	}
}

func TestWrapCode(t *testing.T) {
	cases := []struct {
		code int32
		want error
	}{
		{0, nil},
		{-1, ErrNotReady},
		{-2, ErrCore1},
		{-3, ErrMapFailed},
		{-4, ErrMapFailed},
		{-5, ErrEngineFail},
		{-6, ErrNotFound},
		{-7, ErrBadValue},
		{-8, ErrNotFound},
		{-9, ErrNotFound},
	}
	for _, c := range cases {
		err := wrapCode(c.code)
		if !errors.Is(err, c.want) {
			t.Errorf("wrapCode(%d) = %v, want %v", c.code, err, c.want)
		}
	}
	err := wrapCode(-42)
	if err == nil || esperr.Code(err) != -42 {
		t.Errorf("wrapCode(-42) = %v", err)
	}
	if want := "esp/wakenet: glue failure"; !strings.Contains(err.Error(), want) {
		t.Errorf("wrapCode(-42).Error() = %q, want %q", err.Error(), want)
	}
}
