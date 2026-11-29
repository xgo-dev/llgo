/* Bluedroid classic (SPP) bridge for the bare-metal gates.
 *
 * The demo's Go code drives the SPP server flow through the flat entry
 * points at the bottom (llgo_btc_*); every host callback funnels into the
 * single llgo_bt_on_event Go export with (kind, a, b, data, len), and SPP
 * received records land in a small slot ring (the pkg/esp/bt glue's proven
 * shape) that llgo_btc_spp_read drains from Go.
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
 *       peer's records land in the data ring, the peer closes -> CLOSE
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

/* ---- Go bridge (osal/bt.go //export) ---- */
extern void llgo_bt_on_event(int32_t kind, int32_t a, int32_t b, uint8_t *data, int32_t len);
extern void llgo_osal_crit_enter(void);
extern void llgo_osal_crit_exit(void);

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

/* ---- SPP received-record ring (8 x 1KiB, producer BTC task, consumer Go)
 * The producer scans from its own cursor (no lock on the hot path); a slot
 * in use is skipped and counted, and the count reaches Go with the read. */

#define SPP_DATA_SLOTS 8
#define SPP_DATA_CAP   1024

typedef struct {
    volatile uint32_t used;
    uint32_t handle;
    uint32_t len;
    uint8_t data[SPP_DATA_CAP];
} spp_data_slot_t;

static spp_data_slot_t s_data[SPP_DATA_SLOTS];
static volatile uint32_t s_data_alloc; /* producer cursor */
static volatile uint32_t s_data_drop;  /* producer-owned overflow count */
static volatile uint32_t s_rx_total;   /* bytes the peer sent */

static void data_push(uint32_t handle, uint16_t len, const uint8_t *data) {
    if (len > SPP_DATA_CAP) {
        len = SPP_DATA_CAP;
    }
    s_rx_total += len;
    for (uint32_t i = 0; i < SPP_DATA_SLOTS; i++) {
        spp_data_slot_t *s = &s_data[(s_data_alloc + i) % SPP_DATA_SLOTS];
        /* rv32 has no lock-free 4-byte atomics in this target: the used-flag
         * transitions run under the OSAL critical section (single hart,
         * interrupts suppressed) - same exclusion the Go poll side gets by
         * being non-preemptive between its own checks. */
        llgo_osal_crit_enter();
        if (s->used) {
            llgo_osal_crit_exit();
            continue;
        }
        s->handle = handle;
        s->len = (uint32_t)len;
        memcpy(s->data, data, (size_t)len);
        s->used = 1;
        s_data_alloc = (s_data_alloc + i + 1) % SPP_DATA_SLOTS;
        llgo_osal_crit_exit();
        return;
    }
    s_data_drop++; /* producer-owned; overflow edges report the count */
}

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
    case ESP_SPP_DATA_IND_EVT:
        data_push(param->data_ind.handle, param->data_ind.len,
                  param->data_ind.data);
        break;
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

/* Drain one record out of the data ring. Returns the record length, 0 when
 * empty; *drop_out carries the producer's drop count (overflow telemetry). */
int llgo_btc_spp_read(uint8_t *out, int cap, uint32_t *handle_out, uint32_t *drop_out) {
    for (uint32_t i = 0; i < SPP_DATA_SLOTS; i++) {
        spp_data_slot_t *s = &s_data[i];
        llgo_osal_crit_enter();
        if (!s->used) {
            llgo_osal_crit_exit();
            continue;
        }
        uint32_t n = s->len < (uint32_t)cap ? s->len : (uint32_t)cap;
        memcpy(out, s->data, n);
        if (handle_out) *handle_out = s->handle;
        s->used = 0;
        if (drop_out) *drop_out = s_data_drop;
        llgo_osal_crit_exit();
        return (int)n;
    }
    if (drop_out) *drop_out = s_data_drop;
    return 0;
}

uint32_t llgo_btc_rx_total(void) { return s_rx_total; }
