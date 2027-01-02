//go:build llgo && baremetal && esp32c3flash
#if !defined(ESPRADIO_S31)
#if defined(__riscv)

/*
 * Trusted hardware entropy for the C3 radio.
 *
 * Two conditions can make RNG_DATA a real entropy source:
 *   - the bootloader-style exclusive SAR ADC window (enable -> fill ->
 *     disable), used only while ADC, temperature sensor and RF are idle;
 *   - the RF/PHY being active, which feeds the hardware RNG while Wi-Fi is
 *     up (the IDF hw_random contract).
 *
 * The C ABI functions esp_fill_random/esp_random never return without a
 * trusted source; the fallible OSI callback uses espradio_entropy_fill and
 * reports an error instead. The SAR ownership tokens live in mmio.c so the
 * ADC and temperature drivers can exclude this window.
 */

#if defined(__riscv)

#include <stdint.h>
#include <stddef.h>
#include <string.h>

#define C3_SYSTEM_BASE              0x600c0000u
#define C3_SYSTEM_PERIP_CLK_EN0     (C3_SYSTEM_BASE + 0x10u)
#define C3_SYSTEM_PERIP_RST_EN0     (C3_SYSTEM_BASE + 0x18u)
#define C3_APB_SARADC_BASE          0x60040000u
#define C3_RTC_CNTL_BASE            0x60008000u
#define C3_RTC_CNTL_SENSOR_CTRL     (C3_RTC_CNTL_BASE + 0x11Cu)
#define C3_RTC_CNTL_ANA_CONF        (C3_RTC_CNTL_BASE + 0x34u)
#define C3_SYSCON_RNG_DATA          0x600260b0u
#define C3_ANA_CONFIG_REG           0x6000e044u
#define C3_ANA_CONFIG2_REG          0x6000e048u
#define C3_ANA_MST_CTRL_REG         0x6000e040u

#define C3_SYS_APB_SARADC_CLK_EN    (1u << 28)
#define C3_SYS_APB_SARADC_RST       (1u << 28)

#define C3_SAR_CTRL                 (C3_APB_SARADC_BASE + 0x00u)
#define C3_SAR_CTRL2                (C3_APB_SARADC_BASE + 0x04u)
#define C3_SAR_FSM_WAIT             (C3_APB_SARADC_BASE + 0x0cu)
#define C3_SAR_PATT_TAB1            (C3_APB_SARADC_BASE + 0x18u)
#define C3_SAR_PATT_TAB2            (C3_APB_SARADC_BASE + 0x1cu)
#define C3_SAR_DMA_CONF             (C3_APB_SARADC_BASE + 0x50u)
#define C3_SAR_CLKM_CONF            (C3_APB_SARADC_BASE + 0x54u)
#define C3_SAR_TSENS_CTRL           (C3_APB_SARADC_BASE + 0x58u)
#define C3_SAR_TSENS_CTRL2          (C3_APB_SARADC_BASE + 0x5cu)

#define C3_ANA_SAR_FORCE_PD         (1u << 18)
#define C3_ANA_SAR_FORCE_PU         (1u << 16)
#define C3_RTC_SAR_I2C_PU           (1u << 22)
#define C3_RTC_FORCE_XPD_SAR        3u

#define C3_REGI2C_SAR_BLOCK         0x69u
#define C3_REGI2C_BUSY_B            (1u << 25)
#define C3_REGI2C_WR_B              (1u << 24)
#define C3_REGI2C_WAIT_CAP          100000u

#define ENTROPY_OFF                 0
#define ENTROPY_SAR                 1
#define ENTROPY_RF                  2

extern int llgo_sar_owner_acquire(uint32_t owner);
extern void llgo_sar_owner_release(uint32_t owner);
extern unsigned int llgoRiscv32Cycle(void) __attribute__((weak));

static volatile int s_entropy_mode;
static volatile int s_rf_owned;
static uint32_t s_last_cycle;

