//go:build esp32s31

// Register facts the baremetal DAC backend needs for the ESP32-S31. Values are
// transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/):
//
//	register/soc/reg_base.h:113   DR_REG_LP_DAC_BASE 0x2081A000
//	register/soc/reg_base.h:92    DR_REG_LP_PERICLKRST_BASE 0x20710000
//	register/soc/dac_reg.h:16,214 DAC_PAD_CFG +0x0, DATA_OUTPUT_CFG +0x10
//	register/soc/dac_reg.h:234    DAC_SINTX_CFG +0x14 (SW_TONE b0)
//	register/soc/dac_reg.h:304    DAC_SINTX_DATA +0x1C (dc_1 [11:0], dc_2 [23:12])
//	register/soc/dac_reg.h:447    DAC_DATE +0x3FC (clk_en b31)
//	register/soc/lp_peri_clkrst_reg.h:414,429,436 LP_DAC clock/reset bits
package dac

type dacReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

const (
	dacS31Base   uintptr = 0x2081A000
	dacS31Clkrst uintptr = 0x20710000 + 0x4C // LP_PERICLKRST_DAC_CTRL_REG

	dacS31PadCfg     uintptr = 0x00
	dacS31DataOutput uintptr = 0x10
	dacS31SintxCfg   uintptr = 0x14
	dacS31SintxData  uintptr = 0x1C
	dacS31Date       uintptr = 0x3FC

	dacS31ClkEn     uint32 = 1 << 30
	dacS31RstEn     uint32 = 1 << 31
	dacS31DateClkEn uint32 = 1 << 31

	dacS31XpdPad0    uint32 = 1 << 1
	dacS31DbufPad0   uint32 = 1 << 5
	dacS31XpdPad1    uint32 = 1 << 8
	dacS31DbufPad1   uint32 = 1 << 12
	dacS31DbufRange0 uint32 = 1 << 30
	dacS31DbufRange1 uint32 = 1 << 31

	dacS31SwTone uint32 = 1 << 0

	dacS31Dc0Shift uint   = 0
	dacS31Dc0Mask  uint32 = 0xFFF
	dacS31Dc1Shift uint   = 12
	dacS31Dc1Mask  uint32 = 0xFFF << 12
)

// s31Init enables the LP DAC clock and releases its reset, then marks the
// block clock-enabled in DAC_DATE.
func s31Init(reg dacReg) int32 {
	v := reg.read(dacS31Clkrst)
	v |= dacS31ClkEn
	v &^= dacS31RstEn
	reg.write(dacS31Clkrst, v)
	reg.set(dacS31Base+dacS31Date, dacS31DateClkEn)
	return 0
}

func s31PadBits(ch int32) (xpd, dbuf, dbufRange uint32) {
	if ch == 1 {
		return dacS31XpdPad1, dacS31DbufPad1, dacS31DbufRange1
	}
	return dacS31XpdPad0, dacS31DbufPad0, dacS31DbufRange0
}

func s31Enable(reg dacReg, ch int32) int32 {
	if ch < 0 || ch >= NumChannels {
		return errBadChannel
	}
	xpd, dbuf, rangeBit := s31PadBits(ch)
	pad := reg.read(dacS31Base + dacS31PadCfg)
	pad |= xpd | dbuf | rangeBit
	reg.write(dacS31Base+dacS31PadCfg, pad)

	// Select the software-tone path (data_output_cfg pad_*_data_sel = 0) and
	// enable SW_TONE so the dc field drives the pad directly.
	reg.clear(dacS31Base+dacS31DataOutput, 1<<uint(ch))
	reg.set(dacS31Base+dacS31SintxCfg, dacS31SwTone)
	return 0
}

func s31Disable(reg dacReg, ch int32) int32 {
	if ch < 0 || ch >= NumChannels {
		return errBadChannel
	}
	xpd, dbuf, rangeBit := s31PadBits(ch)
	pad := reg.read(dacS31Base + dacS31PadCfg)
	pad &^= xpd | dbuf | rangeBit
	reg.write(dacS31Base+dacS31PadCfg, pad)
	return 0
}

func s31Write(reg dacReg, ch int32, value uint8) int32 {
	if ch < 0 || ch >= NumChannels {
		return errBadChannel
	}
	code := uint32(value) << 4 // 8-bit linear -> top 8 bits of the 12-bit code
	v := reg.read(dacS31Base + dacS31SintxData)
	if ch == 0 {
		v &^= dacS31Dc0Mask
		v |= code & dacS31Dc0Mask
	} else {
		v &^= dacS31Dc1Mask
		v |= (code << dacS31Dc1Shift) & dacS31Dc1Mask
	}
	reg.write(dacS31Base+dacS31SintxData, v)
	return 0
}

func s31Readback(reg dacReg, ch int32) uint8 {
	v := reg.read(dacS31Base + dacS31SintxData)
	if ch == 0 {
		return uint8((v & dacS31Dc0Mask) >> 4)
	}
	return uint8(((v & dacS31Dc1Mask) >> dacS31Dc1Shift) >> 4)
}
