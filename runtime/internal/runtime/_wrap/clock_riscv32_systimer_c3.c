/* Monotonic clock source for the ESP32-C3 family: the SYSTIMER unit-0
 * counter, not the cycle CSR.
 *
 * These cores implement no base cycle CSR - IDF counts cycles in the
 * custom performance-counter CSR 0x7e2 (riscv/rv_utils.h), and a base
 * `csrr cycle` is an illegal instruction (measured on real silicon and in
 * esp-emu; mtval carries the csrrs encoding 0xc0002573). The PCCR is not
 * a good time base either: it counts core cycles at whatever frequency
 * the ROM left the CPU at (50 MHz measured on a real board, no fixed
 * ratio), so durations computed with a nominal core frequency are wrong.
 * The SYSTIMER instead ticks from the 40 MHz XTAL on real silicon -
 * independent of the CPU clock and stable - and the emulator models it
 * (at 16 MHz), which is why the C3 flash target already read it and why
 * the SRAM boot path now does the same.
 *
 * Read protocol per the pinned IDF systimer_ll.h / systimer_hal.c:
 * CLK_FO + UNIT0_WORK_EN once (idempotent OR), latch a snapshot by writing
 * UNIT0_OP.timer_unit_update (bit 30), spin on UNIT0_OP.value_valid
 * (bit 29 - asserts within a few emu ticks, measured), then read
 * UNIT0_VALUE_LO. The bounded spin falls back to the last returned value
 * so the clock can never regress even if the handshake stalls. Only the
 * low 32 bits are used - the wrap window is 107 s at 40 MHz, and the
 * runtime's forward-distance extension owns the carry. Integer-only
 * register pokes: safe from trap context. The symbol is weak: a device
 * file that owns a counter can still override it.
 */
#include <stdint.h>

/* The stall note goes through the early console writer (earlypanic_riscv32.c):
 * a bare polled FIFO push with no stdio lock or buffer, so a stall hit inside
 * an ISR or a trap can still report without deadlocking on stdio. */
extern void llgo_early_write(const char *s, uint32_t n);

static char *c3_clock_u32(char *p, uint32_t v)
{
    char tmp[10];
    int n = 0;
    do {
        tmp[n++] = (char)('0' + v % 10u);
        v /= 10u;
    } while (v != 0);
    while (n-- > 0) {
        *p++ = tmp[n];
    }
    return p;
}

static char *c3_clock_hex32(char *p, uint32_t v)
{
    static const char digits[] = "0123456789abcdef";
    for (int i = 28; i >= 0; i -= 4) {
        *p++ = digits[(v >> i) & 0xfu];
    }
    return p;
}

/* ROM ets_delay_us, called at its fixed address (pinned esp32c3.rom.ld) so
 * the runtime clock keeps linking without any blob package's rom.ld on the
 * command line. A failed call (stale address) simply yields a zero-length
 * window and the calibration falls back to the nominal rate below. */
#define C3_ROM_ETS_DELAY_US 0x40000050u

/* Nominal counter rate when the calibration cannot run: 16 MHz, the
 * esp-emu model (and the XTAL/2.5 divider the register docs describe).
 * Real silicon measures ~40 MHz with CLK_FO forced - the calibration is
 * what tells the two regimes apart, so a build that skips it degrades to
 * the emu rate, never to a wrong-but-confident value. */
#define C3_SYSTIMER_NOMINAL_HZ 16000000u

unsigned int llgoRiscv32Cycle(void); /* defined below (weak) */

/* The counter's real tick rate, calibrated once at the first read against
 * a ~2 ms ROM delay window. This is the single conversion factor every
 * consumer shares - the Go runtime's BaremetalNanoTime and the C-side
 * OSAL esp_timer both call llgoTimeTicksPerUs, so no hardcoded 40/16 MHz
 * split can survive a chip or emulator whose model differs. Sanity band
 * 5..100 ticks/us covers the 16 MHz emu model and the ~40 MHz real
 * measurement; outside it, keep the nominal. */
static uint32_t s_ticks_per_us; /* calibrated ticks/us; 0 = not calibrated */

unsigned int llgoTimeTicksPerUs(void)
{
    if (s_ticks_per_us == 0) {
        uint32_t t0 = llgoRiscv32Cycle();
        ((void (*)(uint32_t))C3_ROM_ETS_DELAY_US)(2000); /* ~2 ms window */
        uint32_t t1 = llgoRiscv32Cycle();
        uint32_t per_us = (t1 - t0) / 2000u;
        if (per_us < 5u || per_us > 100u) {
            per_us = C3_SYSTIMER_NOMINAL_HZ / 1000000u;
        }
        s_ticks_per_us = per_us;
    }
    return s_ticks_per_us;
}

__attribute__((weak)) unsigned int llgoRiscv32Cycle(void)
{
    static unsigned int last;
    static unsigned int stalls, stalls_recovered;
    volatile unsigned int *conf = (volatile unsigned int *)0x60023000u;
    volatile unsigned int *op = (volatile unsigned int *)0x60023004u;
    volatile unsigned int *lo = (volatile unsigned int *)0x60023044u;
    /* CONF bits per the C3 TRM (systimer_reg.h): bit0 = SYSTIMER_CLK_FO
     * forces the peripheral clock on - without it the counter is clock
     * gated and ticks at an irregular ~16 MHz instead of 40 MHz (measured
     * on a real board: 40,000,083 ticks/s with the bit set, Sleep exact);
     * bit30 = TIMER_UNIT0_WORK_EN enables the unit (set it explicitly
     * instead of relying on the reset default). */
    *conf |= (1u << 0) | (1u << 30);
    *op = 1u << 30;    /* timer_unit_update */
    for (unsigned int guard = 0; guard < 64u; guard++) {
        if ((*op >> 29) & 1u) { /* timer_unit_value_valid */
            last = *lo;
            return last;
        }
    }
    /* Same stall-recovery contract as the S31 clock: a stale return would
     * freeze every Go timer behind a deadline-now spin (the S31 BT bring-up
     * documents the failure shape); the C3 radio blobs can gate the unit
     * the same way. Re-arm and retry once, count, print sparsely. */
    stalls++;
    *conf |= (1u << 0) | (1u << 30);
    *op = 1u << 30;
    for (unsigned int guard = 0; guard < 64u; guard++) {
        if ((*op >> 29) & 1u) {
            stalls_recovered++;
            last = *lo;
            return last;
        }
    }
    if ((stalls & (stalls - 1)) == 0) {
        char line[64];
        char *p = line;
        const char *pre = "[CLK] stall n=";
        while (*pre != 0) {
            *p++ = *pre++;
        }
        p = c3_clock_u32(p, stalls);
        pre = " rec=";
        while (*pre != 0) {
            *p++ = *pre++;
        }
        p = c3_clock_u32(p, stalls_recovered);
        pre = " last=";
        while (*pre != 0) {
            *p++ = *pre++;
        }
        p = c3_clock_hex32(p, last);
        *p++ = '\n';
        llgo_early_write(line, (uint32_t)(p - line));
    }
    return last;
}
