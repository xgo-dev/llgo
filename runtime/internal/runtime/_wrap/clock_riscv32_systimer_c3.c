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
__attribute__((weak)) unsigned int llgoRiscv32Cycle(void)
{
    static unsigned int last;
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
    return last;
}
