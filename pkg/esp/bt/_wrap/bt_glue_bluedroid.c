/* Thin C glue between llgo-compiled Go code and the ESP-IDF Bluedroid
 * classic Bluetooth stack (SPP server data channel + lifecycle events).
 *
 * This file is a TEMPLATE: copy it into your project's main component so the
 * IDF build compiles it there (the llgo package never builds C code). Two
 * integration recipes - copy-into-main or CMake-reference - and the boundary
 * rules this glue implements are documented in pkg/esp/README.md.
 *
 * Rules that keep the llgo fiber runtime safe on the other side of the
 * boundary:
 *   (1) integer-and-pointer-only signatures - no float values cross the
 *       Go<->C link (see the _demo/esp-idf-bt host/make-artifact.sh
 *       float-ABI step);
 *   (2) no large stack buffers: Go goroutines run on small fiber stacks, and
 *       the BTC task's callback stack is IDF's own - bulk data (received SPP
 *       payloads) lives in the static slot ring below, never on either stack;
 *   (3) BT_CONTROLLER_INIT_CONFIG_DEFAULT() and the esp_spp_cfg_t record stay
 *       here: the macro embeds dozens of Kconfig constants and the cfg embeds
 *       IDF enums that Go cannot spell;
 *   (4) events never call back into Go. Bluedroid profile callbacks run on
 *       the BTC task and the llgo fiber scheduler is single-task global
 *       state - an entry from a second FreeRTOS task would corrupt it. The
 *       callbacks only copy into the mailboxes below; Go polls the ctrl ring
 *       paced by vTaskDelay(1) and pulls data records with llgo_bt_spp_read.
 *
 * Mailbox layout (the two rings are independent, so a ctrl flood never
 * back-pressures data and vice versa):
 *
 *   ctrl ring   8 slots x {kind, status, handle, aux, addr[6]} - lifecycle
 *               events, SPSC: the BTC task pushes (s_ctrl_head), the Go
 *               poller pops (s_ctrl_tail), each side touches only its own
 *               index; drop counter is producer-owned.
 *   data ring   8 slots x {handle, len, used, data[1024]} - received SPP
 *               records; the BTC task fills free slots (s_data_alloc hint is
 *               producer-owned), the consumer clears the used flag after
 *               copying out. `used` is the only flag two sides touch: the
 *               producer stores 1 after the payload, the consumer stores 0
 *               after the copy - release/acquire orders make that a lock-free
 *               SPSC hand-off per slot. An overflowing ring increments the
 *               drop counter; the loss is reported once through the ctrl
 *               ring's EvOverflow edge (counters are monotonic, the Go poller
 *               keeps its seen-snapshot).
 *
 * No C->Go trampoline exists anywhere in this file, and no RV32/RISC-V
 * read-modify-write on shared flags: every shared word is written by exactly
 * one side (single-writer counters, per-slot flag hand-off), the only
 * cross-checkable state.
 *
 * Outside an ESP-IDF build the whole body compiles away, so stray globbing
 * (hosted builds, IDE tasks, over-broad CMake file lists) stays harmless.
 */

#if defined(ESP_PLATFORM)

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "esp_bt.h"
#include "esp_bt_main.h"
#include "esp_gap_bt_api.h"
#include "esp_spp_api.h"
#include "esp_timer.h"
#include "nvs_flash.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"

#if !CONFIG_BT_BLUEDROID_ENABLED || !CONFIG_BT_CLASSIC_ENABLED || \
    !CONFIG_BT_SPP_ENABLED
#error "llgo bt glue needs classic Bluetooth: set CONFIG_BT_BLUEDROID_ENABLED, \
CONFIG_BT_CLASSIC_ENABLED and CONFIG_BT_SPP_ENABLED in sdkconfig.defaults \
(see _demo/esp-idf-bt/idfproj/sdkconfig.defaults)"
#endif

/* The A2DP sister glue (bt_glue_a2dp.c, same main component) shares this
 * file's ctrl ring publisher and ready flag; its audio path joins the same
 * lifecycle - Deinit tears it down with the stack, before the host goes
 * away (see bt_teardown below). */
/* Shared baremetal BTDM + Bluedroid lifecycle coordinator. */
extern esp_err_t llgo_bluedroid_acquire(void);
extern esp_err_t llgo_bluedroid_release(void);

/* RV32IMC (no A extension) memory-ordered load/store helpers. */
#define BT_FENCE() __asm__ volatile("fence rw, rw" ::: "memory")
#define BT_LOAD_ACQ(var) ({ __typeof__(var) _v = *(volatile __typeof__(var) *)&(var); BT_FENCE(); _v; })
#define BT_STORE_REL(var, val) do { BT_FENCE(); *(volatile __typeof__(var) *)&(var) = (val); } while (0)

/* Weak profile teardown defaults; the a2dpsrc/a2dpsink/avrc glues provide
 * strong overrides when they are linked. */
