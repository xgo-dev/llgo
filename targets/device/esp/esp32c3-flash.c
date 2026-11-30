/* Monotonic clock for the ESP32-C3 flash (XIP) target: the SYSTIMER
 * unit 0 counter in place of the cycle CSR.
 *
 * esp-emu's esp32c3 core implements no clock CSR at all (measured: csrr
 * cycle traps as an illegal instruction on both the SRAM and XIP boot
 * paths; the vendor C3 firmware never reads it - it times everything from
 * this SYSTIMER, which the emulator does model). The counter ticks at the
 * fixed 16 MHz, so this target's CPU_FREQUENCY (esp32c3-flash.memory.ld)
 * is 16 MHz and the runtime's nanosecond conversion is exact.
 *
 * Read protocol per the pinned IDF systimer_ll.h / systimer_hal.c:
 * clk_en once (idempotent OR), latch a snapshot by writing
 * UNIT0_OP.timer_unit_update (bit 30), spin on UNIT0_OP.value_valid
 * (bit 29 - asserts within a few emu ticks, measured), then read
 * UNIT0_VALUE_LO. The bounded spin falls back to the last returned value
 * so the clock can never regress even if the handshake stalls. Only the
 * low 32 bits are used - the wrap window is 268 s at 16 MHz, and the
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
    *conf |= 1u << 31; /* clk_en */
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

/* hexstr2bin for the net80211 blob: on the C3 the ROM carries no such
 * helper (it is not in any esp32c3 ROM ld script) and the vendor build
 * satisfies the blob's reference from the wpa_supplicant source copy
 * (components/wpa_supplicant/common.c). Same semantics: parse n/2 hex
 * pairs from the string, return the byte count written. */
