/* Idle wait for the ESP32-S31: park the hart in WFI until the scheduler's
 * earliest deadline instead of spinning at 160 MHz.
 *
 * Wake source: SYSTIMER unit-0 target (COMP0) comparator, routed through
 * the interrupt matrix (source 33) to CPU interrupt line 30 (CLIC line 46).
 * The SYSTIMER counter is the same XTAL-derived tick source the runtime
 * clock reads (clock_riscv32_systimer_s31.c), so it is independent of the
 * CPU clock.
 *
 * The line comes from the spare range: the Wi-Fi stack owns CPU line 1 and
 * Bluedroid lines 2..9 (bt_stack.c BT_INTR_LINE_FIRST/LAST), so 30 is free
 * in both worlds.
 *
 * Interrupt states on this target:
 *   - mstatus.MIE = 0: the enabled line stays pending and wakes WFI without
 *     being taken as a trap; this function clears the SYSTIMER flag itself
 *     before returning.
 *   - mstatus.MIE = 1, CLIC vector table installed (mtvec mode 3 + mtvt):
 *     SHV=1 makes the trap go through mtvt[46] to the CLIC dispatch, which
 *     finds the line unregistered and masks its IE bit; the SYSTIMER flag
 *     is cleared here afterwards.
 *   - mstatus.MIE = 1, no CLIC vector table (plain app, no radio OSAL):
 *     MIE is masked across the park and the pending line wakes WFI, the
 *     same agreement the ESP32-C3 backend makes.
 *
 * A threshold at or above the line's level (1) would hold the interrupt
 * pending without it ever being admitted, so the park is skipped there.
 *
 * Registers per the pinned IDF headers:
 *   SYSTIMER (0x20399000): CONF 0x00 (TARGET0_WORK_EN bit24, UNIT0_WORK_EN
 *     bit30), UNIT0_OP 0x04 (update bit30, valid bit29), TARGET0_HI 0x1c,
 *     TARGET0_LO 0x20, TARGET0_CONF 0x34, UNIT0_VALUE_HI 0x40,
 *     UNIT0_VALUE_LO 0x44, COMP0_LOAD 0x50, INT_ENA 0x64, INT_RAW 0x68,
 *     INT_CLR 0x6c.
 *   CLIC: ctrl base 0x10801000, word (line) has IP[0] / IE[8] / SHV[16] /
 *     TRIG[18:17] (0 = level) / CTL[31:24]; the ROM's set_priority stores
 *     prio<<5 in the top byte, and mintthresh (CSR 0x347) compares the
 *     same level field, written as (level<<5)|0x1f.
 *     Interrupt matrix: 0x20585000 + 4*source holds the target CPU line
 *     (num + 16 = CLIC line).
 *   CSRs: mintthresh 0x347, mtvec / mtvt (mtvt2) 0x307.
 *
 * Automatic light sleep: when pkg/esp/pm allows it (LightSleep configured and
 * no NoLightSleep lock held), it installs a hook through
 * llgo_s31_set_idle_light_sleep_hook. A park whose wait is long enough is
 * handed to the hook in microseconds instead of the WFI path: the hook puts
 * the CPU into light sleep on the LP timer (the SYSTIMER stops in light
 * sleep, so the SYSTIMER comparator cannot wake it) and compensates the
 * runtime clock. The hook returns 0 when the sleep did not happen (refused,
 * unavailable, a busy core-1 job), and the park falls back to the WFI path
 * below unchanged. mstatus.MIE is masked across the hook call (the plain
 * boot path leaves it set) and restored afterwards.
 *
 * The light-sleep branch runs only when the WFI path would park: the
 * mintthresh check and the "no enabled CLIC line pending" probe come first,
 * so an interrupt that is already deliverable is serviced before the CPU
 * parks (WFI would wake at once; light sleep would hold it for the whole
 * deadline).
 */
#include <stdint.h>

