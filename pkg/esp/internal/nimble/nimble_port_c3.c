//go:build llgo && baremetal && (esp32c3flash || esp32s3)

#if defined(__riscv) || defined(__XTENSA__)
/* Bare-metal NimBLE port & ESP32-C3 VHCI transport bridge.
 *
 * Implements:
 *   - nimble_platform_mem_{malloc,calloc,free} backed by bt_arena.c
 *   - ble_transport_to_ll_{cmd,acl}_impl / ble_transport_ll_{init,deinit}
 *   - VHCI callbacks bridging libbtdm_app_flash.a <-> NimBLE host
 *   - nimble_port_{init,deinit,run,stop,get_dflt_eventq}
 *   - nimble_port_freertos_{init,deinit} running the host loop on an llgo fiber
 *   - NVS-backed NimBLE bond/CCCD store (ble_store_config.c + ble_store_nvs.c)
 */

#include <stdint.h>
#include <stdbool.h>
#include <stddef.h>
#include <string.h>
#include <stdio.h>

#include "sdkconfig.h"
#include "freertos/FreeRTOS.h"
#include "esp_err.h"
#include "esp_bt.h"
#include "esp_nimble_mem.h"
#include "esp_nimble_hci.h"
#include "os/os.h"
#include "os/os_mbuf.h"
#include "nimble/hci_common.h"
#include "nimble/transport.h"
#include "nimble/nimble_npl.h"
#include "nimble/nimble_port.h"
#include "nimble/nimble_port_freertos.h"
#include "host/ble_hs.h"
#include "services/gap/ble_svc_gap.h"
#include "services/gatt/ble_svc_gatt.h"
#include "store/config/ble_store_config.h"

extern void *llgo_bt_malloc(size_t size);
extern void *llgo_bt_calloc(size_t n, size_t size);
extern void *llgo_bt_realloc(void *ptr, size_t new_size);
extern void llgo_bt_free(void *ptr);
extern int32_t espradio_task_create_pinned_to_core(void *task_func, const char *name,
    uint32_t stack_depth, void *param, uint32_t prio, void *task_handle, uint32_t core_id);
extern void espradio_task_yield_go(void);
extern void os_mempool_module_init(void);
extern int os_msys_buf_alloc(void);
extern void os_msys_init(void);
extern void os_msys_buf_free(void);
extern void ble_hs_deinit(void);
extern esp_err_t ble_buf_alloc(void);
extern void ble_buf_free(void);
extern void ble_transport_init(void);
extern void ble_transport_deinit(void);
extern void ble_transport_hs_init(void);
extern void llgo_bt_arena_stats(uint32_t *used, uint32_t *cap);

/* ---- NimBLE heap hooks (all routed into bt_arena) ---- */
void *nimble_platform_mem_malloc(size_t size) { return llgo_bt_malloc(size); }
void *nimble_platform_mem_calloc(size_t n, size_t size) { return llgo_bt_calloc(n, size); }
void *nimble_platform_mem_realloc(void *ptr, size_t size) { return llgo_bt_realloc(ptr, size); }
void nimble_platform_mem_free(void *ptr) { llgo_bt_free(ptr); }

void *bt_osi_mem_malloc(size_t size) { return llgo_bt_malloc(size); }
void *bt_osi_mem_calloc(size_t n, size_t size) { return llgo_bt_calloc(n, size); }
void *bt_osi_mem_malloc_internal(size_t size) { return llgo_bt_malloc(size); }
void *bt_osi_mem_calloc_internal(size_t n, size_t size) { return llgo_bt_calloc(n, size); }
void bt_osi_mem_free(void *ptr) { llgo_bt_free(ptr); }
void bt_osi_mem_free_internal(void *ptr) { llgo_bt_free(ptr); }

/* ---- VHCI <-> NimBLE transport bridge ---- */
#define BLE_HCI_UART_H4_NONE 0x00
#define BLE_HCI_UART_H4_CMD  0x01
#define BLE_HCI_UART_H4_ACL  0x02
#define BLE_HCI_UART_H4_EVT  0x04

static struct ble_npl_sem s_vhci_tx_sem;
static uint8_t s_vhci_inited;
static uint8_t s_acl_tx_buf[MYNEWT_VAL(BLE_TRANSPORT_ACL_SIZE) + 1];

static void vhci_host_send_avail_cb(void) {
    ble_npl_sem_release(&s_vhci_tx_sem);
}