__attribute__((weak)) int32_t bt_a2dp_teardown(void) { return ESP_OK; }
__attribute__((weak)) int32_t bt_a2dp_sink_teardown(void) { return ESP_OK; }
__attribute__((weak)) int32_t bt_avrc_teardown(void) { return ESP_OK; }
__attribute__((weak)) int32_t llgo_bt_a2dp_enable(int32_t mclk, int32_t bclk, int32_t ws, int32_t dout, int32_t dma_desc, int32_t dma_frames) {
    (void)mclk; (void)bclk; (void)ws; (void)dout; (void)dma_desc; (void)dma_frames;
    return ESP_ERR_NOT_SUPPORTED;
}
__attribute__((weak)) int32_t llgo_bt_a2dp_disable(void) { return ESP_ERR_NOT_SUPPORTED; }
__attribute__((weak)) int32_t llgo_bt_a2dp_volume_set(int32_t volume) { (void)volume; return ESP_ERR_NOT_SUPPORTED; }
__attribute__((weak)) int32_t llgo_bt_a2dp_stats(uint32_t *total, uint32_t *written, uint32_t *dropped) {
    if (total) *total = 0;
    if (written) *written = 0;
    if (dropped) *dropped = 0;
    return 0;
}

extern volatile int32_t s_ready;

/* Glue contract version: the Go package checks llgo_bt_glue_abi before any
 * control call and refuses a mismatch (BT_ERR_GLUE_ABI). Bump together with
 * bt.go's glueABIVersion when a signature or a mailbox kind changes. */
#define LLGO_BT_GLUE_ABI 2

/* ---- ctrl ring ---- */

#define CTRL_SLOTS 8

typedef struct {
    int32_t kind;
    int32_t status;
    uint32_t handle;
    int32_t aux;
    uint8_t addr[6];
} ctrl_slot_t;

/* Host-side mailboxes park in the PSRAM NOLOAD section: the BTC task is a
 * CPU0-hosted context and the controller never touches these, the same
 * passenger class as the a2dpsrc PCM ring. The f-flash .psram_bss window
 * zeroes at chip bring-up inside bt.Init, before any first touch. */
#define BT_PSRAM_BSS __attribute__((section(".psram_bss.btmail")))

static ctrl_slot_t s_ctrl[CTRL_SLOTS] BT_PSRAM_BSS;
static volatile uint32_t s_ctrl_head BT_PSRAM_BSS; /* producer side: BTC task only */
static volatile uint32_t s_ctrl_tail BT_PSRAM_BSS; /* consumer side: Go poller only */
static volatile uint32_t s_ctrl_drop BT_PSRAM_BSS; /* producer-owned counter */

/* ---- SPP data ring ---- */

#define SPP_DATA_SLOTS 8
#define SPP_DATA_CAP   1024

typedef struct {
    volatile uint8_t used; /* hand-off flag, see file comment */
    uint32_t handle;
    uint32_t len;
    uint8_t data[SPP_DATA_CAP];
} data_slot_t;

/* The SPP RX slot ring is streaming-time payload staging (the a2dpsrc PCM
 * ring class): the reset path re-zeroes the used flags before reuse. */
static data_slot_t s_data[SPP_DATA_SLOTS] BT_PSRAM_BSS;
static volatile uint32_t s_data_head BT_PSRAM_BSS; /* producer side: BTC task only */
static volatile uint32_t s_data_tail BT_PSRAM_BSS; /* consumer side: Go reader only */
static volatile uint32_t s_data_drop BT_PSRAM_BSS; /* producer-owned counter */

/* The Go poller's seen-snapshot of the drop counters (consumer side only). */
static uint32_t s_drop_seen_ctrl BT_PSRAM_BSS;
static uint32_t s_drop_seen_data BT_PSRAM_BSS;

/* ctrl_push publishes one lifecycle event. BTC task context. Non-static on
 * purpose: the a2dp sister glue (bt_glue_a2dp.c, same main component)
 * publishes its profile events through this one ring - one mailbox, one
 * poller, one set of drop counters. */
void ctrl_push(int32_t kind, int32_t status, uint32_t handle,
               int32_t aux, const uint8_t *addr)
{
    uint32_t head = s_ctrl_head;
    uint32_t next = (head + 1) % CTRL_SLOTS;
    if (next == BT_LOAD_ACQ(s_ctrl_tail)) {
        s_ctrl_drop++; /* producer-owned; overflow edges report the count */
        return;
    }
    ctrl_slot_t *s = &s_ctrl[head];
    s->kind = kind;
    s->status = status;
    s->handle = handle;
    s->aux = aux;
    if (addr != NULL) {
        memcpy(s->addr, addr, 6);
    } else {
        memset(s->addr, 0, 6);
    }
    BT_STORE_REL(s_ctrl_head, next);
}

