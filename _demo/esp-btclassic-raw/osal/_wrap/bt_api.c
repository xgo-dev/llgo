/* Bluedroid classic (SPP) bridge for the bare-metal gates.
 *
 * The demo's Go code drives the SPP server flow through the flat entry
 * points at the bottom (llgo_btc_*); every host callback funnels into the
 * single llgo_bt_on_event Go export with (kind, a, b, data, len), and SPP
 * received records travel in the mailbox as EV_SPP_RX events (btPost copies
 * the bytes), so delivery is exactly-once and ordered.
 *
 * Flow (matches bumble_classic_peer.py's spp profile):
 *   C1  controller init (CLASSIC_BT) + enable + esp_bluedroid_init/enable
 *       (synchronous in IDF v6: enable parks on a future the BTC task
 *       completes) + GAP callback registration -> stack up
 *   C2  device name + discoverable scan mode + esp_spp_enhanced_init +
 *       esp_spp_start_srv -> INIT/START events
 *   C3  the peer pages in: ACL connect, SDP discovery, RFCOMM setup ->
 *       SRV_OPEN event with the peer address
 *   C4  esp_spp_write records (the peer verifies the byte pattern), the
 *       peer's records arrive as RX events, the peer closes -> CLOSE
 *       event; ACL teardown lands in the GAP callback.
 *
 * Everything in here runs on the calling task (goroutine) or on the BTC
 * task (callbacks) - no ISR context anywhere on this path, so the OSAL's
 * plain blocking primitives are safe.
 */
#include <stdint.h>
#include <stddef.h>
#include <string.h>
#include <stdio.h>

#include "soc/soc_caps.h"
#include "sdkconfig.h"
#include "esp_err.h"
#include "esp_bt.h"
#include "esp_bt_main.h"
#include "esp_bt_device.h"
#include "esp_gap_bt_api.h"
#include "esp_spp_api.h"
#include "private/esp_coexist_internal.h" /* coex arm (see init) */

/* ---- Go bridge (osal/bt.go //export) ---- */
extern void llgo_bt_on_event(int32_t kind, int32_t a, int32_t b, uint8_t *data, int32_t len);

/* bt_stack.c glue */
int llgo_bt_classic_init(void);

/* event kinds (mirrored in osal/bt.go) */
#define EV_STACK_UP  12
#define EV_SPP_INIT  13
#define EV_SPP_START 14
#define EV_SPP_OPEN  15
#define EV_SPP_RX    16
#define EV_SPP_CLOSE 17
#define EV_ACL_DISC  18
#define EV_SPP_CONG  19

/* ---- received-record telemetry: the records themselves travel through the
 * Go event mailbox (EV_SPP_RX, btPost copies them), so delivery is
 * exactly-once and ordered without a polling race against the BTC task.
 * Only the byte count stays here, produced where the record arrives. */
static volatile uint32_t s_rx_total; /* bytes the peer sent */

/* ---- Bluedroid callbacks (all BTC task context) ---- */

static volatile int32_t s_acl_links;

static void spp_cb(esp_spp_cb_event_t event, esp_spp_cb_param_t *param) {
    switch (event) {
    case ESP_SPP_INIT_EVT:
        llgo_bt_on_event(EV_SPP_INIT, (int32_t)param->init.status, 0, NULL, 0);
        break;
    case ESP_SPP_START_EVT: /* server listening: scn in b */
        llgo_bt_on_event(EV_SPP_START, (int32_t)param->start.status,
                         (int32_t)param->start.scn, NULL, 0);
        break;
    case ESP_SPP_SRV_OPEN_EVT: /* peer connected: peer address attached */
        llgo_bt_on_event(EV_SPP_OPEN, (int32_t)param->srv_open.handle,
                         (int32_t)param->srv_open.status,
                         param->srv_open.rem_bda, 6);
        break;
    case ESP_SPP_CLOSE_EVT: /* b: async flag (1 = peer initiated) */
        llgo_bt_on_event(EV_SPP_CLOSE, (int32_t)param->close.handle,
                         param->close.async ? 1 : 0, NULL, 0);
        break;
    case ESP_SPP_CONG_EVT:
        llgo_bt_on_event(EV_SPP_CONG, (int32_t)param->cong.handle,
                         param->cong.cong ? 1 : 0, NULL, 0);
        break;
    case ESP_SPP_DATA_IND_EVT: {
        static uint32_t s_rx_events;
        if (s_rx_events < 3 || s_rx_events % 10 == 0) {
            printf("btc: DATA_IND n=%u len=%u\n", s_rx_events,
                   (unsigned)param->data_ind.len);
        }
        s_rx_events++;
        s_rx_total += param->data_ind.len;
        llgo_bt_on_event(EV_SPP_RX, (int32_t)param->data_ind.handle,
                         (int32_t)param->data_ind.len,
                         param->data_ind.data, (int32_t)param->data_ind.len);
        break;
    }
    case ESP_SPP_WRITE_EVT:
        /* TX drain report; esp_spp_write's return code is the flow answer */
        break;
    default:
        break;
    }
}

static void gap_cb(esp_bt_gap_cb_event_t event, esp_bt_gap_cb_param_t *param) {
    switch (event) {
    case ESP_BT_GAP_ACL_CONN_CMPL_STAT_EVT:
        s_acl_links++;
        break;
    case ESP_BT_GAP_ACL_DISCONN_CMPL_STAT_EVT:
        if (s_acl_links > 0) {
            s_acl_links--;
        }
        llgo_bt_on_event(EV_ACL_DISC, (int32_t)param->acl_disconn_cmpl_stat.reason,
                         (int32_t)param->acl_disconn_cmpl_stat.handle, NULL, 0);
        break;
    default:
        break;
    }
}

