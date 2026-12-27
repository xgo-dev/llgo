/* Host coverage harness for _wrap_s31/s31_pure.c (AP config/sta-list
 * conversions, event parsers, esp_fill_random, esp_event_post). */
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>

typedef int esp_err_t;
typedef const char *esp_event_base_t;
typedef int wifi_auth_mode_t;
typedef int wifi_interface_t;
#define WIFI_IF_AP 1
#define ESP_OK 0
#define ESP_ERR_INVALID_ARG 0x102
#define ESP_ERR_WIFI_NOT_STARTED 0x3001

typedef struct {
    uint8_t mac[6];
    int8_t rssi;
    uint8_t pad;
} wifi_sta_info_t;

typedef struct {
    wifi_sta_info_t sta[15];
    int num;
} wifi_sta_list_t;

typedef struct {
    struct {
        uint8_t ssid[32];
        uint8_t password[64];
        uint8_t ssid_len;
        uint8_t channel;
        wifi_auth_mode_t authmode;
        uint8_t ssid_hidden;
        uint8_t max_connection;
    } ap;
} wifi_config_t;

typedef struct {
    uint8_t mac[6];
    uint8_t aid;
    bool is_mesh_child;
    uint16_t reason;
} wifi_event_ap_stadisconnected_t;

typedef struct {
    uint8_t ssid[32];
    uint8_t ssid_len;
    uint8_t bssid[6];
    uint8_t reason;
} wifi_event_sta_disconnected_t;

#include "../../radio/_wrap_s31/s31_pure.c"
#include <assert.h>

/* ---- blob stubs ---- */
static wifi_interface_t set_ifx;
static wifi_config_t set_cfg;
static int set_calls;
static esp_err_t set_ret;

esp_err_t esp_wifi_set_config(wifi_interface_t ifx, wifi_config_t *conf) {
    set_calls++;
    set_ifx = ifx;
    if (conf) set_cfg = *conf;
    return set_ret;
}

static wifi_interface_t get_ifx;
static wifi_config_t get_cfg;
static int get_calls;
static esp_err_t get_ret;

esp_err_t esp_wifi_get_config(wifi_interface_t ifx, wifi_config_t *conf) {
    get_calls++;
    get_ifx = ifx;
    if (conf) *conf = get_cfg;
    return get_ret;
}

static wifi_sta_list_t sta_list;
static int sta_list_calls;
static esp_err_t sta_list_ret;

esp_err_t esp_wifi_ap_get_sta_list(wifi_sta_list_t *sta) {
    sta_list_calls++;
    if (sta) *sta = sta_list;
    return sta_list_ret;
}

static uint8_t aid_mac[6];
static uint16_t aid_val;
static int aid_calls;
static esp_err_t aid_ret;

esp_err_t esp_wifi_ap_get_sta_aid(const uint8_t mac[6], uint16_t *aid) {
    aid_calls++;
    memcpy(aid_mac, mac, 6);
    if (aid) *aid = aid_val;
    return aid_ret;
}

static int deauth_calls;
static uint16_t deauth_aid;
static esp_err_t deauth_ret;

esp_err_t esp_wifi_deauth_sta(uint16_t aid) {
    deauth_calls++;
    deauth_aid = aid;
    return deauth_ret;
}

static int rand_calls;
static uint32_t rand_val;

uint32_t esp_random(void) {
    rand_calls++;
    return rand_val + (uint32_t)rand_calls;
}

static int post_calls;
static const char *post_base;
static int32_t post_id;
static void *post_data;
static size_t post_size;
static uint32_t post_tick;
static int32_t post_ret;

