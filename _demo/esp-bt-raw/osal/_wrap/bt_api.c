/* NimBLE host API bridge for the bare-metal gates.
 *
 * The demo's Go code drives the BLE central flow through the flat entry
 * points at the bottom (llgo_ble_*); every host callback funnels into the
 * single llgo_bt_on_event Go export with (kind, a, b, data, len) so the Go
 * side stays free of NimBLE types.
 *
 * Flow (matches the bumble_peer.py peer: echo service FFF0/FFF1/FFF2 plus a
 * 128-bit pair, notifications mirror writes):
 *   sync (ble_hs_cfg.sync_cb)
 *     -> B2: llgo_ble_scan_start (active, 8s window) - each adv report is an
 *        event; the "llgo-peer" report is matched and remembered for B3
 *     -> B3: llgo_ble_connect   (ble_gap_connect to the remembered addr)
 *        CONNECT event
 *     -> B4: service discovery (ble_gattc_disc_all_svcs -> per-svc
 *        disc_all_chrs -> CCCD discovery on the notify characteristic),
 *        read FFF1, subscribe FFF2, write FFF1 echo, notification arrives.
 */
#include <stdint.h>
#include <stddef.h>
#include <string.h>

#include "soc/soc_caps.h"
#include "sdkconfig.h"
#include "esp_err.h"
#include "host/ble_hs.h"
#include "host/ble_gap.h"
#include "host/ble_gatt.h"
#include "os/os_mbuf.h"
#include "nimble/nimble_port.h"

/* ---- Go bridge (osal/bt.go //export) ---- */
extern void llgo_bt_on_event(int32_t kind, int32_t a, int32_t b, uint8_t *data, int32_t len);

/* bt_stack.c glue */
int nimble_port_freertos_init_shim(void (*fn)(void *));

/* event kinds */
#define EV_SYNC       1
#define EV_ADV        2
#define EV_CONNECTED  3
#define EV_DISCONNECT 4
#define EV_SVC        5
#define EV_CHR        6
#define EV_READ       7
#define EV_NOTIFY     8
#define EV_WRITE      9
#define EV_SCAN_DONE  10
#define EV_RESET      11

/* peer the gates track: the bumble_peer.py defaults */
static const char *peer_name = "llgo-peer";
static ble_addr_t peer_addr;
static int peer_found;

static uint16_t conn_handle;
static int conn_up;

static uint16_t chr_read_handle;   /* FFF1 */
static uint16_t chr_notify_handle; /* FFF2 */
static uint16_t cccd_handle;

/* forward decls for the gatt callback chain */
static int chr_cb(uint16_t conn, const struct ble_gatt_error *error,
                  const struct ble_gatt_chr *chr, void *arg);
static int dsc_cb(uint16_t conn, const struct ble_gatt_error *error,
                  uint16_t chr_val_handle, const struct ble_gatt_dsc *dsc, void *arg);
static int read_cb(uint16_t conn, const struct ble_gatt_error *error,
                   struct ble_gatt_attr *attr, void *arg);
static int write_cb(uint16_t conn, const struct ble_gatt_error *error,
                    struct ble_gatt_attr *attr, void *arg);

static int gap_event(struct ble_gap_event *event, void *arg);

static void host_task(void *param) {
    (void)param;
    nimble_port_run(); /* returns on nimble_port_stop */
    /* this build has no nimble_port_freertos_deinit machinery; the task
     * body just ends (the OSAL tombstone keeps identity queries honest). */
}


/* Flatten an os_mbuf chain into a static buffer for the Go bridge (read and
 * notify values are small; 128 bytes matches the peer's echo bound). */
static uint8_t value_flat[128];
static uint8_t *om_flat(struct os_mbuf *om, int32_t *len_out) {
    uint16_t n = om ? OS_MBUF_PKTLEN(om) : 0;
    if (n > sizeof(value_flat)) {
        n = sizeof(value_flat);
    }
    if (n) {
        os_mbuf_copydata(om, 0, n, value_flat);
    }
    *len_out = n;
    return value_flat;
}

/* ---- host callbacks ---- */

static void on_sync(void) {
    llgo_bt_on_event(EV_SYNC, 0, 0, NULL, 0);
}

static void on_reset(int reason) {
    llgo_bt_on_event(EV_RESET, reason, 0, NULL, 0);
}

