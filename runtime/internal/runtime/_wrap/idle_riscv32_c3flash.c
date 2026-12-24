/* Idle wait for the ESP32-C3 flash target: park the hart in WFI until the
 * scheduler's earliest deadline instead of spinning at 160 MHz.
 *
 * Wake source: SYSTIMER unit-0 target (COMP0) comparator, routed through
 * the interrupt matrix to CPU interrupt 2. The SYSTIMER counter is the same
 * 40 MHz XTAL-derived tick source the runtime clock already reads, so it is
 * independent of the CPU clock and of the flash-cache/XIP path.
 *
 * The pending SYSTIMER line wakes WFI without being taken as a trap, so no
 * ISR/vector is installed or shared with the radio or device trap handlers:
 * when mstatus.MIE=0 (the C3 polled-WiFi configuration) the line stays
 * pending and this function clears the SYSTIMER target flag and the CPU-level
 * pending bit itself before returning. When MIE=1 and no other interrupt
 * line is enabled (a plain sleep-only app), MIE is masked only around the
 * park and restored on return; when MIE=1 with other enabled lines (BLE/
 * real-time configs) it returns immediately and the scheduler keeps its
 * spin so those handlers are not delayed.
 *
 * Register offsets from ESP-IDF v5.5 soc/esp32c3 systimer_reg.h and
 * interrupt_core0_reg.h:
 *   SYSTIMER_CONF 0x00 (CLK_FO b0, TARGET0_WORK_EN b24, UNIT0_WORK_EN b30)
 *   UNIT0_OP 0x04 (update b30, valid b29), TARGET0_HI 0x1c, TARGET0_LO 0x20
 *   TARGET0_CONF 0x34 (period_mode b30, unit_sel b31)
 *   UNIT0_VALUE_HI 0x40, UNIT0_VALUE_LO 0x44, COMP0_LOAD 0x50
 *   INT_ENA 0x64, INT_CLR 0x6c (target0 bit 0)
 *   INTERRUPT_CORE0_SYSTIMER_TARGET0_INT_MAP 0x94, CPU_INT_ENABLE 0x104,
 *   CPU_INT_TYPE 0x108, CPU_INT_CLEAR 0x10c, CPU_INT_PRI_2 0x11c
 */
#include <stdint.h>

#define C3_ST_BASE     0x60023000u
#define C3_ST_CONF     (C3_ST_BASE + 0x00u)
#define C3_ST_OP0      (C3_ST_BASE + 0x04u)
#define C3_ST_TGT0_HI  (C3_ST_BASE + 0x1cu)
#define C3_ST_TGT0_LO  (C3_ST_BASE + 0x20u)
#define C3_ST_TGT0_CFG (C3_ST_BASE + 0x34u)
#define C3_ST_VAL0_HI  (C3_ST_BASE + 0x40u)
#define C3_ST_VAL0_LO  (C3_ST_BASE + 0x44u)
#define C3_ST_COMP0_LOAD (C3_ST_BASE + 0x50u)
#define C3_ST_INT_ENA  (C3_ST_BASE + 0x64u)
#define C3_ST_INT_CLR  (C3_ST_BASE + 0x6cu)

#define C3_INTC_BASE  0x600C2000u
#define C3_INTC_ENABLE (C3_INTC_BASE + 0x104u)
#define C3_INTC_TYPE   (C3_INTC_BASE + 0x108u)
#define C3_INTC_CLEAR  (C3_INTC_BASE + 0x10cu)
#define C3_INTC_THRESH (C3_INTC_BASE + 0x194u)
#define C3_INTC_PRI(n) (C3_INTC_BASE + 0x114u + (uint32_t)(n) * 4u)
#define C3_ST_TGT0_MAP (C3_INTC_BASE + 0x94u) /* peripheral source 37 */

#define C3_IDLE_CPU_INT 2u
#define C3_IDLE_CPU_BIT (1u << C3_IDLE_CPU_INT)

static inline uint32_t rd32(uintptr_t a) { return *(volatile uint32_t *)a; }
static inline void wr32(uintptr_t a, uint32_t v) { *(volatile uint32_t *)a = v; }

static uint32_t s_idle_inited;