/* data_push parks one received SPP record in strict FIFO ring order. */
static void data_push(uint32_t handle, int len, const uint8_t *data)
{
    if (len <= 0 || data == NULL) {
        return;
    }
    if (len > SPP_DATA_CAP) {
        len = SPP_DATA_CAP;
        s_data_drop++;
    }
    uint32_t head = s_data_head;
    uint32_t next = (head + 1) % SPP_DATA_SLOTS;
    data_slot_t *s = &s_data[head];
    if (next == BT_LOAD_ACQ(s_data_tail) || BT_LOAD_ACQ(s->used)) {
        s_data_drop++; /* producer-owned; overflow edges report the count */
        return;
    }
    s->handle = handle;
    s->len = (uint32_t)len;
    memcpy(s->data, data, (size_t)len);
    BT_STORE_REL(s->used, 1);
    BT_STORE_REL(s_data_head, next);
}

/* ---- Bluedroid callbacks (all BTC task context) ---- */

/* Profile-teardown handshake: esp_spp_deinit only POSTS the deinit to the BTC
 * task and returns, and racing it against esp_bluedroid_disable (which stops
 * the BTC/BTU threads) aborts the stack in osi_thread_post when an in-flight
 * profile message lands on an already-freed thread. The handshake serializes
 * the two: the UNINIT event (the profile's last callback) gives the
 * semaphore, llgo_bt_deinit takes it before touching the host. The wait is a
 * one-shot freeze of the llgo task inside a C call - the same class as the
 * OS-semaphore park inside esp_bluedroid_enable/disable themselves. */
static SemaphoreHandle_t s_uninit_sem BT_PSRAM_BSS;

extern int ets_printf(const char *, ...);

/* ACL handle of the live link (from the ACL connect-complete event):
 * lets SPPDisconnect tear the ACL down with the session (see
 * llgo_bt_spp_disconnect). */
static volatile uint16_t s_acl_handle BT_PSRAM_BSS;
static uint8_t s_last_peer[6] BT_PSRAM_BSS;
static volatile int32_t s_last_peer_valid BT_PSRAM_BSS;

static void spp_cb(esp_spp_cb_event_t event, esp_spp_cb_param_t *param)
{
    switch (event) {
    case ESP_SPP_INIT_EVT:
        ctrl_push(1, (int32_t)param->init.status, 0, 0, NULL);
        break;
    case ESP_SPP_START_EVT: /* server listening: scn in aux */
        ctrl_push(2, (int32_t)param->start.status, param->start.handle,
                  (int32_t)param->start.scn, NULL);
        break;
    case ESP_SPP_SRV_OPEN_EVT: /* peer connected: peer address attached */
        ets_printf("[SPP3] st=%d hdl=%d\n", (int)param->srv_open.status,
                   (int)param->srv_open.handle);
        memcpy(s_last_peer, param->srv_open.rem_bda, 6);
        s_last_peer_valid = 1;
        ctrl_push(3, (int32_t)param->srv_open.status, param->srv_open.handle,
                  0, param->srv_open.rem_bda);
        break;
    case ESP_SPP_OPEN_EVT: /* client connection open: peer address attached */
        ets_printf("[SPP8] st=%d hdl=%d\n", (int)param->open.status,
                   (int)param->open.handle);
        memcpy(s_last_peer, param->open.rem_bda, 6);
        s_last_peer_valid = 1;
        ctrl_push(8, (int32_t)param->open.status, param->open.handle,
                  0, param->open.rem_bda);
        break;
    case ESP_SPP_CL_INIT_EVT:
        ets_printf("[SPPCLI] st=%d hdl=%d\n", (int)param->cl_init.status, (int)param->cl_init.handle);
        ctrl_push(9, (int32_t)param->cl_init.status, param->cl_init.handle, 0, NULL);
        break;
    case ESP_SPP_CLOSE_EVT: /* aux 1 = peer initiated (async FALSE is local) */
        ets_printf("[SPP4] hdl=%d async=%d st=%d\n", (int)param->close.handle, (int)param->close.async, (int)param->close.status);
        ctrl_push(4, (int32_t)param->close.status, param->close.handle,
                  param->close.async ? 1 : 0, NULL);
        break;
    case ESP_SPP_CONG_EVT: /* TX buffer drained; v6.3 reports the edge only */
        ctrl_push(5, (int32_t)param->cong.status, param->cong.handle,
                  param->cong.cong ? 1 : 0, NULL);
        break;
    case ESP_SPP_DATA_IND_EVT: /* received record -> data ring */
        data_push(param->data_ind.handle, param->data_ind.len,
                  param->data_ind.data);
        break;
    case ESP_SPP_SRV_STOP_EVT:
        ctrl_push(6, (int32_t)param->srv_stop.status, 0,
                  (int32_t)param->srv_stop.scn, NULL);
        break;
    case ESP_SPP_UNINIT_EVT:
        ctrl_push(7, (int32_t)param->uninit.status, 0, 0, NULL);
        if (s_uninit_sem != NULL) {
            xSemaphoreGive(s_uninit_sem);
        }
        break;
    case ESP_SPP_WRITE_EVT:
        /* TX chunk-drain report. Flow control goes through the esp_spp_write
         * return code plus CONG_EVT (v6.3 semantics), so this record carries
         * no information the Go side needs. */
        break;
    default:
        break;
    }
}