#define S31_ST_CONF        0x20399000u
#define S31_ST_OP0         0x20399004u
#define S31_ST_TGT0_HI     0x2039901cu
#define S31_ST_TGT0_LO     0x20399020u
#define S31_ST_TGT0_CFG    0x20399034u
#define S31_ST_VAL0_HI     0x20399040u
#define S31_ST_VAL0_LO     0x20399044u
#define S31_ST_COMP0_LOAD  0x20399050u
#define S31_ST_INT_ENA     0x20399064u
#define S31_ST_INT_RAW     0x20399068u
#define S31_ST_INT_CLR     0x2039906cu

#define S31_CLIC_CTRL_BASE 0x10801000u
#define S31_INTR_MATRIX    0x20585000u
#define S31_ST_TGT0_SRC    33u /* ETS_SYSTIMER_TARGET0_INTR_SOURCE */
#define S31_CLIC_NUM_INTR  48u /* CLIC_INT_INFO_REG.num_int */

#define S31_IDLE_CLIC_LINE (30u + 16u) /* CPU line 30 -> CLIC line 46 */

/* Shorter waits than this stay on the WFI path: the light-sleep entry and
 * wake overhead is on the order of the LP timer's tick period, so sleeping
 * a couple of milliseconds or less gains nothing and mis-times the wake. */
#define S31_IDLE_LIGHT_MIN_US 2000u

typedef int (*llgo_s31_idle_light_fn)(uint32_t delta_us);
static volatile llgo_s31_idle_light_fn s_idle_light;

/* llgo_s31_set_idle_light_sleep_hook installs (or clears, with 0) the
 * automatic light-sleep hook the scheduler idle park calls. */
void llgo_s31_set_idle_light_sleep_hook(llgo_s31_idle_light_fn fn)
{
    s_idle_light = fn;
}

static inline uint32_t rd32(uintptr_t a) { return *(volatile uint32_t *)a; }
static inline void wr32(uintptr_t a, uint32_t v) { *(volatile uint32_t *)a = v; }

/* Snapshot-read the 64-bit unit-0 counter (same handshake as the runtime's
 * clock source). Returns 0 when the valid bit never asserts. */
static int systimer_now64(uint64_t *out)
{
    wr32(S31_ST_CONF, rd32(S31_ST_CONF) | (1u << 0) | (1u << 30));
    wr32(S31_ST_OP0, 1u << 30);
    for (uint32_t guard = 0; guard < (1u << 16); guard++) {
        if ((rd32(S31_ST_OP0) >> 29) & 1u) {
            uint32_t lo = rd32(S31_ST_VAL0_LO);
            uint32_t hi = rd32(S31_ST_VAL0_HI);
            *out = ((uint64_t)hi << 32) | lo;
            return 1;
        }
    }
    return 0;
}

/* clic_any_pending reports whether any CLIC line is both enabled and
 * pending: such an interrupt must be taken before a light sleep, not held
 * back for the whole idle deadline by the parked CPU. */
static int clic_any_pending(void)
{
    for (uint32_t line = 0; line < S31_CLIC_NUM_INTR; line++) {
        uint32_t w = rd32(S31_CLIC_CTRL_BASE + 4u * line);
        if ((w & 0x100u) != 0u && (w & 1u) != 0u) {
            return 1;
        }
    }
    return 0;
}

/* llgo_s31_idle_sleep parks the hart until delta_ticks SYSTIMER ticks have
 * elapsed or another pending interrupt wakes WFI. It returns immediately
 * when the environment makes a park unsafe. */
