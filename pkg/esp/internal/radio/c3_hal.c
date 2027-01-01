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

static uint32_t s_modem_power_domain_ref;

/* Shared WiFi/BT modem power-domain bring-up. The modem reset pulse must run
 * only when the domain transitions from off to on: doing it again when the
 * second radio initializes resets the first radio's baseband/MAC (for
 * example, WiFi Setup after BLE Init leaves WiFi scan unable to receive
 * beacons and causes association reason 201 / NO_AP_FOUND). */
void espradio_modem_power_domain_on(void) {
    uint32_t s = espradio_c3_int_disable();
    if (s_modem_power_domain_ref++ == 0u) {
        REG32(C3_RTC_DIG_PWC_REG) &= ~(C3_DIG_PWC_WIFI_FORCE_PD | C3_DIG_PWC_BT_FORCE_PD);
        REG32(C3_WIFI_RST_EN_REG) |= C3_MODEM_RESET_FIELD_WHEN_PU;
        REG32(C3_WIFI_RST_EN_REG) &= ~C3_MODEM_RESET_FIELD_WHEN_PU;
        REG32(C3_RTC_DIG_ISO_REG) &= ~(C3_DIG_ISO_FORCE_OFF | C3_DIG_ISO_WIFI_FORCE_ISO | C3_DIG_ISO_BT_FORCE_ISO);
        __asm__ volatile("fence iorw, iorw" ::: "memory");
    }
    espradio_c3_int_restore(s);
}

void espradio_modem_power_domain_off(void) {
    uint32_t s = espradio_c3_int_disable();
    if (s_modem_power_domain_ref > 0u) {
        s_modem_power_domain_ref--;
    }
    espradio_c3_int_restore(s);
}

/* Match espradio/radio_esp32c3.go initHardware(). */
void espradio_c3_init_hardware(void) {
    /* Clear stale g_osi_funcs_p left across soft resets so wifi_osi_funcs_register runs full init. */
    extern wifi_osi_funcs_t *g_osi_funcs_p;
    g_osi_funcs_p = NULL;
    espradio_modem_power_domain_on();
}

/* Match espradio/esp32c3/esp32c3.go HAL callbacks. */
static uint32_t s_hal_wifi_clock_refcnt;

void espradio_hal_init_clocks_go(void) {
    uint32_t s = espradio_c3_int_disable();
    uint32_t next = ++s_hal_wifi_clock_refcnt;
    if (next == 1u) {
        REG32(C3_RTC_DIG_PWC_REG) &= ~C3_DIG_PWC_WIFI_FORCE_PD;
        REG32(C3_WIFI_RST_EN_REG) |= C3_HAL_WIFI_RST_MASK;
        REG32(C3_WIFI_RST_EN_REG) &= ~C3_HAL_WIFI_RST_MASK;
        REG32(C3_RTC_DIG_ISO_REG) &= ~C3_DIG_ISO_WIFI_FORCE_ISO;
        REG32(C3_WIFI_CLK_EN_REG) |= C3_HAL_WIFI_CLK_EN;
        __asm__ volatile("fence iorw, iorw" ::: "memory");
    }
    espradio_c3_int_restore(s);
}

void espradio_hal_disable_clocks_go(void) {
    uint32_t s = espradio_c3_int_disable();
    if (s_hal_wifi_clock_refcnt > 0u) {
        s_hal_wifi_clock_refcnt--;
        if (s_hal_wifi_clock_refcnt == 0u) {
            REG32(C3_WIFI_CLK_EN_REG) &= ~C3_HAL_WIFI_CLK_EN;
            REG32(C3_RTC_DIG_PWC_REG) |= C3_DIG_PWC_WIFI_FORCE_PD;
            REG32(C3_RTC_DIG_ISO_REG) |= C3_DIG_ISO_WIFI_FORCE_ISO;
        }
    }
    espradio_c3_int_restore(s);
}

void espradio_hal_wifi_rtc_enable_iso_go(void) {
    REG32(C3_RTC_DIG_ISO_REG) |= C3_DIG_ISO_WIFI_FORCE_ISO;
}