/* GAP callback: the ACL link accounting lands here - the link count lets
 * Deinit wait for the baseband teardown, and the disconnect reason explains
 * link loss behind an SPP close (status in the 0x100+ HCI range). Adding
 * discovery/pairing later means new cases here and new kinds in bt.go,
 * nothing else. */
static volatile int32_t s_acl_links BT_PSRAM_BSS;



void llgo_bt_console_trace(const char *s, uintptr_t slen, uintptr_t v);
void llgo_bt_console_trace(const char *s, uintptr_t slen, uintptr_t v) {
    /* (ptr,len,id) - the llgo string ABI; bounded print to the ROM UART
     * bridge so the bench harness sees the Go-side milestones. */
    char buf[64];
    unsigned n = (unsigned)slen;
    if (n > sizeof(buf) - 24) {
        n = sizeof(buf) - 24;
    }
    for (unsigned i = 0; i < n; i++) {
        buf[i] = (s && s[i] >= 32 && s[i] < 127) ? s[i] : '?';
    }
    buf[n] = 0;
    ets_printf("[BTT] %s %u\n", buf, (unsigned)v);
}

static void gap_cb(esp_bt_gap_cb_event_t event, esp_bt_gap_cb_param_t *param)
{
    switch (event) {
    case ESP_BT_GAP_ACL_CONN_CMPL_STAT_EVT:
        if (param->acl_conn_cmpl_stat.stat == ESP_BT_STATUS_SUCCESS) {
            s_acl_links++;
            s_acl_handle = param->acl_conn_cmpl_stat.handle;
        }
        break;
    case ESP_BT_GAP_ACL_DISCONN_CMPL_STAT_EVT:
        if (s_acl_links > 0) {
            s_acl_links--;
        }
        ctrl_push(32, (int32_t)param->acl_disconn_cmpl_stat.reason,
                  (uint32_t)param->acl_disconn_cmpl_stat.handle, 0,
                  param->acl_disconn_cmpl_stat.bda);
        break;
    case ESP_BT_GAP_DISC_RES_EVT:
        /* one record per discovered peer; Aux carries the RSSI when the
         * responder's EIR includes it. Peers answer once per inquiry
         * window, so a client gating a connect on its peer's address sees
         * the positive signal here. */
        {
            int32_t rssi = 0;
            for (int i = 0; i < param->disc_res.num_prop; i++) {
                if (param->disc_res.prop[i].type == ESP_BT_GAP_DEV_PROP_RSSI &&
                    param->disc_res.prop[i].val) {
                    rssi = (int32_t)(int8_t)*(uint8_t *)param->disc_res.prop[i].val;
                }
            }
            ctrl_push(13, 0, 0, rssi, param->disc_res.bda);
        }
        break;
    case ESP_BT_GAP_DISC_STATE_CHANGED_EVT:
        /* Aux: 1 = inquiry running, 0 = finished (or cancelled) */
        ctrl_push(14, 0, 0, (int32_t)param->disc_st_chg.state, NULL);
        break;
    case ESP_BT_GAP_CFM_REQ_EVT:
        /* Just Works: confirm the numeric comparison without a UI. */
        esp_bt_gap_ssp_confirm_reply(param->cfm_req.bda, true);
        break;
    case ESP_BT_GAP_KEY_NOTIF_EVT:
        esp_bt_gap_ssp_passkey_reply(param->key_notif.bda, true, 0);
        break;
    case ESP_BT_GAP_KEY_REQ_EVT:
        esp_bt_gap_ssp_passkey_reply(param->key_req.bda, true, 0);
        break;
    case ESP_BT_GAP_PIN_REQ_EVT: {
        esp_bt_pin_code_t pin = {'0', '0', '0', '0'};
        esp_bt_gap_pin_reply(param->pin_req.bda, true, 4, pin);
        break;
    }
    default:
        break;
    }
}

/* ---- lifecycle ---- */

/* Non-static: the a2dp sister glue gates its control calls on it too. */
volatile int32_t s_ready;
static StaticSemaphore_t s_uninit_sem_buf BT_PSRAM_BSS;

/* Bring-up stage bookkeeping. Init can fail between stages, and without a
 * record of how far it got the intermediate state is unrecoverable: a retry
 * would hit INVALID_STATE on the already-initialized stage, and a deinit
 * gated on s_ready would refuse to clean up. Every stage marks itself here
 * on success; a failure path (or a Deinit) then tears down exactly what
 * came up, in reverse order. */