static void idle_init(void)
{
    if (s_idle_inited) {
        return;
    }
    s_idle_inited = 1u;
    /* Force the SYSTIMER clock on and unit 0 running (the runtime clock
     * read does the same, idempotently). */
    wr32(C3_ST_CONF, rd32(C3_ST_CONF) | (1u << 0) | (1u << 30));
    /* Alarm 0: counter unit 0, one-shot, no period. */
    wr32(C3_ST_TGT0_CFG, 0u);
    /* Route SYSTIMER_TARGET0 -> CPU interrupt 2, level, pri 3 (> reset
     * threshold 0 and the radio trap's threshold 1). */
    wr32(C3_ST_TGT0_MAP, C3_IDLE_CPU_INT);
    wr32(C3_INTC_ENABLE, rd32(C3_INTC_ENABLE) & ~C3_IDLE_CPU_BIT);
    wr32(C3_INTC_CLEAR, rd32(C3_INTC_CLEAR) | C3_IDLE_CPU_BIT);
    wr32(C3_INTC_CLEAR, rd32(C3_INTC_CLEAR) & ~C3_IDLE_CPU_BIT);
    wr32(C3_INTC_TYPE, rd32(C3_INTC_TYPE) & ~C3_IDLE_CPU_BIT);
    wr32(C3_INTC_PRI(C3_IDLE_CPU_INT), 3u);
    wr32(C3_INTC_ENABLE, rd32(C3_INTC_ENABLE) | C3_IDLE_CPU_BIT);
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}

/* Snapshot-read the 64-bit unit-0 counter (same handshake as the runtime's
 * clock source). Returns 0 when the valid bit never asserts. */
static int systimer_now64(uint64_t *out)
{
    wr32(C3_ST_CONF, rd32(C3_ST_CONF) | (1u << 0) | (1u << 30));
    wr32(C3_ST_OP0, 1u << 30); /* timer_unit_update */
    for (uint32_t guard = 0; guard < (1u << 16); guard++) {
        if ((rd32(C3_ST_OP0) >> 29) & 1u) { /* timer_unit_value_valid */
            uint32_t lo = rd32(C3_ST_VAL0_LO);
            uint32_t hi = rd32(C3_ST_VAL0_HI);
            *out = ((uint64_t)hi << 32) | lo;
            return 1;
        }
    }
    return 0;
}

/* llgo_c3_idle_sleep parks the hart until delta_ticks SYSTIMER ticks have
 * elapsed, or until any other pending CPU interrupt wakes WFI. It returns
 * immediately (no sleep) when MIE is set or the counter handshake stalls. */
void llgo_c3_idle_sleep(uint32_t delta_ticks)
{
    if (delta_ticks == 0u) {
        return;
    }
    uint32_t mstatus;
    __asm__ volatile("csrr %0, mstatus" : "=r"(mstatus));
    uint32_t mie = mstatus & 8u;

    idle_init();
    /* If global interrupts are on and any other line is enabled, masking
     * MIE across a park would delay that line's handler (radio/BLE
     * real-time configs): leave the scheduler's spin in charge there. */
    if (mie && (rd32(C3_INTC_ENABLE) & ~C3_IDLE_CPU_BIT) != 0u) {
        return;
    }
    /* The level interrupt only wakes WFI when its priority is above the
     * global threshold; if someone raised the threshold, skip instead of
     * risking a park nothing can wake. */
    if ((rd32(C3_INTC_THRESH) & 0xfu) >= 3u) {
        return;
    }
    if (mie) {
        __asm__ volatile("csrci mstatus, 8" ::: "memory");
    }

    uint64_t now;
    if (!systimer_now64(&now)) {
        return;
    }
    uint64_t target = now + (uint64_t)delta_ticks;
    if (target <= now) {
        return;
    }

    uint32_t conf = rd32(C3_ST_CONF);
    wr32(C3_ST_CONF, conf & ~(1u << 24)); /* alarm0 off while reprogramming */
    wr32(C3_ST_TGT0_HI, (uint32_t)(target >> 32));
    wr32(C3_ST_TGT0_LO, (uint32_t)target);
    wr32(C3_ST_COMP0_LOAD, 1u); /* latch the target into comparator 0 */
    wr32(C3_ST_INT_CLR, rd32(C3_ST_INT_CLR) | 1u);
    wr32(C3_ST_CONF, conf | (1u << 24)); /* TARGET0_WORK_EN */
    wr32(C3_ST_INT_ENA, rd32(C3_ST_INT_ENA) | 1u);
    __asm__ volatile("fence iorw, iorw" ::: "memory");

    __asm__ volatile("wfi");

    __asm__ volatile("fence iorw, iorw" ::: "memory");
    wr32(C3_ST_INT_ENA, rd32(C3_ST_INT_ENA) & ~1u);
    wr32(C3_ST_CONF, rd32(C3_ST_CONF) & ~(1u << 24));
    wr32(C3_ST_INT_CLR, rd32(C3_ST_INT_CLR) | 1u);
    /* Acknowledge the CPU-level latch of CPU interrupt 2 (pending was set
     * by the level line even though global MIE kept it from trapping). */
    wr32(C3_INTC_CLEAR, rd32(C3_INTC_CLEAR) | C3_IDLE_CPU_BIT);
    wr32(C3_INTC_CLEAR, rd32(C3_INTC_CLEAR) & ~C3_IDLE_CPU_BIT);
    if (mie) {
        __asm__ volatile("csrsi mstatus, 8" ::: "memory");
    }
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}
