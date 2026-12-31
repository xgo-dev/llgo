/* Pure-C slices of s31_wifi.c that run on the host.
 *
 * The AP config/sta-list conversions, the event parsers and esp_fill_random
 * only touch the blob-facing esp_wifi_* entry points, which the host
 * coverage harness stubs. s31_wifi.c includes this file in place of those
 * sections so the target build compiles the same translation unit, while
 * the host coverage harness compiles this file directly.
 */
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

extern esp_err_t esp_wifi_set_config(wifi_interface_t ifx, wifi_config_t *conf);
extern esp_err_t esp_wifi_get_config(wifi_interface_t ifx, wifi_config_t *conf);
extern esp_err_t esp_wifi_ap_get_sta_list(wifi_sta_list_t *sta);
extern esp_err_t esp_wifi_ap_get_sta_aid(const uint8_t mac[6], uint16_t *aid);
extern esp_err_t esp_wifi_deauth_sta(uint16_t aid);

static int bss_addr_ok(uint32_t a) {
    return (a >= 0x2f000000u && a < 0x2f800000u) ||
           (a >= 0x50000000u && a < 0x60000000u);
}

uint8_t espradio_c3_parse_disconnected_reason(const void *data) {
    if (!data) return 0;
    const wifi_event_sta_disconnected_t *ev = (const wifi_event_sta_disconnected_t *)data;
    return ev->reason;
}

int32_t espradio_ap_set_config_ext(const uint8_t *ssid, int32_t ssid_len,
                                   const uint8_t *pwd, int32_t pwd_len,
                                   int32_t channel, int32_t hidden,
                                   int32_t max_sta, int32_t auth_mode) {
    wifi_config_t cfg;
    memset(&cfg, 0, sizeof(cfg));
    if (ssid && ssid_len > 0) {
        if (ssid_len > 32) ssid_len = 32;
        memcpy(cfg.ap.ssid, ssid, (size_t)ssid_len);
        cfg.ap.ssid_len = (uint8_t)ssid_len;
    }
    if (pwd && pwd_len > 0) {
        if (pwd_len > 63) pwd_len = 63;
        memcpy(cfg.ap.password, pwd, (size_t)pwd_len);
    }
    cfg.ap.channel = (uint8_t)(channel > 0 ? channel : 1);
    cfg.ap.ssid_hidden = (uint8_t)(hidden ? 1 : 0);
    cfg.ap.max_connection = (uint8_t)(max_sta > 0 ? max_sta : 4);
    cfg.ap.authmode = (wifi_auth_mode_t)auth_mode;
    return (int32_t)esp_wifi_set_config(WIFI_IF_AP, &cfg);
}

int32_t espradio_ap_get_config(uint8_t *ssid, int32_t ssid_max, int32_t *ssid_len,
                               int32_t *channel, int32_t *hidden,
                               int32_t *max_sta, int32_t *auth_mode) {
    wifi_config_t cfg;
    memset(&cfg, 0, sizeof(cfg));
    esp_err_t rc = esp_wifi_get_config(WIFI_IF_AP, &cfg);
    if (rc != ESP_OK) return (int32_t)rc;
    int32_t n = (int32_t)cfg.ap.ssid_len;
    if (n == 0) n = (int32_t)strnlen((const char *)cfg.ap.ssid, 32);
    if (ssid && ssid_max > 0) {
        int32_t cp = n < ssid_max ? n : ssid_max;
        memcpy(ssid, cfg.ap.ssid, (size_t)cp);
    }
    if (ssid_len) *ssid_len = n;
    if (channel) *channel = cfg.ap.channel;
    if (hidden) *hidden = cfg.ap.ssid_hidden;
    if (max_sta) *max_sta = cfg.ap.max_connection;
    if (auth_mode) *auth_mode = (int32_t)cfg.ap.authmode;
    return 0;
}

typedef struct {
    uint8_t mac[6];
    int8_t  rssi;
    uint8_t pad;
} s31_ap_sta_item_t;

int32_t espradio_ap_get_sta_list(void *out, int32_t max, int32_t *out_count) {
    if (out_count) *out_count = 0;
    wifi_sta_list_t list;
    memset(&list, 0, sizeof(list));
    esp_err_t rc = esp_wifi_ap_get_sta_list(&list);
    if (rc != ESP_OK) return (int32_t)rc;
    int32_t n = list.num;
    if (n > max) n = max;
    if (out && n > 0) {
        s31_ap_sta_item_t *dst = (s31_ap_sta_item_t *)out;
        for (int32_t i = 0; i < n; i++) {
            memcpy(dst[i].mac, list.sta[i].mac, 6);
            dst[i].rssi = list.sta[i].rssi;
            dst[i].pad = 0;
        }
    }
    if (out_count) *out_count = n;
    return 0;
}

int32_t espradio_ap_deauth_sta(const uint8_t *mac) {
    if (!mac) return ESP_ERR_INVALID_ARG;
    uint16_t aid = 0;
    esp_err_t rc = esp_wifi_ap_get_sta_aid(mac, &aid);
    if (rc != ESP_OK) return (int32_t)rc;
    return (int32_t)esp_wifi_deauth_sta(aid);
}

void espradio_parse_ap_sta_event(const void *data, uint8_t *mac_out,
                                 uint16_t *aid_out, int32_t *reason_out) {
    if (!data) return;
    const wifi_event_ap_stadisconnected_t *ev = (const wifi_event_ap_stadisconnected_t *)data;
    if (mac_out) memcpy(mac_out, ev->mac, 6);
    if (aid_out) *aid_out = ev->aid;
    if (reason_out) *reason_out = (int32_t)ev->reason;
}

/* C3-only DMA/arena compatibility no-ops on S31 */
void espradio_ensure_osi_ptr(void) {}
void espradio_save_rom_ptrs(void) {}
int32_t espradio_rom_ptrs_ready(void) { return 1; }
void espradio_c3_flush_stdout(void) {}
void espradio_arena_stats(uint32_t *used, uint32_t *total) {
    if (used) *used = 0;
    if (total) *total = 0;
}

/* ---- 4. IDF v6.1.1 libnet80211 / libwpa_supplicant data & compatibility shims ---- */
esp_event_base_t const WIFI_EVENT = "WIFI_EVENT";
int mesh_sta_auth_expire_time = 10;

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

bool esp_wifi_skip_supp_pmkcaching(void) { return false; }
uint8_t *esp_wifi_sta_get_rsnxe(uint8_t *bssid) { (void)bssid; return NULL; }

extern uint32_t esp_random(void);
extern int32_t llgo_osal_event_post(const char *base, int32_t id, void *data, size_t size, uint32_t tick);

void esp_fill_random(void *buf, size_t len) {
    uint8_t *p = (uint8_t *)buf;
    while (len > 0) {
        uint32_t r = esp_random();
        size_t n = len < 4 ? len : 4;
        memcpy(p, &r, n);
        p += n;
        len -= n;
    }
}

esp_err_t esp_event_post(esp_event_base_t event_base, int32_t event_id,
                         const void *event_data, size_t event_data_size,
                         uint32_t ticks_to_wait) {
    return (esp_err_t)llgo_osal_event_post((const char *)event_base, event_id,
                                           (void *)event_data, event_data_size,
                                           ticks_to_wait);
}
