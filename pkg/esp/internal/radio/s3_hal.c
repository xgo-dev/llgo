//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

#include <stdint.h>
#include <stdbool.h>
#include <stddef.h>
#include <string.h>
#include "espradio.h"

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

/* ESP32-S3 RTC_CNTL / SYSCON / EFUSE registers (IDF v6.1.1 soc/esp32s3). */
#define S3_RTC_DIG_PWC_REG   0x60008090u
#define S3_RTC_DIG_ISO_REG   0x60008094u
#define S3_WIFI_CLK_EN_REG   0x60026014u
#define S3_WIFI_RST_EN_REG   0x60026018u
#define S3_EFUSE_MAC0_REG    0x60007044u
#define S3_EFUSE_MAC1_REG    0x60007048u

#define S3_DIG_PWC_WIFI_FORCE_PD  (1u << 17)
#define S3_DIG_PWC_BT_FORCE_PD    (1u << 11)
#define S3_DIG_ISO_WIFI_FORCE_ISO (1u << 28)
#define S3_DIG_ISO_BT_FORCE_ISO   (1u << 22)
#define S3_DIG_ISO_FORCE_OFF      (1u << 7)

#define S3_MODEM_RESET_FIELD_WHEN_PU \
    ((1u << 0) | (1u << 1) | (1u << 2) | (1u << 3) | (1u << 4) | (1u << 9) | (1u << 11) | (1u << 13))

#define S3_HAL_WIFI_CLK_EN   0x00FB9FCFu
#define S3_HAL_WIFI_RST_MASK ((1u << 0) | (1u << 1) | (1u << 2))
#define S3_HAL_WIFI_MAC_RST  (1u << 2)

extern void ets_delay_us(uint32_t us);

/* Interrupt masking on Xtensa: raise PS.INTLEVEL to 15 and return the old PS. */
uint32_t espradio_c3_int_disable(void) {
    uint32_t prev;
    __asm__ volatile("rsil %0, 15" : "=r"(prev));
    return prev;
}

void espradio_c3_int_restore(uint32_t prev) {
    __asm__ volatile("wsr.ps %0\n\trsync" :: "r"(prev) : "memory");
}

#define HAL_SCAN_ACTIVE_MAX_MS 300

static inline void hal_modem_power_on_hw(void) {
    REG32(S3_RTC_DIG_PWC_REG) &= ~(S3_DIG_PWC_WIFI_FORCE_PD | S3_DIG_PWC_BT_FORCE_PD);
    REG32(S3_WIFI_RST_EN_REG) |= S3_MODEM_RESET_FIELD_WHEN_PU;
    __asm__ volatile("memw" ::: "memory");
    REG32(S3_WIFI_RST_EN_REG) &= ~S3_MODEM_RESET_FIELD_WHEN_PU;
    __asm__ volatile("memw" ::: "memory");
    REG32(S3_RTC_DIG_ISO_REG) &= ~(S3_DIG_ISO_FORCE_OFF | S3_DIG_ISO_WIFI_FORCE_ISO | S3_DIG_ISO_BT_FORCE_ISO);
    __asm__ volatile("memw" ::: "memory");
}

static inline void hal_init_clocks_hw(void) {
    /* Match IDF esp_wifi_bt_power_domain_on(): the modem domain needs
     * settle time after power-down is released, and the full modem reset
     * field (WiFi BB/FE/MAC plus BT BB/MAC/LP) must be pulsed. Without
     * this the BT baseband never raises a radio event even though the
     * HCI command path succeeds. */
    REG32(S3_RTC_DIG_PWC_REG) &= ~S3_DIG_PWC_WIFI_FORCE_PD;
    ets_delay_us(10);
    REG32(S3_WIFI_CLK_EN_REG) |= 0x78078Fu; /* SYSTEM_WIFI_CLK_WIFI_BT_COMMON_M */
    REG32(S3_WIFI_RST_EN_REG) |= S3_MODEM_RESET_FIELD_WHEN_PU;
    __asm__ volatile("memw" ::: "memory");
    REG32(S3_WIFI_RST_EN_REG) &= ~S3_MODEM_RESET_FIELD_WHEN_PU;
    __asm__ volatile("memw" ::: "memory");
    REG32(S3_RTC_DIG_ISO_REG) &= ~S3_DIG_ISO_WIFI_FORCE_ISO;
    REG32(S3_WIFI_CLK_EN_REG) |= S3_HAL_WIFI_CLK_EN;
    __asm__ volatile("memw" ::: "memory");
}

