//go:build esp32s3

// Host checks for the ESP32-S3 I2C register table (the file carries only the
// chip tag, so a hosted `go test -tags esp32s3` compiles it). Every value is
// cross-checked against the IDF headers cited in i2c_regs_esp32s3.go.
package i2c

import "testing"

// TestI2CRegisterTableS3 pins the two port windows, singal indices and the
// clock-tree / GPIO-matrix facts the driver writes.
func TestI2CRegisterTableS3(t *testing.T) {
	if i2cPortCount != 2 {
		t.Fatalf("i2cPortCount = %d, want 2 (SOC_I2C_NUM, soc_caps.h:213)", i2cPortCount)
	}
	if i2cPortBase(0) != 0x60013000 || i2cPortBase(1) != 0x60027000 {
		t.Fatalf("i2cPortBase = %#x/%#x, want 0x60013000/0x60027000", i2cPortBase(0), i2cPortBase(1))
	}
	if i2cSclSig(0) != 89 || i2cSdaSig(0) != 90 || i2cSclSig(1) != 91 || i2cSdaSig(1) != 92 {
		t.Fatal("I2C GPIO-matrix signal indices drifted (gpio_sig_map.h:169-176)")
	}
	if i2cSourceHz != 40_000_000 || i2cSCLWaitUS != 2000 || i2cHwFsmRst {
		t.Fatalf("I2C HAL facts drifted: %d Hz, %d us, hwFsmRst=%v", i2cSourceHz, i2cSCLWaitUS, i2cHwFsmRst)
	}
	if cyclesPerMs != 40_000 {
		t.Fatalf("cyclesPerMs = %d, want 40 kHz tick at 40 MHz XTAL", cyclesPerMs)
	}
	if i2cRegClkConf != 0x54 || i2cClkDivNum != 0xFF || i2cClkActiveB != 1<<21 {
		t.Fatalf("I2C_CLK_CONF facts drifted: %#x %#x %#x", i2cRegClkConf, i2cClkDivNum, i2cClkActiveB)
	}
	if systemBase != 0x600c0000 || systemPeripClkEn0 != 0x18 || systemPeripRstEn0 != 0x20 {
		t.Fatalf("SYSTEM block drifted: %#x %#x %#x", systemBase, systemPeripClkEn0, systemPeripRstEn0)
	}
	if systemI2CExt0Bit != 1<<7 || systemI2CExt1Bit != 1<<18 {
		t.Fatalf("I2C clock/reset bits drifted: %#x %#x", systemI2CExt0Bit, systemI2CExt1Bit)
	}
}

// TestI2CPinMuxS3 pins the GPIO matrix and IO_MUX arithmetic.
func TestI2CPinMuxS3(t *testing.T) {
	if gpioBaseI2C != 0x60004000 || ioMuxBaseI2C != 0x60009000 {
		t.Fatalf("GPIO/IO_MUX bases drifted: %#x %#x", gpioBaseI2C, ioMuxBaseI2C)
	}
	if gpioFuncOutSelBase != 0x554 || gpioFuncInSelBase != 0x154 {
		t.Fatalf("selector bases drifted: %#x %#x", gpioFuncOutSelBase, gpioFuncInSelBase)
	}
	if gpioOutSelMask != 0x1FF || gpioInSelMask != 0x3F || gpioSigInSelB != 1<<7 {
		t.Fatalf("selector masks drifted: %#x %#x %#x", gpioOutSelMask, gpioInSelMask, gpioSigInSelB)
	}
	if gpioPinRegBase != 0x74 || gpioPinODB != 1<<2 {
		t.Fatalf("GPIO pin reg facts drifted: %#x %#x", gpioPinRegBase, gpioPinODB)
	}
	if gpioOutW1TSPin0 != 0x08 || gpioOutW1TSPin1 != 0x14 ||
		gpioEnW1TSPin0 != 0x24 || gpioEnW1TSPin1 != 0x30 {
		t.Fatalf("GPIO W1TS offsets drifted: %#x %#x %#x %#x",
			gpioOutW1TSPin0, gpioOutW1TSPin1, gpioEnW1TSPin0, gpioEnW1TSPin1)
	}
	if i2cIOMuxFirstOff != 0x04 || i2cIOMuxStride != 4 || i2cPinCount != 49 {
		t.Fatalf("IO_MUX pad map drifted: %#x %d %d", i2cIOMuxFirstOff, i2cIOMuxStride, i2cPinCount)
	}
	if i2cIOMuxFunPU != 1<<8 || i2cIOMuxFunIE != 1<<9 || i2cIOMuxMcuSel != 0x7<<12 || i2cPinFuncGPIO != 1 {
		t.Fatalf("IO_MUX function bits drifted: %#x %#x %#x %#x",
			i2cIOMuxFunPU, i2cIOMuxFunIE, i2cIOMuxMcuSel, i2cPinFuncGPIO)
	}
}

// TestI2CPinOKS3 pins the usable pad set: 0..48 minus the four holes at
// 22..25 (soc_caps.h:186,193).
func TestI2CPinOKS3(t *testing.T) {
	for pin := int32(-1); pin <= 50; pin++ {
		want := pin >= 0 && pin <= 48 && !(pin >= 22 && pin <= 25)
		if got := i2cPinOK(pin); got != want {
			t.Fatalf("i2cPinOK(%d) = %v, want %v", pin, got, want)
		}
	}
}
