/* Host coverage harness for espnow/_wrap/espnow_glue.c. The IDF esp_now
 * entry points are stubbed so the callback registration, peer argument
 * translation, SPSC ring and overflow reporting can be driven directly. */
#include "../../../espnow/_wrap/espnow_glue.c"
#include <stdio.h>

static esp_err_t init_rc, recv_reg_rc, send_reg_rc, deinit_rc;
static int init_calls, deinit_calls;
static esp_now_recv_cb_t recv_cb;
static esp_now_send_cb_t send_cb;
static int send_calls;
static uint8_t last_send_mac[6];
static int last_send_len;
static esp_now_peer_info_t last_peer;
static int add_peer_calls, mod_peer_calls, del_peer_calls;
static esp_err_t add_peer_rc, mod_peer_rc, del_peer_rc, get_peer_rc;
static int peer_exists;
static esp_err_t peer_num_rc;
static int peer_total, peer_enc;
static esp_err_t pmk_rc, set_channel_rc, get_mac_rc;
static int version_calls;
static uint8_t own_mac[6];

esp_err_t esp_now_init(void) { init_calls++; return init_rc; }
esp_err_t esp_now_deinit(void) { deinit_calls++; return deinit_rc; }
esp_err_t esp_now_register_recv_cb(esp_now_recv_cb_t cb) {
    recv_cb = cb;
    return recv_reg_rc;
}
esp_err_t esp_now_register_send_cb(esp_now_send_cb_t cb) {
    send_cb = cb;
    return send_reg_rc;
}
esp_err_t esp_now_get_version(uint32_t *ver) {
    version_calls++;
    *ver = 0x02010000u;
    return ESP_OK;
}
esp_err_t esp_now_send(const uint8_t *mac, const uint8_t *data, size_t len) {
    send_calls++;
    memcpy(last_send_mac, mac, 6);
    last_send_len = (int)len;
    (void)data;
    return ESP_OK;
}
esp_err_t esp_now_add_peer(const esp_now_peer_info_t *peer) {
    add_peer_calls++;
    last_peer = *peer;
    return add_peer_rc;
}
esp_err_t esp_now_del_peer(const uint8_t *mac) { (void)mac; del_peer_calls++; return del_peer_rc; }
bool esp_now_is_peer_exist(const uint8_t *mac) { (void)mac; return peer_exists != 0; }
esp_err_t esp_now_get_peer_num(esp_now_peer_num_t *num) {
    num->total_num = peer_total;
    num->encrypt_num = peer_enc;
    return peer_num_rc;
}
esp_err_t esp_now_set_pmk(const uint8_t *key) { (void)key; return pmk_rc; }
esp_err_t esp_now_get_peer(const uint8_t *mac, esp_now_peer_info_t *peer) {
    (void)mac;
    if (get_peer_rc != ESP_OK) return get_peer_rc;
    memset(peer, 0, sizeof *peer);
    peer->channel = 6;
    return ESP_OK;
}
esp_err_t esp_now_mod_peer(const esp_now_peer_info_t *peer) {
    mod_peer_calls++;
    last_peer = *peer;
    return mod_peer_rc;
}
esp_err_t esp_wifi_set_channel(uint8_t primary, wifi_second_chan_t second) {
    (void)primary; (void)second;
    return set_channel_rc;
}
esp_err_t esp_wifi_get_mac(wifi_interface_t ifx, uint8_t mac[6]) {
    (void)ifx;
    if (get_mac_rc != ESP_OK) return get_mac_rc;
    memcpy(mac, own_mac, 6);
    return ESP_OK;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static uint8_t mac1[6] = {1, 2, 3, 4, 5, 6};
static uint8_t mac2[6] = {9, 8, 7, 6, 5, 4};

int main(void) {
    uint32_t ver = 0;
    int32_t total = 0, enc = 0;

    /* ---- init error paths ---- */
    init_rc = ESP_FAIL;
    CHECK(llgo_espnow_init() == ESP_FAIL);
    CHECK(deinit_calls == 0);
    init_rc = ESP_OK;
    recv_reg_rc = ESP_FAIL;
    CHECK(llgo_espnow_init() == ESP_FAIL);
    CHECK(deinit_calls == 1);
    recv_reg_rc = ESP_OK;
    send_reg_rc = ESP_FAIL;
    CHECK(llgo_espnow_init() == ESP_FAIL);
    CHECK(deinit_calls == 2);
    send_reg_rc = ESP_OK;
    CHECK(llgo_espnow_init() == ESP_OK);
    CHECK(recv_cb != NULL && send_cb != NULL);
    CHECK(llgo_espnow_deinit() == ESP_OK);
    CHECK(llgo_espnow_glue_abi() == 1);

    CHECK(llgo_espnow_version(&ver) == ESP_OK);
    CHECK(ver == 0x02010000u && version_calls == 1);

    /* ---- send argument checks ---- */
    uint8_t data[250];
    memset(data, 0xab, sizeof data);
    CHECK(llgo_espnow_send(mac1, NULL, 4) == ESP_ERR_ESPNOW_ARG);
    CHECK(llgo_espnow_send(mac1, data, 0) == ESP_ERR_ESPNOW_ARG);
    CHECK(llgo_espnow_send(mac1, data, ESP_NOW_MAX_DATA_LEN + 1) == ESP_ERR_ESPNOW_ARG);
    CHECK(llgo_espnow_send(mac1, data, 10) == ESP_OK);
    CHECK(send_calls == 1 && last_send_len == 10 && memcmp(last_send_mac, mac1, 6) == 0);

    /* ---- peer management ---- */
    add_peer_rc = ESP_OK;
    CHECK(llgo_espnow_add_peer(mac1, NULL, 6, 0, 0) == ESP_OK);
    CHECK(last_peer.channel == 6 && !last_peer.encrypt && last_peer.lmk[0] == 0);
    uint8_t lmk[ESP_NOW_KEY_LEN];
    memset(lmk, 0x77, sizeof lmk);
    CHECK(llgo_espnow_add_peer(mac2, lmk, 11, 1, 1) == ESP_OK);
    CHECK(last_peer.encrypt && memcmp(last_peer.lmk, lmk, ESP_NOW_KEY_LEN) == 0);
    add_peer_rc = ESP_FAIL;
    CHECK(llgo_espnow_add_peer(mac1, NULL, 1, 0, 0) == ESP_FAIL);
    add_peer_rc = ESP_OK;

    CHECK(llgo_espnow_del_peer(mac1) == ESP_OK);
    CHECK(del_peer_calls == 1);
    del_peer_rc = ESP_FAIL;
    CHECK(llgo_espnow_del_peer(mac1) == ESP_FAIL);
    del_peer_rc = ESP_OK;

    peer_exists = 1;
    CHECK(llgo_espnow_peer_exists(mac1) == 1);
    peer_exists = 0;
    CHECK(llgo_espnow_peer_exists(mac1) == 0);

    peer_num_rc = ESP_OK;
    peer_total = 2; peer_enc = 1;
    CHECK(llgo_espnow_peer_num(&total, &enc) == ESP_OK);
    CHECK(total == 2 && enc == 1);
    peer_num_rc = ESP_FAIL;
    CHECK(llgo_espnow_peer_num(&total, &enc) == ESP_FAIL);
    peer_num_rc = ESP_OK;

    pmk_rc = ESP_OK;
    CHECK(llgo_espnow_set_pmk(lmk) == ESP_OK);
    pmk_rc = ESP_FAIL;
    CHECK(llgo_espnow_set_pmk(lmk) == ESP_FAIL);

    get_peer_rc = ESP_OK;
    CHECK(llgo_espnow_set_peer_key(mac1, lmk) == ESP_OK);
    CHECK(mod_peer_calls == 1 && last_peer.channel == 6);
    CHECK(memcmp(last_peer.lmk, lmk, ESP_NOW_KEY_LEN) == 0);
    mod_peer_rc = ESP_FAIL;
    CHECK(llgo_espnow_set_peer_key(mac1, lmk) == ESP_FAIL);
    get_peer_rc = ESP_FAIL;
    CHECK(llgo_espnow_set_peer_key(mac1, lmk) == ESP_FAIL);
    mod_peer_rc = ESP_OK;
    get_peer_rc = ESP_OK;

    set_channel_rc = ESP_OK;
    CHECK(llgo_espnow_set_channel(6) == ESP_OK);
    set_channel_rc = ESP_FAIL;
    CHECK(llgo_espnow_set_channel(6) == ESP_FAIL);

    memcpy(own_mac, mac2, 6);
    get_mac_rc = ESP_OK;
    uint8_t got[6] = {0};
    llgo_espnow_own_mac(got, 0);
    CHECK(memcmp(got, mac2, 6) == 0);
    get_mac_rc = ESP_FAIL;
    memset(got, 0x11, 6);
    llgo_espnow_own_mac(got, 0);
    for (int i = 0; i < 6; i++) CHECK(got[i] == 0);

    /* ---- event ring ---- */
    int32_t kind = 0, aux = 0, len = 0;
    uint8_t evmac[6] = {0};
    uint8_t evdata[ESP_NOW_MAX_DATA_LEN];
    CHECK(llgo_espnow_poll(&kind, evmac, &aux, evdata, &len) == 0);

    /* Receive with rx_ctrl and source address. */
    wifi_pkt_rx_ctrl_t rxc;
    memset(&rxc, 0, sizeof rxc);
    rxc.rssi = -42;
    esp_now_recv_info_t info;
    memset(&info, 0, sizeof info);
    info.src_addr = mac1;
    info.rx_ctrl = &rxc;
    uint8_t payload[4] = {1, 2, 3, 4};
    recv_cb(&info, payload, 4);
    CHECK(llgo_espnow_poll(&kind, evmac, &aux, evdata, &len) == 1);
    CHECK(kind == EN_EV_RECV && aux == -42 && len == 4);
    CHECK(memcmp(evmac, mac1, 6) == 0 && memcmp(evdata, payload, 4) == 0);

    /* Receive with NULL info/data: zero mac/rssi, length 0, and oversize
     * data is clamped to ESP_NOW_MAX_DATA_LEN. */
    recv_cb(NULL, NULL, -5);
    CHECK(llgo_espnow_poll(&kind, evmac, &aux, evdata, &len) == 1);
    CHECK(kind == EN_EV_RECV && aux == 0 && len == 0);
    for (int i = 0; i < 6; i++) CHECK(evmac[i] == 0);

    uint8_t big[ESP_NOW_MAX_DATA_LEN + 20];
    memset(big, 0xcd, sizeof big);
    esp_now_recv_info_t info2;
    memset(&info2, 0, sizeof info2);
    info2.src_addr = mac2;
    recv_cb(&info2, big, (int)sizeof big);
    CHECK(llgo_espnow_poll(&kind, evmac, &aux, evdata, &len) == 1);
    CHECK(len == ESP_NOW_MAX_DATA_LEN && evdata[0] == 0xcd);

    /* Send-done events with and without tx_info. */
    esp_now_send_info_t tx;
    memset(&tx, 0, sizeof tx);
    tx.des_addr = mac1;
    send_cb(&tx, 7);
    CHECK(llgo_espnow_poll(&kind, evmac, &aux, evdata, &len) == 1);
    CHECK(kind == EN_EV_SEND_DONE && aux == 7 && len == 0);
    CHECK(memcmp(evmac, mac1, 6) == 0);

    send_cb(NULL, 3);
    CHECK(llgo_espnow_poll(&kind, evmac, &aux, evdata, &len) == 1);
    CHECK(kind == EN_EV_SEND_DONE && aux == 3);
    for (int i = 0; i < 6; i++) CHECK(evmac[i] == 0);

    /* Fill the ring past capacity: extra events are dropped and reported
     * once through the overflow event. */
    for (int i = 0; i < EN_SLOTS + 3; i++) {
        recv_cb(&info, payload, 1);
    }
    for (int i = 0; i < EN_SLOTS; i++) {
        CHECK(llgo_espnow_poll(&kind, evmac, &aux, evdata, &len) == 1);
        CHECK(kind == EN_EV_RECV);
    }
    CHECK(llgo_espnow_poll(&kind, evmac, &aux, evdata, &len) == 1);
    CHECK(kind == EN_EV_OVERFLOW && aux == 3 && len == 0);
    CHECK(llgo_espnow_poll(&kind, evmac, &aux, evdata, &len) == 0);

    printf("espnow_glue_test ok\n");
    return 0;
}