void espradio_hal_wifi_rtc_disable_iso_go(void) {
    REG32(C3_RTC_DIG_ISO_REG) &= ~C3_DIG_ISO_WIFI_FORCE_ISO;
}

void espradio_hal_reset_wifi_mac_go(void) {
    REG32(C3_WIFI_RST_EN_REG) |= C3_HAL_WIFI_MAC_RST;
    REG32(C3_WIFI_RST_EN_REG) &= ~C3_HAL_WIFI_MAC_RST;
}

int espradio_hal_read_mac_go(unsigned char *mac, unsigned int iftype) {
    if (!mac) return -1;
    uint32_t w0 = REG32(C3_EFUSE_MAC0_REG);
    uint32_t w1 = REG32(C3_EFUSE_MAC1_REG) & 0xFFFFu;
    mac[0] = (uint8_t)((w1 >> 8) & 0xFFu);
    mac[1] = (uint8_t)(w1 & 0xFFu);
    mac[2] = (uint8_t)((w0 >> 24) & 0xFFu);
    mac[3] = (uint8_t)((w0 >> 16) & 0xFFu);
    mac[4] = (uint8_t)((w0 >> 8) & 0xFFu);
    mac[5] = (uint8_t)(w0 & 0xFFu);
    if (iftype != 0u) {
        mac[0] |= 0x02u;
        mac[5] = (uint8_t)(mac[5] + (uint8_t)iftype);
    }
    return 0;
}

/* WiFi-only build: BLE scheduler tick is a no-op. */
void espradio_bt_sched_tick(void) {}

/* Thin C wrappers around esp_wifi_* APIs with Go-friendly flat signatures. */
int espradio_c3_wifi_set_mode(int mode) {
    return (int)esp_wifi_set_mode((wifi_mode_t)mode);
}

int espradio_c3_wifi_start_sta_mode(void) {
    wifi_mode_t mode = WIFI_MODE_NULL;
    esp_err_t rc = esp_wifi_get_mode(&mode);
    if (rc != ESP_OK) return (int)rc;
    if (mode != WIFI_MODE_STA) {
        rc = esp_wifi_set_mode(WIFI_MODE_STA);
        if (rc != ESP_OK) return (int)rc;
    }
    return 0;
}

int espradio_c3_wifi_set_ps_none(void) {
    return (int)esp_wifi_set_ps(WIFI_PS_NONE);
}

int espradio_c3_wifi_set_ps(int32_t ps) {
    return (int)esp_wifi_set_ps((wifi_ps_type_t)ps);
}

int espradio_c3_wifi_get_ps(int32_t *out) {
    wifi_ps_type_t t = WIFI_PS_NONE;
    if (out == 0) return ESP_ERR_INVALID_ARG;
    int rc = (int)esp_wifi_get_ps(&t);
    *out = (int32_t)t;
    return rc;
}

int espradio_c3_wifi_set_max_tx_power(int qdbm) {
    return (int)esp_wifi_set_max_tx_power((int8_t)qdbm);
}

int espradio_c3_wifi_stop(void) {
    int rc = (int)esp_wifi_stop();
    extern void espradio_entropy_rf_disable(void);
    espradio_entropy_rf_disable();
    return rc;
}

int espradio_c3_wifi_disconnect(void) {
    extern esp_err_t esp_wifi_disconnect_internal(void);
    return (int)esp_wifi_disconnect_internal();
}

int espradio_c3_wifi_connect_internal(void) {
    extern esp_err_t esp_wifi_connect_internal(void);
    return (int)esp_wifi_connect_internal();
}

int espradio_c3_wifi_get_rssi(int *out_rssi) {
    return (int)esp_wifi_sta_get_rssi(out_rssi);
}

void espradio_c3_flush_stdout(void) {
    /* Bare-metal stdout writes directly via _write(1, ...); avoid touching
     * uninitialized newlib FILE* stdio state. */
}

/* Compact scan record returned to Go without C struct layout fragility. */
typedef struct {
    uint8_t ssid[33];
    uint8_t bssid[6];
    uint8_t channel;
    int8_t  rssi;
    uint8_t authmode;
} espradio_ap_summary_t;

