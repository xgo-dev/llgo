//go:build llgo && baremetal && esp32s31

/* BT modem clock bring-up for the bare-metal S31 link.
 *
 * Replaces the vendored esp_hw_support modem_clock.c + esp32s31
 * modem_clock_impl.c + modem_clock_hal.c trio: the full port drags in the
 * PMU/analog power-domain machinery this build compiles out, while the BT
 * path needs a fixed, one-shot enable sequence. Every operation mirrors one
 * configure step from the pinned port (function names in the comments),
 * expressed through the same modem_syscon_ll / modem_lpcon_ll helpers the
 * port itself uses.
 *
 * Sequences (btdm_lp.c -> modem_clock calls):
 *   btdm_lp_enable_clock:
 *     modem_clock_module_enable(PERIPH_BT_MODULE)      - BLE_CLOCK_DEPS
 *     modem_clock_module_enable(PERIPH_BT_APB_MODULE)  - BT_APB_CLOCK_DEPS
 *     modem_clock_module_mac_reset(PERIPH_BT_MODULE)
 *   btdm_lp slow-clock select (main XTAL, divider 4):
 *     modem_clock_select_lp_clock_source(PERIPH_BT_MODULE, MAIN_XTAL, 4)
 */
#include <stdint.h>
#include <stddef.h>
#include <stdbool.h>

#include "esp_private/esp_modem_clock.h"
#include "hal/modem_syscon_ll.h"
#include "hal/modem_lpcon_ll.h"

extern void llgo_osal_crit_enter(void);
extern void llgo_osal_crit_exit(void);
extern void llgo_bt_ets_printf(const char *fmt, ...);

/* register bases (soc/reg_base.h; MODEM_SYSCON = MODEM+0x9c00 per the wifi
 * OSAL's transcription) */
#define MODEM_SYSCON_BASE  0x20109C00u
#define MODEM_LPCON_BASE   0x2010F000u
#define HP_SYS_CLKRST_BASE 0x20587000u
#define HP_ALIVE_SYS_BASE  0x20589000u
#define PMU_BASE           0x20704000u

extern void ets_delay_us(uint32_t us);

static modem_syscon_dev_t *const SYSCON = (modem_syscon_dev_t *)(uintptr_t)MODEM_SYSCON_BASE;
static modem_lpcon_dev_t *const LPCON = (modem_lpcon_dev_t *)(uintptr_t)MODEM_LPCON_BASE;

/* ICG bitmap code: ungate modem clocks across all 4 PMU ICG codes (0..3).
 * On bare-metal silicon without pmu_init(), PMU_HP_ACTIVE_DIG_ICG_MODEM_CODE
 * resets to 0 (bit 0); using 0x6 (bits 2|1 only) hardware-gates every modem
 * clock off in HP_ACTIVE and hangs the first read to 0x2010b000. */
/* IDF working-state ICG maps captured on this board (see
 * artifacts/IDF-BT-DIFF.md): the bt and fe domains run with map 0x4, the
 * other modem domains with 0x6 - NOT the all-states 0xF mask this file
 * used before. The original 0xF was chosen from a C-series reading of
 * "0x6 gates the clocks off in HP_ACTIVE"; on the S31 the IDF stack runs
 * the radio fine with exactly these values, and the previous 0xF state
 * correlated with a dead radio. Match IDF bit-for-bit. */
#define ICG_MAP_BT 0x6u /* covers the PMU state the baremetal core actually
                           * rests in: without pm state management the HP core
                           * stays in state 1, and a state-2-only map (0x4)
                           * gates BT off outside rf windows */
#define ICG_MAP_FE 0x4u /* same as the other domains: the baremetal core rests in
                     * PMU state 1, and a state-2-only map gates the domain shut */
#define ICG_MAP_STD 0x6u

static bool bt_clk_on;

/* Power up BBPLL (480M/160M) per IDF clk_ll_bbpll_enable(), then switch
 * HP_SYS_CLKRST.modem_conf to PLL and keep XTAL enabled (modem_clock_ll.h). */
