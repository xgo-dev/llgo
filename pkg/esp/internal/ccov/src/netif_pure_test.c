/* Host coverage harness for _wrap/netif_pure.c (RX ring, TX retry gate,
 * MAC/stats accessors). */
#include <stdlib.h>

typedef int esp_err_t;
#define ESP_OK 0
#define ESP_ERR_NO_MEM 0x101
#define ESP_ERR_WIFI_NOT_STARTED 0x3001
#define ESP_ERR_WIFI_NOT_CONNECT 0x3002
typedef enum { WIFI_IF_STA = 0, WIFI_IF_AP = 1 } wifi_interface_t;
#define ESPRADIO_MEMORY_BARRIER() ((void)0)

static volatile uint32_t s_tx_done_cb_count;

#include "../../radio/_pure/netif_pure.c"
#include <assert.h>

/* ---- blob/platform stubs ---- */
static int freed_buffers;
static int reg_calls;
static wifi_interface_t reg_ifx;
static esp_err_t (*reg_fn)(void *, uint16_t, void *);
static esp_err_t reg_ret;

esp_err_t esp_wifi_internal_reg_rxcb(wifi_interface_t ifx, esp_err_t (*fn)(void *, uint16_t, void *)) {
    reg_calls++;
    reg_ifx = ifx;
    reg_fn = fn;
    return reg_ret;
}
static int tx_calls;
static int tx_last_ifx;
static int tx_last_len;
static void *tx_last_buf;
static int tx_script[16];
static int tx_script_len;
static int tx_script_pos;