#define BT_STAGE_OFF       0 /* nothing initialized */
#define BT_STAGE_CTRL_INIT 1 /* esp_bt_controller_init done */
#define BT_STAGE_CTRL_EN   2 /* controller enabled (BTDM) */
#define BT_STAGE_HOST_INIT 3 /* esp_bluedroid_init done */
#define BT_STAGE_READY     4 /* bluedroid enabled, GAP registered */
static volatile int32_t s_stage BT_PSRAM_BSS;
static volatile int32_t s_spp_up BT_PSRAM_BSS; /* the SPP profile came up (SPPListen) */

/* Tear down whatever came up, in reverse order. Best-effort: every step
 * runs regardless of the previous one's result, and the first error is
 * reported. Safe on any stage - including mid-bring-up failure states and
 * the full-stack state. */
static int32_t bt_teardown(void)
{
    esp_err_t err = ESP_OK, first = ESP_OK;
    s_ready = 0;
    if (s_stage >= BT_STAGE_HOST_INIT) {
        if (s_spp_up) {
            esp_spp_deinit(); /* posts to BTC; the handshake serializes it */
            if (s_uninit_sem != NULL &&
                xSemaphoreTake(s_uninit_sem, pdMS_TO_TICKS(8000)) != pdTRUE) {
                /* keep going: the host teardown decides if it can come
                 * down cleanly without the confirmation */
            }
            s_spp_up = 0;
        }
        if ((err = bt_a2dp_teardown()) != ESP_OK && first == ESP_OK) {
            first = err; /* wedged pump: report, and let the caller retry
                          * Deinit - the channel and pump stay alive */
        }
        if ((err = bt_a2dp_sink_teardown()) != ESP_OK && first == ESP_OK) {
            first = err;
        }
        if ((err = bt_avrc_teardown()) != ESP_OK && first == ESP_OK) {
            first = err;
        }
        /* Bluedroid auto-closes an idle ACL about five seconds after its
         * last profile drops, and a disconnect completion racing
         * esp_bluedroid_disable aborts the stack (the event posts to an
         * already-freed host thread). Wait the link count to zero out
         * before stopping the host, so the teardown never overlaps an
         * in-flight baseband event. */
        for (int32_t waited = 0; s_acl_links > 0 && waited < 8000;
             waited += 50) {
            vTaskDelay(pdMS_TO_TICKS(50));
        }
        if ((err = llgo_bluedroid_release()) != ESP_OK && first == ESP_OK) {
            first = err;
        }
    }
    s_stage = BT_STAGE_OFF;
    s_ready = 0;
    s_acl_links = 0;
    /* The BTC task is gone by the time bluedroid_deinit returns (when the
     * host ever came up), so nothing can race this reset: a following Init
     * starts with empty mailboxes. On a pre-host failure state there was
     * never a producer either. */
    s_ctrl_head = s_ctrl_tail = 0;
    s_ctrl_drop = 0;
    s_drop_seen_ctrl = s_drop_seen_data = 0;
    s_data_head = s_data_tail = 0;
    s_data_drop = 0;
    for (int i = 0; i < SPP_DATA_SLOTS; i++) {
        s_data[i].used = 0;
    }
    return first;
}

int32_t llgo_bt_glue_abi(void)
{
    return LLGO_BT_GLUE_ABI;
}

int32_t llgo_bt_ready(void)
{
    return s_ready;
}

/* Assert-time diagnostic dump (orca EMS pools + tlsf heap map), callable
 * on demand - the same dump the compressed-assert handler prints. */
void llgo_bt_assert_diag(unsigned int id, unsigned int p1, unsigned int p2);

int32_t llgo_bt_diag_dump(void)
{
    llgo_bt_assert_diag(0, 0, 0);
    return 0;
}

void llgo_bt_clock_dump(void);

int32_t llgo_bt_clk_dump(void)
{
    llgo_bt_clock_dump();
    return 0;
}

extern uint32_t btdm_stat_callout_fires;
extern uint32_t btdm_stat_malloc_total;
extern uint32_t btdm_stat_free_total;
extern volatile uint32_t llgo_osal_trap_count;
extern volatile uint32_t llgo_osal_isr_spins; /* may not exist; see below */

int32_t llgo_bt_stats(uint32_t *callouts, uint32_t *traps,
                      uint32_t *mallocs, uint32_t *frees)
{
    *callouts = btdm_stat_callout_fires;
    *traps = llgo_osal_trap_count;
    *mallocs = btdm_stat_malloc_total;
    *frees = btdm_stat_free_total;
    return 0;
}

