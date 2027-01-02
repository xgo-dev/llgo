//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

/* Bare-metal C glue between pkg/esp/espnow and ESP-IDF v6.1.1 libespnow.a.
 *
 * Sibling C compiled for the ESP32 targets; callbacks execute in the WiFi
 * driver task context and only copy into a fixed static SPSC ring (zero
 * allocation, no Go callbacks, target fence-based release/acquire without RMW).
 */
#if defined(__riscv) || defined(__XTENSA__)

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "sdkconfig.h"
#if __has_include("include.h")
#include "include.h"
#else
#include "esp_wifi.h"
#endif
#include "esp_now.h"

enum { EN_EV_RECV = 1, EN_EV_SEND_DONE = 2 };

#define EN_EV_OVERFLOW (-1)

/* 8 slots (~2.1 KiB static BSS) balances burst absorption against C3's
 * 384 KiB SRAM budget; must remain a power of two for bitmask indexing. */
#define EN_SLOTS 8

typedef struct {
    int32_t kind;
    int32_t aux;
    uint8_t mac[6];
    int32_t len;
    uint8_t data[ESP_NOW_MAX_DATA_LEN];
} en_slot_t;

static en_slot_t s_q[EN_SLOTS];
static volatile uint32_t s_wr, s_rd;
static volatile uint32_t s_dropped;
static uint32_t s_dropped_seen;

/* RV32IMC has no A extension, so Clang rejects __atomic_load/store_n on
 * 4-byte words under -Werror=atomic-alignment. Aligned 32-bit loads/stores
 * are single-instruction atomic on RV32; pair them with a RISC-V fence to
 * provide release/acquire ordering for the SPSC ring. Xtensa orders with
 * the memw barrier instead. */
#if defined(__riscv)
#define EN_FENCE() __asm__ volatile("fence rw, rw" ::: "memory")
#elif defined(__XTENSA__)
#define EN_FENCE() __asm__ volatile("memw" ::: "memory")
#else
#define EN_FENCE() __atomic_thread_fence(__ATOMIC_SEQ_CST)
#endif

static inline void en_publish(volatile uint32_t *p, uint32_t val)
{
    EN_FENCE();
    *p = val;
}

static inline uint32_t en_acquire(const volatile uint32_t *p)
{
    uint32_t v = *p;
    EN_FENCE();
    return v;
}

static void en_push(int32_t kind, int32_t aux, const uint8_t *mac,
                    const uint8_t *data, int32_t len)
{
    uint32_t w = s_wr;
    if (w - en_acquire(&s_rd) >= EN_SLOTS) {
        s_dropped = s_dropped + 1;
        return;
    }
    en_slot_t *slot = &s_q[w & (EN_SLOTS - 1)];
    slot->kind = kind;
    slot->aux = aux;
    if (mac) {
        memcpy(slot->mac, mac, 6);
    } else {
        memset(slot->mac, 0, 6);
    }
    slot->len = 0;
    if (data && len > 0) {
        if (len > ESP_NOW_MAX_DATA_LEN) {
            len = ESP_NOW_MAX_DATA_LEN;
        }
        memcpy(slot->data, data, (size_t)len);
        slot->len = len;
    }
    en_publish(&s_wr, w + 1);
}

static void en_on_recv(const esp_now_recv_info_t *info, const uint8_t *data, int data_len)
{
    int32_t rssi = 0;
    if (info && info->rx_ctrl) {
        rssi = (int32_t)((const wifi_pkt_rx_ctrl_t *)info->rx_ctrl)->rssi;
    }
    en_push(EN_EV_RECV, rssi, info ? info->src_addr : NULL,
            data, (int32_t)data_len);
}

static void en_on_send(const esp_now_send_info_t *tx_info, esp_now_send_status_t status)
{
    en_push(EN_EV_SEND_DONE, (int32_t)status,
            tx_info ? tx_info->des_addr : NULL, NULL, 0);
}

int32_t llgo_espnow_glue_abi(void)
{
    return 1;
}

