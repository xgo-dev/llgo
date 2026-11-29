/* Monotonic clock for the ESP32-C3 flash (XIP) target: the SYSTIMER
 * unit 0 counter in place of the cycle CSR.
 *
 * esp-emu's esp32c3 core implements no clock CSR at all (measured: csrr
 * cycle traps as an illegal instruction on both the SRAM and XIP boot
 * paths; the vendor C3 firmware never reads it - it times everything from
 * this SYSTIMER, which the emulator does model). The counter ticks at the
 * fixed 16 MHz, so this target's CPU_FREQUENCY (esp32c3-flash.memory.ld)
 * is 16 MHz: the runtime's nanosecond conversion
 * (counter * 1000 / CPU_FREQUENCY_MHz) is then exact.
 *
 * Read protocol per the pinned IDF systimer_ll.h / systimer_hal.c:
 * clk_en once (idempotent OR), latch a snapshot by writing
 * UNIT0_OP.timer_unit_update (bit 30), spin on UNIT0_OP.value_valid
 * (bit 29 - asserts within a few emu ticks, measured), then read
 * UNIT0_VALUE_LO. The bounded spin falls back to the last returned value
 * so the clock can never regress even if the handshake stalls; the static
 * also serves the first read after a stalled handshake. Only the low 32
 * bits are used - the wrap window is 268 s at 16 MHz, far beyond any OSAL
 * idle stretch, and the runtime's forward-distance extension owns the
 * carry. Integer-only register pokes: safe from trap context.
 */
unsigned int llgoRiscv32Cycle(void) {
    static unsigned int last;
    volatile unsigned int *conf = (volatile unsigned int *)0x60023000u;
    volatile unsigned int *op = (volatile unsigned int *)0x60023004u;
    volatile unsigned int *lo = (volatile unsigned int *)0x60023044u;
    *conf |= 1u << 31; /* clk_en */
    *op = 1u << 30;    /* timer_unit_update */
    for (unsigned int guard = 0; guard < 64u; guard++) {
        if ((*op >> 29) & 1u) { /* timer_unit_value_valid */
            last = *lo;
            return last;
        }
    }
    return last;
}