static void hp_sys_clkrst_modem_on(void) {
    /* 1. Power up BBPLL circuit (IDF esp_hal_clock/esp32s31/include/hal/clk_tree_ll.h) */
    volatile uint32_t *pmu_imm_ck1 = (volatile uint32_t *)(uintptr_t)(PMU_BASE + 0x0f4u);
    volatile uint32_t *pmu_act_ck  = (volatile uint32_t *)(uintptr_t)(PMU_BASE + 0x01cu);
    volatile uint32_t *hp_clk_ctrl = (volatile uint32_t *)(uintptr_t)(HP_ALIVE_SYS_BASE + 0x000u);
    *pmu_imm_ck1 |= (1u << 28) | (1u << 24); /* TIE_HIGH_XPD_BBPLL | TIE_HIGH_XPD_BBPLL_I2C */
    *pmu_imm_ck1 |= (1u << 20);              /* TIE_HIGH_GLOBAL_BBPLL_ICG */
    *hp_clk_ctrl |= (1u << 30);              /* HP_SPLL_480M_CLK_EN */
    *pmu_act_ck  |= (1u << 28) | (1u << 24); /* HP_ACTIVE_XPD_BBPLL | HP_ACTIVE_XPD_BBPLL_I2C */
    ets_delay_us(100);

    /* 2. Enable ref_160m & modem root clock, then 3-step switch to PLL + XTAL */
    volatile uint32_t *modem_ctrl0 = (volatile uint32_t *)(uintptr_t)(HP_SYS_CLKRST_BASE + 0x040);
    volatile uint32_t *ref160      = (volatile uint32_t *)(uintptr_t)(HP_SYS_CLKRST_BASE + 0x180);
    volatile uint32_t *modem_conf  = (volatile uint32_t *)(uintptr_t)(HP_SYS_CLKRST_BASE + 0x1e0);
    *modem_ctrl0 |= 1u;
    *ref160 |= (1u << 8); /* reg_ref_160m_clk_en */
    uint32_t v = *modem_conf;
    v |= (1u << 0);  /* apb en */
    v |= (1u << 2);  /* clk en */
    v |= (1u << 4);  /* pll_clk_en */
    v &= ~(1u << 1); /* rst deassert */
    v &= ~(1u << 5); /* xtal off */
    *modem_conf = v;
    v = *modem_conf;
    v |= (1u << 3); /* modem_clk_source_sel = pll */
    *modem_conf = v;
    v = *modem_conf;
    v |= (1u << 5); /* re-enable modem_xtal_clk_en (IDF modem_clock_ll.h step 3) */
    *modem_conf = v;
    /* Force-on BT/BLE/MODEM_SEC/ETM clocks in MODEM_SYSCON_CLK_CONF_FORCE_ON_REG (+0x08). */
    *(volatile uint32_t *)(uintptr_t)(MODEM_SYSCON_BASE + 0x08u) |=
        (1u << 30) | (1u << 29) | (1u << 28) | (1u << 7) | (1u << 6) | (1u << 5);
    /* Enable LP_TIMER + COEX clocks in MODEM_LPCON_CLK_CONF_REG (+0x18). */
    *(volatile uint32_t *)(uintptr_t)(MODEM_LPCON_BASE + 0x18u) |= (1u << 3) | (1u << 1);
}

static unsigned btclk_crit(void) {
    unsigned prev;
    __asm__ volatile ("csrrc %0, mstatus, %1" : "=r"(prev) : "r"(1u << 3));
    return prev;
}
static void btclk_uncrit(unsigned prev) {
    __asm__ volatile ("csrs mstatus, %0" :: "r"(prev & (1u << 3)));
}