int32_t llgo_bt_init(void)
{
    if (s_ready) {
        return ESP_OK; /* idempotent: Go's Init is safe to call twice */
    }
    if (s_stage != BT_STAGE_OFF) {
        /* A previous bring-up failed midway: clear it before retrying,
         * otherwise the next controller call hits INVALID_STATE forever. */
        bt_teardown();
    }
    esp_err_t err;
    /* The stack persists its config (link keys) to NVS; without the
     * partition initialized every bring-up logs a config_save failure. The
     * partition is never formatted here - erasing is an application
     * decision, not a stack bring-up's. */
    extern void llgo_bt_ets_printf(const char *fmt, ...);
    extern void llgo_bt_stage_probe(int stage);
#ifndef LLGO_NVS_SKIP
    err = nvs_flash_init();
#endif
    llgo_bt_ets_printf("nvs: flash_init rc=0x%x\n", (unsigned)err);
    if (err != ESP_OK && err != ESP_ERR_NVS_NO_FREE_PAGES &&
        err != ESP_ERR_NVS_NEW_VERSION_FOUND) {
        return err;
    }
#ifndef LLGO_NVS_SKIP
    {
        /* btc_config uses nvs_open("config"); probe the same call so the
         * link's nvs wiring is visible at boot, not on a config failure. */
        uint32_t h = 0;
        int orc = nvs_open("config", 1, &h); /* NVS_READWRITE */
        llgo_bt_ets_printf("nvs: open config rc=0x%x handle=%u\n",
                           (unsigned)(orc < 0 ? (unsigned)-orc : (unsigned)orc), h);
    }
#endif
    llgo_bt_stage_probe(100); /* post-NVS: flash IO + cache windows survived */
    if (s_uninit_sem == NULL) {
        s_uninit_sem = xSemaphoreCreateBinaryStatic(&s_uninit_sem_buf);
    }
    /* Clear a stale give from an earlier lifecycle (the deinit path takes
     * with a bound, so a timeout leave can in principle leave one). */
    xSemaphoreTake(s_uninit_sem, 0);
    err = llgo_bluedroid_acquire();
    if (err != ESP_OK) {
        return err;
    }
    s_stage = BT_STAGE_HOST_INIT;
    /* esp_bt_gap_register_callback requires an enabled stack, and the ACL
     * disconnect source should exist before any profile comes up. */
    err = esp_bt_gap_register_callback(gap_cb);
    if (err != ESP_OK) {
        bt_teardown();
        return err;
    }
    {
        uint8_t io_cap = ESP_BT_IO_CAP_NONE;
        esp_bt_gap_set_security_param(ESP_BT_SP_IOCAP_MODE, &io_cap,
                                      sizeof(io_cap));
    }
    s_ready = 1;
    s_stage = BT_STAGE_READY;
    s_acl_links = 0;
    return ESP_OK;
}

int32_t llgo_bt_deinit(void)
{
    /* Works on any bring-up stage: a full stack tears down in IDF's own
     * order (see bt_teardown), and a failed bring-up's leftovers go too -
     * which is what makes a retry after an Init failure possible. */
    if (s_stage == BT_STAGE_OFF) {
        return ESP_ERR_INVALID_STATE;
    }
    return bt_teardown();
}

/* ---- GAP control ---- */

static char s_dev_name[ESP_BT_GAP_MAX_BDNAME_LEN + 1] BT_PSRAM_BSS; /* async-read storage */

int32_t llgo_bt_set_name(const uint8_t *name, int32_t len)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    if (len < 0) {
        len = 0;
    }
    if (len > ESP_BT_GAP_MAX_BDNAME_LEN) {
        len = ESP_BT_GAP_MAX_BDNAME_LEN;
    }
    memcpy(s_dev_name, name, (size_t)len);
    s_dev_name[len] = '\0';
    esp_err_t dn_rc = esp_bt_gap_set_device_name(s_dev_name);
    return dn_rc;
}

int32_t llgo_bt_set_scan_mode(int32_t discoverable)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    if (discoverable) {
        }
    esp_err_t sm_rc;
    if (discoverable) {
        sm_rc = esp_bt_gap_set_scan_mode(ESP_BT_CONNECTABLE,
                                         ESP_BT_GENERAL_DISCOVERABLE);
    } else {
        sm_rc = esp_bt_gap_set_scan_mode(ESP_BT_NON_CONNECTABLE,
                                         ESP_BT_NON_DISCOVERABLE);
    }
    return sm_rc;
}

/* ---- SPP ---- */

int32_t llgo_bt_spp_init(void)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    esp_err_t err;
    if ((err = esp_spp_register_callback(spp_cb)) != ESP_OK) {
        return err;
    }
    esp_spp_cfg_t cfg = {
        .mode = ESP_SPP_MODE_CB,          /* records land in the data ring */
        .enable_l2cap_ertm = true,        /* v6.3 default transport */
        .tx_buffer_size = ESP_SPP_DEFAULT_TX_BUFFER_SIZE, /* 9900 B */
    };
    /* Returns immediately; the profile's INIT event confirms through the
     * ctrl ring and SPPListen waits for it in Go. From here on a teardown
     * has to bring the profile down as well. */
    err = esp_spp_enhanced_init(&cfg);
    if (err == ESP_OK) {
        s_spp_up = 1;
    }
    return err;
}

