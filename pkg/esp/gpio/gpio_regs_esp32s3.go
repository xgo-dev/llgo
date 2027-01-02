//go:build esp32s3

// Register facts the baremetal GPIO backend needs for the ESP32-S3. Every
// value below is transcribed from the ESP-IDF SOC headers (paths relative to
// components/soc/esp32s3/) together with the line it comes from; nothing here
// is from memory.
//
//	register/soc/reg_base.h:9          DR_REG_GPIO_BASE   = 0x60004000
//	register/soc/reg_base.h:18         DR_REG_IO_MUX_BASE = 0x60009000
//	register/soc/gpio_reg.h:53,61,69   GPIO_OUT_REG 0x4, W1TS 0x8, W1TC 0xC
//	register/soc/gpio_reg.h:77,85,93   GPIO_OUT1_REG 0x10, W1TS 0x14, W1TC 0x18
//	register/soc/gpio_reg.h:117,125    GPIO_ENABLE_W1TS 0x24, W1TC 0x28
//	register/soc/gpio_reg.h:141,149    GPIO_ENABLE1_W1TS 0x30, W1TC 0x34
//	register/soc/gpio_reg.h:165,173    GPIO_IN_REG 0x3C, GPIO_IN1_REG 0x40
//	register/soc/gpio_reg.h:7789       GPIO_FUNC0_OUT_SEL_CFG_REG 0x554
//	include/soc/gpio_sig_map.h:449     SIG_GPIO_OUT_IDX = 256
//	register/soc/io_mux_reg.h:183,...  PERIPHS_IO_MUX_*_U offsets
//	register/soc/io_mux_reg.h:140      PIN_FUNC_GPIO = 1
//	include/soc/soc_caps.h:186,193     SOC_GPIO_PIN_COUNT = 49, valid mask
//	                                   excludes BIT22..BIT25
package gpio

// gpioBaremetalChip names the SoC in the backend's diagnostics.
const gpioBaremetalChip = "esp32s3"

const (
	// gpioBase is DR_REG_GPIO_BASE (reg_base.h:9).
	gpioBase uintptr = 0x60004000
	// ioMuxBase is DR_REG_IO_MUX_BASE (reg_base.h:18).
	ioMuxBase uintptr = 0x60009000

	// GPIO register offsets inside gpioBase.
	gpioRegOut        = 0x04  // GPIO_OUT_REG (gpio_reg.h:53)
	gpioRegOutW1TS    = 0x08  // GPIO_OUT_W1TS_REG (gpio_reg.h:61)
	gpioRegOutW1TC    = 0x0C  // GPIO_OUT_W1TC_REG (gpio_reg.h:69)
	gpioRegOut1       = 0x10  // GPIO_OUT1_REG (gpio_reg.h:77)
	gpioRegOut1W1TS   = 0x14  // GPIO_OUT1_W1TS_REG (gpio_reg.h:85)
	gpioRegOut1W1TC   = 0x18  // GPIO_OUT1_W1TC_REG (gpio_reg.h:93)
	gpioRegEnableW1S  = 0x24  // GPIO_ENABLE_W1TS_REG (gpio_reg.h:117)
	gpioRegEnableW1C  = 0x28  // GPIO_ENABLE_W1TC_REG (gpio_reg.h:125)
	gpioRegEnable1W1S = 0x30  // GPIO_ENABLE1_W1TS_REG (gpio_reg.h:141)
	gpioRegEnable1W1C = 0x34  // GPIO_ENABLE1_W1TC_REG (gpio_reg.h:149)
	gpioRegIn         = 0x3C  // GPIO_IN_REG (gpio_reg.h:165)
	gpioRegIn1        = 0x40  // GPIO_IN1_REG (gpio_reg.h:173)
	gpioRegFuncOutSel = 0x554 // GPIO_FUNC0_OUT_SEL_CFG_REG (gpio_reg.h:7789); per-pin stride 4
	sigGpioOutIdx     = 256   // SIG_GPIO_OUT_IDX (gpio_sig_map.h:449)

	// GPIO pins 0..48 exist; pads 22..25 are holes in the pad map
	// (soc_caps.h:186 SOC_GPIO_PIN_COUNT = 49, soc_caps.h:193 valid mask
	// = all 49 minus BIT22..BIT25).
	gpioPinCount = 49
	// gpioPinGapMask marks those four holes.
	gpioPinGapMask uint64 = 1<<22 | 1<<23 | 1<<24 | 1<<25

	// I/O MUX register addressing: gpio0 sits at IO_MUX+0x04 and every
	// later pad is 4 bytes further (io_mux_reg.h:183-...: GPIO0_U 0x04,
	// GPIO1_U 0x08, ..., SPICLK_N_U / GPIO48 0xc4).
	ioMuxFirstOffset = 0x04
	ioMuxStride      = 4

	// Pad hold registers (rtc_cntl_reg.h:2399,2533). Pins 0..21 are the RTC
	// pads and hold through RTC_CNTL_PAD_HOLD_REG bit n (rtc_io_desc hold_force
	// is BIT(n), rtc_io_periph.c); the digital pads 26..48 hold through
	// RTC_CNTL_DIG_PAD_HOLD_REG with GPIO_HOLD_MASK[pin] = BIT(pin-21)
	// (gpio_periph.c, gpio_ll.h:471).
	rtcCntlBase          uintptr = 0x60008000 // DR_REG_RTCCNTL_BASE (reg_base.h)
	rtcCntlPadHoldOff    uintptr = 0x0D8      // RTC_CNTL_PAD_HOLD_REG
	rtcCntlDigPadHoldOff uintptr = 0x0DC      // RTC_CNTL_DIG_PAD_HOLD_REG
	rtcioPinCount        int32   = 22         // SOC_RTCIO_PIN_COUNT (soc_caps.h:282)
	digHoldBitBase       int32   = 21         // GPIO_HOLD_MASK[pin] = BIT(pin-21)
)