static int vhci_host_recv_cb(uint8_t *data, uint16_t len) {
    if (!data || len < 2u) return 0;
    uint8_t h4_type = data[0];
    uint8_t *payload = data + 1;
    uint16_t plen = (uint16_t)(len - 1u);

    if (h4_type == BLE_HCI_UART_H4_EVT) {
        if (plen < 2u) return 0;
        bool discardable = (payload[0] == BLE_HCI_EVCODE_LE_META &&
                            plen >= 3u &&
                            (payload[2] == BLE_HCI_LE_SUBEV_ADV_RPT ||
                             payload[2] == BLE_HCI_LE_SUBEV_EXT_ADV_RPT));
        uint8_t *ev = (uint8_t *)ble_transport_alloc_evt(discardable ? 1 : 0);
        if (!ev) {
            return 0;
        }
        uint16_t copy_len = plen;
        if (copy_len > MYNEWT_VAL(BLE_TRANSPORT_EVT_SIZE)) {
            copy_len = MYNEWT_VAL(BLE_TRANSPORT_EVT_SIZE);
        }
        memcpy(ev, payload, copy_len);
        return ble_transport_to_hs_evt(ev);
    }

    if (h4_type == BLE_HCI_UART_H4_ACL) {
        if (plen < BLE_HCI_DATA_HDR_SZ || plen > MYNEWT_VAL(BLE_TRANSPORT_ACL_SIZE)) {
            return 0;
        }
        struct os_mbuf *om = ble_transport_alloc_acl_from_ll();
        if (!om) {
            return 0;
        }
        if (os_mbuf_append(om, payload, plen) != 0) {
            os_mbuf_free_chain(om);
            return 0;
        }
        return ble_transport_to_hs_acl(om);
    }
    return 0;
}

static const esp_vhci_host_callback_t s_vhci_cb = {
    .notify_host_send_available = vhci_host_send_avail_cb,
    .notify_host_recv = vhci_host_recv_cb,
};

esp_err_t esp_nimble_hci_init(void) {
    if (s_vhci_inited) return ESP_OK;
    ble_npl_sem_init(&s_vhci_tx_sem, 1);
    esp_err_t rc = esp_vhci_host_register_callback(&s_vhci_cb);
    if (rc != ESP_OK) return rc;
    s_vhci_inited = 1;
    return ESP_OK;
}

esp_err_t esp_nimble_hci_deinit(void) {
    if (!s_vhci_inited) return ESP_OK;
    ble_npl_sem_deinit(&s_vhci_tx_sem);
    s_vhci_inited = 0;
    return ESP_OK;
}

int ble_hci_trans_hs_cmd_tx(uint8_t *cmd) {
    if (!cmd) return BLE_HS_EINVAL;
    /* On ESP32-C3 (!SOC_ESP_NIMBLE_CONTROLLER && CONFIG_BT_CONTROLLER_ENABLED),
     * ble_hs_hci_cmd_send() leaves cmd[0] reserved for the H4 packet type and
     * writes {opcode_lo, opcode_hi, param_len, params...} starting at cmd[1]. */
    cmd[0] = BLE_HCI_UART_H4_CMD;
    uint16_t len = (uint16_t)(1u + 3u + cmd[3]);

    int rc = 0;
    if (esp_vhci_host_check_send_available() ||
        ble_npl_sem_pend(&s_vhci_tx_sem, ble_npl_time_ms_to_ticks32(2000)) == BLE_NPL_OK) {
        (void)ble_npl_sem_pend(&s_vhci_tx_sem, 0);
        esp_vhci_host_send_packet(cmd, len);
    } else {
        rc = BLE_HS_ETIMEOUT_HCI;
    }
    ble_transport_free(cmd);
    return rc;
}

int ble_hci_trans_hs_acl_tx(struct os_mbuf *om) {
    if (!om) return 0;
    uint16_t pkt_len = OS_MBUF_PKTLEN(om);
    if (pkt_len == 0u || pkt_len > MYNEWT_VAL(BLE_TRANSPORT_ACL_SIZE)) {
        os_mbuf_free_chain(om);
        return 0;
    }
    s_acl_tx_buf[0] = BLE_HCI_UART_H4_ACL;
    os_mbuf_copydata(om, 0, pkt_len, &s_acl_tx_buf[1]);

    int rc = 0;
    if (esp_vhci_host_check_send_available() ||
        ble_npl_sem_pend(&s_vhci_tx_sem, ble_npl_time_ms_to_ticks32(2000)) == BLE_NPL_OK) {
        (void)ble_npl_sem_pend(&s_vhci_tx_sem, 0);
        esp_vhci_host_send_packet(s_acl_tx_buf, (uint16_t)(pkt_len + 1u));
    } else {
        rc = BLE_HS_ETIMEOUT_HCI;
    }
    os_mbuf_free_chain(om);
    return rc;
}

int ble_transport_to_ll_cmd_impl(void *buf) {
    return ble_hci_trans_hs_cmd_tx((uint8_t *)buf);
}

int ble_transport_to_ll_acl_impl(struct os_mbuf *om) {
    return ble_hci_trans_hs_acl_tx(om);
}

void ble_transport_ll_init(void) {}
void ble_transport_ll_deinit(void) {}

/* ---- NimBLE port lifecycle ---- */
static struct ble_npl_eventq s_dflt_evq;
static struct ble_npl_sem s_stop_sem;
static struct ble_npl_sem s_exit_sem;
static struct ble_npl_event s_stop_ev;
static struct ble_hs_stop_listener s_stop_listener;
static volatile uint8_t s_host_running;
static uint8_t s_port_inited;

struct ble_npl_eventq *nimble_port_get_dflt_eventq(void) {
    return &s_dflt_evq;
}

static void stop_cb(int status, void *arg) {
    (void)status; (void)arg;
    ble_npl_sem_release(&s_stop_sem);
}