static char s_srv_name[65] BT_PSRAM_BSS; /* async-read storage (see llgo_bt_set_name) */

int32_t llgo_bt_spp_start_srv(int32_t scn, const uint8_t *name, int32_t len)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    if (len < 0) {
        len = 0;
    }
    if (len > 64) {
        len = 64;
    }
    memcpy(s_srv_name, name, (size_t)len);
    s_srv_name[len] = '\0';
    esp_err_t err = esp_spp_start_srv(ESP_SPP_SEC_NONE, ESP_SPP_ROLE_SLAVE, scn,
                                      s_srv_name);
    if (err == ESP_OK) {
        /* Later ROM calls re-point mtvec at the ROM vectored table, which
         * buries synchronous faults in ROM handler frames; route them back
         * through the OSAL entry so fault-time state stays readable. */
        extern void llgo_osal_mtvec_reinstall(void);
        llgo_osal_mtvec_reinstall();
    }
    return err;
}

/* GAP inquiry: run a general inquiry for duration seconds collecting at
 * most num_results peers; results stream out as EvGapDiscResult records.
 * Async - the inquiry proceeds on the stack's own task and the events
 * arrive through the mailbox. */
int32_t llgo_bt_gap_start_discovery(int32_t num_results, int32_t duration_s)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    /* esp_bt_gap_start_discovery(mode, inq_len seconds, num_rsps) */
    return esp_bt_gap_start_discovery(ESP_BT_INQ_MODE_GENERAL_INQUIRY,
                                      (uint8_t)duration_s, (uint8_t)num_results);
}

int32_t llgo_bt_gap_cancel_discovery(void)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_bt_gap_cancel_discovery();
}

int32_t llgo_bt_spp_connect(int32_t scn, const uint8_t *addr)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    /* mirroring esp_spp_start_srv's args: no security, client role */
    esp_bd_addr_t peer;
    memcpy(peer, addr, 6);
    return esp_spp_connect(ESP_SPP_SEC_NONE, ESP_SPP_ROLE_MASTER,
                           (uint8_t)scn, peer);
}

int32_t llgo_bt_spp_disconnect(uint32_t handle)
{
    esp_err_t rc = esp_spp_disconnect(handle);
    /* Last SPP link on the air: tear the ACL down with it. Repeated
     * open/close cycles over one persistent ACL wedge the peer-side
     * JV/PM bookkeeping (observed on the stock SPP acceptor after ~10
     * rapid cycles); a fresh page per session keeps both ends' link
     * state clean, and every SPP session then exercises a genuinely new
     * ACL. Runs after the RFCOMM close so the DLC always sees a proper
     * close path; the ACL disconnect aborts whatever lingers. Reason
     * 0x13 = remote-user-terminated, the code a host-side disconnect
     * carries. */
    if (rc == ESP_OK && s_acl_links <= 1 && s_acl_handle != 0) {
        extern int btsnd_hcic_disconnect(uint16_t handle, uint8_t reason);
        btsnd_hcic_disconnect(s_acl_handle, 0x13);
    }
    return rc;
}

/* v6.3 esp_spp_write copies the whole buffer into the profile's TX
 * ringbuffer before returning, so the Go-side memory is free on return and
 * the raw return code is the flow-control answer (ESP_OK queued,
 * ESP_ERR_NO_MEM full - Go waits the CONG edge and retries). */
int32_t llgo_bt_spp_write(uint32_t handle, const uint8_t *data, int32_t len)
{
    return esp_spp_write(handle, (int)len, (uint8_t *)data);
}

/* Copies the oldest queued record of `handle` out of the FIFO data ring. */
int32_t llgo_bt_spp_read(uint32_t handle, uint8_t *dst, int32_t cap)
{
    if (cap <= 0) {
        return 0;
    }
    uint32_t head = BT_LOAD_ACQ(s_data_head);
    uint32_t tail = s_data_tail;
    /* Advance tail past any already-consumed prefix slots. */
    while (tail != head && !BT_LOAD_ACQ(s_data[tail].used)) {
        tail = (tail + 1) % SPP_DATA_SLOTS;
    }
    if (tail != s_data_tail) {
        BT_STORE_REL(s_data_tail, tail);
    }
    for (uint32_t idx = tail; idx != head; idx = (idx + 1) % SPP_DATA_SLOTS) {
        data_slot_t *s = &s_data[idx];
        if (!BT_LOAD_ACQ(s->used)) {
            continue;
        }
        if (s->handle != handle) {
            continue;
        }
        uint32_t n = s->len;
        if (n > (uint32_t)cap) {
            n = (uint32_t)cap;
        }
        memcpy(dst, s->data, n);
        BT_STORE_REL(s->used, 0);
        if (idx == tail) {
            uint32_t new_tail = (tail + 1) % SPP_DATA_SLOTS;
            while (new_tail != head && !BT_LOAD_ACQ(s_data[new_tail].used)) {
                new_tail = (new_tail + 1) % SPP_DATA_SLOTS;
            }
            BT_STORE_REL(s_data_tail, new_tail);
        }
        return (int32_t)n;
    }
    return 0;
}

