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

static modem_syscon_dev_t *const SYSCON = (modem_syscon_dev_t *)(uintptr_t)MODEM_SYSCON_BASE;
static modem_lpcon_dev_t *const LPCON = (modem_lpcon_dev_t *)(uintptr_t)MODEM_LPCON_BASE;

/* ICG bitmap code: clock ungated in the HP_ACTIVE and HP_MODEM modulator
 * modes (PMU_HP_ICG_MODEM_CODE_ACTIVE=2, _MODEM=1; the wifi bring-up saw
 * 0x6 per IDF domain field). */
#define ICG_ACTIVE_MODEM ((1u << 2) | (1u << 1))

static bool bt_clk_on;

/* HP_SYS_CLKRST.modem_conf (offset 0x1e0): the modem PLL/XTAL gating and
 * source select - the same two-pass write the WiFi OSAL proved. */
static void hp_sys_clkrst_modem_on(void) {
    volatile uint32_t *modem_ctrl0 = (volatile uint32_t *)(uintptr_t)(HP_SYS_CLKRST_BASE + 0x040);
    volatile uint32_t *modem_conf = (volatile uint32_t *)(uintptr_t)(HP_SYS_CLKRST_BASE + 0x1e0);
    *modem_ctrl0 |= 1u;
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
    /* Keep modem/bt/fe clocks forced on (same idle mask verified in IDF) */
    *(volatile uint32_t *)(uintptr_t)(MODEM_SYSCON_BASE + 0x0cu) |= 0x64646400u;
    *(volatile uint32_t *)(uintptr_t)(MODEM_SYSCON_BASE + 0x14u) |= 0x0038e7ffu;
}

void modem_clock_module_enable(shared_periph_module_t module) {
    llgo_osal_crit_enter();
    switch (module) {
    case PERIPH_BT_MODULE:
        /* BLE_CLOCK_DEPS: SOC_PLL_SOURCE_CG, COEXIST, ETM, BT_MAC,
         * BT_PERIPHERAL, BT_APB, BT_I154_COMMON_BB */
        if (!bt_clk_on) {
            int __DECLARE_RCC_ATOMIC_ENV = 0;
            hp_sys_clkrst_modem_on();
            modem_syscon_ll_set_bt_icg_bitmap(SYSCON, ICG_ACTIVE_MODEM);
            modem_syscon_ll_set_modem_periph_icg_bitmap(SYSCON, ICG_ACTIVE_MODEM);
            modem_syscon_ll_set_fe_icg_bitmap(SYSCON, ICG_ACTIVE_MODEM);
            modem_syscon_ll_set_ieee802154_icg_bitmap(SYSCON, ICG_ACTIVE_MODEM);
            modem_syscon_ll_set_wifi_icg_bitmap(SYSCON, ICG_ACTIVE_MODEM);
            modem_syscon_ll_set_modem_apb_icg_bitmap(SYSCON, ICG_ACTIVE_MODEM);
            modem_lpcon_ll_set_coex_icg_bitmap(LPCON, ICG_ACTIVE_MODEM);
            modem_lpcon_ll_set_i2c_master_icg_bitmap(LPCON, ICG_ACTIVE_MODEM);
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
            modem_lpcon_ll_enable_coex_clock(LPCON, true);
            bt_clk_on = true;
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
        modem_syscon_ll_set_wifi_icg_bitmap(SYSCON, ICG_ACTIVE_MODEM);
        modem_syscon_ll_enable_wifibb_80x1_clock(SYSCON, true);
        break;
    case PERIPH_COEX_MODULE:
        modem_lpcon_ll_set_coex_icg_bitmap(LPCON, ICG_ACTIVE_MODEM);
        modem_lpcon_ll_enable_coex_clock(LPCON, true);
        break;
    default:
        break;
    }
    llgo_osal_crit_exit();
}

void modem_clock_module_disable(shared_periph_module_t module) {
    llgo_osal_crit_enter();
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
    llgo_osal_crit_exit();
}

void modem_clock_module_mac_reset(shared_periph_module_t module) {
    if (module != PERIPH_BT_MODULE) {
        return;
    }
    llgo_osal_crit_enter();
    modem_syscon_ll_reset_btmac(SYSCON);
    modem_syscon_ll_reset_btmac_apb(SYSCON);
    modem_syscon_ll_reset_ble_timer(SYSCON);
    modem_syscon_ll_reset_modem_sec(SYSCON);
    llgo_osal_crit_exit();
}

void modem_clock_select_lp_clock_source(shared_periph_module_t module,
                                        modem_clock_lpclk_src_t src, uint32_t divider) {
    if (module != PERIPH_BT_MODULE) {
        return;
    }
    llgo_osal_crit_enter();
    /* modem_clock_hal_select_ble_rtc_timer_lpclk_source shape: one source
     * enabled; this build's cfg selects main XTAL (btdm_lp default path). */
    modem_lpcon_ll_enable_ble_rtc_timer_slow_osc(LPCON, src == MODEM_CLOCK_LPCLK_SRC_RC_SLOW);
    modem_lpcon_ll_enable_ble_rtc_timer_fast_osc(LPCON, src == MODEM_CLOCK_LPCLK_SRC_RC_FAST);
    modem_lpcon_ll_enable_ble_rtc_timer_main_xtal(LPCON, src == MODEM_CLOCK_LPCLK_SRC_MAIN_XTAL);
    modem_lpcon_ll_enable_ble_rtc_timer_32k_xtal(LPCON, src == MODEM_CLOCK_LPCLK_SRC_XTAL32K);
    modem_lpcon_ll_set_ble_rtc_timer_divisor_value(LPCON, divider);
    llgo_osal_crit_exit();
}

void modem_clock_deselect_lp_clock_source(shared_periph_module_t module) {
    (void)module; /* symmetric stub: this build never deselects */
}