static int gap_event(struct ble_gap_event *event, void *arg) {
    (void)arg;
    switch (event->type) {
    case BLE_GAP_EVENT_DISC: {
        struct ble_hs_adv_fields fields;
        int32_t matched = 0;
        if (ble_hs_adv_parse_fields(&fields, event->disc.data,
                                    event->disc.length_data) == 0 &&
            fields.name != NULL && fields.name_len > 0) {
            size_t n = fields.name_len < strlen(peer_name) ? fields.name_len : strlen(peer_name);
            if (memcmp(fields.name, peer_name, n) == 0 && fields.name_len >= strlen(peer_name)) {
                peer_addr = event->disc.addr;
                peer_found = 1;
                matched = 1;
            }
        }
        llgo_bt_on_event(EV_ADV, event->disc.rssi, matched,
                         (uint8_t *)event->disc.data,
                         event->disc.length_data);
        break;
    }
    case BLE_GAP_EVENT_DISC_COMPLETE:
        llgo_bt_on_event(EV_SCAN_DONE, 0, 0, NULL, 0);
        break;
    case BLE_GAP_EVENT_CONNECT:
        if (event->connect.status == 0) {
            conn_handle = event->connect.conn_handle;
            conn_up = 1;
            llgo_bt_on_event(EV_CONNECTED, event->connect.conn_handle, 0, NULL, 0);
        } else {
            conn_up = 0;
            llgo_bt_on_event(EV_DISCONNECT, event->connect.status, 0, NULL, 0);
        }
        break;
    case BLE_GAP_EVENT_DISCONNECT:
        conn_up = 0;
        llgo_bt_on_event(EV_DISCONNECT, event->disconnect.reason, 0, NULL, 0);
        break;
    case BLE_GAP_EVENT_NOTIFY_RX: {
        int32_t n = 0;
        uint8_t *p = om_flat(event->notify_rx.om, &n);
        llgo_bt_on_event(EV_NOTIFY, event->notify_rx.conn_handle, n, p, n);
        break;
    }
    default:
        break;
    }
    return 0;
}

/* ---- GATT discovery chain (gate B4) ---- */

static const ble_uuid_t *uuid_chr_echo = BLE_UUID16_DECLARE(0xFFF1);
static const ble_uuid_t *uuid_chr_notify = BLE_UUID16_DECLARE(0xFFF2);

/* Discovery is a strictly serial state machine: NimBLE keeps one GATT
 * procedure per pool slot (CONFIG_BT_NIMBLE_GATT_MAX_PROCS) and a procedure
 * started from another one's callback keeps that slot busy, so a
 * characteristic walk started per discovered service exhausts the pool
 * (ENOMEM on the descriptor walk). Services are collected first, then walked
 * one at a time. */
#define MAX_SVCS 12
static struct {
    uint16_t start;
    uint16_t end;
} svcs[MAX_SVCS];
static int svc_n;
static int svc_i;
static uint16_t dsc_pending_val;
static uint16_t dsc_pending_end;

static void next_svc_disc(uint16_t conn);

static int svc_cb(uint16_t conn, const struct ble_gatt_error *error,
                  const struct ble_gatt_svc *svc, void *arg) {
    (void)arg;
    if (error->status == BLE_HS_EDONE) {
        svc_i = 0;
        next_svc_disc(conn);
        return 0;
    }
    if (error->status != 0) {
        return 0;
    }
    if (svc_n < MAX_SVCS) {
        svcs[svc_n].start = svc->start_handle;
        svcs[svc_n].end = svc->end_handle;
        svc_n++;
    }
    llgo_bt_on_event(EV_SVC, svc->start_handle, svc->end_handle, NULL, 0);
    return 0;
}

static void next_svc_disc(uint16_t conn) {
    while (svc_i < svc_n) {
        int i = svc_i++;
        int rc = ble_gattc_disc_all_chrs(conn, svcs[i].start, svcs[i].end,
                                         chr_cb, (void *)(uintptr_t)svcs[i].end);
        if (rc == 0) {
            return;
        }
    }
}

static int chr_cb(uint16_t conn, const struct ble_gatt_error *error,
                  const struct ble_gatt_chr *chr, void *arg) {
    uint16_t svc_end = (uint16_t)(uintptr_t)arg;
    if (error->status == BLE_HS_EDONE) {
        if (dsc_pending_val != 0) {
            uint16_t val = dsc_pending_val;
            uint16_t end = dsc_pending_end;
            dsc_pending_val = 0;
            if (ble_gattc_disc_all_dscs(conn, val, end, dsc_cb, NULL) == 0) {
                return 0;
            }
        }
        next_svc_disc(conn);
        return 0;
    }
    if (error->status != 0) {
        return 0;
    }
    if (ble_uuid_cmp(&chr->uuid.u, uuid_chr_echo) == 0) {
        chr_read_handle = chr->val_handle;
        llgo_bt_on_event(EV_CHR, chr->val_handle, 1, NULL, 0);
    } else if (ble_uuid_cmp(&chr->uuid.u, uuid_chr_notify) == 0) {
        chr_notify_handle = chr->val_handle;
        llgo_bt_on_event(EV_CHR, chr->val_handle, 2, NULL, 0);
        dsc_pending_val = chr->val_handle;
        dsc_pending_end = svc_end;
    }
    return 0;
}

