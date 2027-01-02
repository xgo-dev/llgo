//go:build llgo && baremetal && esp32c3flash
#if !defined(ESPRADIO_S31)
#include <stddef.h>

#if defined(__riscv)
#include <stdint.h>
#include <stdbool.h>
#include <stddef.h>
#include <string.h>
#include "espradio.h"

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

/* ESP32-C3 interrupt controller threshold register (RV32IMC without mintthresh CSR). */
#define C3_INTC_THRESH_REG   0x600C2194u

/* ESP32-C3 RTC_CNTL / SYSCON / EFUSE registers. */
#define C3_RTC_DIG_PWC_REG   0x60008088u
#define C3_RTC_DIG_ISO_REG   0x6000808Cu
#define C3_WIFI_CLK_EN_REG   0x60026014u
#define C3_WIFI_RST_EN_REG   0x60026018u
#define C3_EFUSE_MAC0_REG    0x60008844u
#define C3_EFUSE_MAC1_REG    0x60008848u

#define C3_DIG_PWC_WIFI_FORCE_PD  (1u << 17)
#define C3_DIG_PWC_BT_FORCE_PD    (1u << 11)
#define C3_DIG_ISO_WIFI_FORCE_ISO (1u << 28)
#define C3_DIG_ISO_BT_FORCE_ISO   (1u << 22)
#define C3_DIG_ISO_FORCE_OFF      (1u << 7)

#define C3_MODEM_RESET_FIELD_WHEN_PU \
    ((1u << 0) | (1u << 1) | (1u << 2) | (1u << 3) | (1u << 4) | (1u << 9) | (1u << 11) | (1u << 13))

#define C3_HAL_WIFI_CLK_EN   0x00FB9FCFu
#define C3_HAL_WIFI_RST_MASK ((1u << 0) | (1u << 1) | (1u << 2))
#define C3_HAL_WIFI_MAC_RST  (1u << 2)

/* Interrupt masking via INTC threshold: safe on C3 rev3 (which traps on mstatus writes). */
uint32_t espradio_c3_int_disable(void) {
    uint32_t prev = REG32(C3_INTC_THRESH_REG) & 0xFu;
    REG32(C3_INTC_THRESH_REG) = 15u;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    return prev;
}

void espradio_c3_int_restore(uint32_t prev) {
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    REG32(C3_INTC_THRESH_REG) = prev & 0xFu;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}

/* Atomic builtins (__atomic_*_4) are provided by llgo's runtime. */

#define HAL_SCAN_ACTIVE_MAX_MS 100

static inline void hal_modem_power_on_hw(void) {
    REG32(C3_RTC_DIG_PWC_REG) &= ~(C3_DIG_PWC_WIFI_FORCE_PD | C3_DIG_PWC_BT_FORCE_PD);
    REG32(C3_WIFI_RST_EN_REG) |= C3_MODEM_RESET_FIELD_WHEN_PU;
    REG32(C3_WIFI_RST_EN_REG) &= ~C3_MODEM_RESET_FIELD_WHEN_PU;
    REG32(C3_RTC_DIG_ISO_REG) &= ~(C3_DIG_ISO_FORCE_OFF | C3_DIG_ISO_WIFI_FORCE_ISO | C3_DIG_ISO_BT_FORCE_ISO);
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}

static inline void hal_init_clocks_hw(void) {
    REG32(C3_RTC_DIG_PWC_REG) &= ~C3_DIG_PWC_WIFI_FORCE_PD;
    REG32(C3_WIFI_RST_EN_REG) |= C3_HAL_WIFI_RST_MASK;
    REG32(C3_WIFI_RST_EN_REG) &= ~C3_HAL_WIFI_RST_MASK;
    REG32(C3_RTC_DIG_ISO_REG) &= ~C3_DIG_ISO_WIFI_FORCE_ISO;
    REG32(C3_WIFI_CLK_EN_REG) |= C3_HAL_WIFI_CLK_EN;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}

static inline void hal_disable_clocks_hw(void) {
    REG32(C3_WIFI_CLK_EN_REG) &= ~C3_HAL_WIFI_CLK_EN;
    REG32(C3_RTC_DIG_PWC_REG) |= C3_DIG_PWC_WIFI_FORCE_PD;
    REG32(C3_RTC_DIG_ISO_REG) |= C3_DIG_ISO_WIFI_FORCE_ISO;
}

