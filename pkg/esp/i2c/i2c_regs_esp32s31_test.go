//go:build esp32s31

// Host checks for the ESP32-S31 I2C register table. The values are pinned
// against the ESP-IDF v6.1.1 SOC headers cited in i2c_regs_esp32s31.go.
package i2c

import "testing"

// TestI2CRegisterTableS31 pins the port windows, clock-tree control words,
// GPIO matrix signal indices and pad map the driver relies on.
func TestI2CRegisterTableS31(t *testing.T) {
	if i2cPortCount != 2 {
		t.Fatalf("i2cPortCount = %d, want 2 (the two HP ports; LP_I2C is separate)", i2cPortCount)
	}
	if i2cPortBase(0) != 0x20385000 || i2cPortBase(1) != 0x20386000 {
		t.Fatalf("i2cPortBase = %#x/%#x, want 0x20385000/0x20386000", i2cPortBase(0), i2cPortBase(1))
	}
	// Any value other than 1 maps to port 0, matching the S3 selector.
	if i2cPortBase(2) != 0x20385000 {
		t.Fatalf("i2cPortBase(2) = %#x, want port 0 fallback", i2cPortBase(2))
	}
}

// TestI2CClkCtrlAddrS31 pins the per-port HP_SYS_CLKRST control registers
// (0x20587000 + 0xdc / 0xe0, hp_sys_clkrst_reg.h:2296,2357).
func TestI2CClkCtrlAddrS31(t *testing.T) {
	if i2cClkCtrlAddr(0) != 0x205870dc || i2cClkCtrlAddr(1) != 0x205870e0 {
		t.Fatalf("i2cClkCtrlAddr = %#x/%#x, want 0x205870dc/0x205870e0",
			i2cClkCtrlAddr(0), i2cClkCtrlAddr(1))
	}
	if clkrstBase != 0x20587000 || clkrstI2C0Ctrl != 0xdc || clkrstI2C1Ctrl != 0xe0 {
		t.Fatalf("CLKRST block drifted: %#x %#x %#x", clkrstBase, clkrstI2C0Ctrl, clkrstI2C1Ctrl)
	}
}

// TestI2CSigS31 pins the GPIO matrix signal indices
// (gpio_sig_map.h:148-155): I2C0 68/69, I2C1 70/71.
func TestI2CSigS31(t *testing.T) {
	for _, tc := range []struct {
		port     int32
		scl, sda uint32
	}{
		{0, 68, 69},
		{1, 70, 71},
	} {
		if got := i2cSclSig(tc.port); got != tc.scl {
			t.Fatalf("i2cSclSig(%d) = %d, want %d", tc.port, got, tc.scl)
		}
		if got := i2cSdaSig(tc.port); got != tc.sda {
			t.Fatalf("i2cSdaSig(%d) = %d, want %d", tc.port, got, tc.sda)
		}
	}
}

// TestI2CPinOKS31 pins the usable pad set: 0..61 minus the holes at GPIO29
// and GPIO41 (soc_caps.h:242).
func TestI2CPinOKS31(t *testing.T) {
	for pin := int32(-2); pin <= 64; pin++ {
		want := pin >= 0 && pin < 62 && pin != 29 && pin != 41
		if got := i2cPinOK(pin); got != want {
			t.Fatalf("i2cPinOK(%d) = %v, want %v", pin, got, want)
		}
	}
}

// TestI2CHalFactsS31 pins the HAL and clock-tree facts the driver's timing
// math depends on: 40 MHz XTAL source, 2.5 ms SCL wait, 160 MHz CPU tick.
func TestI2CHalFactsS31(t *testing.T) {
	if i2cSourceHz != 40_000_000 {
		t.Fatalf("i2cSourceHz = %d, want 40 MHz XTAL", i2cSourceHz)
	}
	if i2cSCLWaitUS != 2500 {
		t.Fatalf("i2cSCLWaitUS = %d, want 2500 (i2c_ll.h default)", i2cSCLWaitUS)
	}
	if !i2cHwFsmRst {
		t.Fatal("i2cHwFsmRst = false, S31 has a usable hardware FSM reset")
	}
	if cyclesPerMs != 160_000 {
		t.Fatalf("cyclesPerMs = %d, want 160 kHz tick at 160 MHz CPU", cyclesPerMs)
	}
}

// TestI2CClkCtrlBitsS31 pins the HP_SYS_CLKRST control bit fields:
// APB_CLK_EN bit0, RST_EN bit1, CLK_SRC_SEL bit3 (0 = XTAL), CLK_EN bit4,
// CLK_DIV_NUM [12:5].
func TestI2CClkCtrlBitsS31(t *testing.T) {
	if clkrstApbClkEn != 1<<0 || clkrstRstEn != 1<<1 || clkrstSrcSelB != 1<<3 || clkrstClkEn != 1<<4 {
		t.Fatalf("clkrst bits drifted: %#x %#x %#x %#x",
			clkrstApbClkEn, clkrstRstEn, clkrstSrcSelB, clkrstClkEn)
	}
	if clkrstDivShift != 5 || clkrstDivMask != 0xFF {
		t.Fatalf("divider field drifted: shift %d mask %#x", clkrstDivShift, clkrstDivMask)
	}
}

// TestI2CMuxTableS31 pins the GPIO matrix and IO_MUX offsets.
func TestI2CMuxTableS31(t *testing.T) {
	if gpioBaseI2C != 0x20583000 || ioMuxBaseI2C != 0x20582000 {
		t.Fatalf("GPIO/IO_MUX bases drifted: %#x %#x", gpioBaseI2C, ioMuxBaseI2C)
	}
	if gpioFuncOutSelBase != 0xaf4 || gpioFuncInSelBase != 0x2f4 {
		t.Fatalf("selector bases drifted: %#x %#x", gpioFuncOutSelBase, gpioFuncInSelBase)
	}
	if gpioOutSelMask != 0x1FF || gpioInSelMask != 0xFF || gpioSigInSelB != 1<<9 {
		t.Fatalf("selector fields drifted: %#x %#x %#x", gpioOutSelMask, gpioInSelMask, gpioSigInSelB)
	}
	if gpioPinRegBase != 0xf4 || gpioPinODB != 1<<2 {
		t.Fatalf("GPIO pin reg facts drifted: %#x %#x", gpioPinRegBase, gpioPinODB)
	}
	if gpioOutW1TSPin0 != 0x08 || gpioOutW1TSPin1 != 0x14 ||
		gpioEnW1TSPin0 != 0x38 || gpioEnW1TSPin1 != 0x44 {
		t.Fatalf("GPIO W1TS offsets drifted: %#x %#x %#x %#x",
			gpioOutW1TSPin0, gpioOutW1TSPin1, gpioEnW1TSPin0, gpioEnW1TSPin1)
	}
	if i2cIOMuxFirstOff != 0x00 || i2cIOMuxStride != 4 {
		t.Fatalf("IO_MUX pad stride drifted: %#x %d", i2cIOMuxFirstOff, i2cIOMuxStride)
	}
	if i2cIOMuxFunPU != 1<<8 || i2cIOMuxFunIE != 1<<9 || i2cIOMuxMcuSel != 0x7<<12 || i2cPinFuncGPIO != 1 {
		t.Fatalf("IO_MUX function bits drifted: %#x %#x %#x %#x",
			i2cIOMuxFunPU, i2cIOMuxFunIE, i2cIOMuxMcuSel, i2cPinFuncGPIO)
	}
}