static int dsc_cb(uint16_t conn, const struct ble_gatt_error *error,
                  uint16_t chr_val_handle, const struct ble_gatt_dsc *dsc, void *arg) {
    (void)conn;
    (void)chr_val_handle;
    (void)arg;
    if (error->status != 0) {
        return 0;
    }
    static const ble_uuid16_t uuid_cccd = BLE_UUID16_INIT(0x2902);
    if (ble_uuid_cmp((const ble_uuid_t *)&dsc->uuid, &uuid_cccd.u) == 0) {
        cccd_handle = dsc->handle;
        llgo_bt_on_event(EV_CHR, dsc->handle, 3, NULL, 0);
    }
    return 0;
}

static int read_cb(uint16_t conn, const struct ble_gatt_error *error,
                   struct ble_gatt_attr *attr, void *arg) {
    (void)conn;
    (void)arg;
    if (error->status != 0 || attr == NULL) {
        llgo_bt_on_event(EV_READ, error ? error->status : -1, 0, NULL, 0);
        return 0;
    }
    int32_t n = 0;
    uint8_t *p = om_flat(attr->om, &n);
    llgo_bt_on_event(EV_READ, n, 0, p, n);
    return 0;
}

static int write_cb(uint16_t conn, const struct ble_gatt_error *error,
                    struct ble_gatt_attr *attr, void *arg) {
    (void)conn;
    (void)attr;
    (void)arg;
    llgo_bt_on_event(EV_WRITE, error ? error->status : -1, 0, NULL, 0);
    return 0;
}

/* ---- flat entry points (Go side) ---- */

int llgo_ble_host_start(void) {
    ble_hs_cfg.sync_cb = on_sync;
    ble_hs_cfg.reset_cb = on_reset;
    return nimble_port_freertos_init_shim(host_task);
}

int llgo_ble_scan_start(uint32_t itvl_ms, uint32_t window_ms) {
    struct ble_gap_disc_params params = {
        .itvl = (uint16_t)(itvl_ms * 1000 / 625),
        .window = (uint16_t)(window_ms * 1000 / 625),
        .filter_policy = 0,
        .limited = 0,
        .passive = 0,
        .filter_duplicates = 0,
    };
    peer_found = 0;
    uint8_t own_addr_type;
    int rc = ble_hs_id_infer_auto(0, &own_addr_type);
    if (rc != 0) return rc;
    return ble_gap_disc(own_addr_type, 8 * 1000 /* ms */, &params, gap_event, NULL);
}

int llgo_ble_scan_stop(void) { return ble_gap_disc_cancel(); }
int llgo_ble_peer_found(void) { return peer_found; }
void llgo_ble_peer_addr(uint8_t *out6) { memcpy(out6, peer_addr.val, 6); }
int llgo_ble_peer_addr_type(void) { return peer_addr.type; }

int llgo_ble_connect(void) {
    if (!peer_found) return -1;
    uint8_t own_addr_type;
    int rc = ble_hs_id_infer_auto(0, &own_addr_type);
    if (rc != 0) return rc;
    struct ble_gap_conn_params params = {
        .scan_itvl = 0x0040,
        .scan_window = 0x0030,
        .itvl_min = 30, /* 37.5 ms in 1.25 ms units */
        .itvl_max = 40,
        .latency = 0,
        .supervision_timeout = 400, /* 4 s in 10 ms units */
        .min_ce_len = 0x0010,
        .max_ce_len = 0x0300,
    };
    return ble_gap_connect(own_addr_type, &peer_addr, 0, &params, gap_event, NULL);
}

int llgo_ble_conn_handle(void) { return conn_up ? (int)conn_handle : -1; }

int llgo_ble_disc_services(void) {
    if (!conn_up) return -1;
    return ble_gattc_disc_all_svcs(conn_handle, svc_cb, NULL);
}

int llgo_ble_read_echo(void) {
    if (!conn_up || !chr_read_handle) return -1;
    return ble_gattc_read(conn_handle, chr_read_handle, read_cb, NULL);
}

int llgo_ble_write_echo(const uint8_t *val, int len) {
    if (!conn_up || !chr_read_handle) return -1;
    return ble_gattc_write_flat(conn_handle, chr_read_handle, val, (uint16_t)len, write_cb, NULL);
}

int llgo_ble_subscribe(int onoff) {
    if (!conn_up || !chr_notify_handle || !cccd_handle) return -1;
    uint16_t cccd = onoff ? 0x0001 : 0x0000;
    return ble_gattc_write_flat(conn_handle, cccd_handle,
                                (const uint8_t *)&cccd, 2, write_cb, NULL);
}

int llgo_ble_disconnect(void) {
    if (!conn_up) return -1;
    return ble_gap_terminate(conn_handle, BLE_ERR_REM_USER_CONN_TERM);
}

/* host sync query for gate B1 (0=unsynced) */
int llgo_ble_synced(void) { return ble_hs_synced(); }

/* gate B4 state probes */
int llgo_ble_read_handle(void) { return chr_read_handle; }
int llgo_ble_notify_handle(void) { return chr_notify_handle; }
int llgo_ble_cccd_handle(void) { return cccd_handle; }