int esp_wifi_internal_tx(wifi_interface_t wifi_if, void *buffer, uint16_t len) {
    tx_calls++;
    tx_last_ifx = (int)wifi_if;
    tx_last_buf = buffer;
    tx_last_len = (int)len;
    if (tx_script_pos < tx_script_len) return tx_script[tx_script_pos++];
    return ESP_OK;
}
void esp_wifi_internal_free_rx_buffer(void *buffer) {
    (void)buffer;
    freed_buffers++;
}
static int mac_calls;
static wifi_interface_t mac_ifx;
static esp_err_t mac_ret;
esp_err_t esp_wifi_get_mac(wifi_interface_t ifx, uint8_t mac[6]) {
    mac_calls++;
    mac_ifx = ifx;
    if (mac != NULL) {
        for (int i = 0; i < 6; i++) mac[i] = (uint8_t)(0x10 + i);
    }
    return mac_ret;
}
static int restores;
void espradio_restore_rom_ptrs(void) { restores++; }
static int yields;
static void (*yield_hook)(void);
void espradio_task_yield_go(void) {
    yields++;
    if (yield_hook) yield_hook();
}
static int pump_passes;
static int pump_bump_done;
void espradio_pump_sched_once(void) {
    pump_passes++;
    if (pump_bump_done) s_tx_done_cb_count++;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static int rx_hook_calls;
static uint16_t rx_hook_len;
static void rx_hook(const void *buf, uint16_t len) {
    (void)buf;
    rx_hook_calls++;
    rx_hook_len = len;
}
static int ap_hook_calls;
static void ap_hook(const void *buf, uint16_t len) {
    (void)buf;
    ap_hook_calls++;
    (void)len;
}

static espradio_rx_frame_t ring[4];
static uint8_t frame[ESPRADIO_NETIF_FRAME_MAX + 16];

static int test_rx(void) {
    uint8_t dst[ESPRADIO_NETIF_FRAME_MAX + 16];
    memset(frame, 0xab, sizeof(frame));
    memset(ring, 0, sizeof(ring));

    /* before init: nothing available, pop returns 0 */
    CHECK(espradio_netif_rx_available() == 0);
    CHECK(espradio_netif_rx_pop(dst, sizeof(dst)) == 0);

    CHECK(espradio_netif_rx_slot_size() == sizeof(espradio_rx_frame_t));
    espradio_netif_rx_ring_init(ring, sizeof(ring));
    CHECK(espradio_netif_rx_available() == 0);

    /* AP rx callback: hook set/unset and null/empty guards */
    espradio_netif_set_ap_rx_hook(ap_hook);
    espradio_ap_rxcb(frame, 10, (void *)0x1);
    CHECK(ap_hook_calls == 1 && freed_buffers == 1);
    espradio_ap_rxcb(NULL, 10, (void *)0x1);
    espradio_ap_rxcb(frame, 0, (void *)0x1);
    CHECK(ap_hook_calls == 1);
    espradio_netif_set_ap_rx_hook(NULL);
    espradio_ap_rxcb(frame, 10, (void *)0x1);
    CHECK(ap_hook_calls == 1);

    /* STA rx callback with a hook installed bypasses the ring */
    espradio_netif_set_rx_hook(rx_hook);
    espradio_sta_rxcb(frame, 64, (void *)0x2);
    CHECK(rx_hook_calls == 1 && rx_hook_len == 64);
    espradio_sta_rxcb(NULL, 64, (void *)0x2);
    espradio_sta_rxcb(frame, 0, (void *)0x2);
    CHECK(rx_hook_calls == 1);
    CHECK(espradio_netif_rx_available() == 0);

    /* no hook: frames land in the ring */
    espradio_netif_set_rx_hook(NULL);
    espradio_sta_rxcb(frame, 32, (void *)0x3);
    CHECK(espradio_netif_rx_available() == 1);
    CHECK(ring[0].len == 32 && ring[0].data[0] == 0xab);

    /* pop: normal frame, then empty */
    uint16_t n = espradio_netif_rx_pop(dst, sizeof(dst));
    CHECK(n == 32 && dst[0] == 0xab);
    CHECK(espradio_netif_rx_available() == 0);
    CHECK(espradio_netif_rx_pop(dst, sizeof(dst)) == 0);

    /* oversize frame (clamped to ESPRADIO_NETIF_FRAME_MAX on produce) and
     * a short destination buffer drops it */
    espradio_sta_rxcb(frame, ESPRADIO_NETIF_FRAME_MAX + 16, (void *)0x4);
    CHECK(ring[1].len == ESPRADIO_NETIF_FRAME_MAX);
    uint32_t over0 = espradio_netif_rx_oversize();
    CHECK(espradio_netif_rx_pop(dst, 100) == 0);
    CHECK(espradio_netif_rx_oversize() == over0 + 1);
    CHECK(espradio_netif_rx_available() == 0); /* dropped frame consumed slot */

    /* ring full: with 4 slots, 3 frames fit (head+1 == tail drops) */
    uint32_t drops0 = espradio_netif_rx_cb_drop();
    for (int i = 0; i < 3; i++) espradio_sta_rxcb(frame, 8, (void *)0x5);
    espradio_sta_rxcb(frame, 8, (void *)0x5);
    CHECK(espradio_netif_rx_cb_drop() == drops0 + 1);
    /* pop wraps the tail and frees slots */
    for (int i = 0; i < 3; i++) CHECK(espradio_netif_rx_pop(dst, sizeof(dst)) == 8);
    CHECK(espradio_netif_rx_available() == 0);

    /* ring size 0 and 1 both drop */
    espradio_netif_rx_ring_init(ring, 0);
    drops0 = espradio_netif_rx_cb_drop();
    espradio_sta_rxcb(frame, 8, (void *)0x6);
    CHECK(espradio_netif_rx_cb_drop() == drops0 + 1);
    espradio_netif_rx_ring_init(ring, sizeof(espradio_rx_frame_t));
    drops0 = espradio_netif_rx_cb_drop();
    espradio_sta_rxcb(frame, 8, (void *)0x6);
    CHECK(espradio_netif_rx_cb_drop() == drops0 + 1);

    /* start_rx registers the right callback for each mode */
    espradio_netif_rx_ring_init(ring, sizeof(ring));
    CHECK(espradio_netif_start_rx(0) == ESP_OK);
    CHECK(reg_ifx == WIFI_IF_STA && reg_fn == espradio_sta_rxcb);
    CHECK(espradio_netif_start_rx(1) == ESP_OK);
    CHECK(reg_ifx == WIFI_IF_AP && reg_fn == espradio_ap_rxcb);
    reg_ret = 0x1234;
    CHECK(espradio_netif_start_rx(0) == 0x1234);
    reg_ret = ESP_OK;

    /* counters */
    CHECK(espradio_netif_rx_cb_count() > 0);
    CHECK(espradio_netif_rx_cb_drop() > 0);
    return 0;
}

static void unblock_tx(void) {
    s_tx_busy = 0;
    s_tx_enabled = 1;
}
static void disable_tx(void) {
    s_tx_enabled = 0;
}
static void unblock_and_disable_tx(void) {
    s_tx_busy = 0;
    s_tx_enabled = 0;
}

static int test_tx(void) {
    uint8_t pkt[8] = {1, 2, 3, 4, 5, 6, 7, 8};

    /* disabled / not connected paths */
    espradio_netif_set_tx_enabled(0);
    CHECK(espradio_netif_tx(pkt, sizeof(pkt)) == ESP_ERR_WIFI_NOT_STARTED);
    espradio_netif_set_tx_enabled(1);
    espradio_netif_set_connected(0);
    CHECK(espradio_netif_connected() == 0);
    CHECK(espradio_netif_tx(pkt, sizeof(pkt)) == ESP_ERR_WIFI_NOT_CONNECT);
    espradio_netif_set_connected(1);
    CHECK(espradio_netif_connected() == 1);

    /* success path */
    tx_calls = 0;
    restores = 0;
    CHECK(espradio_netif_tx(pkt, sizeof(pkt)) == ESP_OK);
    CHECK(tx_calls == 1 && tx_last_ifx == WIFI_IF_STA && tx_last_len == 8);
    CHECK(tx_last_buf == pkt && restores == 1);
    CHECK(espradio_netif_tx_busy() == 0);

    /* AP tx uses WIFI_IF_AP */
    CHECK(espradio_netif_ap_tx(pkt, sizeof(pkt)) == ESP_OK);
    CHECK(tx_last_ifx == WIFI_IF_AP);

    /* busy gate: yields until cleared */
    yields = 0;
    s_tx_busy = 1;
    yield_hook = unblock_tx;
    CHECK(espradio_netif_tx(pkt, sizeof(pkt)) == ESP_OK);
    CHECK(yields == 1);
    yield_hook = NULL;

    /* busy gate: disabled while waiting -> NOT_STARTED */
    s_tx_busy = 1;
    yield_hook = disable_tx;
    CHECK(espradio_netif_tx(pkt, sizeof(pkt)) == ESP_ERR_WIFI_NOT_STARTED);
    s_tx_busy = 0;
    s_tx_enabled = 1;
    yield_hook = NULL;

    /* busy gate: busy clears and tx is disabled before the loop exits ->
     * the post-loop enabled check fires */
    s_tx_busy = 1;
    yield_hook = unblock_and_disable_tx;
    CHECK(espradio_netif_tx(pkt, sizeof(pkt)) == ESP_ERR_WIFI_NOT_STARTED);
    yield_hook = NULL;
    s_tx_enabled = 1;

    /* NO_MEM retry: success on second attempt */
    tx_calls = 0;
    tx_script[0] = ESP_ERR_NO_MEM;
    tx_script[1] = ESP_OK;
    tx_script_len = 2;
    tx_script_pos = 0;
    pump_passes = 0;
    pump_bump_done = 1;
    uint32_t retries0 = 0;
    espradio_netif_tx_stats(NULL, NULL, NULL, NULL, NULL, &retries0, NULL);
    CHECK(espradio_netif_tx(pkt, sizeof(pkt)) == ESP_OK);
    CHECK(tx_calls == 2);
    CHECK(pump_passes == 1); /* done count changed on first pump */
    uint32_t retries1 = 0;
    espradio_netif_tx_stats(NULL, NULL, NULL, NULL, NULL, &retries1, NULL);
    CHECK(retries1 == retries0 + 1);

    /* NO_MEM retry: pump never sees completion, exhausts the budget */
    tx_calls = 0;
    for (int i = 0; i < 16; i++) tx_script[i] = ESP_ERR_NO_MEM;
    tx_script_len = 16;
    tx_script_pos = 0;
    pump_passes = 0;
    pump_bump_done = 0;
    uint32_t other0 = 0;
    espradio_netif_tx_stats(NULL, NULL, &other0, NULL, NULL, NULL, NULL);
    CHECK(espradio_netif_tx(pkt, sizeof(pkt)) == ESP_ERR_NO_MEM);
    CHECK(tx_calls == 1 + ESPRADIO_TX_RETRIES);
    CHECK(pump_passes == ESPRADIO_TX_RETRIES * ESPRADIO_TX_PUMP_PASSES);
    uint32_t nomem1 = 0, other1 = 0;
    espradio_netif_tx_stats(NULL, &nomem1, &other1, NULL, NULL, NULL, NULL);
    CHECK(other1 == other0 && nomem1 >= 1);

    /* other error counts separately */
    tx_calls = 0;
    tx_script[0] = ESP_ERR_WIFI_NOT_STARTED;
    tx_script_len = 1;
    tx_script_pos = 0;
    uint32_t other2 = 0;
    CHECK(espradio_netif_tx(pkt, sizeof(pkt)) == ESP_ERR_WIFI_NOT_STARTED);
    espradio_netif_tx_stats(NULL, NULL, &other2, NULL, NULL, NULL, NULL);
    CHECK(other2 == other1 + 1);

    /* stats: all fields populated, and NULL args tolerated */
    uint32_t att = 0, fnm = 0, foth = 0, nc = 0, td = 0, rty = 0, bw = 0;
    espradio_netif_tx_stats(&att, &fnm, &foth, &nc, &td, &rty, &bw);
    CHECK(att > 0 && nc > 0 && rty > 0 && bw > 0);
    espradio_netif_tx_stats(NULL, NULL, NULL, NULL, NULL, NULL, NULL);

    /* MAC accessors */
    uint8_t mac[6] = {0};
    mac_ret = ESP_OK;
    CHECK(espradio_netif_get_mac(mac) == ESP_OK);
    CHECK(mac_ifx == WIFI_IF_STA && mac[0] == 0x10 && mac[5] == 0x15);
    CHECK(espradio_netif_get_ap_mac(mac) == ESP_OK);
    CHECK(mac_ifx == WIFI_IF_AP);
    mac_ret = 0x55;
    CHECK(espradio_netif_get_mac(mac) == 0x55);
    return 0;
}

int main(void) {
    if (test_rx()) return 1;
    if (test_tx()) return 1;
    printf("netif_pure harness OK\n");
    return 0;
}
