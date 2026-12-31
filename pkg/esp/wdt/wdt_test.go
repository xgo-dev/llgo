//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host-build tests for the watchdog surface: config encoding, validation and
// the honest-stub contract.
package wdt

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestWDTConfigEncoding(t *testing.T) {
	cfg := encodeConfig0(true, wdtUseXTALBit)
	if cfg&wdtEnBit == 0 {
		t.Fatalf("expected WDT_EN bit set in %#x", cfg)
	}
	if (cfg>>wdtStg0Shift)&0x3 != wdtStgActionSys {
		t.Fatalf("expected STG0=3 (system reset) in %#x", cfg)
	}
	if cfg&wdtConfUpdateBit == 0 {
		t.Fatalf("expected CONF_UPDATE_EN set in %#x", cfg)
	}
	if cfg&wdtUseXTALBit == 0 {
		t.Fatalf("expected USE_XTAL set in %#x", cfg)
	}

	if got := encodeConfig0(false, wdtUseXTALBit); got != wdtConfUpdateBit {
		t.Fatalf("disable config0 = %#x, want %#x", got, wdtConfUpdateBit)
	}
	if got := encodeConfig1(wdtPrescale40MHz); got != ((20000 << 16) | wdtDivCntRstBit) {
		t.Fatalf("config1 = %#x, want %#x", got, uint32((20000<<16)|wdtDivCntRstBit))
	}
	if got := timeoutTicks(5000); got != 10000 {
		t.Fatalf("timeoutTicks(5000) = %d, want 10000", got)
	}
}

func TestWDTValidationAndStub(t *testing.T) {
	if err := Enable(50); !errors.Is(err, ErrInvalidTimeout) {
		t.Fatalf("Enable(50) = %v, want ErrInvalidTimeout", err)
	}
	if err := Enable(MaxTimeoutMs + 1); !errors.Is(err, ErrInvalidTimeout) {
		t.Fatalf("Enable(Max+1) = %v, want ErrInvalidTimeout", err)
	}
	if err := Enable(5000); esperr.Code(err) != errUnsupported {
		t.Fatalf("Enable(5000) on host = %v, want errUnsupported", err)
	}
	if Enabled() {
		t.Fatal("Enabled() on host should be false")
	}
	Feed()
	Disable()
}