static const uint32_t s_sar_saved_addrs[15] = {
    C3_RTC_CNTL_SENSOR_CTRL, C3_RTC_CNTL_ANA_CONF, C3_ANA_CONFIG_REG,
    C3_ANA_CONFIG2_REG, C3_SYSTEM_PERIP_CLK_EN0, C3_SYSTEM_PERIP_RST_EN0,
    C3_SAR_CTRL, C3_SAR_CTRL2, C3_SAR_FSM_WAIT, C3_SAR_PATT_TAB1,
    C3_SAR_PATT_TAB2, C3_SAR_DMA_CONF, C3_SAR_CLKM_CONF,
    C3_SAR_TSENS_CTRL, C3_SAR_TSENS_CTRL2,
};
static uint32_t s_sar_saved[15];

static uint32_t reg_read(uint32_t addr) { return *(volatile uint32_t *)(uintptr_t)addr; }
static void reg_write(uint32_t addr, uint32_t v) { *(volatile uint32_t *)(uintptr_t)addr = v; }
static void reg_set(uint32_t addr, uint32_t m) { reg_write(addr, reg_read(addr) | m); }
static void reg_clear(uint32_t addr, uint32_t m) { reg_write(addr, reg_read(addr) & ~m); }
static void reg_field(uint32_t addr, uint32_t shift, uint32_t mask, uint32_t v) {
    reg_write(addr, (reg_read(addr) & ~(mask << shift)) | ((v & mask) << shift));
}

static int regi2c_wait_idle(void) {
    for (uint32_t i = 0; i < C3_REGI2C_WAIT_CAP; i++) {
        if ((reg_read(C3_ANA_MST_CTRL_REG) & C3_REGI2C_BUSY_B) == 0) return 1;
    }
    return 0;
}

static int regi2c_read(uint8_t reg) {
    if (!regi2c_wait_idle()) return -1;
    reg_write(C3_ANA_MST_CTRL_REG, C3_REGI2C_SAR_BLOCK | ((uint32_t)reg << 8));
    if (!regi2c_wait_idle()) return -1;
    return (int)((reg_read(C3_ANA_MST_CTRL_REG) >> 16) & 0xff);
}

static int regi2c_write_mask(uint8_t reg, uint8_t msb, uint8_t lsb, uint8_t data) {
    int cur = regi2c_read(reg);
    if (cur < 0) return 0;
    uint32_t width = (uint32_t)(msb - lsb + 1u);
    uint32_t mask = ((1u << width) - 1u);
    uint32_t v = ((uint32_t)cur & ~(mask << lsb)) | (((uint32_t)data & mask) << lsb);
    if (!regi2c_wait_idle()) return 0;
    reg_write(C3_ANA_MST_CTRL_REG,
              C3_REGI2C_SAR_BLOCK | ((uint32_t)reg << 8) | C3_REGI2C_WR_B | ((v & 0xffu) << 16));
    return regi2c_wait_idle();
}

/* Hardware RNG word. The C3 hw_random contract spaces reads by at least
 * 16 APB cycles; the C3 XIP SYSTIMER ticks at 16 MHz (40 MHz XTAL / 2.5),
 * so 16 of its ticks are 1 us = 80 APB cycles at 80 MHz, still a
 * conservative spacing. */
static uint32_t c3_cycles(void) {
    if (llgoRiscv32Cycle) return llgoRiscv32Cycle();
    return 0;
}

static void rng_wait_spacing(void) {
    uint32_t c = c3_cycles();
    if (c == 0) {
        for (volatile int i = 0; i < 64; i++) { }
        return;
    }
    for (uint32_t i = 0; i < C3_REGI2C_WAIT_CAP; i++) {
        uint32_t n = c3_cycles();
        if (n != 0 && (uint32_t)(n - s_last_cycle) >= 16u) {
            s_last_cycle = n;
            return;
        }
    }
}

