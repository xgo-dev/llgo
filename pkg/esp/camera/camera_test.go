//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package camera

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func validCameraConfig() Config {
	return Config{
		Width: 320, Height: 240,
		Data:  [8]int32{4, 5, 6, 7, 15, 16, 17, 18},
		VSYNC: 3, DE: 2, PCLK: 1, XCLK: 0,
	}
}

func resetCamera() {
	s_inited = false
	s_cfg = Config{}
	s_frameBytes = 0
}

type fakeCam struct {
	initRet    int32
	captureRet int32
	captureN   int32
	captureErr int32
	deinitRet  int32
	initCalls  int
	capBuf     *byte
	capLen     int32
	capTimeout int32
	deinitN    int
}

func installCam(t *testing.T, f *fakeCam) {
	t.Helper()
	oldInit, oldCap, oldDeinit := init_, capture_, deinit_
	t.Cleanup(func() {
		init_, capture_, deinit_ = oldInit, oldCap, oldDeinit
		resetCamera()
	})
	init_ = func() int32 { f.initCalls++; return f.initRet }
	capture_ = func(buf *byte, n int32, timeoutMs int32) (int32, int32) {
		f.capBuf, f.capLen, f.capTimeout = buf, n, timeoutMs
		return f.captureN, f.captureErr
	}
	deinit_ = func() int32 { f.deinitN++; return f.deinitRet }
}

func TestDefaultStubAndConfig(t *testing.T) {
	var b byte
	if init_() != errUnsupported || deinit_() != errUnsupported {
		t.Fatal("default stub bindings")
	}
	if n, code := capture_(&b, 1, 1); n != 0 || code != errUnsupported {
		t.Fatalf("capture stub = %d/%d", n, code)
	}
	c := validCameraConfig()
	if !validConfig(c) {
		t.Fatal("valid config rejected")
	}
	for _, mut := range []func(*Config){
		func(c *Config) { c.Width = 0 },
		func(c *Config) { c.Height = 0 },
		func(c *Config) { c.Width, c.Height = 321, 240 },
		func(c *Config) { c.Width = 4096 },
		func(c *Config) { c.Data[0] = -1 },
		func(c *Config) { c.Data[0] = 22 },
		func(c *Config) { c.VSYNC = 25 },
		func(c *Config) { c.DE = 49 },
		func(c *Config) { c.PCLK = -1 },
		func(c *Config) { c.XCLK = 64 },
		func(c *Config) { c.XCLKFreq = 30_000_000 },
		func(c *Config) { c.XCLKFreq = 3_000_000 },
		func(c *Config) { c.XCLKFreq = 1 },
		func(c *Config) { c.XCLKFreq = 156_250 },
	} {
		x := c
		mut(&x)
		if validConfig(x) {
			t.Errorf("invalid config accepted: %+v", x)
		}
	}
	// Zero XCLKFreq defaults to 20 MHz and is valid.
	c.XCLKFreq = 0
	if !validConfig(c) {
		t.Fatal("zero XCLKFreq rejected")
	}
}

func TestStateMachineAndErrors(t *testing.T) {
	resetCamera()
	if err := Deinit(); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Deinit before Init: %v", err)
	}
	if _, err := Capture(nil, 10); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Capture before Init: %v", err)
	}
	f := &fakeCam{initRet: errUnsupported}
	installCam(t, f)
	bad := validCameraConfig()
	bad.Width = 0
	if err := Init(bad); !errors.Is(err, ErrBadConfig) {
		t.Fatalf("bad config: %v", err)
	}
	if err := Init(validCameraConfig()); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("init unsupported: %v", err)
	}
	if s_inited {
		t.Fatal("failed Init set state")
	}
	f.initRet = 0
	if err := Init(validCameraConfig()); err != nil {
		t.Fatal(err)
	}
	if err := Init(validCameraConfig()); !errors.Is(err, ErrAlreadyInit) {
		t.Fatalf("second Init: %v", err)
	}
	if _, err := Capture(make([]byte, 10), 10); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("small buffer: %v", err)
	}
	buf := make([]byte, 320*240)
	f.captureN = 320 * 240
	f.captureErr = 0
	if n, err := Capture(buf, 50); err != nil || n != 320*240 || f.capLen != 320*240 || f.capTimeout != 50 {
		t.Fatalf("Capture: n=%d err=%v len=%d timeout=%d", n, err, f.capLen, f.capTimeout)
	}
	f.captureN = 0
	f.captureErr = errTimeout
	if _, err := Capture(buf, 10); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Capture timeout: %v", err)
	}
	f.deinitRet = errTimeout
	if err := Deinit(); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Deinit error: %v", err)
	}
	if s_inited {
		t.Fatal("Deinit failure left state")
	}
	if f.deinitN != 1 {
		t.Fatalf("deinit calls = %d", f.deinitN)
	}
}

func TestErrOf(t *testing.T) {
	initSentinels()
	for code, want := range map[int32]*esperr.Error{
		0: nil, errNotInit: ErrNotInit, errAlreadyInit: ErrAlreadyInit,
		errBadConfig: ErrBadConfig, errBadFrame: ErrBadFrame,
		errTimeout: ErrTimeout, errDMA: ErrDMA, errUnsupported: ErrUnsupported,
	} {
		got := errOf(code)
		if want == nil {
			if got != nil {
				t.Errorf("errOf(%d) = %v", code, got)
			}
			continue
		}
		if !errors.Is(got, want) {
			t.Errorf("errOf(%d) = %v want %v", code, got, want)
		}
	}
	if got := errOf(0x102); got == nil || esperr.Code(got) != 0x102 {
		t.Errorf("unknown code: %v", got)
	}
}
