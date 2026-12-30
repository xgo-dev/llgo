/* Monotonic clock source for the ESP32-S31 HP core: the SYSTIMER unit-0
 * counter, with the cycle CSR as a probe-selected fallback.
 *
 * The cycle CSR advances at the CPU clock, which is exactly what a bare-metal
 * boot cannot pin down: the ROM hands off at the XTAL rate, and the BT/PSRAM
 * bring-up later switches the core onto a PLL (a real board measured ~249
 * MHz there vs 40 MHz XTAL at boot). No compile-time constant can convert
 * both regimes, and the BT blob additionally programs mcountinhibit.CY, so
 * the counter can freeze mid-run. The SYSTIMER instead ticks from the 40 MHz
 * XTAL through a fixed divider - independent of the CPU clock, never touched
 * by mcountinhibit - so it is the primary source, and its real tick rate is
 * measured once at boot against the ROM's ets_delay_us rather than assumed.
 *
 * Source pick (first read): the SYSTIMER must advance across a bounded spin;
 * esp-emu may model no SYSTIMER for this chip, in which case the runtime
 * falls back to the cycle CSR - the counter the emulator does advance (at
 * the simulated 240 MHz), calibrated the same way when the ROM delay
 * primitive answers, nominal otherwise.
 *
 * mcountinhibit guard: this file is compiled only for the esp32s31 targets.
 * The S31 implements mcountinhibit (CSR 0x320) and the blob's PMU
 * programming can set CY mid-run, so every fallback cycle read clears CY
 * first. The C3 family must never see this code: a 0x320 access there is an
 * illegal instruction (measured on a board, mtval carries the csrr
 * encoding), and C3's clock reads its own SYSTIMER anyway
 * (clock_riscv32_systimer_c3.c).
 *
 * Registers per the pinned IDF headers (soc/esp32s31/register/soc):
 *   HP_SYS_CLKRST SYSTIMER_CTRL0 (0x20587120): apb_clk_en bit0 and clk_en
 *     bit4 default to 0 at reset - bare-metal boots with the SYSTIMER
 *     clocks gated off, so both are set once; clk_src_sel bit3 stays 0
 *     (XTAL; setting it would select RC_FAST).
 *   SYSTIMER CONF (0x20399000): UNIT0_WORK_EN bit30 (explicitly set instead
 *     of trusting the reset default) and CLK_EN bit31.
 *   UNIT0_OP (0x20399004): write UNIT0_UPDATE bit30, poll UNIT0_VALUE_VALID
 *     bit29 (asserts within a few ticks, measured on the C3), then read
 *     UNIT0_VALUE_LO (0x20399044).
 *
 * Only the low 32 bits are used - the wrap window is 268 s at 16 MHz - and
 * the runtime's forward-distance extension owns the carry. The bounded
 * handshake spin falls back to the last returned value so the clock can
 * never regress even if the valid handshake stalls. Integer-only register
 * pokes: safe from trap context.
 *
 * Light-sleep offset: the SYSTIMER stops while the CPU is in light sleep, so
 * the idle light-sleep path measures the sleep on the always-on LP timer and
 * adds the elapsed time in SYSTIMER ticks through llgo_s31_clock_add_ticks.
 * Every reader of llgoRiscv32Cycle then advances across the sleep: the Go
 * monotonic clock, the sleeper deadlines and the driver wait budgets all
 * share that one counter. The offset wraps with the counter and the forward
 * distance extension owns the carry the same way a hardware wrap does.
 */
#include <stdint.h>

#define S31_HPSYS_CLKRST_SYSTIMER_CTRL0 0x20587120u
#define S31_SYSTIMER_CONF               0x20399000u
#define S31_SYSTIMER_UNIT0_OP           0x20399004u
#define S31_SYSTIMER_UNIT0_VALUE_LO     0x20399044u

/* ROM ets_delay_us, called at its fixed address (pinned esp32s31.rom.ld) so
 * the runtime clock keeps linking without any blob package's rom.ld on the
 * command line. A failed call (stale address) simply yields a zero-length
 * window and the calibration falls back to the nominal rate below. */
#define S31_ROM_ETS_DELAY_US 0x2f80003cu

/* Nominal ticks/us per source when the ROM-delay calibration cannot run:
 * SYSTIMER at the XTAL/2.5 divider, cycle CSR at the esp-emu model rate
 * (which is also within a few percent of the PLL rate a clock bring-up
 * selects on real silicon). */
#define S31_SYSTIMER_NOMINAL_HZ 16000000u
#define S31_CYCLE_NOMINAL_HZ    240000000u

static unsigned int s_systimer_last;
static unsigned int s_source;   /* 0 = SYSTIMER, 1 = cycle CSR */
static uint32_t s_ticks_per_us; /* calibrated ticks/us; 0 = not picked yet */
static unsigned int s_stalls, s_stalls_recovered;
static uint32_t s_sleep_ticks;  /* SYSTIMER ticks compensated for light sleep */
/* The stall diagnostic goes through the early console writer
 * (earlypanic_riscv32.c): a bare polled FIFO push with no stdio lock or
 * buffer, so a stall hit inside an ISR or a trap can still report without
 * deadlocking on stdio. It must not reach for ets_printf either: the ROM
 * symbol only links when a BT package drags the rom linker script in, which
 * would break every plain baremetal app. */