static uint32_t rng_word(void) {
    uint32_t result = 0;
    for (int i = 0; i < 4; i++) {
        rng_wait_spacing();
        result ^= reg_read(C3_SYSCON_RNG_DATA);
    }
    result ^= reg_read(C3_SYSCON_RNG_DATA);
    return result;
}

static int entropy_ready(void) {
    int mode = s_entropy_mode;
    return mode == ENTROPY_SAR || (mode == ENTROPY_RF && s_rf_owned);
}

int espradio_entropy_ready(void) {
    return entropy_ready() ? 1 : 0;
}

int espradio_entropy_sar_begin(void) {
    if (s_entropy_mode != ENTROPY_OFF) return -1;
    if (llgo_sar_owner_acquire(1u << 3) != 0) return -1;

    /* Snapshot every shared block register touched by the SAR window so the
     * following ADC/temperature/RF bring-up sees its pre-window state. */
    for (int i = 0; i < 15; i++) s_sar_saved[i] = reg_read(s_sar_saved_addrs[i]);

    /* bootloader_random_esp32c3.c + hal/adc_ll.h (IDF v6.1.1). */
    reg_field(C3_RTC_CNTL_SENSOR_CTRL, 30, 3, C3_RTC_FORCE_XPD_SAR);
    reg_set(C3_RTC_CNTL_ANA_CONF, C3_RTC_SAR_I2C_PU);
    reg_set(C3_SYSTEM_PERIP_CLK_EN0, C3_SYS_APB_SARADC_CLK_EN);
    reg_set(C3_SYSTEM_PERIP_RST_EN0, C3_SYS_APB_SARADC_RST);
    reg_clear(C3_SYSTEM_PERIP_RST_EN0, C3_SYS_APB_SARADC_RST);
    /* The block reset clears APB_TSENS registers; restore the snapshot. */
    reg_write(C3_SAR_TSENS_CTRL, s_sar_saved[13]);
    reg_write(C3_SAR_TSENS_CTRL2, s_sar_saved[14]);
    /* adc_ll_enable_func_clock(true), adc_ll_digi_clk_sel(APB). */
    reg_set(C3_SAR_CLKM_CONF, 1u << 20);
    reg_field(C3_SAR_CLKM_CONF, 21, 3, 2);
    reg_set(C3_SAR_CTRL, 1u << 6);
    /* adc_ll_digi_controller_clk_div(15, 0, 0). */
    reg_field(C3_SAR_CLKM_CONF, 0, 0xff, 15);
    reg_field(C3_SAR_CLKM_CONF, 8, 0x3f, 0);
    reg_field(C3_SAR_CLKM_CONF, 14, 0x3f, 0);
    /* adc_ll_digi_set_power_manage(ADC_LL_POWER_SW_ON). */
    reg_set(C3_SAR_CTRL, 1u << 6);
    reg_field(C3_SAR_CTRL, 27, 3, 3);
    /* adc_ll_digi_set_fsm_time(8, 5, 100). */
    reg_write(C3_SAR_FSM_WAIT, (100u << 16) | (8u << 8) | 5u);
    /* regi2c_saradc_enable(). */
    reg_clear(C3_ANA_CONFIG_REG, C3_ANA_SAR_FORCE_PD);
    reg_set(C3_ANA_CONFIG2_REG, C3_ANA_SAR_FORCE_PU);
    /* adc_ll_regi2c_init(): DTEST=0, ENT=1, ENCAL_REF1/2=1. */
    if (!regi2c_write_mask(0x7, 1, 0, 0) ||
        !regi2c_write_mask(0x7, 2, 2, 1) ||
        !regi2c_write_mask(0x7, 4, 4, 1) ||
        !regi2c_write_mask(0x7, 6, 6, 1)) {
        goto fail;
    }
    /* ADC_UNIT_2, ADC_CHANNEL_1, ADC_ATTEN_DB_12 -> 0x27 in pattern slot 0. */
    reg_field(C3_SAR_PATT_TAB1, 18, 0x3f, 0x27);
    reg_field(C3_SAR_CTRL, 15, 0x7, 0); /* pattern length 1 */
    reg_set(C3_SAR_DMA_CONF, 1u << 31);
    reg_field(C3_SAR_CTRL, 7, 0xff, 1); /* adc_ll_digi_set_clk_div(1) */
    reg_field(C3_SAR_CTRL2, 12, 0xfff, 100); /* trigger interval */
    reg_set(C3_SAR_CTRL2, 1u << 24); /* trigger enable */

    s_last_cycle = 0;
    s_entropy_mode = ENTROPY_SAR;
    return 0;

fail:
    for (int i = 14; i >= 0; i--) reg_write(s_sar_saved_addrs[i], s_sar_saved[i]);
    llgo_sar_owner_release(1u << 3);
    return -1;
}