void modem_clock_module_enable(shared_periph_module_t module) {
    extern int ets_printf(const char *, ...);
    unsigned btck = btclk_crit();
    { extern int ets_printf(const char *, ...); ets_printf("[LP] a\n"); }
    switch (module) {
    case PERIPH_BT_MODULE:
        /* BLE_CLOCK_DEPS: SOC_PLL_SOURCE_CG, COEXIST, ETM, BT_MAC,
         * BT_PERIPHERAL, BT_APB, BT_I154_COMMON_BB */
        if (!bt_clk_on) {
            int __DECLARE_RCC_ATOMIC_ENV = 0;
            hp_sys_clkrst_modem_on();
            modem_syscon_ll_set_bt_icg_bitmap(SYSCON, ICG_MAP_BT);
            modem_syscon_ll_set_modem_periph_icg_bitmap(SYSCON, ICG_MAP_STD);
            modem_syscon_ll_set_fe_icg_bitmap(SYSCON, ICG_MAP_FE);
            modem_syscon_ll_set_ieee802154_icg_bitmap(SYSCON, ICG_MAP_STD);
            modem_syscon_ll_set_wifi_icg_bitmap(SYSCON, ICG_MAP_STD);
            modem_syscon_ll_set_modem_apb_icg_bitmap(SYSCON, ICG_MAP_STD);
            modem_lpcon_ll_set_coex_icg_bitmap(LPCON, ICG_MAP_STD);
            modem_lpcon_ll_set_i2c_master_icg_bitmap(LPCON, ICG_MAP_STD);
            { extern int ets_printf(const char *, ...); ets_printf("[LP] b\n"); }
            /* SOC_PLL_SOURCE_CG: the PLL gate is the modem_conf.pll_clk_en
             * bit hp_sys_clkrst_modem_on() already set (the upstream
             * modem_clock_ll_enable_pll_clock_source does the same bit
             * through the HP_SYS_CLKRST struct instance this build does not
             * link). */
            modem_syscon_ll_enable_bt_mac_clock(SYSCON, true);
            modem_syscon_ll_enable_bt_bb_clock(SYSCON, true);
            modem_syscon_ll_enable_bt_apb_clock(SYSCON, true);
            modem_syscon_ll_enable_modem_sec_clock(SYSCON, true);
            modem_syscon_ll_enable_modem_sec_apb_clock(SYSCON, true);
            modem_syscon_ll_enable_ble_timer_clock(SYSCON, true);
            modem_syscon_ll_enable_etm_clock(SYSCON, true);
            modem_syscon_ll_enable_wifibb_80x1_clock(SYSCON, true);
            /* PHY_CALIBRATION_CLOCK_DEPS shape from the pinned
             * modem_clock_impl.c: the full esp_phy_enable acquires the
             * WIFI-BB clocks - reset pulse, main configure, 44M, APB -
             * before calibration, and the BT-only IDF boot still has them
             * on when bt_bb_v2_init_cmplx reads the wifi-AGC registers
             * (0x20107cd0 via bt_agc_gain_set). The reduced phy path here
             * skips that acquisition, so without it the WIFI-BB APB
             * endpoint stays clockless and the first blob access wedges
             * the whole HP bus. */
            modem_syscon_ll_reset_wifibb(SYSCON);
            modem_syscon_ll_clk_wifibb_configure(SYSCON, true);
            modem_syscon_ll_enable_wifibb_44m_clock(SYSCON, true);
            modem_syscon_ll_enable_wifi_apb_clock(SYSCON, true);
            modem_lpcon_ll_enable_coex_clock(LPCON, true);
            { extern int ets_printf(const char *, ...); ets_printf("[LP] c\n"); }
            bt_clk_on = true;
            {
                extern int ets_printf(const char *, ...);
                ets_printf("[P2L] c post bt_enable (no read)\n");
            }
        }
        break;
    case PERIPH_BT_APB_MODULE:
        /* BT_APB_CLOCK_DEPS: BT_APB, ETM, SOC_PLL_SOURCE_CG, BT_MAC */
        modem_syscon_ll_enable_bt_apb_clock(SYSCON, true);
        modem_syscon_ll_enable_modem_sec_apb_clock(SYSCON, true);
        break;
    case PERIPH_PHY_MODULE:
        /* PHY_CLOCK_DEPS minus what the wifi PHY path already brings: the
         * shared BB 80x1 clock. */
        modem_syscon_ll_set_wifi_icg_bitmap(SYSCON, ICG_MAP_STD);
        modem_syscon_ll_enable_wifibb_80x1_clock(SYSCON, true);
        break;
    case PERIPH_COEX_MODULE:
        modem_lpcon_ll_set_coex_icg_bitmap(LPCON, ICG_MAP_STD);
        modem_lpcon_ll_enable_coex_clock(LPCON, true);
        break;
    default:
        break;
    }
    btclk_uncrit(btck);
}