void llgo_s31_idle_sleep(uint32_t delta_ticks)
{
    if (delta_ticks == 0u) {
        return;
    }
    uint32_t mstatus;
    __asm__ volatile("csrr %0, mstatus" : "=r"(mstatus));
    uint32_t mie = mstatus & 8u;

    /* The WFI path refuses to park when mintthresh admits level >= 1:
     * such an interrupt is taken regardless of MIE, so it could trap
     * inside the light-sleep hook where the CPU clock tree is parked.
     * pending_ms excludes an already-pending enabled line from entering
     * light sleep: WFI wake-up would service it at once, light sleep
     * would defer it for the whole idle deadline. */
    uint32_t thresh;
    __asm__ volatile("csrr %0, 0x347" : "=r"(thresh));
    if ((thresh >> 5) >= 1u) {
        return;
    }

    llgo_s31_idle_light_fn light = s_idle_light;
    int pending = light != 0 && clic_any_pending();
    if (light != 0 && !pending) {
        extern unsigned int llgoTimeTicksPerUs(void);
        uint32_t per_us = llgoTimeTicksPerUs();
        if (per_us != 0u) {
            uint64_t us = (uint64_t)delta_ticks / per_us;
            if (us >= S31_IDLE_LIGHT_MIN_US && us <= 0xffffffffu) {
                if (mie) {
                    __asm__ volatile("csrci mstatus, 8" ::: "memory");
                }
                int slept = light((uint32_t)us);
                if (mie) {
                    __asm__ volatile("csrsi mstatus, 8" ::: "memory");
                }
                if (slept) {
                    return;
                }
            }
        }
    }

    int vectored = 0;
    if (mie) {
        uint32_t mtvec, mtvt;
        __asm__ volatile("csrr %0, mtvec" : "=r"(mtvec));
        if ((mtvec & 3u) == 3u) {
            __asm__ volatile("csrr %0, 0x307" : "=r"(mtvt));
            if (mtvt != 0u) {
                vectored = 1;
            }
        }
    }

    uint64_t now;
    if (!systimer_now64(&now)) {
        return;
    }
    uint64_t target = now + (uint64_t)delta_ticks;
    if (target <= now) {
        return;
    }

    wr32(S31_INTR_MATRIX + 4u * S31_ST_TGT0_SRC, S31_IDLE_CLIC_LINE);
    uint32_t clic = S31_CLIC_CTRL_BASE + 4u * S31_IDLE_CLIC_LINE;
    uint32_t ctl = rd32(clic);
    ctl &= ~((0xffu << 24) | (1u << 17) | (1u << 18) | (1u << 8));
    ctl |= 0x20u << 24; /* level 1: the ROM's set_priority writes prio<<5 */
    ctl |= (1u << 16);  /* SHV: vectored through mtvt[] */
    wr32(clic, ctl);

    uint32_t conf = rd32(S31_ST_CONF);
    wr32(S31_ST_CONF, conf & ~(1u << 24)); /* alarm 0 off while reprogramming */
    wr32(S31_ST_TGT0_CFG, 0u);             /* unit 0, one-shot */
    wr32(S31_ST_TGT0_HI, (uint32_t)(target >> 32));
    wr32(S31_ST_TGT0_LO, (uint32_t)target);
    wr32(S31_ST_COMP0_LOAD, 1u);
    wr32(S31_ST_INT_CLR, rd32(S31_ST_INT_CLR) | 1u);
    wr32(S31_ST_CONF, conf | (1u << 24)); /* TARGET0_WORK_EN */
    wr32(S31_ST_INT_ENA, rd32(S31_ST_INT_ENA) | 1u);

    if (mie && !vectored) {
        __asm__ volatile("csrci mstatus, 8" ::: "memory");
    }
    wr32(clic, ctl | (1u << 8)); /* IE */
    __asm__ volatile("fence iorw, iorw" ::: "memory");

    /* Tiny deltas can fire before WFI; the CLIC dispatch then masked the
     * line and no interrupt is left to wake a park. */
    if ((rd32(S31_ST_INT_RAW) & 1u) == 0u) {
        __asm__ volatile("wfi");
    }

    __asm__ volatile("fence iorw, iorw" ::: "memory");
    wr32(S31_ST_INT_ENA, rd32(S31_ST_INT_ENA) & ~1u);
    wr32(S31_ST_CONF, rd32(S31_ST_CONF) & ~(1u << 24));
    wr32(S31_ST_INT_CLR, rd32(S31_ST_INT_CLR) | 1u);
    wr32(clic, ctl); /* IE off */
    if (mie && !vectored) {
        __asm__ volatile("csrsi mstatus, 8" ::: "memory");
    }
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}