int32_t llgo_osal_event_post(const char *base, int32_t id, void *data, size_t size, uint32_t tick) {
    post_calls++;
    post_base = base;
    post_id = id;
    post_data = data;
    post_size = size;
    post_tick = tick;
    return post_ret;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static int test_bss_addr_ok(void) {
    CHECK(!bss_addr_ok(0x2effffffu));
    CHECK(bss_addr_ok(0x2f000000u));
    CHECK(bss_addr_ok(0x2f7fffffu));
    CHECK(!bss_addr_ok(0x2f800000u));
    CHECK(!bss_addr_ok(0x4fffffffu));
    CHECK(bss_addr_ok(0x50000000u));
    CHECK(bss_addr_ok(0x5fffffffu));
    CHECK(!bss_addr_ok(0x60000000u));
    CHECK(!bss_addr_ok(0));
    return 0;
}

static int test_disconnected_reason(void) {
    CHECK(espradio_c3_parse_disconnected_reason(NULL) == 0);
    wifi_event_sta_disconnected_t ev;
    memset(&ev, 0, sizeof(ev));
    ev.reason = 8;
    CHECK(espradio_c3_parse_disconnected_reason(&ev) == 8);
    ev.reason = 201;
    CHECK(espradio_c3_parse_disconnected_reason(&ev) == 201);
    return 0;
}

static int test_ap_config(void) {
    /* set: clamps ssid/password lengths and fills defaults */
    uint8_t ssid[40], pwd[80];
    memset(ssid, 'S', sizeof(ssid));
    memset(pwd, 'P', sizeof(pwd));
    set_calls = 0;
    set_ret = ESP_OK;
    CHECK(espradio_ap_set_config_ext(ssid, 40, pwd, 80, 6, 1, 8, 3) == ESP_OK);
    CHECK(set_calls == 1 && set_ifx == WIFI_IF_AP);
    CHECK(set_cfg.ap.ssid_len == 32 && set_cfg.ap.ssid[0] == 'S' && set_cfg.ap.ssid[31] == 'S');
    CHECK(set_cfg.ap.password[0] == 'P' && set_cfg.ap.password[62] == 'P' && set_cfg.ap.password[63] == 0);
    CHECK(set_cfg.ap.channel == 6 && set_cfg.ap.ssid_hidden == 1);
    CHECK(set_cfg.ap.max_connection == 8 && set_cfg.ap.authmode == 3);

    /* set: zero lengths, NULL pointers and default channel/max_sta */
    CHECK(espradio_ap_set_config_ext(NULL, 0, NULL, 0, 0, 0, 0, 0) == ESP_OK);
    CHECK(set_cfg.ap.ssid_len == 0 && set_cfg.ap.channel == 1);
    CHECK(set_cfg.ap.ssid_hidden == 0 && set_cfg.ap.max_connection == 4);
    CHECK(set_cfg.ap.authmode == 0);
    /* negative lengths are ignored like zero */
    CHECK(espradio_ap_set_config_ext(ssid, -1, pwd, -1, -3, 2, -1, 4) == ESP_OK);
    CHECK(set_cfg.ap.ssid_len == 0 && set_cfg.ap.password[0] == 0);
    CHECK(set_cfg.ap.channel == 1 && set_cfg.ap.max_connection == 4);
    /* exact 32/63 byte lengths are not clamped */
    CHECK(espradio_ap_set_config_ext(ssid, 32, pwd, 63, 11, 0, 15, 1) == ESP_OK);
    CHECK(set_cfg.ap.ssid_len == 32 && set_cfg.ap.password[62] == 'P' && set_cfg.ap.password[63] == 0);
    /* error return propagates */
    set_ret = 0x55;
    CHECK(espradio_ap_set_config_ext(ssid, 1, NULL, 0, 1, 0, 1, 0) == 0x55);
    set_ret = ESP_OK;

    /* get: error propagates without touching outputs */
    get_ret = 0x77;
    uint8_t out[40];
    int32_t olen = -1, och = -1, ohid = -1, omax = -1, oauth = -1;
    CHECK(espradio_ap_get_config(out, sizeof(out), &olen, &och, &ohid, &omax, &oauth) == 0x77);
    CHECK(olen == -1);
    get_ret = ESP_OK;

    /* get: ssid_len set */
    memset(&get_cfg, 0, sizeof(get_cfg));
    memcpy(get_cfg.ap.ssid, "hello", 5);
    get_cfg.ap.ssid_len = 5;
    get_cfg.ap.channel = 9;
    get_cfg.ap.ssid_hidden = 1;
    get_cfg.ap.max_connection = 7;
    get_cfg.ap.authmode = 4;
    memset(out, 0, sizeof(out));
    CHECK(espradio_ap_get_config(out, sizeof(out), &olen, &och, &ohid, &omax, &oauth) == 0);
    CHECK(get_ifx == WIFI_IF_AP);
    CHECK(olen == 5 && memcmp(out, "hello", 5) == 0);
    CHECK(och == 9 && ohid == 1 && omax == 7 && oauth == 4);

    /* get: ssid_len == 0 falls back to strnlen */
    get_cfg.ap.ssid_len = 0;
    memset(out, 0, sizeof(out));
    CHECK(espradio_ap_get_config(out, sizeof(out), &olen, NULL, NULL, NULL, NULL) == 0);
    CHECK(olen == 5 && memcmp(out, "hello", 5) == 0);

    /* get: short destination truncates the copy */
    get_cfg.ap.ssid_len = 5;
    memset(out, 0, sizeof(out));
    CHECK(espradio_ap_get_config(out, 3, &olen, NULL, NULL, NULL, NULL) == 0);
    CHECK(olen == 5 && memcmp(out, "hel", 3) == 0 && out[3] == 0);

    /* get: NULL outputs and non-positive max are tolerated */
    CHECK(espradio_ap_get_config(NULL, 0, NULL, NULL, NULL, NULL, NULL) == 0);
    CHECK(espradio_ap_get_config(out, -1, &olen, NULL, NULL, NULL, NULL) == 0);
    return 0;
}

static int test_ap_sta(void) {
    /* sta list: error propagates, out_count zeroed */
    sta_list_ret = 0x66;
    int32_t cnt = 99;
    CHECK(espradio_ap_get_sta_list(NULL, 4, &cnt) == 0x66);
    CHECK(cnt == 0);
    sta_list_ret = ESP_OK;

    /* sta list: conversion with num > max clamps */
    memset(&sta_list, 0, sizeof(sta_list));
    sta_list.num = 3;
    for (int i = 0; i < 3; i++) {
        sta_list.sta[i].mac[0] = (uint8_t)(0xa0 + i);
        sta_list.sta[i].mac[5] = (uint8_t)(0xb0 + i);
        sta_list.sta[i].rssi = (int8_t)(-40 - i);
    }
    s31_ap_sta_item_t items[4];
    memset(items, 0xff, sizeof(items));
    CHECK(espradio_ap_get_sta_list(items, 4, &cnt) == 0);
    CHECK(cnt == 3);
    for (int i = 0; i < 3; i++) {
        CHECK(items[i].mac[0] == (uint8_t)(0xa0 + i) && items[i].mac[5] == (uint8_t)(0xb0 + i));
        CHECK(items[i].rssi == (int8_t)(-40 - i) && items[i].pad == 0);
    }
    /* clamp to max */
    CHECK(espradio_ap_get_sta_list(items, 2, &cnt) == 0);
    CHECK(cnt == 2);
    /* NULL out, NULL out_count */
    CHECK(espradio_ap_get_sta_list(NULL, 4, &cnt) == 0 && cnt == 3);
    CHECK(espradio_ap_get_sta_list(items, 4, NULL) == 0);
    /* max <= 0 yields zero count and no copy */
    CHECK(espradio_ap_get_sta_list(items, 0, &cnt) == 0 && cnt == 0);
    CHECK(espradio_ap_get_sta_list(items, -1, &cnt) == 0 && cnt == -1); /* negative max passes through */

    /* deauth: NULL mac */
    CHECK(espradio_ap_deauth_sta(NULL) == ESP_ERR_INVALID_ARG);
    /* deauth: aid lookup failure propagates */
    uint8_t mac[6] = {1, 2, 3, 4, 5, 6};
    aid_ret = 0x88;
    CHECK(espradio_ap_deauth_sta(mac) == 0x88);
    CHECK(aid_calls == 1 && memcmp(aid_mac, mac, 6) == 0);
    /* deauth: success forwards the aid */
    aid_ret = ESP_OK;
    aid_val = 0x1234;
    deauth_ret = ESP_OK;
    deauth_calls = 0;
    CHECK(espradio_ap_deauth_sta(mac) == ESP_OK);
    CHECK(deauth_calls == 1 && deauth_aid == 0x1234);
    deauth_ret = 0x99;
    CHECK(espradio_ap_deauth_sta(mac) == 0x99);

    /* event parser */
    espradio_parse_ap_sta_event(NULL, NULL, NULL, NULL);
    wifi_event_ap_stadisconnected_t ev;
    memset(&ev, 0, sizeof(ev));
    ev.mac[0] = 0xaa;
    ev.mac[5] = 0xbb;
    ev.aid = 7;
    ev.reason = 8;
    uint8_t mac_out[6] = {0};
    uint16_t aid_out = 0;
    int32_t reason_out = 0;
    espradio_parse_ap_sta_event(&ev, mac_out, &aid_out, &reason_out);
    CHECK(mac_out[0] == 0xaa && mac_out[5] == 0xbb && aid_out == 7 && reason_out == 8);
    /* NULL outputs are tolerated individually */
    espradio_parse_ap_sta_event(&ev, NULL, NULL, NULL);
    espradio_parse_ap_sta_event(&ev, mac_out, NULL, NULL);
    espradio_parse_ap_sta_event(&ev, NULL, &aid_out, NULL);
    espradio_parse_ap_sta_event(&ev, NULL, NULL, &reason_out);
    CHECK(aid_out == 7 && reason_out == 8);
    return 0;
}

static int test_misc(void) {
    espradio_ensure_osi_ptr();
    espradio_save_rom_ptrs();
    CHECK(espradio_rom_ptrs_ready() == 1);
    espradio_c3_flush_stdout();
    uint32_t used = 5, total = 6;
    espradio_arena_stats(&used, &total);
    CHECK(used == 0 && total == 0);
    espradio_arena_stats(NULL, NULL);
    espradio_arena_stats(&used, NULL);
    CHECK(used == 0);

    CHECK(esp_wifi_skip_supp_pmkcaching() == false);
    uint8_t bssid[6] = {0};
    CHECK(esp_wifi_sta_get_rsnxe(bssid) == NULL);

    CHECK(strcmp(WIFI_EVENT, "WIFI_EVENT") == 0);
    CHECK(mesh_sta_auth_expire_time == 10);
    CHECK(est_PHY_INIT_FTM_COMP_20_20U_MHZ == 449);
    CHECK(est_PHY_RESP_FTM_COMP_40_40D_MHZ_DIS == 83);

    /* esp_fill_random: 0, short and multi-word lengths */
    uint8_t buf[16];
    memset(buf, 0, sizeof(buf));
    rand_calls = 0;
    rand_val = 0;
    esp_fill_random(buf, 0);
    CHECK(rand_calls == 0);
    esp_fill_random(buf, 3);
    CHECK(rand_calls == 1);
    esp_fill_random(buf, 10);
    CHECK(rand_calls == 4); /* 1 + ceil(10/4) */
    /* deterministic check: first call returns rand_val+1 */
    rand_calls = 0;
    rand_val = 0x100;
    memset(buf, 0, sizeof(buf));
    esp_fill_random(buf, 4);
    uint32_t word;
    memcpy(&word, buf, 4);
    CHECK(word == 0x101);

    /* esp_event_post forwards to the Go export */
    post_calls = 0;
    post_ret = 0x123;
    uint8_t payload[4] = {1, 2, 3, 4};
    CHECK(esp_event_post(WIFI_EVENT, 42, payload, sizeof(payload), 7) == 0x123);
    CHECK(post_calls == 1 && strcmp(post_base, "WIFI_EVENT") == 0);
    CHECK(post_id == 42 && post_data == payload && post_size == 4 && post_tick == 7);
    return 0;
}

int main(void) {
    if (test_bss_addr_ok()) return 1;
    if (test_disconnected_reason()) return 1;
    if (test_ap_config()) return 1;
    if (test_ap_sta()) return 1;
    if (test_misc()) return 1;
    printf("s31_pure harness OK\n");
    return 0;
}