void modem_clock_module_disable(shared_periph_module_t module) {
    unsigned btck = btclk_crit();
    switch (module) {
    case PERIPH_BT_APB_MODULE:
        /* PERIPH_BT_MODULE holds a BLE_CLOCK_DEPS reference on BT_APB; do not
         * gate BT APB off while BT is active or reads to 0x2010b000 hang. */
        if (!bt_clk_on) {
            modem_syscon_ll_enable_bt_apb_clock(SYSCON, false);
            modem_syscon_ll_enable_modem_sec_apb_clock(SYSCON, false);
        }
        break;
    case PERIPH_BT_MODULE:
        /* symmetric disable; this build never reaches it (sleep_en = 0) */
        break;
    default:
        break;
    }
    btclk_uncrit(btck);
}

void modem_clock_module_mac_reset(shared_periph_module_t module) {
    if (module != PERIPH_BT_MODULE) {
        return;
    }
    unsigned btck = btclk_crit();
    modem_syscon_ll_reset_btmac(SYSCON);
    modem_syscon_ll_reset_btmac_apb(SYSCON);
    modem_syscon_ll_reset_ble_timer(SYSCON);
    modem_syscon_ll_reset_modem_sec(SYSCON);
    btclk_uncrit(btck);
}

void modem_clock_select_lp_clock_source(shared_periph_module_t module,
                                        modem_clock_lpclk_src_t src, uint32_t divider) {
    if (module != PERIPH_BT_MODULE) {
        return;
    }
    unsigned btck = btclk_crit();
    /* modem_clock_hal_select_ble_rtc_timer_lpclk_source shape: one source
     * enabled; this build's cfg selects main XTAL (btdm_lp default path). */
    modem_lpcon_ll_enable_ble_rtc_timer_slow_osc(LPCON, src == MODEM_CLOCK_LPCLK_SRC_RC_SLOW);
    modem_lpcon_ll_enable_ble_rtc_timer_fast_osc(LPCON, src == MODEM_CLOCK_LPCLK_SRC_RC_FAST);
    modem_lpcon_ll_enable_ble_rtc_timer_main_xtal(LPCON, src == MODEM_CLOCK_LPCLK_SRC_MAIN_XTAL);
    modem_lpcon_ll_enable_ble_rtc_timer_32k_xtal(LPCON, src == MODEM_CLOCK_LPCLK_SRC_XTAL32K);
    modem_lpcon_ll_set_ble_rtc_timer_divisor_value(LPCON, divider);
    btclk_uncrit(btck);
}

void modem_clock_deselect_lp_clock_source(shared_periph_module_t module) {
    (void)module; /* symmetric stub: this build never deselects */
}

/* ---- radio bring-up diagnosis: dump the modem clock windows ----
 * Compare against what hp_sys_clkrst_modem_on()/modem_clock_module_enable()
 * wrote; a bit that reads back clear is a write that never took effect. */
static int s_clkdump_n;
void llgo_bt_clock_dump(void)
{
    extern int printf(const char *, ...);
    volatile uint32_t *sys = (volatile uint32_t *)(uintptr_t)0x20109C00u;
    volatile uint32_t *lpc = (volatile uint32_t *)(uintptr_t)0x2010F000u;
    volatile uint32_t *hps = (volatile uint32_t *)(uintptr_t)0x20587000u;
    extern volatile uint32_t llgo_osal_trap_count;
    printf("[clkdump] seq=%d traps=%u\n", s_clkdump_n++, llgo_osal_trap_count);
    for (int w = 0; w < 16; w += 4) {
        printf("[clkdump] sys+%02x %08x %08x %08x %08x\n", w * 4,
               sys[w], sys[w+1], sys[w+2], sys[w+3]);
    }
    for (int w = 0; w < 16; w += 4) {
        printf("[clkdump] lpc+%02x %08x %08x %08x %08x\n", w * 4,
               lpc[w], lpc[w+1], lpc[w+2], lpc[w+3]);
    }
    for (int w = 0; w < 24; w += 4) {
        printf("[clkdump] hps+%02x %08x %08x %08x %08x\n", w * 4,
               hps[w], hps[w+1], hps[w+2], hps[w+3]);
    }
    printf("[clkdump] hps+40 %08x hps+180 %08x hps+1e0 %08x hps+68 %08x\n",
           hps[0x40/4], hps[0x180/4], hps[0x1e0/4], hps[0x68/4]);
}

