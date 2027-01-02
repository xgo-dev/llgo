//go:build llgo && baremetal && esp32c3

#if defined(__riscv)

/* ESP32-C3 clock and analog-I2C helpers for the bare-metal sleep backend.
 *
 * The C3 predates the S31 PMU: light sleep switches the CPU to the XTAL and
 * powers the BBPLL down before rtc_sleep_init, then brings the BBPLL back up
 * and restores the saved CPU clock row after wake or rejection. The analog
 * trims go through the C3 ROM regi2c entry points, matching IDF
 * esp_hal_regi2c/esp32c3/rom.regi2c.ld; 0x6000E040 is the BBPLL calibration
 * control register (I2C_MST_ANA_CONF0), not a transaction register.
 */
#include <stdint.h>

#define C3_REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

#define C3_ROM_ETS_UPDATE_CPU_FREQ 0x40000588u
#define C3_ROM_REGI2C_WRITE        0x4000195cu
#define C3_ROM_REGI2C_WRITE_MASK   0x40001960u

#define C3_RTCCNTL_OPTIONS0 0x60008000u
#define C3_ANA_CONF0        0x6000E040u /* I2C_MST_ANA_CONF0: BBPLL cal start/stop */
#define C3_ANA_CONFIG       0x6000E044u /* ANA_CONFIG: bit 17 gates BBPLL analog I2C */
#define C3_CPU_PER_CONF     0x600C0008u /* CPUPERIOD_SEL [1:0], PLL_FREQ_SEL b2 */
#define C3_SYSCLK_CONF      0x600C0058u /* SOC_CLK_SEL [11:10], PRE_DIV_CNT [9:0] */

static uint32_t c3_cpu_mhz(uint32_t cpu_per_conf, uint32_t sysclk_conf)
{
    uint32_t src = (sysclk_conf >> 10) & 3u;
    if (src == 1u) {
        /* 480/320 MHz BBPLL: CPUPERIOD_SEL 0 = 80 MHz, 1 = 160 MHz. */
        return (cpu_per_conf & 3u) ? 160u : 80u;
    }
    if (src == 0u) {
        /* XTAL (40 MHz on this board) through PRE_DIV_CNT + 1. */
        return 40u / ((sysclk_conf & 0x3FFu) + 1u);
    }
    return 20u; /* RC_FAST */
}

void llgo_sleep_c3_regi2c_write_mask(uint8_t block, uint8_t host_id, uint8_t reg_addr,
                                     uint8_t msb, uint8_t lsb, uint8_t data)
{
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t, uint8_t, uint8_t))C3_ROM_REGI2C_WRITE_MASK)(
        block, host_id, reg_addr, msb, lsb, data);
}

static void c3_regi2c_write(uint8_t block, uint8_t host_id, uint8_t reg_addr, uint8_t data)
{
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t))C3_ROM_REGI2C_WRITE)(
        block, host_id, reg_addr, data);
}

static void c3_regi2c_write_mask(uint8_t block, uint8_t host_id, uint8_t reg_addr,
                                 uint8_t msb, uint8_t lsb, uint8_t data)
{
    ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t, uint8_t, uint8_t))C3_ROM_REGI2C_WRITE_MASK)(
        block, host_id, reg_addr, msb, lsb, data);
}

/* Power up the BBPLL and restore its 480/320 MHz analog configuration. The
 * sequence mirrors rtc_clk_bbpll_enable/configure in IDF v6.1.1. */
static void c3_bbpll_init(uint32_t pll480)
{
    uint8_t div7_0 = pll480 ? 8u : 4u;
    uint8_t mode_hf = pll480 ? 0x6Bu : 0x69u;

    C3_REG32(C3_ANA_CONFIG) &= ~(1u << 17); /* enable BBPLL analog I2C */
    C3_REG32(C3_RTCCNTL_OPTIONS0) &= ~((1u << 10) | (1u << 8) | (1u << 6));
    if (pll480) {
        C3_REG32(C3_CPU_PER_CONF) |= (1u << 2);
    } else {
        C3_REG32(C3_CPU_PER_CONF) &= ~(1u << 2);
    }
    C3_REG32(C3_ANA_CONF0) &= ~(1u << 2); /* calibration start */
    C3_REG32(C3_ANA_CONF0) |= (1u << 3);

    c3_regi2c_write(0x66, 0, 4, mode_hf);
    c3_regi2c_write(0x66, 0, 2, 0x50);
    c3_regi2c_write(0x66, 0, 3, div7_0);
    c3_regi2c_write_mask(0x66, 0, 5, 2, 0, 0); /* OC_DR1 */
    c3_regi2c_write_mask(0x66, 0, 5, 6, 4, 0); /* OC_DR3 */
    c3_regi2c_write(0x66, 0, 6, 0x93);         /* OC_DCUR + DHREF + DLREF */
    c3_regi2c_write_mask(0x66, 0, 9, 1, 0, 2); /* OC_VCO_DBIAS */
    c3_regi2c_write_mask(0x66, 0, 6, 5, 4, 2); /* OC_DHREF_SEL */
    c3_regi2c_write_mask(0x66, 0, 6, 7, 6, 1); /* OC_DLREF_SEL */
    for (volatile int i = 0; i < 1000; i++) {
    }
}

/* Switch the CPU to the XTAL and power the BBPLL down before sleep. */
void llgo_sleep_c3_clk_down(uint32_t parked_sysclk)
{
    ((void (*)(uint32_t))C3_ROM_ETS_UPDATE_CPU_FREQ)(40u);
    C3_REG32(C3_SYSCLK_CONF) = parked_sysclk;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    C3_REG32(C3_RTCCNTL_OPTIONS0) |= (1u << 10) | (1u << 8) | (1u << 6);
    for (volatile int i = 0; i < 200; i++) {
    }
}

/* Restore the saved CPU clock row and BBPLL after sleep wake or rejection. */
void llgo_sleep_c3_clk_up(uint32_t saved_cpu_per_conf, uint32_t restored_sysclk)
{
    uint32_t src = (restored_sysclk >> 10) & 3u;
    if (src == 1u) {
        c3_bbpll_init((saved_cpu_per_conf & (1u << 2)) != 0);
    }
    C3_REG32(C3_CPU_PER_CONF) = saved_cpu_per_conf;
    C3_REG32(C3_SYSCLK_CONF) = restored_sysclk;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    for (volatile int i = 0; i < 200; i++) {
    }
    ((void (*)(uint32_t))C3_ROM_ETS_UPDATE_CPU_FREQ)(
        c3_cpu_mhz(saved_cpu_per_conf, restored_sysclk));
}

#endif /* defined(__riscv) */