static void stop_ev_fn(struct ble_npl_event *ev) {
    (void)ev;
    int rc = ble_hs_stop(&s_stop_listener, stop_cb, NULL);
    if (rc != 0) {
        ble_npl_sem_release(&s_stop_sem);
    }
}

esp_err_t nimble_port_init(void) {
    if (s_port_inited) return ESP_OK;

    esp_bt_controller_config_t bt_cfg = BT_CONTROLLER_INIT_CONFIG_DEFAULT();
    /* Controller sleep: BTDM sleep mode 1 with the main XTAL as the 1 MHz
     * low-power clock. The controller sleeps between BLE events; the OSI
     * sleep callbacks in btdm_c3.c/btdm_s3.c run the host-side handshake
     * (wake-up timer, NoLightSleep lock, PHY power). */
    bt_cfg.sleep_mode = ESP_BT_SLEEP_MODE_1;
    bt_cfg.sleep_clock = ESP_BT_SLEEP_CLOCK_MAIN_XTAL;
    esp_err_t rc = esp_bt_controller_init(&bt_cfg);
    if (rc != ESP_OK) return rc;

    rc = esp_bt_controller_enable(ESP_BT_MODE_BLE);
    if (rc != ESP_OK) {
        esp_bt_controller_deinit();
        return rc;
    }

    ble_npl_eventq_init(&s_dflt_evq);
    ble_npl_sem_init(&s_stop_sem, 0);
    ble_npl_sem_init(&s_exit_sem, 0);
    ble_npl_event_init(&s_stop_ev, stop_ev_fn, NULL);

    os_mempool_module_init();
    if (os_msys_buf_alloc() != 0) {
        rc = ESP_ERR_NO_MEM;
        goto fail_ctrl;
    }
    os_msys_init();
    if (ble_buf_alloc() != ESP_OK) {
        rc = ESP_ERR_NO_MEM;
        goto fail_msys;
    }
    ble_transport_init();
    ble_transport_hs_init();

    rc = esp_nimble_hci_init();
    if (rc != ESP_OK) {
        goto fail_transport;
    }

    ble_svc_gap_init();
    ble_svc_gatt_init();

    /* Install the NVS-backed bond/CCCD store callbacks and restore any keys
     * persisted by a previous boot before the host starts. Deferred to
     * llgo_nimble_store_config_init so the Go host subscription is installed
     * before the allocation-heavy store step runs. */
    s_port_inited = 1;
    return ESP_OK;

fail_transport:
    ble_transport_deinit();
    ble_buf_free();
fail_msys:
    os_msys_buf_free();
fail_ctrl:
    ble_npl_sem_deinit(&s_exit_sem);
    ble_npl_sem_deinit(&s_stop_sem);
    ble_npl_eventq_deinit(&s_dflt_evq);
    esp_bt_controller_disable();
    esp_bt_controller_deinit();
    return rc;
}

void llgo_nimble_store_config_init(void)
{
    ble_store_config_init();
}

void nimble_port_run(void) {
    s_host_running = 1;
    while (s_host_running) {
        struct ble_npl_event *ev = ble_npl_eventq_get(&s_dflt_evq, ble_npl_time_ms_to_ticks32(10));
        if (ev) {
            ble_npl_event_run(ev);
        }
    }
    ble_npl_sem_release(&s_exit_sem);
}

int nimble_port_stop(void) {
    if (!s_host_running) return 0;
    ble_npl_eventq_put(&s_dflt_evq, &s_stop_ev);
    ble_npl_sem_pend(&s_stop_sem, ble_npl_time_ms_to_ticks32(2000));
    s_host_running = 0;
    ble_npl_sem_pend(&s_exit_sem, ble_npl_time_ms_to_ticks32(1000));
    return 0;
}

esp_err_t nimble_port_deinit(void) {
    if (!s_port_inited) return ESP_OK;
    /* Stop controller before freeing NimBLE pools so VHCI RX callbacks cannot
     * touch freed mbufs or event queues. */
    esp_bt_controller_disable();
    esp_nimble_hci_deinit();
    ble_hs_deinit();
    ble_transport_deinit();
    ble_buf_free();
    os_msys_buf_free();
    ble_npl_sem_deinit(&s_exit_sem);
    ble_npl_sem_deinit(&s_stop_sem);
    ble_npl_eventq_deinit(&s_dflt_evq);
    esp_bt_controller_deinit();
    s_port_inited = 0;
    return ESP_OK;
}

esp_err_t nimble_port_freertos_init(nimble_host_task_fn_t host_task_fn) {
    if (!host_task_fn) return ESP_ERR_INVALID_ARG;
#if defined(__XTENSA__)
    const uint32_t host_stack = 16384u;
#else
    const uint32_t host_stack = 4096u;
#endif
    int ok = (int)espradio_task_create_pinned_to_core(
        (void *)host_task_fn, "nimble_host", host_stack, NULL, 5, NULL, 0);
    return ok ? ESP_OK : ESP_ERR_NO_MEM;
}

esp_err_t nimble_port_freertos_deinit(void) {
    return ESP_OK;
}

#endif /* __riscv */