/* ---- interrupt-path diagnosis for the silent radio ----
 * The BT radio lines (MAC src 124 -> CLIC line 3, BB src 133 -> line 4)
 * showed zero deliveries while the SPP server idled. Distinguish "the
 * hardware never asserts" from "the assert never reaches the CPU":
 * dump the interrupt-matrix map/level registers and the CLIC CSR state
 * (mtvt, mintie, mintip, mintstatus) as seen by the CPU. */
void llgo_bt_intr_diag(void)
{
    extern int printf(const char *, ...);
    volatile uint32_t *im = (volatile uint32_t *)(uintptr_t)0x20585000u; /* INTR0 */
    uint32_t mtvec, mtvt, mintstatus, mintthresh;
    __asm__ volatile("csrr %0, mtvec" : "=r"(mtvec));
    __asm__ volatile("csrr %0, 0x307" : "=r"(mtvt));
    __asm__ volatile("csrr %0, 0xfb1" : "=r"(mintstatus));
    __asm__ volatile("csrr %0, 0x347" : "=r"(mintthresh));
    /* matrix is indexed by source: src124 (BT MAC) at +124*4=0x1f0,
     * src133 (BT BB) at +133*4=0x214, src125 at +0x1f4 for contrast. */
    printf("[intrdiag] src124=%08x src125=%08x src133=%08x src134=%08x\n",
           im[124u], im[125u], im[133u], im[134u]);
    printf("[intrdiag] mtvec=%08x mtvt=%08x mintstatus=%08x mintthresh=%08x\n",
           mtvec, mtvt, mintstatus, mintthresh);
}

/* Dump the orca EMS/tlsf pool area near the assertion-time context pointer
 * (0x2f0669f4 landed in .bss): a null or all-zero pool head means the pool
 * was never created; garbage in the block chain means it was corrupted. */
void llgo_bt_ems_dump(void)
{
    extern int printf(const char *, ...);
    volatile uint32_t *base = (volatile uint32_t *)(uintptr_t)0x2f066900u;
    for (int w = 0; w < 0x140u; w += 4) {
        printf("[emsdump] %08x %08x %08x %08x\n",
               base[w], base[w+1], base[w+2], base[w+3]);
        base += 0; /* silence potential compiler reorder assumptions */
        base = (volatile uint32_t *)(uintptr_t)0x2f066900u;
        break; /* replaced below */
    }
    /* simple linear dump */
    for (uint32_t addr = 0x2f066600u; addr < 0x2f066a80u; addr += 16u) {
        volatile uint32_t *r = (volatile uint32_t *)(uintptr_t)addr;
        printf("[emsdump] %08x %08x %08x %08x %08x\n",
               addr, r[0], r[1], r[2], r[3]);
    }
}


/* ---- interrupt-delivery diagnosis for the BT lines ----
 * The total trap counter cannot tell "the peripheral never asserts" from
 * "the line fires but its handler is a no-op". This dumps the per-CPU-line
 * hit counts (indexed like llgo_osal_set_intr's num), each line's CLIC
 * control word (IE bit 8, IP bit 0, SHV bit 16), the interrupt-matrix
 * entries for the three sources the BT stack allocates (124 BT_MAC, 127
 * MODEM_LP_TIMER, 133 BT_MAC_INT1), and the MODEM_PWR register block
 * (0x2010d000) that the btdm LP-timer module drives. The LP timer line
 * being the driver of the OLC alarm (r_btdm_clkn_timer_isr ->
 * r_olc_event_set(10)), a zero hit count next to a pending alarm is the
 * "hardware never raises the interrupt" signature. */