/* ---- mailbox drain ---- */

int32_t llgo_bt_poll(int32_t *kind, int32_t *status, uint32_t *handle,
                     int32_t *aux, uint8_t *addr)
{
    /* Edge-triggered overflow report: the producer-owned counters are
     * monotonic, and the Go poller (this function's only caller) keeps its
     * seen-snapshot here, so each batch of losses collapses into exactly one
     * EvOverflow record. */
    uint32_t dc = BT_LOAD_ACQ(s_ctrl_drop);
    uint32_t dd = BT_LOAD_ACQ(s_data_drop);
    if (dc != s_drop_seen_ctrl || dd != s_drop_seen_data) {
        s_drop_seen_ctrl = dc;
        s_drop_seen_data = dd;
        *kind = -1;
        *status = (int32_t)dc;
        *handle = 0;
        *aux = (int32_t)dd;
        memset(addr, 0, 6);
        return 1;
    }
    uint32_t head = BT_LOAD_ACQ(s_ctrl_head);
    if (head == s_ctrl_tail) {
        return 0;
    }
    ctrl_slot_t *s = &s_ctrl[s_ctrl_tail];
    *kind = s->kind;
    *status = s->status;
    *handle = s->handle;
    *aux = s->aux;
    memcpy(addr, s->addr, 6);
    BT_STORE_REL(s_ctrl_tail, (s_ctrl_tail + 1) % CTRL_SLOTS);
    return 1;
}

uint32_t llgo_bt_now_ms(void)
{
    return (uint32_t)(esp_timer_get_time() / 1000LL);
}

int32_t llgo_bt_backend_name(uint8_t *buf, int32_t n)
{
    const char *name = "bluedroid";
    if (n <= 0) {
        return 0;
    }
    int32_t len = (int32_t)strlen(name);
    if (len > n - 1) {
        len = n - 1;
    }
    memcpy(buf, name, (size_t)len);
    return len;
}

#else /* !ESP_PLATFORM */

/* Hosted builds: the symbols exist (a stray glob or IDE task linking this
 * file stays happy) but every control call reports the package's unsupported
 * tag, the same value the Go host stubs carry. */
#define LLGO_BT_UNSUPPORTED 0x7F00

int32_t llgo_bt_glue_abi(void) { return 0; }
int32_t llgo_bt_ready(void) { return 0; }
int32_t llgo_bt_init(void) { return LLGO_BT_UNSUPPORTED; }
int32_t llgo_bt_deinit(void) { return LLGO_BT_UNSUPPORTED; }
int32_t llgo_bt_set_name(const uint8_t *name, int32_t len)
{
    (void)name; (void)len;
    return LLGO_BT_UNSUPPORTED;
}
int32_t llgo_bt_set_scan_mode(int32_t discoverable)
{
    (void)discoverable;
    return LLGO_BT_UNSUPPORTED;
}
int32_t llgo_bt_spp_init(void) { return LLGO_BT_UNSUPPORTED; }
int32_t llgo_bt_spp_start_srv(int32_t scn, const uint8_t *name, int32_t len)
{
    (void)scn; (void)name; (void)len;
    return LLGO_BT_UNSUPPORTED;
}
int32_t llgo_bt_spp_disconnect(uint32_t handle)
{
    (void)handle;
    return LLGO_BT_UNSUPPORTED;
}
int32_t llgo_bt_spp_write(uint32_t handle, const uint8_t *data, int32_t len)
{
    (void)handle; (void)data; (void)len;
    return LLGO_BT_UNSUPPORTED;
}
int32_t llgo_bt_spp_read(uint32_t handle, uint8_t *dst, int32_t cap)
{
    (void)handle; (void)dst; (void)cap;
    return 0;
}
int32_t llgo_bt_poll(int32_t *kind, int32_t *status, uint32_t *handle,
                     int32_t *aux, uint8_t *addr)
{
    (void)kind; (void)status; (void)handle; (void)aux; (void)addr;
    return 0;
}
uint32_t llgo_bt_now_ms(void) { return 0; }
int32_t llgo_bt_backend_name(uint8_t *buf, int32_t n)
{
    (void)buf; (void)n;
    return 0;
}

#endif /* ESP_PLATFORM */