static inline void hal_wifi_rtc_enable_iso_hw(void) {
    REG32(C3_RTC_DIG_ISO_REG) |= C3_DIG_ISO_WIFI_FORCE_ISO;
}

static inline void hal_wifi_rtc_disable_iso_hw(void) {
    REG32(C3_RTC_DIG_ISO_REG) &= ~C3_DIG_ISO_WIFI_FORCE_ISO;
}

static inline void hal_reset_wifi_mac_hw(void) {
    REG32(C3_WIFI_RST_EN_REG) |= C3_HAL_WIFI_MAC_RST;
    REG32(C3_WIFI_RST_EN_REG) &= ~C3_HAL_WIFI_MAC_RST;
}

static inline void hal_read_mac_hw(uint32_t *w0, uint32_t *w1) {
    *w0 = REG32(C3_EFUSE_MAC0_REG);
    *w1 = REG32(C3_EFUSE_MAC1_REG);
}

static inline void hal_wifi_stop_hook(void) {
    extern void espradio_entropy_rf_disable(void);
    espradio_entropy_rf_disable();
}

#include "hal_common.h"

/* ESP-IDF v6.1.1 FTM PHY calibration constants for ESP32-C3 (from ftm_calibration_data.h). */
uint32_t est_PHY_INIT_FTM_COMP_20_20U_MHZ     = 449;
uint32_t est_PHY_INIT_FTM_COMP_20_20U_MHZ_DIS = 448;
uint32_t est_PHY_INIT_FTM_COMP_20_20D_MHZ     = 450;
uint32_t est_PHY_INIT_FTM_COMP_20_20D_MHZ_DIS = 452;
uint32_t est_PHY_RESP_FTM_COMP_20_20U_MHZ     = 441;
uint32_t est_PHY_RESP_FTM_COMP_20_20U_MHZ_DIS = 441;
uint32_t est_PHY_RESP_FTM_COMP_20_20D_MHZ     = 433;
uint32_t est_PHY_RESP_FTM_COMP_20_20D_MHZ_DIS = 433;
uint32_t est_PHY_INIT_FTM_COMP_20_40U_MHZ     = 267;
uint32_t est_PHY_INIT_FTM_COMP_20_40U_MHZ_DIS = 267;
uint32_t est_PHY_INIT_FTM_COMP_20_40D_MHZ     = 270;
uint32_t est_PHY_INIT_FTM_COMP_20_40D_MHZ_DIS = 270;
uint32_t est_PHY_RESP_FTM_COMP_20_40U_MHZ     = 260;
uint32_t est_PHY_RESP_FTM_COMP_20_40U_MHZ_DIS = 260;
uint32_t est_PHY_RESP_FTM_COMP_20_40D_MHZ     = 255;
uint32_t est_PHY_RESP_FTM_COMP_20_40D_MHZ_DIS = 253;
uint32_t est_PHY_INIT_FTM_COMP_40_40U_MHZ     = 437;
uint32_t est_PHY_INIT_FTM_COMP_40_40U_MHZ_DIS = 437;
uint32_t est_PHY_INIT_FTM_COMP_40_40D_MHZ     = 438;
uint32_t est_PHY_INIT_FTM_COMP_40_40D_MHZ_DIS = 438;
uint32_t est_PHY_RESP_FTM_COMP_40_40U_MHZ     = 86;
uint32_t est_PHY_RESP_FTM_COMP_40_40U_MHZ_DIS = 86;
uint32_t est_PHY_RESP_FTM_COMP_40_40D_MHZ     = 83;
uint32_t est_PHY_RESP_FTM_COMP_40_40D_MHZ_DIS = 83;

/* Compatibility shims for prebuilt libwpa_supplicant.a linked against IDF v6.1.1 net80211. */
bool esp_wifi_skip_supp_pmkcaching(void) { return false; }
uint8_t *esp_wifi_sta_get_rsnxe(uint8_t *bssid) { (void)bssid; return NULL; }

#endif /* __riscv */
#endif