void llgo_bt_intr_line_dump(void)
{
    extern int printf(const char *, ...);
    extern uint32_t llgo_osal_line_hits_get(uint32_t line);
    extern uint32_t llgo_osal_trap_count_get(void);
    volatile uint32_t *im = (volatile uint32_t *)(uintptr_t)0x20585000u;
    volatile uint32_t *clic = (volatile uint32_t *)(uintptr_t)0x10801000u;
    volatile uint32_t *mpwr = (volatile uint32_t *)(uintptr_t)0x2010d000u;
    printf("[linedump] traps=%u\n", llgo_osal_trap_count_get());
    for (uint32_t l = 0; l < 10; l++) {
        printf("[linedump] line %u hits=%u ctrl=%08x\n", l,
               llgo_osal_line_hits_get(l), clic[l + 16u]);
    }
    printf("[linedump] im[124]=%08x im[127]=%08x im[133]=%08x\n",
           im[124u], im[127u], im[133u]);
    for (int w = 0; w < 0x50 / 4; w += 4) {
        printf("[linedump] mpwr+%02x %08x %08x %08x %08x\n", w * 4,
               mpwr[w], mpwr[w + 1], mpwr[w + 2], mpwr[w + 3]);
    }
}

/* One-line LP timer state: the two BT interrupt line hit counts plus the
 * MODEM_PWR words the btdm LP-timer module reads/writes (0x10/0x14 enable,
 * 0x24 start/clear, 0x6c target, 0x38/0x58/0x44/0x48 status). Poll it while
 * an alarm is pending to see whether the timer is armed and whether the
 * MODEM_LP_TIMER interrupt (line 2) ever fires. */
void llgo_bt_lp_timer_state(void)
{
    extern int printf(const char *, ...);
    extern uint32_t llgo_osal_line_hits_get(uint32_t line);
    volatile uint32_t *p = (volatile uint32_t *)(uintptr_t)0x2010d000u;
    volatile uint32_t *lpc = (volatile uint32_t *)(uintptr_t)0x2010f000u;
    printf("[lpt] h2=%u h3=%u r10=%08x r14=%08x r24=%08x r2c=%08x r38=%08x "
           "r44=%08x r48=%08x r58=%08x r6c=%08x lpc04=%08x lpc08=%08x lpc0c=%08x lpc18=%08x lpc1c=%08x\n",
           llgo_osal_line_hits_get(2), llgo_osal_line_hits_get(3),
           p[0x10 / 4], p[0x14 / 4], p[0x24 / 4], p[0x2c / 4], p[0x38 / 4],
           p[0x44 / 4], p[0x48 / 4], p[0x58 / 4], p[0x6c / 4],
           lpc[1], lpc[2], lpc[3], lpc[6], lpc[7]);
}

/* Write/read-back probe for the MODEM_PWR register block: does a store at
 * 0x2010d000+0x58 stick, or does the block read as zero regardless? The
 * blob's LP-timer init ORs 0x11 into that word, so a dropped write means
 * the block is held in reset / unpowered on the baremetal bring-up. */
void llgo_bt_mpwr_probe(void)
{
    extern int printf(const char *, ...);
    volatile uint32_t *p = (volatile uint32_t *)(uintptr_t)0x2010d000u;
    uint32_t before = p[0x58 / 4];
    p[0x58 / 4] = before | 0x11u;
    uint32_t after = p[0x58 / 4];
    printf("[mpwr-probe] before=%08x after=%08x\n", before, after);
    p[0x58 / 4] = before;
    printf("[mpwr-probe] restored=%08x\n", p[0x58 / 4]);
}

/* PMU window dump (same dump points the IDF working-state diff used):
 * read-only probe of 0x20704000+0..0x40. */
void llgo_bt_pmu_dump(void)
{
    extern int printf(const char *, ...);
    volatile uint32_t *pmu = (volatile uint32_t *)(uintptr_t)0x20704000u;
    for (int w = 0; w < 0x120 / 4; w += 4) {
        printf("[pmu] +%02x %08x %08x %08x %08x\n", w * 4,
               pmu[w], pmu[w + 1], pmu[w + 2], pmu[w + 3]);
    }
    volatile uint32_t *sysc = (volatile uint32_t *)(uintptr_t)0x20109c00u;
    for (int w = 0; w < 0x100 / 4; w += 4) {
        printf("[sysc] +%02x %08x %08x %08x %08x\n", w * 4,
               sysc[w], sysc[w + 1], sysc[w + 2], sysc[w + 3]);
    }
}
