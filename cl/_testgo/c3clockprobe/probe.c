#include <stdint.h>
#include <stdio.h>

void llgo_probe_flush(void) { fflush(0); }

/* The performance-counter CSR IDF reads on the SOC_CPU_HAS_CSR_PC family
 * (riscv/rv_utils.h: CSR_PCCR_MACHINE). */
uint32_t llgo_probe_pccr(void) {
    uint32_t v;
    __asm__ volatile ("csrr %0, 0x7e2" : "=r"(v));
    return v;
}

/* C3 SYSTIMER per the pinned IDF headers: CONF 0x60023000 (clk_en bit31),
 * OP 0x60023004 (update=bit30, valid=bit29), LO 0x60023044. */
uint32_t llgo_probe_systimer(void) {
    volatile uint32_t *conf = (volatile uint32_t *)0x60023000u;
    volatile uint32_t *op = (volatile uint32_t *)0x60023004u;
    volatile uint32_t *lo = (volatile uint32_t *)0x60023044u;
    uint32_t last = 0;
    *conf |= 1u << 31;
    *op = 1u << 30;
    for (unsigned i = 0; i < 64; i++) {
        if ((*op >> 29) & 1u) { last = *lo; break; }
    }
    return last;
}