extern void llgo_early_write(const char *s, uint32_t n);
static void clock_console(const char *s)
{
    uint32_t n = 0;
    while (s[n] != 0) {
        n++;
    }
    llgo_early_write(s, n);
}

static unsigned int systimer_read(void)
{
    volatile uint32_t *clkrst = (volatile uint32_t *)S31_HPSYS_CLKRST_SYSTIMER_CTRL0;
    volatile uint32_t *conf = (volatile uint32_t *)S31_SYSTIMER_CONF;
    volatile uint32_t *op = (volatile uint32_t *)S31_SYSTIMER_UNIT0_OP;
    volatile uint32_t *lo = (volatile uint32_t *)S31_SYSTIMER_UNIT0_VALUE_LO;
    /* Enable the SYSTIMER clocks once (idempotent), keeping the XTAL
     * source: bit3 clk_src_sel is explicitly cleared, bits 0/4 set. */
    uint32_t v = *clkrst;
    v &= ~(1u << 3);
    v |= (1u << 0) | (1u << 4);
    *clkrst = v;
    *conf |= (1u << 30) | (1u << 31);
    *op = 1u << 30; /* timer_unit0_update */
    for (unsigned int guard = 0; guard < 64u; guard++) {
        if ((*op >> 29) & 1u) { /* timer_unit0_value_valid */
            s_systimer_last = *lo;
            return s_systimer_last;
        }
    }
    /* The update handshake stalled. A stale return here freezes the clock:
     * Sleep parks on deadline-now over the raw counter, so every Go timer
     * spins forever - the BT bring-up's clock dance intermittently gates
     * the unit out from under us exactly that way. Re-arm the unit and
     * retry once; rate-limited prints keep the stall visible without
     * flooding the bridge. */
    s_stalls++;
    v = *clkrst;
    v |= (1u << 0) | (1u << 4);
    *clkrst = v;
    *conf |= (1u << 30) | (1u << 31);
    *op = 1u << 30;
    for (unsigned int guard = 0; guard < 64u; guard++) {
        if ((*op >> 29) & 1u) {
            s_stalls_recovered++;
            s_systimer_last = *lo;
            return s_systimer_last;
        }
    }
    if ((s_stalls & (s_stalls - 1)) == 0) {
        clock_console("[CLK] systimer handshake stall\n");
    }
    return s_systimer_last;
}

static unsigned int cycle_read_guarded(void)
{
    /* The BT blob's PMU programming can set mcountinhibit.CY and freeze
     * mcycle; clear CY before every read. S31-only by file selection - the
     * C3 family traps on any 0x320 access. */
    __asm__ volatile ("csrci 0x320, 1");
    unsigned int cycles;
    __asm__ volatile ("csrr %0, cycle" : "=r"(cycles));
    return cycles;
}

static unsigned int (*const s_sources[2])(void) = { systimer_read, cycle_read_guarded };

static void clock_pick_and_calibrate(void)
{
    volatile uint32_t spin = 0;
    uint32_t t0, t1;
    /* Liveness probe: a dead (unmodeled) SYSTIMER returns a constant. A
     * live one covers thousands of ticks across a spin of this length at
     * any plausible rate. */
    t0 = systimer_read();
    for (unsigned int i = 0; i < 200000u; i++) {
        spin += i;
    }
    t1 = systimer_read();
    if ((uint32_t)(t1 - t0) >= 1000u) {
        s_source = 0;
    } else {
        s_source = 1;
    }

    /* Calibrate the picked source against a ~2 ms ROM delay window. The
     * sanity band 5..400 ticks/us covers every plausible rate on both
     * sides (16/40 MHz SYSTIMER models, 40 MHz XTAL boot CPU, ~240 MHz emu
     * model); outside it, keep the nominal. */
    unsigned (*read)(void) = s_sources[s_source];
    uint32_t nominal = (s_source == 0 ? S31_SYSTIMER_NOMINAL_HZ : S31_CYCLE_NOMINAL_HZ) / 1000000u;
    t0 = read();
    ((void (*)(uint32_t))S31_ROM_ETS_DELAY_US)(2000);
    t1 = read();
    uint32_t per_us = (t1 - t0) / 2000u;
    if (per_us < 5u || per_us > 400u) {
        per_us = nominal;
    }
    s_ticks_per_us = per_us;
}

/* llgo_s31_clock_add_ticks steps the runtime clock across a light sleep:
 * the idle hook passes the LP-timer-measured sleep duration in ticks of
 * this clock (llgoTimeTicksPerUs). Wraps with the counter. */
void llgo_s31_clock_add_ticks(uint32_t ticks)
{
    s_sleep_ticks += ticks;
}

unsigned int llgoRiscv32Cycle(void)
{
    if (s_ticks_per_us == 0) {
        clock_pick_and_calibrate();
    }
    return s_sources[s_source]() + s_sleep_ticks;
}

unsigned int llgoTimeTicksPerUs(void)
{
    if (s_ticks_per_us == 0) {
        clock_pick_and_calibrate();
    }
    return s_ticks_per_us;
}