static inline void hal_disable_clocks_hw(void) {
    REG32(S3_WIFI_CLK_EN_REG) &= ~S3_HAL_WIFI_CLK_EN;
    REG32(S3_RTC_DIG_PWC_REG) |= S3_DIG_PWC_WIFI_FORCE_PD;
    REG32(S3_RTC_DIG_ISO_REG) |= S3_DIG_ISO_WIFI_FORCE_ISO;
}

static inline void hal_wifi_rtc_enable_iso_hw(void) {
    REG32(S3_RTC_DIG_ISO_REG) |= S3_DIG_ISO_WIFI_FORCE_ISO;
}

static inline void hal_wifi_rtc_disable_iso_hw(void) {
    REG32(S3_RTC_DIG_ISO_REG) &= ~S3_DIG_ISO_WIFI_FORCE_ISO;
}

static inline void hal_reset_wifi_mac_hw(void) {
    REG32(S3_WIFI_RST_EN_REG) |= S3_HAL_WIFI_MAC_RST;
    REG32(S3_WIFI_RST_EN_REG) &= ~S3_HAL_WIFI_MAC_RST;
}

static inline void hal_read_mac_hw(uint32_t *w0, uint32_t *w1) {
    *w0 = REG32(S3_EFUSE_MAC0_REG);
    *w1 = REG32(S3_EFUSE_MAC1_REG);
}

static inline void hal_wifi_stop_hook(void) {}

#include "hal_common.h"

/* Keep the radio package linkable on S3 BLE-only images, where the
 * Bluedroid compat shim that normally provides this weak hook is absent. */
__attribute__((weak)) void llgo_gc_set_alloc_hooks(void *m, void *c, void *r, void *f) {
    (void)m;
    (void)c;
    (void)r;
    (void)f;
}

/* ESP-IDF v6.1.1 FTM PHY calibration constants for ESP32-S3 (from ftm_calibration_data.h). */
uint32_t est_PHY_INIT_FTM_COMP_20_20U_MHZ     = 453;
uint32_t est_PHY_INIT_FTM_COMP_20_20U_MHZ_DIS = 453;
uint32_t est_PHY_INIT_FTM_COMP_20_20D_MHZ     = 453;
uint32_t est_PHY_INIT_FTM_COMP_20_20D_MHZ_DIS = 454;
uint32_t est_PHY_RESP_FTM_COMP_20_20U_MHZ     = 444;
uint32_t est_PHY_RESP_FTM_COMP_20_20U_MHZ_DIS = 444;
uint32_t est_PHY_RESP_FTM_COMP_20_20D_MHZ     = 440;
uint32_t est_PHY_RESP_FTM_COMP_20_20D_MHZ_DIS = 440;
uint32_t est_PHY_INIT_FTM_COMP_20_40U_MHZ     = 271;
uint32_t est_PHY_INIT_FTM_COMP_20_40U_MHZ_DIS = 269;
uint32_t est_PHY_INIT_FTM_COMP_20_40D_MHZ     = 270;
uint32_t est_PHY_INIT_FTM_COMP_20_40D_MHZ_DIS = 270;
uint32_t est_PHY_RESP_FTM_COMP_20_40U_MHZ     = 262;
uint32_t est_PHY_RESP_FTM_COMP_20_40U_MHZ_DIS = 262;
uint32_t est_PHY_RESP_FTM_COMP_20_40D_MHZ     = 261;
uint32_t est_PHY_RESP_FTM_COMP_20_40D_MHZ_DIS = 258;
uint32_t est_PHY_INIT_FTM_COMP_40_40U_MHZ     = 443;
uint32_t est_PHY_INIT_FTM_COMP_40_40U_MHZ_DIS = 442;
uint32_t est_PHY_INIT_FTM_COMP_40_40D_MHZ     = 443;
uint32_t est_PHY_INIT_FTM_COMP_40_40D_MHZ_DIS = 445;
uint32_t est_PHY_RESP_FTM_COMP_40_40U_MHZ     = 88;
uint32_t est_PHY_RESP_FTM_COMP_40_40U_MHZ_DIS = 89;
uint32_t est_PHY_RESP_FTM_COMP_40_40D_MHZ     = 84;
uint32_t est_PHY_RESP_FTM_COMP_40_40D_MHZ_DIS = 82;

#endif /* __XTENSA__ */
