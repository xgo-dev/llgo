//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

/* ESP32-S3 clock and analog-I2C helpers for the bare-metal sleep backend.
 *
 * Light sleep on the S3 (ESP-IDF rtc_sleep_init with the default light-sleep
 * flag set: XTAL and RC_8M powered down, RTC peripherals powered down when
 * no GPIO wakeup is armed) needs the CPU to run from the crystal and the
 * BBPLL powered down while asleep, with the PLL brought back up on wake
 * (esp_sleep_start -> rtc_clk_cpu_freq_set_xtal_for_sleep before sleep,
 * rtc_clk_cpu_freq_set_config after it). The ROM calls and the register
 * sequence mirror esp_s3_clk_init in targets/device/esp/esp32s3.c, which
 * brings the chip up on the same 480 MHz BBPLL at boot.
 *
 * The analog-I2C trims go through the ROM regi2c entry points: the S3's
 * analog i2c master is only reachable through them, and the I2C_DIG_REG
 * slave needs host id 1.
 */
#include <stdint.h>

/* The board C (targets/device/esp/esp32s3.c) owns the running CCOUNT tick
 * rate and runtime monotonic accumulator. llgoS3SetTicksPerUs flushes the
 * elapsed segment at the old rate and switches the rate for the XTAL/BBPLL
 * light-sleep path, so the runtime clock stays consistent with the CPU. */
extern unsigned int llgoTimeTicksPerUs(void);
extern void llgoS3SetTicksPerUs(unsigned int mhz) __attribute__((weak));

#define S3_REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

#define S3_ROM_ETS_UPDATE_CPU_FREQ 0x40001a4cu
#define S3_ROM_REGI2C_WRITE        0x40005d60u
#define S3_ROM_REGI2C_WRITE_MASK   0x40005d6cu

#define S3_RTCCNTL_OPTIONS0 0x60008000u
#define S3_ANA_CONF0        0x6000E040u /* I2C_MST_ANA_CONF0: cal start/stop/done */
#define S3_ANA_CONFIG       0x6000E044u
#define S3_CPU_PER_CONF     0x600C0010u /* CPUPERIOD_SEL [1:0], PLL_FREQ_SEL b2 */
#define S3_SYSCLK_CONF      0x600C0060u /* SOC_CLK_SEL [11:10], PRE_DIV_CNT [9:0] */

static uint32_t s_saved_cpu_per_conf;
static uint32_t s_saved_sysclk_conf;
static uint32_t s_saved_mhz;

static void s3_update_ticks(uint32_t mhz)
{
    ((void (*)(uint32_t))S3_ROM_ETS_UPDATE_CPU_FREQ)(mhz);
    if (llgoS3SetTicksPerUs != 0) {
        llgoS3SetTicksPerUs(mhz);
    }
}

void llgo_sleep_s3_regi2c_write_mask(uint8_t block, uint8_t host_id, uint8_t reg_addr,
                                     uint8_t msb, uint8_t lsb, uint8_t data)
{
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t, uint8_t, uint8_t))S3_ROM_REGI2C_WRITE_MASK)(
        block, host_id, reg_addr, msb, lsb, data);
}

/* BBPLL power-up, 480 MHz setup and self-calibration: the boot sequence
 * (esp_s3_clk_init), needed again after a sleep that powered the PLL down. */
static void s3_bbpll_init(void)
{
    S3_REG32(S3_ANA_CONFIG) &= ~(1u << 17); /* enable the BBPLL analog i2c link */
    S3_REG32(S3_RTCCNTL_OPTIONS0) &= ~((1u << 10) | (1u << 8) | (1u << 6));
    S3_REG32(S3_CPU_PER_CONF) |= (1u << 2); /* PLL_FREQ_SEL: 480 MHz */

    S3_REG32(S3_ANA_CONF0) &= ~(1u << 2); /* calibration start */
    S3_REG32(S3_ANA_CONF0) |= (1u << 3);

    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t))S3_ROM_REGI2C_WRITE)(0x66, 1, 4, 0x6B);
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t))S3_ROM_REGI2C_WRITE)(0x66, 1, 2, 0x50);
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t))S3_ROM_REGI2C_WRITE)(0x66, 1, 3, 8);
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t, uint8_t, uint8_t))S3_ROM_REGI2C_WRITE_MASK)(0x66, 1, 5, 2, 0, 0);
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t, uint8_t, uint8_t))S3_ROM_REGI2C_WRITE_MASK)(0x66, 1, 5, 6, 4, 0);
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t))S3_ROM_REGI2C_WRITE)(0x66, 1, 6, 0x73);
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t, uint8_t, uint8_t))S3_ROM_REGI2C_WRITE_MASK)(0x66, 1, 9, 1, 0, 3);

    while (!(S3_REG32(S3_ANA_CONF0) & (1u << 24))) { /* calibration done */ }
    S3_REG32(S3_ANA_CONF0) &= ~(1u << 3);
    S3_REG32(S3_ANA_CONF0) |= (1u << 2); /* calibration stop */
}

/* llgo_sleep_s3_clk_down switches the CPU to the crystal (40 MHz) and
 * powers down the BBPLL before a light sleep. */
void llgo_sleep_s3_clk_down(void)
{
    s_saved_cpu_per_conf = S3_REG32(S3_CPU_PER_CONF);
    s_saved_sysclk_conf = S3_REG32(S3_SYSCLK_CONF);
    s_saved_mhz = llgoTimeTicksPerUs();

    s3_update_ticks(40);
    S3_REG32(S3_SYSCLK_CONF) &= ~0x3FFu;       /* PRE_DIV_CNT = 0: divider 1 */
    S3_REG32(S3_SYSCLK_CONF) &= ~(0x3u << 10); /* SOC_CLK_SEL = 0: XTAL */

    S3_REG32(S3_RTCCNTL_OPTIONS0) |= (1u << 10) | (1u << 8) | (1u << 6);
}

/* llgo_sleep_s3_clk_up undoes llgo_sleep_s3_clk_down: BBPLL back on and
 * re-calibrated, the saved CPU clock selection and tick rate restored. */
void llgo_sleep_s3_clk_up(void)
{
    if (((s_saved_sysclk_conf >> 10) & 3u) == 1u) {
        s3_bbpll_init();
    }
    S3_REG32(S3_CPU_PER_CONF) = s_saved_cpu_per_conf;
    S3_REG32(S3_SYSCLK_CONF) = s_saved_sysclk_conf;
    /* The S3 flash clock source follows the CPU clock source. A flash
     * literal fetch issued immediately after switching back to PLL hangs,
     * so let the switch settle before the ROM tick call loads its
     * literals. */
    for (volatile int i = 0; i < 200; i++) { }
    s3_update_ticks(s_saved_mhz);
}

#endif /* defined(__XTENSA__) */
