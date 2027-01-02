// Package wdt provides a bare-metal hardware Main Watchdog Timer (TIMG0 MWDT0)
// driver for ESP32-C3, ESP32-S31 and ESP32-S3.
//
// Enable configures Stage 0 to perform a full system reset if Feed is not
// called within timeoutMs milliseconds. All register writes are bracketed by
// the TIMG write-protect unlock key (0x50D83AA1) and re-locked immediately so
// stray pointer writes cannot accidentally disarm the watchdog.
package wdt

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

const (
	// MinTimeoutMs and MaxTimeoutMs bound the hardware watchdog timeout.
	MinTimeoutMs uint32 = 100
	MaxTimeoutMs uint32 = 600_000 // 10 minutes

	// TIMG0 MWDT0 register offsets (identical on ESP32-C3/S31/S3).
	regWDTConfig0  uintptr = 0x48
	regWDTConfig1  uintptr = 0x4C
	regWDTConfig2  uintptr = 0x50
	regWDTFeed     uintptr = 0x60
	regWDTWProtect uintptr = 0x64

	wdtWriteKey uint32 = 0x50D83AA1

	// TIMG_WDTCONFIG0 bit definitions.
	wdtEnBit          uint32 = 1 << 31
	wdtStg0Shift      uint32 = 29
	wdtStgActionSys   uint32 = 3 // 3 = reset system
	wdtConfUpdateBit  uint32 = 1 << 22
	wdtUseXTALBit     uint32 = 1 << 21 // ESP32-C3: select 40 MHz XTAL clock
	wdtCPUResetLen    uint32 = 3 << 18 // 400 ns
	wdtSysResetLen    uint32 = 3 << 15 // 400 ns
	wdtProCPUResetBit uint32 = 1 << 13

	// wdtPrescale40MHz divides a 40 MHz clock by 20,000 -> 2,000 Hz
	// (0.5 ms per tick) on the C3/S31; the S3 divides its 80 MHz APB clock
	// by 40,000 for the same tick.
	wdtPrescale40MHz uint32 = 20_000
	wdtTicksPerMs    uint32 = 2
	wdtDivCntRstBit  uint32 = 1 << 0

	errUnsupported int32 = 0x7F00
)

var (
	// ErrInvalidTimeout reports a timeout outside [MinTimeoutMs, MaxTimeoutMs].
	ErrInvalidTimeout error
)

// initSentinels builds the sentinel block. It runs from Enable, not from
// package init: llgo never invokes this package's init, and the llgo
// var-initializer context does not execute the cross-package call that
// constructs an esperr value (both leave every sentinel nil, and Enable's
// own guard is the first consumer).
func initSentinels() {
	if ErrInvalidTimeout != nil {
		return
	}
	ErrInvalidTimeout = esperr.New("esp/wdt: invalid timeout")
}

func encodeConfig0(enable bool, extraFlags uint32) uint32 {
	if !enable {
		return wdtConfUpdateBit
	}
	return wdtEnBit |
		(wdtStgActionSys << wdtStg0Shift) |
		wdtConfUpdateBit |
		extraFlags |
		wdtCPUResetLen |
		wdtSysResetLen |
		wdtProCPUResetBit
}

func encodeConfig1(prescale uint32) uint32 {
	return ((prescale & 0xFFFF) << 16) | wdtDivCntRstBit
}

func timeoutTicks(timeoutMs uint32) uint32 {
	return timeoutMs * wdtTicksPerMs
}

// Enable starts TIMG0 MWDT0 with a Stage 0 system-reset timeout of timeoutMs
// milliseconds and immediately feeds the counter.
func Enable(timeoutMs uint32) error {
	initSentinels()
	if timeoutMs < MinTimeoutMs || timeoutMs > MaxTimeoutMs {
		return esperr.Wrap("wdt: enable", ErrInvalidTimeout)
	}
	if rc := hwEnable(timeoutMs); rc != 0 {
		return esperr.Coded(rc, "WDT_ERR_UNSUPPORTED")
	}
	return nil
}

// Feed resets the hardware watchdog countdown. Safe to call repeatedly from
// the application's main loop or supervisor goroutine.
func Feed() {
	hwFeed()
}

// Disable stops TIMG0 MWDT0 cleanly.
func Disable() {
	hwDisable()
}

// Enabled reports whether TIMG0 MWDT0 is currently armed.
func Enabled() bool {
	return hwEnabled()
}