int32_t llgo_espnow_init(void)
{
    esp_err_t e = esp_now_init();
    if (e != ESP_OK) {
        return e;
    }
    if ((e = esp_now_register_recv_cb(en_on_recv)) != ESP_OK) {
        esp_now_deinit();
        return e;
    }
    if ((e = esp_now_register_send_cb(en_on_send)) != ESP_OK) {
        esp_now_deinit();
        return e;
    }
    return ESP_OK;
}

int32_t llgo_espnow_deinit(void)
{
    return esp_now_deinit();
}

int32_t llgo_espnow_version(uint32_t *ver)
{
    return esp_now_get_version(ver);
}

int32_t llgo_espnow_send(const uint8_t *mac, const uint8_t *data, int32_t len)
{
    if (data == NULL || len < 1 || len > ESP_NOW_MAX_DATA_LEN) {
        return ESP_ERR_ESPNOW_ARG;
    }
    return esp_now_send(mac, data, (size_t)len);
}

int32_t llgo_espnow_add_peer(const uint8_t *mac, const uint8_t *lmk,
                             int32_t channel, int32_t ifidx, int32_t encrypt)
{
    esp_now_peer_info_t peer;
    memset(&peer, 0, sizeof peer);
    memcpy(peer.peer_addr, mac, 6);
    if (lmk && encrypt) {
        memcpy(peer.lmk, lmk, ESP_NOW_KEY_LEN);
    }
    peer.channel = (uint8_t)channel;
    peer.ifidx = (wifi_interface_t)ifidx;
    peer.encrypt = (encrypt != 0);
    return esp_now_add_peer(&peer);
}

int32_t llgo_espnow_del_peer(const uint8_t *mac)
{
    return esp_now_del_peer(mac);
}

int32_t llgo_espnow_peer_exists(const uint8_t *mac)
{
    return esp_now_is_peer_exist(mac) ? 1 : 0;
}

int32_t llgo_espnow_peer_num(int32_t *total, int32_t *encrypted)
{
    esp_now_peer_num_t num;
    memset(&num, 0, sizeof num);
    esp_err_t e = esp_now_get_peer_num(&num);
    if (e != ESP_OK) {
        return e;
    }
    *total = (int32_t)num.total_num;
    *encrypted = (int32_t)num.encrypt_num;
    return ESP_OK;
}

int32_t llgo_espnow_set_pmk(const uint8_t *key)
{
    return esp_now_set_pmk(key);
}

int32_t llgo_espnow_set_peer_key(const uint8_t *mac, const uint8_t *key)
{
    esp_now_peer_info_t peer;
    memset(&peer, 0, sizeof peer);
    esp_err_t e = esp_now_get_peer(mac, &peer);
    if (e != ESP_OK) {
        return e;
    }
    memcpy(peer.lmk, key, ESP_NOW_KEY_LEN);
    return esp_now_mod_peer(&peer);
}

int32_t llgo_espnow_set_channel(int32_t channel)
{
    return esp_wifi_set_channel((uint8_t)channel, WIFI_SECOND_CHAN_NONE);
}

void llgo_espnow_own_mac(uint8_t *mac, int32_t ifidx)
{
    if (esp_wifi_get_mac((wifi_interface_t)ifidx, mac) != ESP_OK) {
        memset(mac, 0, 6);
    }
}

int32_t llgo_espnow_poll(int32_t *kind, uint8_t *mac, int32_t *aux,
                         uint8_t *data, int32_t *len)
{
    uint32_t r = s_rd;
    if (en_acquire(&s_wr) != r) {
        en_slot_t s = s_q[r & (EN_SLOTS - 1)];
        en_publish(&s_rd, r + 1);
        *kind = s.kind;
        *aux = s.aux;
        *len = s.len;
        memcpy(mac, s.mac, 6);
        if (s.len > 0) {
            memcpy(data, s.data, (size_t)s.len);
        }
        return 1;
    }
    uint32_t dropped = en_acquire(&s_dropped);
    if (dropped != s_dropped_seen) {
        uint32_t delta = dropped - s_dropped_seen;
        s_dropped_seen = dropped;
        *kind = EN_EV_OVERFLOW;
        *aux = (int32_t)delta;
        *len = 0;
        memset(mac, 0, 6);
        return 1;
    }
    return 0;
}

#endif /* __riscv || __XTENSA__ */