/* ---- flat entry points (Go side) ---- */

static volatile int32_t s_stack_up;

int32_t llgo_btc_stack_up(void) { return s_stack_up; }
int32_t llgo_btc_acl_links(void) { return s_acl_links; }

/* Full classic bring-up: the pkg/esp/bt glue's proven sequence, minus NVS
 * (this build has no NVS; the stack's link-key store falls back to memory,
 * which a no-bonding demo does not need) - the fallback is the stack's own
 * btc_config path (config_new fails on the uninitialized NVS shim and
 * btc_config keeps an empty in-memory config). */
int llgo_bt_classic_init(void) {
    esp_err_t err;
    /* Arm coexist first - the same pitfall the BLE round hit (its REPORT
     * §3-6): the controller's coex_core_request dispatches through the ROM
     * coexist hw-timer table, which only coex_pre_init/coex_init (libcoexist,
     * fed by the adapter table the library itself exports) fill in. Without
     * this the enable path load-faults in coex_core_request. */
    {
        extern coex_adapter_funcs_t g_coex_adapter_funcs;
        int rc_adp = esp_coex_adapter_register(&g_coex_adapter_funcs);
        int rc_pre = coex_pre_init();
        int rc_cx = coex_init();
        printf("btc: coex arm adp=%d pre=%d init=%d\n", rc_adp, rc_pre, rc_cx);
    }
    esp_bt_controller_config_t cfg = BT_CONTROLLER_INIT_CONFIG_DEFAULT();
    err = esp_bt_controller_init(&cfg);
    if (err != ESP_OK) {
        printf("btc: controller init failed rc=%d\n", (int)err);
        return err;
    }
    /* BR_EDR_ONLY controller config: the mode effective value already is
     * CLASSIC_BT (BTDM_CONTROLLER_MODE_EFF), pass it explicitly anyway. */
    err = esp_bt_controller_enable(ESP_BT_MODE_CLASSIC_BT);
    if (err != ESP_OK) {
        printf("btc: controller enable failed rc=%d\n", (int)err);
        return err;
    }
    err = esp_bluedroid_init();
    if (err != ESP_OK) {
        printf("btc: bluedroid init failed rc=%d\n", (int)err);
        return err;
    }
    /* Synchronous in IDF v6: parks on a future the BTC task completes. The
     * calling goroutine parks in the OSAL semaphore; the BTC/BTU/HCI tasks
     * (goroutines) run their bring-up work. */
    err = esp_bluedroid_enable();
    if (err != ESP_OK) {
        printf("btc: bluedroid enable failed rc=%d\n", (int)err);
        return err;
    }
    err = esp_bt_gap_register_callback(gap_cb);
    if (err != ESP_OK) {
        printf("btc: gap register failed rc=%d\n", (int)err);
        return err;
    }
    s_stack_up = 1;
    llgo_bt_on_event(EV_STACK_UP, 0, 0, NULL, 0);
    return ESP_OK;
}

static char s_dev_name[ESP_BT_GAP_MAX_BDNAME_LEN + 1]; /* async-read storage */

int llgo_btc_set_name(const uint8_t *name, int len) {
    if (!s_stack_up) return -100;
    if (len < 0) len = 0;
    if (len > ESP_BT_GAP_MAX_BDNAME_LEN) len = ESP_BT_GAP_MAX_BDNAME_LEN;
    memcpy(s_dev_name, name, (size_t)len);
    s_dev_name[len] = '\0';
    return esp_bt_gap_set_device_name(s_dev_name);
}

int llgo_btc_set_discoverable(int onoff) {
    if (!s_stack_up) return -100;
    if (onoff) {
        return esp_bt_gap_set_scan_mode(ESP_BT_CONNECTABLE,
                                        ESP_BT_GENERAL_DISCOVERABLE);
    }
    return esp_bt_gap_set_scan_mode(ESP_BT_NON_CONNECTABLE,
                                    ESP_BT_NON_DISCOVERABLE);
}

static volatile int32_t s_spp_up;
static volatile uint32_t s_srv_handle; /* the listening server's handle */

int llgo_btc_spp_listen(int scn) {
    if (!s_stack_up) return -100;
    esp_err_t err;
    if ((err = esp_spp_register_callback(spp_cb)) != ESP_OK) {
        return err;
    }
    esp_spp_cfg_t cfg = {
        .mode = ESP_SPP_MODE_CB,       /* records land in the data ring */
        .enable_l2cap_ertm = true,     /* v6.3 default transport */
        .tx_buffer_size = ESP_SPP_DEFAULT_TX_BUFFER_SIZE,
    };
    err = esp_spp_enhanced_init(&cfg);
    if (err != ESP_OK) {
        return err;
    }
    s_spp_up = 1;
    return esp_spp_start_srv(ESP_SPP_SEC_NONE, ESP_SPP_ROLE_SLAVE, scn,
                             "llgo-classic-spp");
}

int llgo_btc_spp_write(uint32_t handle, const uint8_t *data, int len) {
    /* v6.3 esp_spp_write copies the whole buffer into the profile's TX
     * ringbuffer before returning; the raw return code is the flow answer. */
    return esp_spp_write(handle, (int)len, (uint8_t *)data);
}

int llgo_btc_spp_disconnect(uint32_t handle) {
    return esp_spp_disconnect(handle);
}

/* retired with the slot ring: records travel through the mailbox as RX
 * events; the Go side no longer polls this. Zero-return keeps the ABI. */
int llgo_btc_spp_read(uint8_t *out, int cap, uint32_t *handle_out, uint32_t *drop_out) {
    (void)out; (void)cap; (void)handle_out;
    if (drop_out) *drop_out = 0;
    return 0;
}

uint32_t llgo_btc_rx_total(void) { return s_rx_total; }