void espradio_entropy_sar_end(void) {
    if (s_entropy_mode != ENTROPY_SAR) return;
    s_entropy_mode = ENTROPY_OFF;
    /* bootloader_random_disable(): stop trigger, reset pattern, drop regi2c
     * gates and bus clock; the snapshot restores the rest. */
    reg_clear(C3_SAR_CTRL2, 1u << 24);
    reg_write(C3_SAR_PATT_TAB1, 0xffffffu);
    reg_write(C3_SAR_PATT_TAB2, 0xffffffu);
    (void)regi2c_write_mask(0x7, 1, 0, 0);
    (void)regi2c_write_mask(0x7, 2, 2, 0);
    (void)regi2c_write_mask(0x7, 4, 4, 0);
    (void)regi2c_write_mask(0x7, 6, 6, 0);
    reg_clear(C3_ANA_CONFIG2_REG, C3_ANA_SAR_FORCE_PU);
    reg_set(C3_ANA_CONFIG_REG, C3_ANA_SAR_FORCE_PD);
    reg_clear(C3_SYSTEM_PERIP_CLK_EN0, C3_SYS_APB_SARADC_CLK_EN);
    for (int i = 14; i >= 0; i--) reg_write(s_sar_saved_addrs[i], s_sar_saved[i]);
    llgo_sar_owner_release(1u << 3);
}

void espradio_entropy_rf_enable(void) {
    if (s_entropy_mode == ENTROPY_SAR) return;
    if (!s_rf_owned) {
        if (llgo_sar_owner_acquire(1u << 2) != 0) return;
        s_rf_owned = 1;
    }
    s_entropy_mode = ENTROPY_RF;
}

void espradio_entropy_rf_disable(void) {
    if (s_rf_owned) {
        s_rf_owned = 0;
        llgo_sar_owner_release(1u << 2);
    }
    if (s_entropy_mode == ENTROPY_RF) s_entropy_mode = ENTROPY_OFF;
}

int espradio_entropy_fill(void *buf, size_t len) {
    if (len == 0) return 0;
    if (buf == NULL) return -1;
    if (!entropy_ready()) return -1;
    uint8_t *p = (uint8_t *)buf;
    while (len > 0) {
        uint32_t w = rng_word();
        size_t n = len < 4 ? len : 4;
        memcpy(p, &w, n);
        p += n;
        len -= n;
    }
    return 0;
}

#endif

/* Bare-metal crypto/rand provider hook. The runtime weak fallback returns
 * failure; linking the C3 radio gives crypto/rand a trusted source only while
 * the RF or exclusive SAR entropy window is active. */
int32_t llgo_baremetal_rand_fill(void *buf, uint32_t len) {
    if (len == 0) return 0;
    if (buf == NULL) return -1;
    return espradio_entropy_fill(buf, (size_t)len) == 0 ? 0 : -1;
}

#endif /* __riscv */

#endif
