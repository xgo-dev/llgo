// Host checks for the SPI-host stub edge paths and pure helpers: both
// buffers empty no-ops, error-code mapping, the tx zero-padding staging, the
// tx half of WriteRead, and the pre-divider fallback.
package spi

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// TestSPIErrOf pins the error-code mapping, including the zero code that
// maps to a nil error and unknown codes that become coded esperr errors.
func TestSPIErrOf(t *testing.T) {
	if err := errOf(0); err != nil {
		t.Fatalf("errOf(0) = %v, want nil", err)
	}
	cases := []struct {
		code int32
		want error
	}{
		{errNotInit, ErrNotInit},
		{errBadFrequency, ErrBadFrequency},
		{errBusy, ErrBusy},
	}
	for _, tc := range cases {
		if got := errOf(tc.code); got != tc.want {
			t.Fatalf("errOf(%#x) = %v, want %v", tc.code, got, tc.want)
		}
	}
	err := errOf(0x1234)
	if esperr.Code(err) != 0x1234 {
		t.Fatalf("errOf(0x1234) = %v (code %#x), want coded 0x1234", err, esperr.Code(err))
	}
}

// TestSPIStubTransferPadPath exercises the tx-shorter-than-rx zero-padding
// staging on a host build, where the transfer binding reports
// errUnsupported after the padding buffer has been built.
func TestSPIStubTransferPadPath(t *testing.T) {
	if n, err := Transfer(nil, nil); n != 0 || err != nil {
		t.Fatalf("Transfer(nil,nil) = (%d,%v), want (0,nil)", n, err)
	}
	if n, err := Transfer([]byte{0xAA}, make([]byte, 4)); n != 0 || esperr.Code(err) != errUnsupported {
		t.Fatalf("Transfer(short tx) = (%d,%v), want errUnsupported", n, err)
	}
	// rx not a multiple of four also goes through the word-rounded staging.
	if n, err := Transfer([]byte{1, 2, 3}, make([]byte, 5)); n != 0 || esperr.Code(err) != errUnsupported {
		t.Fatalf("Transfer(unrounded rx) = (%d,%v), want errUnsupported", n, err)
	}
}

// TestSPIStubWriteReadTxPath exercises WriteRead's tx half on a host build,
// where the binding reports errUnsupported. An all-empty call stays a no-op.
func TestSPIStubWriteReadTxPath(t *testing.T) {
	if err := WriteRead(nil, nil); err != nil {
		t.Fatalf("WriteRead(nil,nil) = %v, want nil", err)
	}
	if err := WriteRead([]byte{1, 2}, nil); esperr.Code(err) != errUnsupported {
		t.Fatalf("WriteRead(tx only) = %v, want errUnsupported", err)
	}
}

// TestSPIStubActualFreqError checks the error propagation of ActualFreqKHz.
func TestSPIStubActualFreqError(t *testing.T) {
	khz, err := ActualFreqKHz()
	if khz != 0 || esperr.Code(err) != errUnsupported {
		t.Fatalf("ActualFreqKHz() = (%d,%v), want (0,errUnsupported)", khz, err)
	}
}

// TestSpiPreDivFallback pins the fallback when no pre-divider in the valid
// range divides the 480 MHz source cleanly: minPre is returned and the
// CLOCK register still takes the clk_equ_sysclk bypass for the resulting
// 480/17 source.
func TestSpiPreDivFallback(t *testing.T) {
	const hz = 480_000_000 / 17 // integer division => total = 17
	if got := spiPreDiv(hz); got != 17 {
		t.Fatalf("spiPreDiv(%d) = %d, want 17 (minPre fallback)", hz, got)
	}
	if got := spiClockReg(480_000_000/17, hz); got != spiClkEquSysclk {
		t.Fatalf("spiClockReg = %#x, want clk_equ_sysclk %#x", got, spiClkEquSysclk)
	}
}
