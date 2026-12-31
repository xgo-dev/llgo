/* Monotonic clock for the ESP32-C3 flash (XIP) target: the SYSTIMER
 * unit 0 counter in place of the cycle CSR.
 *
 * esp-emu's esp32c3 core implements no base clock CSR at all (measured:
 * csrr cycle traps as an illegal instruction on both the SRAM and XIP
 * boot paths; the vendor C3 firmware never reads it - it times everything
 * from this SYSTIMER, which the emulator does model). The SYSTIMER ticks
 * from the 40 MHz XTAL on real silicon (the runtime clock constant for
 * the C3 family, cross-checked on a real board) and at 16 MHz under the
 * emulator; the flash boot path therefore stretches emulated durations
 * ~2.5x, which the fixtures tolerate. A strong definition is kept here
 * (it predates the runtime's own SYSTIMER source for the family); the
 * address and read protocol match the weak one in
 * runtime/internal/runtime/_wrap/clock_riscv32_systimer_c3.c.
 *
 * Read protocol per the pinned IDF systimer_ll.h / systimer_hal.c:
 * CLK_FO + UNIT0_WORK_EN once (idempotent OR), latch a snapshot by writing
 * UNIT0_OP.timer_unit_update (bit 30), spin on UNIT0_OP.value_valid
 * (bit 29 - asserts within a few emu ticks, measured), then read
 * UNIT0_VALUE_LO. The bounded spin falls back to the last returned value
 * so the clock can never regress even if the handshake stalls. Only the
 * low 32 bits are used - the wrap window is 107 s at 40 MHz, and the
 * runtime's forward-distance extension owns the carry. Integer-only
 * register pokes: safe from trap context.
 */
/* Handshake observability (gdb): calls, fallback hits, last fresh value. */
volatile unsigned int llgo_sys_calls;
volatile unsigned int llgo_sys_fails;
volatile unsigned int llgo_sys_last;

unsigned int llgoRiscv32Cycle(void) {
    static unsigned int last;
    volatile unsigned int *conf = (volatile unsigned int *)0x60023000u;
    volatile unsigned int *op = (volatile unsigned int *)0x60023004u;
    volatile unsigned int *lo = (volatile unsigned int *)0x60023044u;
    llgo_sys_calls++;
    /* CONF bits per the C3 TRM (systimer_reg.h): bit0 = SYSTIMER_CLK_FO
     * forces the peripheral clock on - without it the counter is clock
     * gated and ticks at an irregular ~16 MHz instead of 40 MHz (measured
     * on a real board: 40,000,083 ticks/s with the bit set, Sleep exact);
     * bit30 = TIMER_UNIT0_WORK_EN enables the unit (set it explicitly
     * instead of relying on the reset default). */
    *conf |= (1u << 0) | (1u << 30);
    *op = 1u << 30;    /* timer_unit_update */
    /* The emulator advances the visible counter lazily (~10 000 ticks per
     * update, measured with the sysprobe firmware), so the valid handshake
     * can outlast a tight poll; the vendor's systimer_hal waits unbounded
     * for it. Guard at 1<<16 polls (~ tens of ms worst case) - the bounded
     * fallback still returns the last latched value so the clock can never
     * regress. */
    for (unsigned int guard = 0; guard < (1u << 16); guard++) {
        if ((*op >> 29) & 1u) { /* timer_unit_value_valid */
            last = *lo;
            llgo_sys_last = last;
            return last;
        }
    }
    llgo_sys_fails++;
    return last;
}

/* CPU clock: the ROM bootloader leaves the C3 at 160 MHz (PLL 480 / 3).
 * Halve it to 80 MHz at boot (PLL 480 / 6) to cut core power on the XIP
 * target. Continuing from the same 480 MHz PLL keeps every bus and
 * peripheral frequency the firmware already depends on:
 *   - APB/AHB stay fixed at 80 MHz whenever the CPU is PLL-sourced
 *     (clk_hal_ahb_get_freq_hz: CLK_LL_AHB_MAX_FREQ_MHZ = 80), so UART /
 *     USB-Serial-JTAG baud, SPI flash XIP timing and GPTimer rates do
 *     not change; I2C runs from XTAL (40 MHz) regardless.
 *   - SYSTIMER ticks from XTAL, so all llgo time conversions and sleep
 *     deadlines are unaffected.
 * The only CPU-sensitive ROM state is the ticks-per-microsecond variable
 * behind ets_delay_us / ets_get_cpu_frequency; update it through the ROM
 * entry (0x40000588, ets_update_cpu_frequency from esp32c3.rom.ld) exactly
 * as IDF's rtc_clk_cpu_freq_to_pll_mhz does, so ROM delays and the
 * llgoTimeTicksPerUs calibration stay in real microseconds.
 * Guard: only switch when the bootloader actually left us on the 480 MHz
 * PLL at CPUPERIOD_SEL=1 (160 MHz); any other configuration is left alone. */
#define C3_SYSTEM_CPU_PER_CONF  0x600C0008u /* SYSTEM_CPU_PER_CONF_REG */
#define C3_SYSTEM_SYSCLK_CONF   0x600C0058u /* SYSTEM_SYSCLK_CONF_REG */
#define C3_ROM_ETS_UPDATE_CPU_FREQ 0x40000588u

__attribute__((constructor)) static void esp32c3_flash_boot_cpu_80mhz(void) {
    volatile unsigned int *per = (volatile unsigned int *)C3_SYSTEM_CPU_PER_CONF;
    volatile unsigned int *sysclk = (volatile unsigned int *)C3_SYSTEM_SYSCLK_CONF;
    unsigned int p = *per;
    unsigned int sc = *sysclk;
    if (((sc >> 10) & 3u) != 1u) { /* SOC_CLK_SEL: 1 = PLL */
        return;
    }
    if ((p & 4u) == 0u) { /* PLL_FREQ_SEL: 1 = 480 MHz */
        return;
    }
    if ((p & 3u) != 1u) { /* CPUPERIOD_SEL: 1 = 160 MHz */
        return;
    }
    *per = p & ~3u; /* CPUPERIOD_SEL = 0 -> 80 MHz */
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    ((void (*)(unsigned int))C3_ROM_ETS_UPDATE_CPU_FREQ)(80u);
}

/* hexstr2bin for the net80211 blob: on the C3 the ROM carries no such
 * helper (it is not in any esp32c3 ROM ld script) and the vendor build
 * satisfies the blob's reference from the wpa_supplicant source copy
 * (components/wpa_supplicant/common.c). Same semantics: parse n/2 hex
 * pairs from the string, return the byte count written. */
