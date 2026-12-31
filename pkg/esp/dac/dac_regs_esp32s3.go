//go:build esp32s3

// Register facts the baremetal DAC backend needs for the ESP32-S3. Values are
// transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/):
//
//	register/soc/reg_base.h:15          DR_REG_RTCIO_BASE 0x60008400
//	register/soc/rtc_io_reg.h:1839,1914 RTC_IO_PAD_DAC1_REG +0xC8, DAC2 +0xCC
//	register/soc/rtc_io_reg.h:1907      PDAC1_DAC bits [10:3], XPD_DAC b11
//	register/soc/rtc_io_reg.h:1895,1901 DAC_XPD_FORCE b12, FUN_IE b13
//	register/soc/rtc_io_reg.h:1859-1869 MUX_SEL b19, FUN_SEL [18:17]
//	register/soc/rtc_io_reg.h:1846-1857 RDE b28, RUE b27
//	register/soc/reg_base.h:9,18        GPIO 0x60004000, IO_MUX 0x60009000
//	register/soc/gpio_reg.h:125         GPIO_ENABLE_W1TC +0x28
//	register/soc/io_mux_reg.h:271,276   DAC pad mux GPIO17 +0x48, GPIO18 +0x4C
package dac

type dacReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

const (
	dacS3RtcIoBase uintptr = 0x60008400
	dacS3PadDac0   uintptr = dacS3RtcIoBase + 0xC8
	dacS3PadDac1   uintptr = dacS3RtcIoBase + 0xCC
	dacS3GpioBase  uintptr = 0x60004000
	dacS3IoMuxBase uintptr = 0x60009000

	dacS3GpioEnW1TC uintptr = 0x28 // GPIO_ENABLE_W1TC_REG

	dacS3IoMuxDac0      uintptr = 0x48 // PERIPHS_IO_MUX_DAC_1_U (GPIO17)
	dacS3IoMuxDac1      uintptr = 0x4C // PERIPHS_IO_MUX_DAC_2_U (GPIO18)
	dacS3IoMuxFunIE     uint32  = 1 << 9
	dacS3IoMuxMcuSelMsk uint32  = 0x7 << 12
	dacS3IoMuxFuncGpio  uint32  = 1 << 12

	dacS3PadDacShift uint   = 3
	dacS3PadDacMask  uint32 = 0xFF << 3
	dacS3XpdDac      uint32 = 1 << 11
	dacS3DacXpdForce uint32 = 1 << 12
	dacS3PadIeBit    uint32 = 1 << 13
	dacS3FunSelMask  uint32 = 0x3 << 17
	dacS3MuxSel      uint32 = 1 << 19
	dacS3Rue         uint32 = 1 << 27
	dacS3Rde         uint32 = 1 << 28
	dacS3PadPin0     uint   = 17
	dacS3PadPin1     uint   = 18
)

func s3PadReg(ch int32) (uintptr, uint) {
	if ch == 1 {
		return dacS3PadDac1, dacS3PadPin1
	}
	return dacS3PadDac0, dacS3PadPin0
}

func s3IoMuxReg(ch int32) uintptr {
	if ch == 1 {
		return dacS3IoMuxBase + dacS3IoMuxDac1
	}
	return dacS3IoMuxBase + dacS3IoMuxDac0
}

// s3Enable switches the pad away from the digital GPIO path, powers the DAC
// and leaves the data field at zero. This mirrors gpio_config_as_analog +
// dac_ll_power_on from the ESP32-S2 driver: digital input/output and pulls
// off, RTCIO mux digital, then XPD_DAC with DAC_XPD_FORCE.
func s3Enable(reg dacReg, ch int32) int32 {
	if ch < 0 || ch >= NumChannels {
		return errBadChannel
	}
	pad, pin := s3PadReg(ch)
	// Disable the digital GPIO output for this pad (write-1-to-clear).
	reg.write(dacS3GpioBase+dacS3GpioEnW1TC, 1<<pin)
	// Analog pad: input buffer off, GPIO mux function (the DAC path is
	// selected by the RTCIO block, not by the IO_MUX digital function).
	mux := s3IoMuxReg(ch)
	v := reg.read(mux)
	v &^= dacS3IoMuxFunIE
	v &^= dacS3IoMuxMcuSelMsk
	v |= dacS3IoMuxFuncGpio
	reg.write(mux, v)

	pv := reg.read(pad)
	pv &^= dacS3PadDacMask | dacS3XpdDac | dacS3DacXpdForce |
		dacS3PadIeBit | dacS3FunSelMask | dacS3MuxSel | dacS3Rue | dacS3Rde
	pv |= dacS3XpdDac | dacS3DacXpdForce
	reg.write(pad, pv)
	return 0
}

func s3Disable(reg dacReg, ch int32) int32 {
	if ch < 0 || ch >= NumChannels {
		return errBadChannel
	}
	pad, _ := s3PadReg(ch)
	pv := reg.read(pad)
	pv &^= dacS3XpdDac | dacS3DacXpdForce
	reg.write(pad, pv)
	return 0
}

func s3Write(reg dacReg, ch int32, value uint8) int32 {
	if ch < 0 || ch >= NumChannels {
		return errBadChannel
	}
	pad, _ := s3PadReg(ch)
	pv := reg.read(pad)
	pv &^= dacS3PadDacMask
	pv |= uint32(value) << dacS3PadDacShift
	reg.write(pad, pv)
	return 0
}

func s3Readback(reg dacReg, ch int32) uint8 {
	pad, _ := s3PadReg(ch)
	return uint8((reg.read(pad) & dacS3PadDacMask) >> dacS3PadDacShift)
}