int espradio_c3_scan_start(int blocking) {
    wifi_scan_config_t cfg;
    memset(&cfg, 0, sizeof(cfg));
    cfg.scan_type = WIFI_SCAN_TYPE_ACTIVE;
    cfg.scan_time.active.min = 0;
    /* Keep the per-channel dwell short enough for C3 software coexistence:
     * with BLE advertising active the scan shares the radio and a 300 ms
     * dwell pushes a full 13-channel scan past the 5 s wait used by callers. */
    cfg.scan_time.active.max = 100;
    cfg.scan_time.passive = 500;
    return (int)esp_wifi_scan_start(&cfg, blocking != 0);
}

int espradio_c3_scan_stop(void) {
    return (int)esp_wifi_scan_stop();
}

int espradio_c3_scan_fetch(espradio_ap_summary_t *out, int max_out, int *out_count) {
    uint16_t num = 0;
    esp_err_t rc = esp_wifi_scan_get_ap_num(&num);
    if (rc != ESP_OK) return (int)rc;
    if (num == 0) {
        if (out_count) *out_count = 0;
        return 0;
    }
    if (max_out > 0 && (int)num > max_out) num = (uint16_t)max_out;
    wifi_ap_record_t *recs = (wifi_ap_record_t *)espradio_malloc(sizeof(wifi_ap_record_t) * num);
    if (!recs) return ESP_ERR_NO_MEM;
    rc = esp_wifi_scan_get_ap_records(&num, recs);
    if (rc == ESP_OK && out) {
        for (uint16_t i = 0; i < num; i++) {
            memset(&out[i], 0, sizeof(out[i]));
            memcpy(out[i].ssid, recs[i].ssid, 32);
            out[i].ssid[32] = 0;
            memcpy(out[i].bssid, recs[i].bssid, 6);
            out[i].channel = recs[i].primary;
            out[i].rssi = recs[i].rssi;
            out[i].authmode = (uint8_t)recs[i].authmode;
        }
    }
    espradio_free(recs);
    if (out_count) *out_count = (int)num;
    return (int)rc;
}

int espradio_c3_scan_blocking(espradio_ap_summary_t *out, int max_out, int *out_count) {
    int rc = espradio_c3_scan_start(1);
    if (rc != 0) return rc;
    return espradio_c3_scan_fetch(out, max_out, out_count);
}

/* Extract fields from wifi_event_sta_connected_t / disconnected_t safely in C. */
void espradio_c3_parse_connected_evt(void *data, uint8_t ssid_out[33], uint8_t *ch_out) {
    wifi_event_sta_connected_t *ev = (wifi_event_sta_connected_t *)data;
    if (!ev) return;
    uint8_t len = ev->ssid_len;
    if (len > 32) len = 32;
    if (ssid_out) {
        memset(ssid_out, 0, 33);
        memcpy(ssid_out, ev->ssid, len);
    }
    if (ch_out) *ch_out = ev->channel;
}

uint8_t espradio_c3_parse_disconnected_reason(void *data) {
    wifi_event_sta_disconnected_t *ev = (wifi_event_sta_disconnected_t *)data;
    return ev ? ev->reason : 0;
}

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

#endif

#if defined(__riscv)
/* The vendor supplicant allocates through newlib malloc; route it to the
 * WiFi arena instead of the tiny newlib sbrk pool. */
extern void *espradio_arena_alloc(size_t size);
extern void *espradio_arena_calloc(size_t n, size_t size);
extern void *espradio_arena_realloc(void *ptr, size_t new_size);
extern void espradio_arena_free(void *ptr);

void *__wrap_malloc(size_t size) { return espradio_arena_alloc(size); }
void *__wrap_calloc(size_t n, size_t size) { return espradio_arena_calloc(n, size); }
void *__wrap_realloc(void *ptr, size_t size) { return espradio_arena_realloc(ptr, size); }
void __wrap_free(void *ptr) { espradio_arena_free(ptr); }

#endif /* __riscv */
#endif
