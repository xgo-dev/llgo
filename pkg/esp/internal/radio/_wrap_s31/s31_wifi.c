/* Bare-metal ESP32-S31 WiFi 6 driver glue and lwIP OSAL bridge.
 *
 * Reuses the shared S31 OSAL / CLIC interrupt / PHY / Coex foundation in
 * pkg/esp/internal/bluedroid so WiFi 6, Classic BT, and BLE coexist on the
 * same chip with zero duplicate symbols.
 */
#include <stdint.h>
#include <stddef.h>
#include <stdbool.h>
#include <string.h>
#include <stdio.h>
#include <stdlib.h>

#ifndef CONFIG_ESP_WIFI_STATIC_RX_BUFFER_NUM
#define CONFIG_ESP_WIFI_STATIC_RX_BUFFER_NUM 8
#endif
#ifndef CONFIG_ESP_WIFI_DYNAMIC_RX_BUFFER_NUM
#define CONFIG_ESP_WIFI_DYNAMIC_RX_BUFFER_NUM 16
#endif
#ifndef CONFIG_ESP_WIFI_TX_BUFFER_TYPE
#define CONFIG_ESP_WIFI_TX_BUFFER_TYPE 1
#endif
#ifndef CONFIG_ESP_WIFI_DYNAMIC_TX_BUFFER_NUM
#define CONFIG_ESP_WIFI_DYNAMIC_TX_BUFFER_NUM 16
#endif
#ifndef CONFIG_ESP_WIFI_DYNAMIC_RX_MGMT_BUF
#define CONFIG_ESP_WIFI_DYNAMIC_RX_MGMT_BUF 0
#endif
#ifndef CONFIG_ESP_WIFI_RX_MGMT_BUF_NUM_DEF
#define CONFIG_ESP_WIFI_RX_MGMT_BUF_NUM_DEF 5
#endif
#ifndef CONFIG_ESP_WIFI_ESPNOW_MAX_ENCRYPT_NUM
#define CONFIG_ESP_WIFI_ESPNOW_MAX_ENCRYPT_NUM 7
#endif

#include "esp_err.h"
#include "esp_wifi.h"
#include "esp_wifi_types.h"
#include "esp_private/wifi.h"
#include "esp_private/wifi_os_adapter.h"
#include "private/esp_coexist_internal.h"

extern esp_err_t esp_supplicant_init(void);

/* ---- Shared S31 OSAL / Coex / Interrupt symbols from pkg/esp/internal/bluedroid ---- */
extern wifi_osi_funcs_t g_wifi_osi_funcs;
extern coex_adapter_funcs_t g_coex_adapter_funcs;
extern const wpa_crypto_funcs_t g_wifi_default_wpa_crypto_funcs;

extern void llgo_osal_intr_init(void);
extern void llgo_osal_wifi_clock_enable(void);
extern void llgo_osal_wifi_reset_mac(void);
extern void llgo_osal_phy_enable(void);
extern void llgo_osal_yield(void);
extern int64_t llgo_osal_esp_timer_get_time(void);

extern void *llgo_osal_semphr_create(uint32_t max, uint32_t init);
extern void llgo_osal_semphr_delete(void *sem);
extern int32_t llgo_osal_semphr_take(void *sem, uint32_t tick);
extern int32_t llgo_osal_semphr_give(void *sem);
extern void *llgo_osal_recursive_mutex_create(void);
extern void llgo_osal_mutex_delete(void *m);
extern int32_t llgo_osal_mutex_lock(void *m, uint32_t tick);
extern int32_t llgo_osal_mutex_unlock(void *m);
extern void *llgo_osal_queue_create(uint32_t len, uint32_t item_size);
extern void llgo_osal_queue_delete(void *q);
extern int32_t llgo_osal_queue_send(void *q, void *item, uint32_t tick);
extern int32_t llgo_osal_queue_recv(void *q, void *item, uint32_t tick);
extern int32_t llgo_osal_task_create_pinned_to_core(void *fn, const char *name,
                                                   uint32_t stack, void *param,
                                                   uint32_t prio, void *handle_out,
                                                   uint32_t core);
extern uint32_t llgo_osal_wifi_int_disable(void *mux);
extern void llgo_osal_wifi_int_restore(void *mux, uint32_t prev);

/* ---- 1. lwIP sys_arch.c OSAL bridge (espradio_* -> llgo_osal_*) ---- */

uint64_t espradio_time_us_now(void) {
    return (uint64_t)llgo_osal_esp_timer_get_time();
}

void espradio_task_yield_go(void) {
    llgo_osal_yield();
}

void *espradio_semphr_create(uint32_t max_count, uint32_t init_count) {
    return llgo_osal_semphr_create(max_count, init_count);
}

void espradio_semphr_delete(void *semphr) {
    llgo_osal_semphr_delete(semphr);
}

int32_t espradio_semphr_take(void *semphr, uint32_t block_time_tick) {
    return llgo_osal_semphr_take(semphr, block_time_tick);
}

int32_t espradio_semphr_give(void *semphr) {
    return llgo_osal_semphr_give(semphr);
}

void *espradio_recursive_mutex_create(void) {
    return llgo_osal_recursive_mutex_create();
}

void espradio_mutex_delete(void *mutex) {
    llgo_osal_mutex_delete(mutex);
}

int32_t espradio_mutex_lock(void *mutex) {
    return llgo_osal_mutex_lock(mutex, OSI_FUNCS_TIME_BLOCKING);
}

int32_t espradio_mutex_unlock(void *mutex) {
    return llgo_osal_mutex_unlock(mutex);
}

void *espradio_generic_queue_create(uint32_t queue_len, uint32_t item_size) {
    return llgo_osal_queue_create(queue_len, item_size);
}

void espradio_generic_queue_delete(void *queue) {
    llgo_osal_queue_delete(queue);
}

int32_t espradio_queue_send(void *queue, void *item, uint32_t block_time_tick) {
    return llgo_osal_queue_send(queue, item, block_time_tick);
}

int32_t espradio_queue_recv(void *queue, void *item, uint32_t block_time_tick) {
    return llgo_osal_queue_recv(queue, item, block_time_tick);
}

int32_t espradio_task_create_pinned_to_core(void *task_func, const char *name,
                                            uint32_t stack_depth, void *param,
                                            uint32_t prio, void *task_handle,
                                            uint32_t core_id) {
    return llgo_osal_task_create_pinned_to_core(task_func, name, stack_depth,
                                                param, prio, task_handle, core_id);
}

uint32_t espradio_wifi_int_disable(void *mux) {
    return llgo_osal_wifi_int_disable(mux);
}

void espradio_wifi_int_restore(void *mux, uint32_t prev) {
    llgo_osal_wifi_int_restore(mux, prev);
}

/* ---- 2. Netif RX/TX bridge (lwIP netif_wifi.c <-> esp_wifi_internal_*) ---- */

typedef void (*espradio_rx_hook_t)(const void *buf, uint16_t len);
static espradio_rx_hook_t s_sta_rx_hook;
static espradio_rx_hook_t s_ap_rx_hook;
static volatile int s_sta_connected;
static volatile int s_tx_enabled;

static void netstack_buf_ref_noop(void *buf) { (void)buf; }
static void netstack_buf_free_noop(void *buf) { (void)buf; }
/* TX completion counters: esp_wifi_set_tx_done_cb fires per transmitted
 * frame from the pp layer. calls advancing across an auth attempt means
 * the pp layer completed (or gave up on) the transmission; ok/fail is
 * the per-frame status the blob reports. */
volatile uint32_t s31_txdone_calls;
volatile uint32_t s31_txdone_ok;
volatile uint32_t s31_txdone_last_status;

static void s31_tx_done_noop(uint8_t ifidx, uint8_t *data, uint16_t *data_len, bool tx_status) {
    (void)ifidx; (void)data; (void)data_len;
    s31_txdone_calls++;
    if (tx_status) {
        s31_txdone_ok++;
    }
    s31_txdone_last_status = tx_status ? 1 : 0;
}

/* One-line live txq snapshot for the auth-window watcher. */
int32_t llgo_wifi_txq_live(uint32_t *out, int32_t max) {
    extern int32_t lmacGetTxFrame(int32_t q);
    extern uint8_t g_txop_queue_status[];
    if (!out || max < 12) return -1;
    for (int q = 0; q < 6; q++) {
        out[q] = (uint32_t)lmacGetTxFrame(q);
    }
    for (int q = 0; q < 5; q++) {
        out[6 + q] = g_txop_queue_status[q];
    }
    return 0;
}

int32_t llgo_wifi_txdone_counts(void) {
    return (int32_t)((s31_txdone_calls << 8) | (s31_txdone_ok & 0xff));
}

volatile uint32_t llgo_rxcb_calls, llgo_rxcb_ebs, llgo_rxcb_freed;
static esp_err_t s31_sta_rxcb(void *buffer, uint16_t len, void *eb) {
    espradio_rx_hook_t hook = s_sta_rx_hook;
    llgo_rxcb_calls++;
    if (hook && buffer && len > 0) {
        hook(buffer, len);
    }
    if (eb) {
        llgo_rxcb_ebs++;
        esp_wifi_internal_free_rx_buffer(eb);
        llgo_rxcb_freed++;
    }
    return ESP_OK;
}

static esp_err_t s31_ap_rxcb(void *buffer, uint16_t len, void *eb) {
    espradio_rx_hook_t hook = s_ap_rx_hook;
    if (hook && buffer && len > 0) {
        hook(buffer, len);
    }
    if (eb) {
        esp_wifi_internal_free_rx_buffer(eb);
    }
    return ESP_OK;
}

void espradio_netif_set_rx_hook(espradio_rx_hook_t cb) {
    s_sta_rx_hook = cb;
}

void espradio_netif_set_ap_rx_hook(espradio_rx_hook_t cb) {
    s_ap_rx_hook = cb;
}

int espradio_netif_tx(void *buf, uint16_t len) {
    if (!s_tx_enabled || !buf || len == 0) {
        return -1;
    }
    return esp_wifi_internal_tx(WIFI_IF_STA, buf, len);
}

int espradio_netif_ap_tx(void *buf, uint16_t len) {
    if (!buf || len == 0) {
        return -1;
    }
    return esp_wifi_internal_tx(WIFI_IF_AP, buf, len);
}

void espradio_netif_init_netstack_cb(void) {
    esp_wifi_internal_reg_netstack_buf_cb(netstack_buf_ref_noop, netstack_buf_free_noop);
    esp_wifi_set_tx_done_cb(s31_tx_done_noop);
    esp_wifi_internal_reg_rxcb(WIFI_IF_STA, s31_sta_rxcb);
    esp_wifi_internal_reg_rxcb(WIFI_IF_AP, s31_ap_rxcb);
}

int32_t espradio_netif_start_rx(int32_t ap_mode) {
    if (ap_mode) {
        return (int32_t)esp_wifi_internal_reg_rxcb(WIFI_IF_AP, s31_ap_rxcb);
    }
    return (int32_t)esp_wifi_internal_reg_rxcb(WIFI_IF_STA, s31_sta_rxcb);
}

void espradio_netif_set_connected(int32_t connected) {
    s_sta_connected = connected ? 1 : 0;
}

int32_t espradio_netif_connected(void) {
    return s_sta_connected;
}

void espradio_netif_set_tx_enabled(int32_t enabled) {
    s_tx_enabled = enabled ? 1 : 0;
}

int32_t espradio_netif_get_mac(uint8_t *mac) {
    if (!mac) return -1;
    return (int32_t)esp_wifi_get_mac(WIFI_IF_STA, mac);
}

int32_t espradio_netif_get_ap_mac(uint8_t *mac) {
    if (!mac) return -1;
    return (int32_t)esp_wifi_get_mac(WIFI_IF_AP, mac);
}

/* ---- 3. WiFi 6 driver control wrappers (consumed by wifi_glue_esp32c3.go) ---- */

static bool s_coex_ready;

extern wifi_osi_funcs_t s31_wifi_osi_funcs;

/* Boot-start RF/BB snapshot: dump the front-end, PHY and baseband
 * register windows BEFORE any init touches them. A first boot after a
 * physical power cycle hears the band; later soft-reset boots go deaf
 * with monotonic decay - the diff between the two boot-start
 * snapshots is the register list the soft reset fails to cover. */
extern int ets_printf(const char *, ...);

void llgo_rf_snapshot(void) {
    /* FE window only: the phy/bb windows stall the bus on this
     * bring-up (reads hang before any init enables those blocks). */
    static const struct { uint32_t base; const char *tag; } win[] = {
        {0x20100000u, "fe"},
    };
    for (unsigned w = 0; w < sizeof(win) / sizeof(win[0]); w++) {
        for (uint32_t off = 0; off < 0x200u; off += 4u) {
            uint32_t v = *(volatile uint32_t *)(uintptr_t)(win[w].base + off);
            if (v != 0) {
                ets_printf("[rf:%s+%03x]=%08x\n", win[w].tag,
                           (unsigned)off, (unsigned)v);
            }
        }
    }
}

int32_t espradio_s31_wifi_init(void) {
    {
        /* S31 reset cause: LP_AONCLKRST_HPCORE0_RESET_CAUSE_REG (0x20701030)
         * bits [6:1] hold soc_reset_reason_t from the reset that started
         * this boot (0x01 power-on, 0x07/0x08 MWDT, 0x09/0x0d/0x10 RWDT,
         * 0x0f brown-out, 0x1a CPU lockup, 0x03 software...). */
        extern int ets_printf(const char *, ...);
        uint32_t rc = *(volatile uint32_t *)(uintptr_t)0x20701030u;
        ets_printf("[rstcause] raw=%08x cause=0x%02x\n", (unsigned)rc,
                   (unsigned)((rc >> 1) & 0x3fu));
    }
    printf("s31-wifi: init enter\n");
    llgo_rf_snapshot();
    /* Bring up BBPLL, modem clocks, ICG=0xF, CLIC interrupts, and coex once. */
    llgo_osal_wifi_clock_enable();
    printf("s31-wifi: clocks on\n");
    llgo_osal_intr_init();
    /* The blob's ic_set_interrupt_handler does the WiFi routing itself:
     * it calls _set_intr for source 122 (MODEM_WIFI_PWR) and 120
     * (MODEM_WIFI_MAC) onto CPU line 1, then _set_isr(1, ...) and
     * _ints_on(2) (verified in its disassembly: li a1,0x7a / 0x78).
     * Do not route anything else onto line 1: 112 and 114 are
     * MSPI_PSRAM / PCNT0 on the S31 interrupt map. */
    if (!s_coex_ready) {
        (void)esp_coex_adapter_register(&g_coex_adapter_funcs);
        (void)coex_pre_init();
        (void)coex_init();
        s_coex_ready = true;
    }

    wifi_init_config_t cfg = WIFI_INIT_CONFIG_DEFAULT();
    /* The blob's wifi_osi_funcs_register demands osi_funcs[0] == 9
     * (ESP_WIFI_OS_ADAPTER_VERSION) and answers ESP_ERR_INVALID_ARG
     * otherwise - the {0} placeholder used to fail exactly there (board
     * boot answered 258; disassembly: ieee80211_api.o lw a2,0(a0);
     * li a4,9; beq). s31_osi_table.c spells the full v9 table over the
     * bluedroid OSAL implementations. */
    {
        extern wifi_osi_funcs_t s31_wifi_osi_funcs;
        cfg.osi_funcs = &s31_wifi_osi_funcs;
    
    }
    cfg.wpa_crypto_funcs = g_wifi_default_wpa_crypto_funcs;
    {
        extern int aes_wrap(const unsigned char *kek, size_t kek_len, int n,
                            const unsigned char *plain, unsigned char *cipher);
        extern int aes_unwrap(const unsigned char *kek, size_t kek_len, int n,
                              const unsigned char *cipher, unsigned char *plain);
        cfg.wpa_crypto_funcs.size = sizeof(wpa_crypto_funcs_t);
        cfg.wpa_crypto_funcs.version = ESP_WIFI_CRYPTO_VERSION;
        cfg.wpa_crypto_funcs.aes_wrap = (esp_aes_wrap_t)aes_wrap;
        cfg.wpa_crypto_funcs.aes_unwrap = (esp_aes_unwrap_t)aes_unwrap;
    }
    /* buffer counts sized against the working IDF station example
     * (sdkconfig: static_rx=10, dynamic_rx=32, dynamic_tx=32). The
     * previous 6/4/6 left the blob's dynamic TX eb pool at six entries:
     * the connect-time scan/beacon traffic drained it instantly and
     * every auth frame died in esf_buf_alloc before reaching the pp
     * queues - the entire "TX never transmits" story. 16 keeps the SRAM
     * arena inside its budget while leaving real headroom. */
    /* known-RX-alive shape (12-22 sessions): 6/4/6 over a 64 KiB SRAM
     * pool. Every deviation tested so far (10/16/16, 6/8/10, pool 192K)
     * left the radio deaf - the RX DMA ring is sensitive to the buffer
     * count, so reintroductions happen one field at a time. */
    cfg.static_rx_buf_num = 6;
    cfg.dynamic_rx_buf_num = 4;
    cfg.tx_buf_type = 1; /* dynamic TX */
    cfg.static_tx_buf_num = 0;
    cfg.dynamic_tx_buf_num = 6;
    cfg.ampdu_rx_enable = 1;
    cfg.ampdu_tx_enable = 1;
    cfg.amsdu_tx_enable = 0;
    cfg.nvs_enable = 0;
    cfg.rx_ba_win = 6;
    cfg.wifi_task_core_id = 0;

    esp_err_t rc = esp_wifi_init_internal(&cfg);
    printf("s31-wifi: esp_wifi_init_internal rc=%d\n", (int)rc);
    /* MAC window 0x40a8/0x40ac probe: both read 0 right after init and are
     * written by the blob itself during start/scan (board-verified), so
     * they are state-machine outputs, not a config we can pin. */
    {
        volatile uint32_t *rxacc = (volatile uint32_t *)0x201040a8u;
        printf("s31-wifi: rxacc post-init a8=%08x ac=%08x\n", rxacc[0], rxacc[1]);
    }
    if (rc != ESP_OK) {
        printf("s31-wifi: esp_wifi_init_internal failed=%d\n", (int)rc);
        return (int32_t)rc;
    }
    (void)esp_wifi_internal_set_log_level(WIFI_LOG_VERBOSE);
    (void)esp_wifi_internal_set_log_mod(WIFI_LOG_MODULE_WIFI,
                                        0xffffffffu, true);
    /* the phy submodule prints the cal/dco/rx-bias messages the deaf
     * boots need to explain themselves */
    (void)esp_wifi_internal_set_log_mod(WIFI_LOG_MODULE_ALL,
                                        0xffffffffu, true);
    rc = esp_supplicant_init();
    if (rc != ESP_OK) {
        printf("s31-wifi: esp_supplicant_init failed=%d\n", (int)rc);
        return (int32_t)rc;
    }
    /* IDF v6.1.1 libnet80211.a reads slot 27 (offset 0x6c: wpa_parse_wpa_ie_scan_only)
     * from struct wpa_funcs, whereas prebuilt libwpa_supplicant.a allocates 27 slots.
     * Re-allocate a 28-slot copy with slot 27 zeroed so libnet80211 falls back cleanly. */
    {
        extern void *wpa_cb;
        extern int esp_wifi_register_wpa_cb_internal(void *cb);
        extern void *llgo_osal_calloc_internal(size_t n, size_t size);
        extern void llgo_osal_free(void *p);
        if (wpa_cb != NULL) {
            void **grown = (void **)llgo_osal_calloc_internal(28, sizeof(void *));
            if (grown != NULL) {
                memcpy(grown, wpa_cb, 27 * sizeof(void *));
                grown[27] = NULL;
                void *old = wpa_cb;
                wpa_cb = grown;
                esp_wifi_register_wpa_cb_internal(grown);
                llgo_osal_free(old);
            }
        }
    }
    espradio_netif_init_netstack_cb();
    /* The wifi blob init's ROM helpers re-point mtvec/mtvt at ROM tables;
     * re-seat ours (the CLIC slots) so SHV=1 lines vector to real
     * handlers instead of the ROM's zero slots. The BT glue does the
     * same after its init. */
    {
        extern void llgo_osal_mtvec_reinstall(void);
        llgo_osal_mtvec_reinstall();
    }
    return 0;
}

int32_t espradio_c3_wifi_start_sta_mode(void) {
    return (int32_t)esp_wifi_set_mode(WIFI_MODE_STA);
}

int32_t espradio_esp_wifi_start(void) {
    extern void s31_trace_gate_set(int on);
    extern int s31_trace_ix_get(void);
    s31_trace_gate_set(1);
    printf("=== start trace begins (ix=%d) ===\n", s31_trace_ix_get());
    esp_err_t rc = esp_wifi_start();
    printf("=== start trace ends rc=%d (ix=%d) ===\n", (int)rc, s31_trace_ix_get());
    s31_trace_gate_set(0);
    if (rc == ESP_OK) {
        espradio_netif_init_netstack_cb();
        esp_wifi_set_ps(WIFI_PS_NONE);
    }
    return (int32_t)rc;
}

int32_t espradio_c3_wifi_set_ps_none(void) {
    return (int32_t)esp_wifi_set_ps(WIFI_PS_NONE);
}

int32_t espradio_c3_wifi_set_max_tx_power(int32_t qdbm) {
    return (int32_t)esp_wifi_set_max_tx_power((int8_t)qdbm);
}

int32_t espradio_c3_wifi_stop(void) {
    s_sta_connected = 0;
    s_tx_enabled = 0;
    return (int32_t)esp_wifi_stop();
}

int32_t espradio_c3_wifi_disconnect(void) {
    return (int32_t)esp_wifi_disconnect();
}

int32_t espradio_set_mode(int32_t mode) {
    return (int32_t)esp_wifi_set_mode((wifi_mode_t)mode);
}

int32_t espradio_set_country_eu_manual(void) {
    wifi_country_t c = {
        .cc = "CN",
        .schan = 1,
        .nchan = 13,
        .max_tx_power = 20,
        .policy = WIFI_COUNTRY_POLICY_MANUAL,
    };
    return (int32_t)esp_wifi_set_country(&c);
}

/* BSSID/channel lock: set before Connect to skip the connect-time channel
 * sweep entirely. The inner scan (type 0x50f) collects zero BSS entries even
 * while the target beacon is on air, so hand the blob a pinned target and
 * let the auth frame fly straight. */
static uint8_t s_bssid_lock_en;
static uint8_t s_bssid_lock[6];
static uint8_t s_chan_lock;

/* Pin the station management TX rate: auth/assoc leave set_tx_desc with
 * rate_idx=2 (5.5M) on most branches; the AP may not hear the auth frame
 * at that rate. Force 1 Mbps DSSS (WIFI_PHY_RATE_1M_L = 0x00) and see if
 * the auth response finally comes back. */
/* keep-awake experiment: force every modem domain out of sleep gating
 * across the auth window. The working IDF runs FORCE_ON=0, so if this
 * changes the auth outcome the pm_sleep_lock stub is causal. */
#define OSAL_REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

extern int ets_printf(const char *, ...);

int32_t llgo_wifi_keepawake(int32_t en) {
    if (en) {
        OSAL_REG32(0x20109C00u + 0x08u) |= 0x07FFDB60u; /* SYSCON FORCE_ON wifi/bb/fe/mac bits */
        OSAL_REG32(0x2010F000u + 0x18u) |= 0x1u;        /* LPCON clk_wifipwr_en */
        OSAL_REG32(0x2010F000u + 0x1Cu) |= 0x7u;        /* LPCON FORCE_ON */
        ets_printf("[keepaw] modem force-on applied\n");
    }
    return 0;
}

int32_t llgo_wifi_set_mgmt_rate(int32_t rate) {
    return (int32_t)esp_wifi_config_80211_tx_rate(WIFI_IF_STA, (wifi_phy_rate_t)rate);
}

int32_t llgo_wifi_set_sweep_dwell(int32_t ms) {
    /* The connect-time sweep's per-channel dwell comes from
     * app_scan_params (+0 active min, +4 active max; the ROM's
     * scan_set_current_scan_times clamps at 1500). 120ms against a
     * ~102ms beacon period makes the ch1 dwell a phase lottery - a
     * miss walks the sweep through all 13 channels and its no-match
     * completion path wedges the blob (ieee80211_ioctl.c 2688). 250ms
     * guarantees at least two beacons per dwell, so the pinned-BSSID
     * match lands on the first dwell every boot. */
    if (ms < 20) ms = 20;
    if (ms > 1500) ms = 1500;
    extern uint8_t app_scan_params[];
    *(volatile uint32_t *)(uintptr_t)(app_scan_params + 0) = (uint32_t)ms;
    *(volatile uint32_t *)(uintptr_t)(app_scan_params + 4) = (uint32_t)ms;
    ets_printf("[sweep] dwell=%d\n", ms);
    return 0;
}

int32_t llgo_pm_force_awake(int32_t on) {
    /* The modem-sleep suspect: the OSAL pm_sleep_lock stubs are empty,
     * and the archive logged the modem domain powering down ~1-2 s after
     * start - exactly when the auth attempt fires. Force the modem
     * state and report pm_is_sleeping before/after. */
    extern int32_t pm_is_sleeping(void);
    extern void pm_mac_force_disable_modem_state(int32_t disable);
    ets_printf("[pm] sleeping-before=%d\n", (int)pm_is_sleeping());
    if (on) {
        pm_mac_force_disable_modem_state(on);
        ets_printf("[pm] force-disable=%d sleeping-after=%d\n",
                   (int)on, (int)pm_is_sleeping());
    }
    return 0;
}

/* The txq-arm suspect: shim hal_mac_txq_enable (the blob's RAM alias
 * resolves here via --wrap) and count calls. A zero count during the
 * connect = the arm chain never ran. */
volatile uint32_t llgo_txq_enable_calls;
volatile uint32_t llgo_txq_enable_last_arg0;
volatile uint32_t llgo_txq_enable_last_arg1;

/* lmacTxFrame invocation counter: the auth frame dies somewhere
 * between the pp enqueue and the desc programming - this shim tells
 * whether lmacTxFrame (2f01d6a6) is even reached. */
static volatile uint32_t s_txframe_cnt;
static volatile uint32_t s_txframe_ret;
static uint32_t s_txframe_orig;

static uint32_t llgo_txframe_thunk(uint32_t a, uint32_t b, uint32_t c,
                                   uint32_t d, uint32_t e, uint32_t f,
                                   uint32_t g, uint32_t h) {
    s_txframe_cnt++;
    uint32_t r = ((uint32_t (*)(uint32_t, uint32_t, uint32_t,
                               uint32_t, uint32_t, uint32_t,
                               uint32_t, uint32_t))s_txframe_orig)(a, b, c, d,
                                                                   e, f, g, h);
    s_txframe_ret = r;
    return r;
}

int32_t llgo_txframe_hook(void) {
    /* lmacTxFrame itself is not in the pp_wdev_funcs table (live romslot
     * dump confirms: tbl[58]=__call_lmacSetTxFrame, tbl[33]=__call_lmacTxDone,
     * no lmacTxFrame spelling anywhere). The descriptor-setup call is the
     * one step before the transmit kick, so count through the
     * lmacSetTxFrame trampoline slot; lmacTxDone through slot 33 reports
     * completions. */
    static const uint32_t variants[] = {
        0x2f800de8u, /* __call_lmacSetTxFrame (tbl[58]) */
        0x2f8354a0u, /* lmacSetTxFrame ROM copy */
        0x2f01d6a6u, /* RAM copies, in case a build relocates */
        0x2f800df0u, /* __call_lmacTxFrame */
        0x2f834562u, /* lmacTxFrame ROM copy */
    };
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    if (tbl < 0x2f000000u || tbl >= 0x2f080000u) return -1;
    if (s_txframe_orig) return 0;
    int32_t hooked = -2;
    for (uint32_t i = 0; i < 400u; i++) {
        volatile uint32_t *cell = (volatile uint32_t *)(uintptr_t)(tbl + i * 4u);
        uint32_t v = *cell;
        for (uint32_t k = 0; k < 5u; k++) {
            if (v == variants[k]) {
                if (hooked < 0) {
                    s_txframe_orig = v;
                    *cell = (uint32_t)(uintptr_t)llgo_txframe_thunk;
                    hooked = (int32_t)i;
                    ets_printf("[txfh] hooked tbl[%u]=%08x\n",
                               (unsigned)i, (unsigned)v);
                } else {
                    ets_printf("[txfh] also tbl[%u]=%08x\n",
                               (unsigned)i, (unsigned)v);
                }
            }
        }
    }
    if (hooked < 0) {
        /* nothing matched - print the ROM-range slots so the real
         * lmacTxFrame spelling is visible in the log */
        for (uint32_t i = 0; i < 400u; i++) {
            uint32_t v = *(volatile uint32_t *)(uintptr_t)(tbl + i * 4u);
            if (v >= 0x2f800000u && v < 0x2f840000u) {
                ets_printf("[txfh] romslot tbl[%u]=%08x\n", (unsigned)i, (unsigned)v);
            }
        }
    }
    return hooked;
}

int32_t llgo_txframe_count(void) { return (int32_t)s_txframe_cnt; }

/* ---- direct connect: feed a prescan bss record to cnx_connect_to_bss ----
 *
 * The connect sweep's per-frame rx delivery is a boot-level lottery
 * (frames reach our prom tap while the sweep's own match path sees
 * nothing), but the prescan's general scan fills the blob's ap list
 * reliably. The scan-match path itself just walks that list and hands
 * records to cnx_connect_to_bss (401617a0), which turns a record into
 * cnx_connect_op -> ieee80211_mlme_connect_bss -> auth with no scan
 * at all. Capture the record for bssid into our own PSRAM pool (the
 * list links through record word 0; the cnx side requires word 0 to
 * be the station node - patch the snapshot, never the live list), and
 * hand the snapshot over.
 *
 * Record facts read off the disassembly: list head = g_ic+312, count
 * = scannum (2f02d134), next link at +0, bssid at +4, rssi byte at
 * +45, ssid at +51, channel byte at +171, sec-channel byte at +172,
 * cnx state byte at +308; cnx_connect_to_bss panics (log + spin) when
 * *(rec) != *(g_ic+16), so the node word is forced before the call.
 * Records come from the OSAL arena in PSRAM; their allocation size is
 * read from the arena block header at rec-8. */
#define BSS_SNAP_SLOTS 2u
#define BSS_SNAP_SIZE 1408u
static uint8_t s_bss_snap[BSS_SNAP_SLOTS][BSS_SNAP_SIZE]
    __attribute__((section(".psram_bss"), aligned(8)));
static uint8_t s_bss_snap_used;

static int bss_addr_ok(uint32_t a) {
    return (a >= 0x2f000000u && a < 0x2f800000u) ||
           (a >= 0x50000000u && a < 0x60000000u);
}

/* Read-only probe: is this BSSID in the scan ap list the blob's connect
 * reuses? Same head (g_ic+312) and record layout (+0 next, +4 bssid) as
 * llgo_bss_direct_connect - the fill-and-leave prescan uses it to tell
 * "this candidate is not on air" from "the radio is deaf". */
int32_t llgo_bss_list_has(const uint8_t *bssid6) {
    extern uint8_t g_ic[];
    uint32_t rec = *(volatile uint32_t *)(uintptr_t)(g_ic + 312u);
    for (uint32_t i = 0; i < 32u && rec; i++) {
        if (!bss_addr_ok(rec)) return 0;
        volatile uint8_t *r = (volatile uint8_t *)(uintptr_t)rec;
        if (memcmp((const void *)(r + 4u), bssid6, 6) == 0) return 1;
        rec = *(volatile uint32_t *)(uintptr_t)rec;
    }
    return 0;
}

extern int32_t llgo_txchain_hook(void);
extern void llgo_txchain_report(void);
extern void llgo_authpath_report(void);
extern int32_t llgo_code_dump(uint32_t addr, uint32_t words);

static void s31_eb_dump(const char *tag, volatile uint32_t *e) {
    ets_printf("[ebdump] %s eb=%08x\n", tag, (unsigned)(uintptr_t)e);
    for (uint32_t w = 0; w < 96u; w += 4u) {
        ets_printf("[ebd+%02u] %08x %08x %08x %08x\n", (unsigned)(w * 4u),
                   (unsigned)e[w], (unsigned)e[w + 1u], (unsigned)e[w + 2u],
                   (unsigned)e[w + 3u]);
    }
}

static void s31_macstat_dump(const char *tag) {
    static const uint32_t offs[24] = {
        0x20, 0x24, 0x28, 0x2c, 0x80, 0x84, 0x88, 0x8c,
        0xa0, 0xa4, 0xa8, 0xac, 0xc0, 0xc4, 0xc8, 0xcc,
        0xd0, 0xd4, 0xd8, 0xdc, 0xe0, 0xe4, 0xe8, 0xec};
    ets_printf("[mstat] %s\n", tag);
    for (uint32_t i = 0; i < 24u; i += 4u) {
        ets_printf("[mstat] %02x:%08x %02x:%08x %02x:%08x %02x:%08x\n",
                   (unsigned)offs[i], (unsigned)*(volatile uint32_t *)(uintptr_t)(0x20104000u + offs[i]),
                   (unsigned)offs[i+1u], (unsigned)*(volatile uint32_t *)(uintptr_t)(0x20104000u + offs[i+1u]),
                   (unsigned)offs[i+2u], (unsigned)*(volatile uint32_t *)(uintptr_t)(0x20104000u + offs[i+2u]),
                   (unsigned)offs[i+3u], (unsigned)*(volatile uint32_t *)(uintptr_t)(0x20104000u + offs[i+3u]));
    }
}

int32_t llgo_bss_direct_connect(const uint8_t *bssid6, int32_t channel) {
    extern uint8_t g_ic[];
    uint32_t node = *(volatile uint32_t *)(uintptr_t)(g_ic + 16u);
    uint32_t rec = *(volatile uint32_t *)(uintptr_t)(g_ic + 312u);
    uint32_t found = 0;
    extern uint16_t scannum;
    ets_printf("[bsscap] head=%08x node=%08x scannum=%u want=%02x:%02x:%02x:%02x:%02x:%02x ch=%d\n",
               (unsigned)rec, (unsigned)node, (unsigned)scannum,
               bssid6[0], bssid6[1], bssid6[2], bssid6[3], bssid6[4], bssid6[5],
               (int)channel);
    if (!bss_addr_ok(node)) return -4;
    for (uint32_t i = 0; i < 32u && rec; i++) {
        if (!bss_addr_ok(rec)) { ets_printf("[bsscap] bad rec=%08x\n", (unsigned)rec); return -2; }
        volatile uint8_t *r = (volatile uint8_t *)(uintptr_t)rec;
        if (memcmp((const void *)(r + 4u), bssid6, 6) == 0) { found = rec; break; }
        ets_printf("[bsscap] rec[%u]=%08x bssid=%02x:%02x:%02x:%02x:%02x:%02x rssi=%d meta=42:%02x 43:%02x 44:%02x 46:%02x ssid=",
                   (unsigned)i, (unsigned)rec, r[4], r[5], r[6], r[7], r[8], r[9],
                   (int)(int8_t)r[45], r[42], r[43], r[44], r[46]);
        for (uint32_t k = 0; k < 12u; k++) {
            uint8_t c = r[10 + k];
            if (!c) break;
            ets_printf("%c", (c >= 32 && c < 127) ? c : '.');
        }
        ets_printf("\n");
        rec = *(volatile uint32_t *)(uintptr_t)rec;
    }
    if (!found) return -1;
    llgo_txchain_hook();
    llgo_txframe_hook();
    /* the ap-list records are the 256-byte scan_bss structs (list stride
     * 0x100): bssid +4, ssid +10, len +42, rssi +45 - no channel byte.
     * Copy exactly the scan record, then translate the cnx-side fields
     * cnx_connect_to_bss reads: channel goes in at +171 (from the scan
     * pin, not the record), sec-channel 0 at +172. */
    uint32_t slot = (s_bss_snap_used < BSS_SNAP_SLOTS) ? s_bss_snap_used : 0u;
    memcpy(s_bss_snap[slot], (const void *)(uintptr_t)found, 256u);
    uint32_t old0 = *(volatile uint32_t *)(uintptr_t)(s_bss_snap[slot] + 0u);
    *(volatile uint32_t *)(uintptr_t)(s_bss_snap[slot] + 0u) = node;
    s_bss_snap[slot][171] = (uint8_t)channel;
    s_bss_snap[slot][172] = 0u;
    if (s_bss_snap_used < BSS_SNAP_SLOTS) s_bss_snap_used++;
    /* The scan record is a different struct from the cnx bss the
     * connect path consumes. On the normal path scan_parse_beacon ->
     * cnx_update_bss_more -> ieee80211_setup_rates fills the cnx rates
     * list at +0x73 (count) / +0x74 (values); that never runs for this
     * snapshot (probe: rec73=0 on every record). With the count at 0,
     * ieee80211_add_rates writes nothing and the assoc request the blob
     * builds carries no Supported Rates IE at all. Fill the 802.11b/g
     * set the AP advertises so the assoc frame is a valid request. */
    {
        static const uint8_t rates8[8] = {0x82, 0x84, 0x8b, 0x96,
                                          0x0c, 0x12, 0x18, 0x24};
        s_bss_snap[slot][0x73] = 8u;
        for (uint32_t i = 0; i < 8u; i++) {
            s_bss_snap[slot][0x74 + i] = rates8[i];
        }
    }
    {
        volatile uint8_t *rr = (volatile uint8_t *)(uintptr_t)found;
        ets_printf("[rates] rec73=%u rec70=%02x%02x%02x%02x snap73=%u\n",
                   (unsigned)rr[0x73], rr[0x70], rr[0x71], rr[0x72], rr[0x74],
                   (unsigned)s_bss_snap[slot][0x73]);
        ets_printf("[rates] rec70w:");
        for (uint32_t i = 0x70u; i < 0x84u; i++) ets_printf(" %02x", rr[i]);
        ets_printf("\n");
        {
            /* ieee80211_setup_rates copies from the node's list at
             * +0x155 (count) / +0x156 (rates) - probe it to tell an
             * empty source table from a never-called setup. */
            uint32_t nd = *(volatile uint32_t *)(uintptr_t)found;
            if (bss_addr_ok(nd)) {
                volatile uint8_t *nb = (volatile uint8_t *)(uintptr_t)nd;
                ets_printf("[nodert] node=%08x cnt155=%u r156:",
                           (unsigned)nd, (unsigned)nb[0x155]);
                for (uint32_t i = 0; i < 8u; i++) ets_printf(" %02x", nb[0x156 + i]);
                ets_printf("\n");
            }
        }
    }
    ets_printf("[bsscap] snap slot=%u from=%08x size=256 w0=%08x->%08x ch=%d rssi=%d\n",
               (unsigned)slot, (unsigned)found,
               (unsigned)old0, (unsigned)node, (int)channel,
               (int)(int8_t)s_bss_snap[slot][45]);
    /* cnx_connect_to_bss itself is a blob-local symbol, but the exported
     * cnx_csa_fn_process hands it the pending-bss anchor (the word right
     * after g_cnxMgr in the blob .bss) and clears the anchor after the
     * call - park the snapshot there and let the exported entry drive the
     * connect. The slot is addressed off the g_cnxMgr symbol: blob .bss
     * addresses move with every link when our own statics change size.
     *
     * cnx_csa_fn_process reads the channel from g_ic+496/497 (the cnx
     * state the scan-match path fills before parking the anchor), and
     * cnx_connect_to_bss compares bss->171 with the chm current channel:
     * equal takes the direct cnx_connect_op path, different goes through
     * chm_acquire_lock and hangs the caller in this bare-metal env (the
     * dc6 boot died inside it). So put the PHY and the chm bookkeeping
     * on the target channel first - same-channel delivery every time. */
    *(volatile uint8_t *)(uintptr_t)(g_ic + 496u) = (uint8_t)channel;
    *(volatile uint8_t *)(uintptr_t)(g_ic + 497u) = 0u;
    /* read-only look at the GetAccess instance table (56-byte stride;
     * our_instances_ptr holds this table's base, so dereference it rather
     * than pinning the address - no writes here, the v12 self-referential
     * fill is retracted). */
    extern uint32_t our_instances_ptr;
    uint32_t instbase = our_instances_ptr;
    if (instbase < 0x2f000000u || instbase >= 0x2f080000u) instbase = 0;
    for (uint32_t i = 0; i < 6u && instbase; i++) {
        volatile uint32_t *ent =
            (volatile uint32_t *)(uintptr_t)(instbase + 56u * i);
        ets_printf("[txqreg] q%u w0=%08x w52=%08x\n", (unsigned)i,
                   (unsigned)ent[0],
                   (unsigned)*(volatile uint32_t *)(uintptr_t)((uint8_t *)ent + 52u));
    }
    extern int phy_change_channel(uint8_t, uint8_t, uint8_t);
    extern void *chm_get_chan_info(uint8_t);
    extern void chm_set_current_channel(void *);
    extern void *chm_get_current_channel(void);
    phy_change_channel((uint8_t)channel, 0u, 0u);
    chm_set_current_channel(chm_get_chan_info((uint8_t)channel));
    ets_printf("[dc] pre-csa ch=%d cur=%d\n", (int)channel,
               (int)*(volatile uint8_t *)chm_get_current_channel());
    extern void cnx_csa_fn_process(void);
    extern uint8_t g_cnxMgr[];
    volatile uint32_t *anchor = (volatile uint32_t *)(g_cnxMgr + 0x1490u);
    /* Build a real cnx bss slot: cnx_bss_alloc picks a g_cnxMgr slot
     * (stride 0x510) and cnx_bss_init zeroes it, stores the node at [0]
     * and initialises the rate table. Then fill what the
     * scan_parse_beacon conversion would set, from the scan record:
     *   +0x4   bssid (cnx_update_bss does memcpy(bss+4, frame+0x10, 6))
     *   +0x18  ssid bytes, +0x28 u16 ssid length (cnx_update_bss_more)
     *   +0x73  rate count +0x74 rates (ieee80211_setup_rates)
     *   +0xab  channel, +0xac = 0
     * cnx_update_bss_more itself is NOT replayed: it expects the parsed
     * beacon struct (IE pointers at 0x1c/0x34/0x3c/0xa0/0xbc/0xc0), not
     * the 256B scan record - calling it with the record crashes at
     * memcpy(bss+0x18, rec[0x1c]=0, 8) in ROM memcpy.
     * What matters: cnx_bss_init leaves +0xc (flags) at 0, where bit0 is
     * the PTK-initialised flag (set by esp_wifi_wpa_ptk_init_done_internal,
     * cleared by cnx_sta_leave/cnx_node_leave). On the raw snapshot that
     * offset holds SSID text ("-pow"), so bit0 was accidentally 1 and
     * cnx_auth_done always took its already-connected early return. */
    uint32_t cbss = 0;
    {
        extern uint32_t cnx_bss_alloc(const void *bssid, int32_t a1, uint32_t a2);
        extern void cnx_bss_init(uint32_t bss, uint32_t arg);
        static const uint8_t rates8[8] = {0x82, 0x84, 0x8b, 0x96,
                                          0x0c, 0x12, 0x18, 0x24};
        uint32_t auth = (uint32_t)*(volatile uint8_t *)(uintptr_t)(found + 0x98u);
        cbss = cnx_bss_alloc((const void *)(uintptr_t)(found + 4u), 0, auth);
        ets_printf("[cnxr] bss=%08x\n", (unsigned)cbss);
        if (cbss >= 0x2f000000u && cbss < 0x2f080000u) {
            volatile uint8_t *b = (volatile uint8_t *)(uintptr_t)cbss;
            volatile uint8_t *r = (volatile uint8_t *)(uintptr_t)found;
            cnx_bss_init(cbss, node);
            for (uint32_t i = 0; i < 6u; i++) b[4u + i] = r[4u + i];
            for (uint32_t i = 0; i < 8u; i++) b[0x18u + i] = r[0xau + i];
            b[0x28] = r[0x2au];
            b[0x29] = 0u;
            b[0x73] = 8u;
            for (uint32_t i = 0; i < 8u; i++) b[0x74u + i] = rates8[i];
            b[0xab] = (uint8_t)channel;
            b[0xac] = 0u;
            ets_printf("[cnxr] init+fill ok +0=%08x +4=%08x +0xc=%08x +0x28=%u +0x73=%u ch=%u\n",
                       (unsigned)*(volatile uint32_t *)(uintptr_t)cbss,
                       (unsigned)*(volatile uint32_t *)(uintptr_t)(cbss + 4u),
                       (unsigned)*(volatile uint32_t *)(uintptr_t)(cbss + 0xcu),
                       (unsigned)*(volatile uint8_t *)(uintptr_t)(cbss + 0x28u),
                       (unsigned)*(volatile uint8_t *)(uintptr_t)(cbss + 0x73u),
                       (unsigned)*(volatile uint8_t *)(uintptr_t)(cbss + 0xabu));
            {
                /* RSN IE source for the assoc request: the construct
                 * reads the STA profile RSN pointer at g_ic+52 when
                 * esp_wifi_sta_prof_is_wpa_internal() is true and
                 * g_ic+64 is null (40146b1a..40146b4c). Probe those and
                 * the raw 256B scan record for the RSN IE bytes. */
                extern int32_t esp_wifi_sta_prof_is_wpa_internal(void);
                uint32_t rsn52 = *(volatile uint32_t *)(uintptr_t)(g_ic + 52u);
                uint32_t x64 = *(volatile uint32_t *)(uintptr_t)(g_ic + 64u);
                int32_t iswpa = esp_wifi_sta_prof_is_wpa_internal();
                ets_printf("[rsnp] iswpa=%d rsn52=%08x x64=%08x\n",
                           (int)iswpa, (unsigned)rsn52, (unsigned)x64);
                if (rsn52 >= 0x2f000000u && rsn52 < 0x2f080000u) {
                    volatile uint8_t *rb = (volatile uint8_t *)(uintptr_t)rsn52;
                    ets_printf("[rsnp] ie:");
                    for (int i = 0; i < 24; i++)
                        ets_printf(" %02x", (unsigned)rb[i]);
                    ets_printf("\n");
                }
                {
                    volatile uint8_t *r2 = (volatile uint8_t *)(uintptr_t)found;
                    ets_printf("[rec256]");
                    for (int i = 0; i < 256; i++)
                        ets_printf(" %02x", (unsigned)r2[i]);
                    ets_printf("\n");
                }
            }
        }
    }
    *anchor = (cbss >= 0x2f000000u && cbss < 0x2f080000u)
                  ? cbss
                  : (uint32_t)(uintptr_t)s_bss_snap[slot];
    llgo_txchain_report();
    llgo_authpath_report();
    ets_printf("[icx] pre 208=%u 209=%u\n",
               (unsigned)(uint8_t)g_ic[0x208], (unsigned)(uint8_t)g_ic[0x209]);
    cnx_csa_fn_process();
    ets_printf("[icx] post 208=%u 209=%u\n",
               (unsigned)(uint8_t)g_ic[0x208], (unsigned)(uint8_t)g_ic[0x209]);
    if ((uint8_t)g_ic[0x208] == 0u && (uint8_t)g_ic[0x209] == 0u) {
        /* scan_reset_cipher_and_akm() seeds this word to 0x0101 on the
         * normal scan-parse path; DirectConnect skips that path, so the
         * bytes stay 0 and the assoc->run gate
         * ((ic[0x208]-1)&0xff <= 1) in ieee80211_sta_new_state refuses
         * cnx_auth_done (the only poster of WIFI_EVENT_STA_CONNECTED). */
        g_ic[0x208] = 1u;
        g_ic[0x209] = 1u;
        ets_printf("[icx] set 208=1 209=1\n");
    }
    {
        /* WPA2 assoc: the assoc-request constructor (ieee80211_assoc_req_construct,
         * 40146b1a) adds the RSN IE only when esp_wifi_sta_prof_is_wpa_internal()
         * is true (g_ic[0x209] in {2,3,6}) and the STA profile RSN pointer at
         * g_ic+52 is non-null (with g_ic+64 null). DirectConnect skips
         * scan_profile_check, which is what fills those, so h rejected the
         * assoc request with status 13 (invalid IE). Supply h's beacon RSN IE
         * (30 14 01 00 00 0f ac 04 01 00 00 0f ac 04 01 00 00 0f ac 02 00 00);
         * the constructor copies from ptr+2 using the length byte at ptr+3. */
        static const uint8_t s_rsn_h[] = {
            0x16, 0x00,
            0x30, 0x14,
            0x01, 0x00, 0x00, 0x0f, 0xac, 0x04,
            0x01, 0x00, 0x00, 0x0f, 0xac, 0x04,
            0x01, 0x00, 0x00, 0x0f, 0xac, 0x02,
            0x00, 0x00
        };
        /* Authmode enum here is 1-based (string table at 0x4005bcb0:
         * 3=WPA-PSK, 4=WPA2-PSK, 5=WPA/WPA2-PSK). Cipher enum:
         * 4=CCMP. Set WPA2-PSK + CCMP to match h's RSN IE. */
        /* 0x209 must be 2/3/6 for esp_wifi_sta_prof_is_wpa_internal()
         * (which gates the RSN IE copy into the assoc request); 4 fails
         * that check and h rejects the assoc with status 13. */
        g_ic[0x209] = 3u;
        /* Cipher fields copied into the cnx bss/security struct
         * (cnx_update_bss_more: bss+672 <- g_ic+524, bss+676 <- g_ic+528):
         * pairwise/group = CCMP (4). */
        /* arg map from the "security:" log: pairwise=bss+522 <- g_ic+0x20a,
         * group=bss+524 <- g_ic+0x20c, pmf=u16@bss+528 <- u16@g_ic+528.
         * So pairwise cipher goes in 0x20a, group in 0x20c; leave pmf 0. */
        g_ic[0x20a] = 3u;
        g_ic[0x20c] = 3u;
        {
            /* __wpa_send_eapol picks the EAPOL-Key descriptor type from
             * wpa_sm+468: 2 -> RSN (0x02), else WPA (0xfe). The only
             * writer is wpa_validate_wpa_ie, called only from the AP-side
             * hostap_new_assoc_sta, so the STA's gWpaSm (0x2f02e080)
             * never gets its version/key_mgmt set. Force WPA2 + PSK. */
            extern uint8_t gWpaSm[];
            volatile uint32_t *sm = (volatile uint32_t *)(uintptr_t)gWpaSm;
            sm[468u / 4u] = 2u;   /* WPA_VERSION_WPA2 */
            sm[472u / 4u] = 2u;   /* WPA_KEY_MGMT_PSK */
            sm[476u / 4u] = 1u;   /* akm bit0: passes PTKSTART mask 0x403cca1 */
            sm[560u / 4u] = 2u;   /* wpa_sm_key_request's wpa_version check */
            sm[496u / 4u] = 2u;   /* WPA_KEY_MGMT_PSK (wpa_set_profile maps authmode 3 -> 2) */
            ets_printf("[wpas] 468=%u 472=%u\n", (unsigned)sm[468u / 4u],
                       (unsigned)sm[472u / 4u]);
            {
                /* Run the normal supplicant bss setup (ssid/password/cipher
                 * from the profile): computes PMK into sm+144 and sets
                 * sm+64 = pmk_len (32). DirectConnect bypassed the whole
                 * wpa_sta_connect chain. */
                extern int32_t wpa_config_bss(const void *bssid);
                uint32_t b528 = sm[528u / 4u], b484 = sm[484u / 4u],
                         b532 = sm[532u / 4u], b64 = sm[64u / 4u];
                int32_t rc = wpa_config_bss((const void *)(uintptr_t)(found + 4u));
                {
                    extern int32_t wpa_set_passphrase(const void *pw);
                    extern const void *esp_wifi_sta_get_prof_password_internal(void);
                    const void *pw = esp_wifi_sta_get_prof_password_internal();
                    /* reset_nvs_pmk flag (g_ic+0x20e): makes wpa_set_passphrase
                     * run PBKDF2-SHA1 into the saved ap-info PMK instead of
                     * just copying an uninitialised stored PMK. */
                    g_ic[0x20e] = 1u;
                    int32_t r2 = wpa_set_passphrase(pw);
                    {
                        uint32_t iep = sm[524u / 4u];
                        if (iep >= 0x2f000000u && iep < 0x2f080000u) {
                            volatile uint8_t *ie = (volatile uint8_t *)(uintptr_t)iep;
                            ets_printf("[wpie] len=%u:", (unsigned)sm[528u / 4u]);
                            for (uint32_t i = 0; i < 44u; i++) ets_printf(" %02x", (unsigned)ie[i]);
                            ets_printf("\n");
                        }
                    }
                    ets_printf("[wpass] r=%d pw=%p sm64=%u pmk=%08x%08x\n",
                               (int)r2, pw, (unsigned)sm[64u / 4u],
                               (unsigned)*(volatile uint32_t *)(uintptr_t)(gWpaSm + 144u),
                               (unsigned)*(volatile uint32_t *)(uintptr_t)(gWpaSm + 148u));
                }
                ets_printf("[wcb3] rc=%d 528:%u->%u 484:%u->%u 532:%x->%x 64:%u->%u\n",
                           (int)rc, (unsigned)b528, (unsigned)sm[528u / 4u],
                           (unsigned)b484, (unsigned)sm[484u / 4u],
                           (unsigned)b532, (unsigned)sm[532u / 4u],
                           (unsigned)b64, (unsigned)sm[64u / 4u]);
                ets_printf("[wcb] rc=%d sm64=%u pmk0=%08x 560=%u 496=%08x\n",
                           (int)rc, (unsigned)sm[64u / 4u],
                           (unsigned)*(volatile uint32_t *)(uintptr_t)(gWpaSm + 144u),
                           (unsigned)sm[560u / 4u], (unsigned)sm[496u / 4u]);
                ets_printf("[wcb2] 488=%08x 492=%08x 500=%08x 504=%08x 524=%08x 528=%08x 348=%u 64=%u\n",
                           (unsigned)sm[488u / 4u], (unsigned)sm[492u / 4u],
                           (unsigned)sm[500u / 4u], (unsigned)sm[504u / 4u],
                           (unsigned)sm[524u / 4u], (unsigned)sm[528u / 4u],
                           (unsigned)sm[348u / 4u], (unsigned)sm[64u / 4u]);
            }
        }
        *(volatile uint16_t *)(uintptr_t)(g_ic + 528u) = 0u;
        *(volatile uint32_t *)(uintptr_t)(g_ic + 52u) = (uint32_t)(uintptr_t)s_rsn_h;
        ets_printf("[wpa2] 209=%u rsn52=%08x\n",
                   (unsigned)(uint8_t)g_ic[0x209],
                   (unsigned)*(volatile uint32_t *)(uintptr_t)(g_ic + 52u));
        /* The beacon security-level check (4016b830) compares the parsed
         * beacon's RSN IE pointer (beacon+160) with the cnx bss's stored
         * RSN IE pointer (bss+1140, filled by cnx_update_bss_more). Without
         * it every beacon from h logs "Not our AP, security level doesn't
         * match" and bcn_timeout fires. Store h's RSN IE in IE layout
         * (id, len, body) - the same layout the parsed beacon pointer has. */
        static const uint8_t s_rsn_bss[22] = {
            0x30, 0x14,
            0x01, 0x00, 0x00, 0x0f, 0xac, 0x04,
            0x01, 0x00, 0x00, 0x0f, 0xac, 0x04,
            0x01, 0x00, 0x00, 0x0f, 0xac, 0x02,
            0x00, 0x00
        };
        if (cbss >= 0x2f000000u && cbss < 0x2f080000u) {
            /* Parsed-beacon field map (ieee80211_parse_beacon switch):
             *   +60 = RSN IE (id 48)   -> cnx bss +1145 (len+2) / +1146 (copy)
             *   +160 = RSNXE (id 244)  -> cnx bss +1140 (ptr)
             * The beacon security-level check compares +60 with bss+1145/1146
             * by memcmp, and +160 with bss+1140. h has an RSN IE and no RSNXE,
             * so fill 1145/1146 and leave 1140 null. */
            volatile uint8_t *b = (volatile uint8_t *)(uintptr_t)cbss;
            b[1145] = 22u;
            for (int i = 0; i < 22; i++) b[1146 + i] = s_rsn_bss[i];
            *(volatile uint32_t *)(uintptr_t)(cbss + 1140u) = 0u;
            ets_printf("[rsnb] bss+1145=%u +1146=%02x%02x +1140=%08x\n",
                       (unsigned)b[1145], (unsigned)b[1146], (unsigned)b[1147],
                       (unsigned)*(volatile uint32_t *)(uintptr_t)(cbss + 1140u));
        }
        ets_printf("[secp] ic: 20a=%u 20c=%u 212=%u 2a4=%u 2a5=%u | bss: 2e=%u 2f=%u 2e8=%u 2ea=%u 2ec=%u 2f6=%u 2fc=%u 4ba=%u 4bb=%u\n",
                   (unsigned)(uint8_t)g_ic[0x20a], (unsigned)(uint8_t)g_ic[0x20c],
                   (unsigned)(uint8_t)g_ic[0x212], (unsigned)(uint8_t)g_ic[0x2a4],
                   (unsigned)(uint8_t)g_ic[0x2a5],
                   cbss ? (unsigned)(*(volatile uint8_t *)(uintptr_t)(cbss + 46u)) : 0,
                   cbss ? (unsigned)(*(volatile uint8_t *)(uintptr_t)(cbss + 47u)) : 0,
                   cbss ? (unsigned)(*(volatile uint8_t *)(uintptr_t)(cbss + 0x2e8u)) : 0,
                   cbss ? (unsigned)(*(volatile uint8_t *)(uintptr_t)(cbss + 0x2eau)) : 0,
                   cbss ? (unsigned)(*(volatile uint8_t *)(uintptr_t)(cbss + 0x2ecu)) : 0,
                   cbss ? (unsigned)(*(volatile uint8_t *)(uintptr_t)(cbss + 0x2f6u)) : 0,
                   cbss ? (unsigned)(*(volatile uint8_t *)(uintptr_t)(cbss + 0x2fcu)) : 0,
                   cbss ? (unsigned)(*(volatile uint8_t *)(uintptr_t)(cbss + 0x4bau)) : 0,
                   cbss ? (unsigned)(*(volatile uint8_t *)(uintptr_t)(cbss + 0x4bbu)) : 0);
    }
    {
        /* cnx_auth_done's first branch after the s4-null check is
         * `lw a5, 0xc(s4); andi a5,1; bnez -> .L1206` (obss scan and
         * return, skipping the whole connected-event block). s4 is
         * *(ic+0x10)+0xe4. Probe the flags word and whether the blob's
         * own cnx-bss array (g_cnxMgr, stride 0x510, see cnx_bss_alloc)
         * ever gets a populated entry (the proper scan->cnx path). */
        uint32_t p1 = *(volatile uint32_t *)(uintptr_t)(g_ic + 0x10u);
        uint32_t node = 0, flags = 0;
        if (p1 >= 0x2f000000u && p1 < 0x2f080000u) {
            node = *(volatile uint32_t *)(uintptr_t)(p1 + 0xe4u);
            if ((node >= 0x2f000000u && node < 0x2f080000u) ||
                (node >= 0x50f00000u && node < 0x51000000u))
                flags = *(volatile uint32_t *)(uintptr_t)(node + 0xcu);
        }
        ets_printf("[nf] p1=%08x node=%08x flags=%08x\n",
                   (unsigned)p1, (unsigned)node, (unsigned)flags);
        {
            extern uint8_t g_cnxMgr[];
            uint32_t cb = (uint32_t)(uintptr_t)g_cnxMgr;
            for (uint32_t ii = 0; ii < 4u; ii++) {
                uint32_t b = cb + ii * 0x510u;
                ets_printf("[cnxb %u] %08x %08x %08x %08x %08x %08x\n",
                           (unsigned)ii,
                           (unsigned)*(volatile uint32_t *)(uintptr_t)b,
                           (unsigned)*(volatile uint32_t *)(uintptr_t)(b + 4u),
                           (unsigned)*(volatile uint32_t *)(uintptr_t)(b + 8u),
                           (unsigned)*(volatile uint32_t *)(uintptr_t)(b + 0xcu),
                           (unsigned)*(volatile uint32_t *)(uintptr_t)(b + 0x10u),
                           (unsigned)*(volatile uint32_t *)(uintptr_t)(b + 0x14u));
            }
        }
    }
    uint32_t left = *anchor;
    ets_printf("[bsscap] done anchor=%08x txf=%u txfret=%08x\n",
               (unsigned)left, (unsigned)s_txframe_cnt, (unsigned)s_txframe_ret);
    llgo_txchain_report();
    llgo_authpath_report();
    /* the frame entered ppTxPkt (ic_tx_pkt tail-jumps to the RAM copy
     * at 2f01dcde) and died before lmacSetTxFrame - dump the RAM code
     * once so the gate can be read */
    static int s_dumped;
    if (!s_dumped) {
        s_dumped = 1;
        llgo_code_dump(0x2f01dcdeu, 96u);
    }
    /* ppTxPkt parks the eb on the per-AC wait list at pTxRx+ac*52+36
     * (ac = wDevCtrl+16 bits 20..23). The [txq] probe keeps showing
     * only q0/q1/q2 TXOP-armed, so the mgmt queue (q3/q4) never opens
     * and the parked frame never drains. Arm the mgmt txops manually
     * (hal_mac_txq_enable writes 0x20104d70 - q*16 bit30:31) and watch
     * the list drain into lmacSetTxFrame. */
    uint32_t ptx = *(volatile uint32_t *)(uintptr_t)0x2f07ff58u;
    uint32_t wc = *(volatile uint32_t *)(uintptr_t)0x2f07ff40u;
    uint32_t acv = 99;
    if (wc >= 0x2f000000u && wc < 0x2f080000u) {
        acv = (*(volatile uint32_t *)(uintptr_t)(wc + 16u) >> 20u) & 15u;
    }
    for (uint32_t ac = 0; ac < 6u; ac++) {
        uint32_t head = 0;
        if (ptx >= 0x2f000000u && ptx < 0x2f080000u) {
            head = *(volatile uint32_t *)(uintptr_t)(ptx + ac * 52u + 36u);
        }
        ets_printf("[waitq] ac=%u head=%08x\n", (unsigned)ac, (unsigned)head);
    }
    ets_printf("[waitq] ptx=%08x ac-chooser=%u\n", (unsigned)ptx, (unsigned)acv);
    /* dump the parked eb and its tx desc BEFORE the kick - ppProcessTxQ
     * rc=0 pulls the frame into lmacTxFrame but txf stays 0, so the
     * frame dies on one of lmacTxFrame's desc gates (attr bit16 /
     * offchan / P[16]&0xC00000 != 0x800000). The dump shows which. */
    uint32_t node0 = *(volatile uint32_t *)(uintptr_t)(ptx + 36u);
    if (bss_addr_ok(node0)) {
        volatile uint32_t *e =
            (volatile uint32_t *)(uintptr_t)(node0 - 48u);
        uint32_t P = e[13];
        ets_printf("[eb] w0=%08x w11=%08x w12=%08x P=%08x\n",
                   (unsigned)e[0], (unsigned)e[11], (unsigned)e[12],
                   (unsigned)P);
        s31_eb_dump("auth", e);
        if (bss_addr_ok(P)) {
            volatile uint32_t *d = (volatile uint32_t *)(uintptr_t)P;
            for (uint32_t w = 0; w < 16u; w += 4u) {
                ets_printf("[dsc+%02u] %08x %08x %08x %08x\n", (unsigned)w,
                           (unsigned)d[w], (unsigned)d[w + 1u],
                           (unsigned)d[w + 2u], (unsigned)d[w + 3u]);
            }
            /* the v16-exact one-shot desc patch on the fresh-parked
             * auth eb: P[0] bit3 (lmacSetTxFrame hard gate) and the P[4]
             * format bits = 2/legacy (else the NAN dead path). No attr
             * bit - with it the frame drains without ever radiating. */
            d[0] |= 0x408u;
            d[4] = (d[4] & ~0xc00000u) | 0x800000u;
            ets_printf("[patch] P0=%08x P4=%08x\n", (unsigned)d[0],
                       (unsigned)d[4]);
            {
                extern int32_t wDev_isNANPktInValidSlot(void *);
                extern uint32_t g_wdev_is_nan_pkt_in_valid_slot_cb[];
                int32_t nr = wDev_isNANPktInValidSlot((void *)(uintptr_t)node0 - 48);
                ets_printf("[nanchk] auth eb=%08x cb=%08x ret=%d\n",
                           (unsigned)(node0 - 48u),
                           (unsigned)*(volatile uint32_t *)(uintptr_t)g_wdev_is_nan_pkt_in_valid_slot_cb,
                           (int)nr);
            }
        }
    }
    /* hal_mac_txq_enable takes a txq handle pointer, not a number (the
     * v10 call dereferenced 3 and faulted). Its real effect is arming
     * the txop grant bits (30:31) in the queue's MMIO register at
     * 0x20104d70 - q*16; do that directly for the mgmt queues q3..q5. */
    /* arm the txop grant bits (30:31) at 0x20104d70 - q*16 for the
     * mgmt queues q3/q4 ONLY: q5's instance entry was never
     * lmacInitAc-initialized (attr byte 00) and a grant on it sends the
     * MAC engine through a NULL instance - the EXC mc=2 right after a
     * successful kick once the dport mask fix made grants real. */
    for (uint32_t q = 3; q < 5u; q++) {
        volatile uint32_t *txop = (volatile uint32_t *)(uintptr_t)(0x20104d70u - q * 16u);
        uint32_t before = *txop;
        *txop = before | 0xc0000000u;
        ets_printf("[arm] q%u %08x -> %08x\n", (unsigned)q,
                   (unsigned)before, (unsigned)*txop);
    }
    ets_printf("[arm] q3/q5 txop bits set, kicking ppProcessTxQ\n");
    /* nobody posts the TXQ service in this bare-metal boot (sig6 =
     * ioctl, sig7 = timer - neither drains the parked frame). Kick the
     * ROM ppProcessTxQ for every queue by hand: it pulls the frame via
     * ppSearchTxframe and converges into lmacTxFrame -> lmacSetTxFrame. */
    extern int32_t ppProcessTxQ(int32_t);
    /* q0..q4 only: q5's pull walks the fixed-rate/bounce queue whose
     * state the second attempt's wait-path re-park leaves mid-flight
     * (the EXC mc=2 on every second attempt). q5 frames are the blob's
     * own service's problem. */
    s31_macstat_dump("dc-pre");
    for (uint32_t q = 0; q < 5u; q++) {
        /* the ppProcessTxQ gate is lmacIsIdle (instances[q].18 == 0,
         * ROM 2f8342aa). Resetting the byte re-opens the gate for the
         * next attempt, but the second frame's processing then faults
         * in the dispatcher - the blob's connect state structurally
         * holds one in-flight attempt per boot in this environment
         * (the ride's reset-between-attempts is the correct model), so
         * the byte stays untouched. */
        int32_t rc = ppProcessTxQ((int32_t)q);
        ets_printf("[kick] q%u rc=%d txf=%u waitq0=%08x\n", (unsigned)q,
                   (int)rc, (unsigned)s_txframe_cnt,
                   (unsigned)*(volatile uint32_t *)(uintptr_t)(ptx + 36u));
    }
    s31_macstat_dump("dc-post");
    extern void ets_delay_us(uint32_t);
    /* kick #1 pulls the auth frame; the auth response lands ~50ms later
     * and the CNX machinery parks the assoc frame around +150ms. The
     * second sweep at +700ms pulls ONLY fresh frames - the wait path
     * re-parks the bounced auth with desc[0] bit16 set, and pulling
     * THAT frame faults the dispatcher (its desc pointer now points at
     * wait-state bookkeeping, whose callback slots are garbage). bit16
     * clear = a fresh frame (the assoc), patch + pull once; bit16 set =
     * the blob's, hands off. */
    ets_delay_us(400 * 1000u);
    for (uint32_t ac = 0; ac < 6u; ac++) {
        uint32_t head = 0;
        if (ptx >= 0x2f000000u && ptx < 0x2f080000u) {
            head = *(volatile uint32_t *)(uintptr_t)(ptx + ac * 52u + 36u);
        }
        ets_printf("[waitq2] ac=%u head=%08x\n", (unsigned)ac, (unsigned)head);
    }
    ets_delay_us(700 * 1000u);
    for (uint32_t q = 0; q < 5u; q++) {
        uint32_t head = *(volatile uint32_t *)(uintptr_t)(ptx + q * 52u + 36u);
        if (head < 0x2f000000u || head >= 0x2f080000u || head - ptx < 400u) {
            continue;
        }
        volatile uint32_t *e = (volatile uint32_t *)(uintptr_t)(head - 48u);
        uint32_t P = e[13];
        if (P < 0x2f000000u || P >= 0x2f080000u) {
            continue;
        }
        volatile uint32_t *d = (volatile uint32_t *)(uintptr_t)P;
        if (d[0] & 0x10000u) {
            continue;   /* the bounced auth frame - the blob owns it */
        }
        d[0] |= 0x408u;
        d[4] = (d[4] & ~0xc00000u) | 0x800000u;
        int32_t rc = ppProcessTxQ((int32_t)q);
        ets_printf("[kick2] q%u rc=%d P0=%08x\n", (unsigned)q, (int)rc,
                   (unsigned)d[0]);
    }
    /* RX kick: the auth response DOES arrive - boots show rxqHead set
     * with pp_sig_cnt[17] stuck at 1 (the merge marker set, so every
     * further pp_post(17) silently drops and the pp task never gets the
     * queue item - the RX eb sits unprocessed and the CNX state machine
     * never sees the response). Clear the counter and re-post: the pp
     * task then consumes the item and hands the frame to the CNX match. */
    uint32_t cnt_ptr = *(volatile uint32_t *)(uintptr_t)0x2f07ff34u;
    if (cnt_ptr >= 0x2f000000u && cnt_ptr < 0x2f080000u) {
        volatile uint8_t *cnt17 = (volatile uint8_t *)(uintptr_t)(cnt_ptr + 17u);
        if (*cnt17 != 0) {
            *cnt17 = 0;
            extern void pp_post(int32_t, int32_t);
            pp_post(17, 0);
            ets_printf("[rxkick] sig17 cleared and re-posted\n");
        }
    }
    /* the ROM's own sig7 timer processor (tbl[89], byte 356): the pp
     * task runs this on every timer tick with the full TX context, and
     * it is the legitimate service for wait-path re-parked (bit16) frames
     * that a raw ppProcessTxQ pull faults on. Drive it once from here so
     * the re-parked assoc frame gets its service inside the window. */
    {
        uint32_t tbl2 = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
        if (tbl2 >= 0x2f000000u && tbl2 < 0x2f080000u) {
            uint32_t f89 = *(volatile uint32_t *)(uintptr_t)(tbl2 + 356u);
            if ((f89 >= 0x2f800000u && f89 < 0x2f900000u) ||
                (f89 >= 0x40000000u && f89 < 0x50000000u)) {
                int32_t (*timer_proc)(uint32_t) =
                    (int32_t (*)(uint32_t))(uintptr_t)f89;
                int32_t rc = timer_proc(0u);
                ets_printf("[t89] rc=%d f55=%08x\n", (int)rc,
                           (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl2 + 220u));
            } else {
                ets_printf("[t89] f89=%08x bad\n", (unsigned)f89);
            }
        }
    }
    ets_printf("[arm] after wait txf=%u txfret=%08x\n",
               (unsigned)s_txframe_cnt, (unsigned)s_txframe_ret);
    return (left == 0) ? 0 : -3;
}

int32_t llgo_txframe_ret(void) { return (int32_t)s_txframe_ret; }

/* periodic TXQ kicker: every parked management frame (auth, assoc, ...)
 * needs a ppProcessTxQ pass - sig6 (ioctl) and sig7 (timer) never drain
 * them in this bare-metal boot. Called from the ladder's connect-window
 * loop; patches the desc template gaps first (P[0] bit3 for the
 * lmacSetTxFrame hard gate, P[4] format bits = 2/legacy so the frame
 * does not take the NAN dead path). */
int32_t llgo_txq_kick(void) {
    uint32_t ptx = *(volatile uint32_t *)(uintptr_t)0x2f07ff58u;
    if (ptx < 0x2f000000u || ptx >= 0x2f080000u) {
        return -10;
    }
    extern int32_t ppProcessTxQ(int32_t);
    int32_t kicked = 0;
    for (uint32_t ac = 0; ac < 6u; ac++) {
        uint32_t slot = ptx + ac * 52u;
        uint32_t head = *(volatile uint32_t *)(uintptr_t)(slot + 36u);
        if (head < 0x2f000000u || head >= 0x2f080000u) {
            continue;   /* empty: head points into the slot area or NULL */
        }
        if (head - ptx < 400u) {
            continue;
        }
        volatile uint32_t *e = (volatile uint32_t *)(uintptr_t)(head - 48u);
        uint32_t P = e[13];
        if (P >= 0x2f000000u && P < 0x2f080000u) {
            volatile uint32_t *d = (volatile uint32_t *)(uintptr_t)P;
            d[0] |= 0x408u;
            d[4] = (d[4] & ~0xc00000u) | 0x800000u | 0x10000u;
        }
        int32_t rc = ppProcessTxQ((int32_t)ac);
        ets_printf("[kicker] ac=%u rc=%d head=%08x\n", (unsigned)ac,
                   (int)rc, (unsigned)head);
        kicked++;
    }
    return kicked;
}

/* g_ic region dump for the BSS-table-head discovery: run once right
 * after the prescan fetch and once in the connect window (post
 * "clear scan ap list"); the word that went NULL and the word holding
 * the ap count bracket the scan ap list head. */
int32_t llgo_bss_dump(int32_t tag) {
    extern uint8_t g_ic[];
    volatile uint32_t *p = (volatile uint32_t *)(void *)g_ic;
    for (uint32_t r = 0; r < 8; r++) {
        ets_printf("[bss%u] +%03x:", (unsigned)tag, (unsigned)(r * 64));
        for (uint32_t i = 0; i < 16; i++)
            ets_printf(" %08x", (unsigned)p[r * 16 + i]);
        ets_printf("\n");
    }
    return 0;
}
int32_t llgo_pp_inst_fill(void) {
    /* Wire the pp instance table (pTxRx+216+4i = arr+56*i). Called on
     * the first TX-signature queue post so the table only exists once
     * TX traffic is imminent - filling it during the scan breaks the
     * sweep match (the RX/scan side shares the array). */
    static int32_t s_done;
    if (s_done) {
        return 0;
    }
    uint32_t base = *(volatile uint32_t *)(uintptr_t)0x2f07ff58u;
    uint32_t ip = *(volatile uint32_t *)(uintptr_t)0x2f84ffe0u;
    if (base < 0x2f000000u || base > 0x2fa00000u ||
        ip < 0x2f000000u || ip > 0x2fa00000u) {
        return 1;
    }
    for (uint32_t i = 0; i < 6; i++) {
        *(volatile uint32_t *)(uintptr_t)(base + 216u + 4u * i) = ip + 56u * i;
    }
    s_done = 1;
    ets_printf("[tblfill] pp instance table wired\n");
    llgo_txframe_hook();
    return 0;
}

int32_t llgo_txq_probe(void) {
    /* The lmacTxFrame gates, read live during the connect window:
     * the 52-byte txq records at *0x2f07ff58, fields +41 (the armed
     * flag - zero = the panic path), +44, +48 and +52 (the desc ptr
     * - zero = the alloc path). */
    uint32_t base = *(volatile uint32_t *)(uintptr_t)0x2f07ff58u;
    extern int32_t llgo_wifi_lmac_idle(void);
    ets_printf("[txq2] idle=%d pTxRx=%08x txf=%u txfret=%08x\n",
               (int)llgo_wifi_lmac_idle(), (unsigned)base,
               (unsigned)s_txframe_cnt, (unsigned)s_txframe_ret);
    {
        extern uint8_t g_wifi_nvs[];
        volatile uint8_t *nvs = (volatile uint8_t *)g_wifi_nvs;
        uint32_t slen = *(volatile uint32_t *)(uintptr_t)(nvs + 4);
        ets_printf("[nvs] len=%u ssid=", (unsigned)slen);
        for (uint32_t i = 0; i < slen && i < 32; i++) {
            ets_printf("%c", nvs[8 + i] >= 32 && nvs[8 + i] < 127
                                 ? nvs[8 + i] : '?');
        }
        ets_printf(" lock=%u bssid=%02x:%02x:%02x:%02x:%02x:%02x\n",
                   (unsigned)nvs[146], (unsigned)nvs[147],
                   (unsigned)nvs[148], (unsigned)nvs[149],
                   (unsigned)nvs[150], (unsigned)nvs[151],
                   (unsigned)nvs[152]);
    }
    if (base < 0x2f000000u || base > 0x2fa00000u) {
        return 1;
    }
    /* The 56-byte instance array lives behind our_instances_ptr
     * (2f84ffe0); pTxRx+216+4i should hold base+56*i entries. */
    uint32_t ip = *(volatile uint32_t *)(uintptr_t)0x2f84ffe0u;
    ets_printf("  our_instances_ptr=%08x\n", (unsigned)ip);
    /* THE FIX: the pp TX machinery reads its per-queue instances from
     * pTxRx+216+4*i - the blob's own init never fills the table with
     * the 56-byte instance array entries, so every TX lookup lands on
     * NULL and the frame is dropped silently. Wire the identity map. */
    if (ip >= 0x2f000000u && ip < 0x2fa00000u) {
        for (uint32_t i = 0; i < 6; i++) {
            uint32_t slot = base + 216u + 4u * i;
            uint32_t want = ip + 56u * i;
            if (*(volatile uint32_t *)(uintptr_t)slot != want) {
                *(volatile uint32_t *)(uintptr_t)slot = want;
                ets_printf("  tbl[%u] <- %08x (was 0)\n", (unsigned)i,
                           (unsigned)want);
            }
        }
    }
    for (uint32_t i = 0; i < 6; i++) {
        uint32_t slot = base + 216u + 4u * i;
        uint32_t rec = *(volatile uint32_t *)(uintptr_t)slot;
        uint32_t src = (ip >= 0x2f000000u && ip < 0x2fa00000u)
                           ? ip + 56u * i : 0u;
        uint32_t f41 = 0xffffffffu, f52 = 0xffffffffu, f4 = 0xffffffffu;
        if (src) {
            f41 = *(volatile uint8_t *)(uintptr_t)(src + 41u);
            f52 = *(volatile uint32_t *)(uintptr_t)(src + 52u);
            f4 = *(volatile uint32_t *)(uintptr_t)(src + 4u);
        }
        ets_printf("  tbl[%u]=%08x arr=%08x f4=%08x f41=%02x f52=%08x\n",
                   (unsigned)i, (unsigned)rec, (unsigned)src,
                   (unsigned)f4, (unsigned)f41, (unsigned)f52);
    }
    return 0;
}

int32_t llgo_code_dump(uint32_t addr, uint32_t words) {
    /* Dump runtime RAM code (the blob's relocated ROM functions: the
     * flash image holds placeholder .data there; the boot copy-table
     * overwrites it with real code). 8 words per line, hex. */
    ets_printf("[code] %08x+%u\n", (unsigned)addr, (unsigned)words);
    for (uint32_t i = 0; i < words; i += 8) {
        for (uint32_t j = 0; j < 8 && i + j < words; j++) {
            ets_printf("%08x ",
                       *(volatile uint32_t *)(uintptr_t)(addr + 4u * (i + j)));
        }
        ets_printf("\n");
    }
    return 0;
}

int32_t llgo_intr_reseat(void) {
    /* The ROM re-points mtvt on every scan start, so re-seat our table
     * right after the scan begins (and each poll tick) - the CLIC
     * vectored lines need real handlers through the whole connect. */
    extern void llgo_osal_mtvec_reinstall(void);
    llgo_osal_mtvec_reinstall();
    return 0;
}

int32_t llgo_phy_pwctrl_probe(int32_t run) {
    /* The FE window diff against the IDF rfdump: FE+1c/+24/+28/+2c/+34
     * are nonzero on the IDF and ZERO here, and those words sit in the
     * part of phy_bb_init's bring-up that runs only when phy_param+164
     * bit3 (the skip-cal flag) is CLEAR - the chain containing
     * phy_tx_pwctrl_init, the TX power-control init that configures the
     * FE/PA. Run it standalone after the wifi init and dump the FE
     * window to see whether the missing words come alive. */
    extern void phy_tx_pwctrl_init(void);
    volatile uint32_t *fe = (volatile uint32_t *)0x20100000u;
    if (run) {
        phy_tx_pwctrl_init();
    }
    ets_printf("[pwctl] fe1c=%08x fe24=%08x fe28=%08x fe2c=%08x fe34=%08x\n",
               (unsigned)fe[7], (unsigned)fe[9], (unsigned)fe[10],
               (unsigned)fe[11], (unsigned)fe[13]);
    return 0;
}

int32_t llgo_wifi_lock_bssid(const uint8_t *bssid, int32_t channel) {
    if (bssid) {
        memcpy(s_bssid_lock, bssid, 6);
        s_bssid_lock_en = 1;
        s_chan_lock = (uint8_t)channel;
        /* a single-channel country does NOT shrink the connect-time
         * sweep (the blob walks its own channel set), so no country
         * manipulation here */
    } else {
        s_bssid_lock_en = 0;
    }
    return 0;
}

int32_t espradio_sta_set_config(const uint8_t *ssid, int32_t ssid_len,
                                const uint8_t *pwd, int32_t pwd_len) {
    wifi_config_t cfg;
    memset(&cfg, 0, sizeof(cfg));
    if (s_bssid_lock_en) {
        memcpy(cfg.sta.bssid, s_bssid_lock, 6);
        cfg.sta.bssid_set = true;
        cfg.sta.channel = s_chan_lock;
    }
    if (ssid && ssid_len > 0) {
        if (ssid_len > 32) ssid_len = 32;
        memcpy(cfg.sta.ssid, ssid, (size_t)ssid_len);
    }
    if (pwd && pwd_len > 0) {
        if (pwd_len > 63) pwd_len = 63;
        memcpy(cfg.sta.password, pwd, (size_t)pwd_len);
        cfg.sta.threshold.authmode = WIFI_AUTH_WPA2_PSK;
    } else {
        cfg.sta.threshold.authmode = WIFI_AUTH_OPEN;
    }
    cfg.sta.pmf_cfg.capable = true;
    cfg.sta.pmf_cfg.required = false;
    int32_t rc = (int32_t)esp_wifi_set_config(WIFI_IF_STA, &cfg);
    /* The ROM's profile matcher (scan_profile_check) reads the SSID from
     * the g_wifi_nvs shadow - g_wifi_nvs+4 = ssid_len, +8 = ssid bytes -
     * and the BSSID lock from +146/+147, not from the g_ic profile the
     * blob's set_config writes. In the FreeRTOS IDF the wrapper layer
     * mirrors the config into that shadow via its NVS save path; the
     * bare-metal port has no such wrapper, so the shadow stays empty and
     * every specific-SSID scan comparison (sweep records, connect's
     * reuse check) fails while general scans still work - the exact
     * asymmetry the sweeps showed. Mirror the fields here. */
    {
        extern uint8_t g_wifi_nvs[];
        volatile uint8_t *nvs = (volatile uint8_t *)g_wifi_nvs;
        if (ssid && ssid_len > 0) {
            int32_t l = ssid_len > 32 ? 32 : ssid_len;
            *(volatile uint32_t *)(nvs + 4) = (uint32_t)l;
            for (int32_t i = 0; i < 32; i++) nvs[8 + i] = 0;
            for (int32_t i = 0; i < l; i++) nvs[8 + i] = ssid[i];
        }
        if (s_bssid_lock_en) {
            nvs[146] = 1;
            for (int32_t i = 0; i < 6; i++) nvs[147 + i] = s_bssid_lock[i];
        }
    }
    return rc;
}

typedef struct {
    uint8_t ssid[33];
    uint8_t bssid[6];
    uint8_t channel;
    int8_t  rssi;
    uint8_t authmode;
} s31_ap_summary_t;

static int32_t s_scan_passive;

int32_t llgo_wifi_scan_passive(int32_t en) {
    s_scan_passive = en;
    return 0;
}

int32_t espradio_c3_scan_start(int32_t blocking) {
    wifi_scan_config_t sc;
    memset(&sc, 0, sizeof(sc));
    sc.show_hidden = true;
    if (s_scan_passive) {
        sc.scan_type = WIFI_SCAN_TYPE_PASSIVE;
        sc.scan_time.passive = 300;
    }
    /* default active dwell is max 120ms per channel against a ~102ms beacon
     * period - one channel hop catches 0-1 beacons and the BSS table comes
     * back empty on unlucky timing. Long dwell + explicit channel list
     * makes the collect deterministic; the connect-time inner scan has its
     * own fixed config, which is the next thing to chase. */
    return (int32_t)esp_wifi_scan_start(&sc, blocking != 0);
}

static volatile uint16_t s_fill_apnum;

int32_t llgo_wifi_scan_fill(int32_t blocking) {
    /* Same scan config the prescan uses, but the results stay in the
     * blob's table: esp_wifi_scan_get_ap_records CONSUMES (clears) the
     * scan results, and the connect's reuse check only skips its inner
     * sweep when a matching BSS is still present. Fill-and-leave lets
     * the pinned connect go straight to connect_op with no sweep at
     * all - no beacon-timing lottery, no sweep-end wedge. */
    wifi_scan_config_t sc;
    memset(&sc, 0, sizeof(sc));
    sc.show_hidden = true;
    if (s_scan_passive) {
        sc.scan_type = WIFI_SCAN_TYPE_PASSIVE;
        sc.scan_time.passive = 300;
    }
    int32_t rc = (int32_t)esp_wifi_scan_start(&sc, blocking != 0);
    if (rc != 0) return rc;
    uint16_t num = 0;
    if (esp_wifi_scan_get_ap_num(&num) == 0) {
        s_fill_apnum = num;
        ets_printf("[fill] apnum=%u\n", num);
    } else {
        s_fill_apnum = 0;
    }
    return 0;
}

int32_t llgo_wifi_last_scan_num(void) {
    return (int32_t)s_fill_apnum;
}

int32_t espradio_c3_scan_fetch(void *out, int32_t max_out, int32_t *out_count) {
    if (out_count) *out_count = 0;
    uint16_t num = 0;
    esp_err_t rc = esp_wifi_scan_get_ap_num(&num);
    if (rc != ESP_OK) return (int32_t)rc;
    if (num == 0 || !out || max_out <= 0) return 0;
    if ((int32_t)num > max_out) num = (uint16_t)max_out;
    /* fetch scratch only - no DMA here, so take it from the PSRAM arena
     * instead of squeezing the SRAM wifi pool */
    extern void *llgo_osal_arena_malloc_pub(size_t);
    wifi_ap_record_t *recs = (wifi_ap_record_t *)llgo_osal_arena_malloc_pub(num * sizeof(wifi_ap_record_t));
    if (!recs) return ESP_ERR_NO_MEM;
    rc = esp_wifi_scan_get_ap_records(&num, recs);
    if (rc == ESP_OK) {
        s31_ap_summary_t *dst = (s31_ap_summary_t *)out;
        for (uint16_t i = 0; i < num; i++) {
            memset(&dst[i], 0, sizeof(dst[i]));
            memcpy(dst[i].ssid, recs[i].ssid, 32);
            dst[i].ssid[32] = 0;
            memcpy(dst[i].bssid, recs[i].bssid, 6);
            dst[i].channel = recs[i].primary;
            dst[i].rssi = recs[i].rssi;
            dst[i].authmode = (uint8_t)recs[i].authmode;
        }
        if (out_count) *out_count = (int32_t)num;
    }
    {
        extern void llgo_osal_arena_free_pub(void *);
        llgo_osal_arena_free_pub(recs);
    }
    return (int32_t)rc;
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

/* --wrap sinks: the closed-source wifi blob reports its failures through
 * puts/printf, which resolve to the ROM console on this link and vanish.
 * Forward to the real implementations (the console the app already uses)
 * so blob diagnostics reach the host log verbatim. */
extern int __real_puts(const char *s);
int __wrap_puts(const char *s) {
    return __real_puts(s);
}
extern int __wrap_printf(const char *fmt, ...);

int32_t llgo_wifi_disconnect(void) {
    /* The blob's esp_wifi_disconnect is not exported by these archives;
     * the internal entry is the same path the disconnect event handler
     * uses. ASSOC_LEAVE (8) is the caller-initiated reason. */
    extern int esp_wifi_internal_issue_disconnect(unsigned char reason);
    esp_wifi_internal_issue_disconnect(8);
    return 0;
}

/* ---- auth-phase promiscuous probe ----
 * The connect ladder stalls with no auth/assoc event while beacons flood
 * in, so the question is whether the AP's unicast auth response reaches
 * the RX path at all. This probe hooks the blob's promiscuous tap and
 * prints one line per management frame (subtype + both MACs + our own
 * station MAC), letting the board log answer three questions directly:
 * does the response arrive, what destination MAC does the AP use, and
 * does it match what we put in the air as our source MAC. Beacons are
 * throttled (one per BSSID per second is still too chatty; only the
 * first 8 are printed) to keep the interesting frames visible. */
#include "esp_wifi.h"

static uint32_t s_prom_bcn;
static uint8_t s_prom_seen[6][6];
static int s_prom_seen_n;

static void s31_prom_cb(void *buf, wifi_promiscuous_pkt_type_t type) {
    wifi_promiscuous_pkt_t *p = (wifi_promiscuous_pkt_t *)buf;
    if (p->rx_ctrl.sig_len < 24) return;
    uint8_t *d = p->payload - 28;
    int sub = (d[0] >> 4) & 0xf;
    if (type != WIFI_PKT_MGMT) return;
    if (sub == 8) { /* beacon: count only (dedup print was hiding the rest) */
        s_prom_bcn++;
        if (s_prom_bcn <= 3 || (s_prom_bcn % 100) == 0) {
            printf("PROM bcn n=%u\n", (unsigned)s_prom_bcn);
        }
        return;
    }
    printf("PROM sub=%d raw:", sub);
    /* scan the buffer around the payload for our own station MAC: the
     * rx_ctrl-to-frame offset is uncertain, but every frame addressed to
     * us (auth response, assoc response) must carry 1c:29:04:d1:f9:fc in
     * its address fields somewhere in the first bytes of the 802.11 header */
    static const uint8_t own[6] = { 0x1c, 0x29, 0x04, 0xd1, 0xf9, 0xfc };
    int hit = 0;
    for (int i = -40; i + 6 < 96; i++) {
        const uint8_t *q = (const uint8_t *)d + i;
        if (memcmp(q, own, 6) == 0) { hit = 1; break; }
    }
    for (int i = 0; i < 40; i++) {
        printf(" %02x", d[i]);
    }
    printf("%s\n", hit ? " TOUS" : "");
}

/* The blob delivers EVERY rx frame through one promiscuous callback slot
 * (wDev_SnifferRxData -> pTxRx+1028), and the scan's BSS table is fed by
 * the dispatcher the blob registered there at init. Registering our tap
 * cb overwrites that dispatcher: the tap sees frames, the scan collects
 * nothing, and the whole connect path dies with reason=201. Save and
 * restore the slot around the tap window. */
static uint32_t s_prom_saved_cb;

/* Manual pp-timer kick: after scan_done the blob's periodic sys-timer
 * stays cancelled (sig7 count freezes at the scan's per-channel tick
 * count), so the pp task never services the TX queues and parked
 * frames never retry. Re-post sig7 with the registered timer-info
 * pointer every ladder poll to keep the txq service running. */
volatile uint32_t llgo_kick_calls;
volatile uint32_t llgo_kick_badinfo;
int32_t llgo_wifi_kick_timer(void) {
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    uint32_t post = *(volatile uint32_t *)(uintptr_t)(tbl + 4u);
    uint32_t infop = *(volatile uint32_t *)(uintptr_t)0x2f07fc7cu;
    llgo_kick_calls++;
    void *info = (void *)(uintptr_t)infop;
    if (post < 0x2f000000u || post >= 0x2f080000u) return -1;
    if (infop < 0x2f000000u || infop >= 0x2f080000u) {
        llgo_kick_badinfo++;
        info = (void *)0;
    }
    /* Bypass the pp task entirely: posting (7, info) merges out almost
     * always (the blind PpSigClear can drop the pending counter under
     * an in-flight item, wrapping it to 255 = merge-forever). The timer
     * processing is what services the TX queues - call it directly. */
    /* sig8 (not sig7) is the TXQ-service signal: the ppTask dispatch
     * calls tbl[89] = pp_timer_do_process with the item param - the
     * parked-frame retry lives in there. Call it directly. */
    uint32_t svc = *(volatile uint32_t *)(uintptr_t)(tbl + 356u);
    if (svc < 0x2f000000u || svc >= 0x2f080000u) return -2;
    return ((int32_t (*)(void *))(uintptr_t)svc)(info);
}
int32_t llgo_wifi_kick_stats(void) {
    return (int32_t)((llgo_kick_calls & 0xffffu) |
                     ((llgo_kick_badinfo & 0xffffu) << 16));
}

/* Force-submit the parked frame: read the sw-txq slot for queue q
 * (slot[0] = the parked eb, slot[18] = present flag) and call
 * lmacTxFrame(eb, q) directly. Inside lmacTxFrame the eb now has the
 * bit16 parked-flag set, so the offchan gate clears and the direct-tx
 * path runs: descriptor build + hal_mac handoff + the tail pp_post
 * kick - bypassing whatever sw-txq service never drains the slot. */
void llgo_wifi_slot_dump(void) {
    /* channel/modem TX-ready state, same fields as the IDF reference
     * dump (g_ic+52 -> P[0], pm state bytes 656-658, wDevCtrl head):
     * the working build answers g_ic+52=NULL, pm 656=01/657=00. */
    {
        extern uint8_t g_ic[];
        uint32_t gic = (uint32_t)(uintptr_t)g_ic;
        uint32_t icp = *(volatile uint32_t *)(uintptr_t)(gic + 52u);
        ets_printf("[txst] g_ic=%08x ic+52=%08x", (unsigned)gic, (unsigned)icp);
        if (icp > 0x2f000000u && icp < 0x2f080000u) {
            ets_printf(" P[0]=%08x",
                       (unsigned)*(volatile uint32_t *)(uintptr_t)icp);
        }
        ets_printf("\n");
        uint32_t pm = *(volatile uint32_t *)(uintptr_t)0x2f07fee8u;
        if (pm > 0x2f000000u && pm < 0x2f080000u) {
            ets_printf("[txst] pm=%08x st656=%02x st657=%02x st658=%02x pm664=%08x pm668=%08x\n",
                       (unsigned)pm,
                       (unsigned)*(volatile uint8_t *)(uintptr_t)(pm + 656u),
                       (unsigned)*(volatile uint8_t *)(uintptr_t)(pm + 657u),
                       (unsigned)*(volatile uint8_t *)(uintptr_t)(pm + 658u),
                       (unsigned)*(volatile uint32_t *)(uintptr_t)(pm + 664u),
                       (unsigned)*(volatile uint32_t *)(uintptr_t)(pm + 668u));
        }
        extern uint8_t wDevCtrl[];
        uint32_t wc = (uint32_t)(uintptr_t)wDevCtrl;
        ets_printf("[txst] wDevCtrl=%08x:", (unsigned)wc);
        for (uint32_t o = 0u; o < 64u; o += 4u) {
            ets_printf(" %08x", (unsigned)*(volatile uint32_t *)(uintptr_t)(wc + o));
        }
        ets_printf("\n");
    }
    /* Live TX-queue state via the blob's own accessors: lmacGetTxFrame
     * returns the queued frame (0 = empty) and the txop status bytes
     * say which queues hold a txop grant. This replaces the raw slot
     * words (which turned out to embed phy callbacks, not frames). */
    {
        extern int32_t lmacGetTxFrame(int32_t q);
        extern uint8_t g_txop_queue_status[];
        ets_printf("[txq] frames:");
        for (int q = 0; q < 6; q++) {
            ets_printf(" q%d=%08x", q, (unsigned)lmacGetTxFrame(q));
        }
        ets_printf(" txop:");
        for (int q = 0; q < 5; q++) {
            ets_printf(" %d", (int)g_txop_queue_status[q]);
        }
        ets_printf("\n");
    }
    uint32_t inst = *(volatile uint32_t *)(uintptr_t)0x2f84ffe0u;
    if (inst < 0x2f000000u || inst >= 0x2f080000u) return;
    for (int qi = 0; qi < 6; qi++) {
        uint32_t slot = inst + (uint32_t)qi * 56u;
        ets_printf("[slot] q%d @%08x:", qi, (unsigned)slot);
        for (int i = 0; i < 56; i += 4) {
            uint32_t v = *(volatile uint32_t *)(uintptr_t)(slot + (uint32_t)i);
            ets_printf(" %02x%02x%02x%02x",
                       (unsigned)((v >> 24) & 0xffu), (unsigned)((v >> 16) & 0xffu),
                       (unsigned)((v >> 8) & 0xffu), (unsigned)(v & 0xffu));
        }
        ets_printf("\n");
    }
}

int32_t llgo_wifi_force_tx(int32_t q) {
    extern int32_t lmacTxFrame(uint32_t eb, int32_t q);
    uint32_t inst = *(volatile uint32_t *)(uintptr_t)0x2f84ffe0u;
    if (inst < 0x2f000000u || inst >= 0x2f080000u) return -1;
    uint32_t slot = inst + (uint32_t)q * 56u;
    /* The q-struct: +16 holds the parked eb (slot dump: q5 +16 =
     * 0x2f020526), +8/+12 the chain, +36..48 the drain-vtable fns. */
    uint32_t eb = *(volatile uint32_t *)(uintptr_t)(slot + 16u);
    if (eb < 0x2f000000u || eb >= 0x2f080000u) return 1; /* nothing parked */
    return lmacTxFrame(eb, q);
}

/* Brute modem-state grant: call the ROM's
 * pm_mac_try_enable_modem_state(pm_instance) directly. The working
 * system reaches it via the pm/coex machinery; our state machine
 * never transitions, so parked sw-txq frames are never flushed.
 * a0 = *(g_pm_ptr @2f07fee8). Returns the new state byte657. */
extern uint8_t pm_mac_try_enable_modem_state(uint32_t inst);
int32_t llgo_wifi_modem_grant(void) {
    uint32_t pm = *(volatile uint32_t *)(uintptr_t)0x2f07fee8u;
    if (pm < 0x2f000000u || pm >= 0x2f080000u) return -1;
    uint8_t st = pm_mac_try_enable_modem_state(pm);
    return (int32_t)st;
}

/* Re-arm the pp sys timer after a scan: the scan dwell re-arms the
 * shared OSAL timer per channel and scan_done disarms it without
 * restoring the tick - the pp task then never services the TX queues
 * and parked frames stay parked forever. */
int32_t llgo_wifi_rearm_timer(void) {
    extern int32_t llgo_osal_timer_rearm(uintptr_t h);
    uint32_t h = *(volatile uint32_t *)(uintptr_t)0x2f07fc7cu;
    if (h < 0x2f000000u || h >= 0x2f080000u) return -3;
    return llgo_osal_timer_rearm((uintptr_t)h);
}

/* Replace the NAN slot-check callback: the auth frame carries the
 * P[16] 0x80000 marker so wDev_isNANPktInValidSlot consults this cb,
 * and a NULL cb reads as "valid slot" (the parked path). Our own
 * callback returns 0 = "not a NAN packet in a valid slot", which
 * sends every frame down the direct-tx path with its tail kick.
 * The cb pointer lives in .bss (RAM-writable); the code itself is
 * flash-mapped and cannot be patched in place. */
static int32_t llgo_nan_slot_cb(uint32_t a, uint32_t b) {
    (void)a; (void)b;
    /* wDev_isNANPktInValidSlot decodes: unmarked frames return 1
     * (valid slot -> direct tx), cb==0 returns 0 (invalid -> park).
     * Our mgmt frames carry the 0x800 marker and reach this cb, so it
     * must answer 1 = valid to keep the direct path. */
    return 1;
}
int32_t llgo_wifi_nanpatch(void) {
    extern uint32_t g_wdev_is_nan_pkt_in_valid_slot_cb[];
    volatile uint32_t *cb = (volatile uint32_t *)(uintptr_t)g_wdev_is_nan_pkt_in_valid_slot_cb;
    uint32_t old = *cb;
    *cb = (uint32_t)(uintptr_t)llgo_nan_slot_cb;
    /* read-back verify: a wrong-cell write would show here */
    if (*cb != (uint32_t)(uintptr_t)llgo_nan_slot_cb) return -1;
    return (int32_t)old;
}

/* Null the NAN slot-check callback: the auth frame carries the
 * P[16] marker that makes wDev_isNANPktInValidSlot consult this cb,
 * and its misfire routes the frame into the parked sw-txq path where
 * it never transmits. STA mode has no NAN traffic - clearing the cb
 * sends every frame down the direct-tx path with its tail kick. */
int32_t llgo_wifi_nan_cb_kill(void) {
    extern uint32_t g_wdev_is_nan_pkt_in_valid_slot_cb[];
    volatile uint32_t *cb = (volatile uint32_t *)(uintptr_t)g_wdev_is_nan_pkt_in_valid_slot_cb;
    int32_t old = (int32_t)*cb;
    *cb = 0u;
    return old;
}

/* Marker for the empty-func pair tbl[369]/tbl[370]: resolved to the
 * stub below at fill time. */
#define LLGO_EMPTY_FN 0x1fffffffu

static bool llgo_wifi_empty_fn(void *p) { return true; }

/* The full working-state ops table from the IDF reference build
 * (same blob vintage, connected to the reference AP). Slots carry
 * ROM/blob addresses verbatim (identical flash mapping on both
 * sides) and app-side wifi-lib functions re-resolved against our
 * link (the same libnet80211/libpp objects, different window). The
 * bare-metal bring-up fills none of these, so every high-slot
 * consumer - the FIQ's dma check, the modem-state machine ops, the
 * txop completion chain, the sw-txq flusher - jumps through NULL. */
static const uint32_t llgo_wifi_hislot[][2] = {
    {134u, 0x2f01c00eu},
    {135u, 0x2f80110cu},
    {136u, 0x2f800d4cu},
    {137u, 0x2f800d94u},
    {138u, 0x2f80103cu},
    {139u, 0x2f01a64au},
    {140u, 0x2f800ea4u},
    {141u, 0x2f01d976u},
    {142u, 0x40155df4u},
    {143u, 0x2f800e70u},
    {144u, 0x2f800e68u},
    {145u, 0x2f01d9eeu},
    {146u, 0x40155de0u},
    {147u, 0x2f800e78u},
    {148u, 0x2f800e74u},
    {149u, 0x2f800d9cu},
    {150u, 0x2f800d98u},
    {151u, 0x2f800e6cu},
    {152u, 0x2f800ed0u},
    {153u, 0x2f800e64u},
    {154u, 0x401571a8u},
    {155u, 0x401562a4u},
    {156u, 0x40156254u},
    {157u, 0x401572f8u},
    {158u, 0x2f01e87cu},
    {159u, 0x40156f04u},
    {160u, 0x2f800ec8u},
    {161u, 0x40156350u},
    {162u, 0x2f800e84u},
    {163u, 0x2f800e88u},
    {164u, 0x2f800e8cu},
    {165u, 0x2f01e628u},
    {166u, 0x2f800f20u},
    {167u, 0x2f01e226u},
    {169u, 0x2f800eccu},
    {170u, 0x2f01e224u},
    {171u, 0x2f800e80u},
    {172u, 0x2f801120u},
    {173u, 0x2f800fe0u},
    {174u, 0x2f01a5d6u},
    {175u, 0x2f8010bcu},
    {176u, 0x40156a7cu},
    {177u, 0x2f800fe8u},
    {179u, 0x4013e980u},
    {182u, 0x401405c8u},
    {183u, 0x2f800ffcu},
    {185u, 0x2f801208u},
    {186u, 0x2f800e50u},
    {187u, 0x2f800e3cu},
    {188u, 0x2f800e40u},
    {190u, 0x2f800e54u},
    {191u, 0x2f800e58u},
    {192u, 0x2f800f04u},
    {193u, 0x2f800eacu},
    {194u, 0x40155ff4u},
    {195u, 0x40156178u},
    {196u, 0x2f8011ccu},
    {197u, 0x2f800da8u},
    {199u, 0x40167ad4u},
    {200u, 0x4015762cu},
    {201u, 0x2f800d8cu},
    {202u, 0x4013ea74u},
    {203u, 0x40158c40u},
    {204u, 0x2f801008u},
    {205u, 0x2f801144u},
    {206u, 0x2f80114cu},
    {207u, 0x2f801158u},
    {208u, 0x2f801164u},
    {209u, 0x2f801178u},
    {210u, 0x2f800e30u},
    {211u, 0x2f800e2cu},
    {212u, 0x2f800e18u},
    {213u, 0x2f800e04u},
    {214u, 0x2f8011dcu},
    {215u, 0x2f8011d4u},
    {216u, 0x2f800d38u},
    {217u, 0x2f800d3cu},
    {218u, 0x2f800d40u},
    {219u, 0x2f801140u},
    {220u, 0x2f800d44u},
    {221u, 0x2f801148u},
    {222u, 0x2f800e24u},
    {223u, 0x2f800e0cu},
    {224u, 0x2f800e14u},
    {225u, 0x2f800e00u},
    {226u, 0x2f800e10u},
    {227u, 0x401440acu},
    {228u, 0x2f8011c4u},
    {229u, 0x2f800f18u},
    {230u, 0x2f801108u},
    {231u, 0x2f01ebbeu},
    {232u, 0x401551d0u},
    {233u, 0x2f800e5cu},
    {235u, 0x2f801264u},
    {236u, 0x2f01dfc4u},
    {237u, 0x4013fd84u},
    {238u, 0x40155d0cu},
    {239u, 0x40155100u},
    {240u, 0x2f01dd80u},
    {241u, 0x2f01dddeu},
    {243u, 0x2f01d620u},
    {244u, 0x2f801010u},
    {245u, 0x2f800f50u},
    {247u, 0x2f801018u},
    {248u, 0x40154c18u},
    {249u, 0x2f01d058u},
    {250u, 0x2f80107cu},
    {251u, 0x2f801080u},
    {253u, 0x2f801004u},
    {254u, 0x2f80100cu},
    {255u, 0x2f801088u},
    {256u, 0x2f801020u},
    {257u, 0x2f801194u},
    {258u, 0x2f801198u},
    {259u, 0x2f801174u},
    {260u, 0x2f801170u},
    {261u, 0x2f8011e0u},
    {262u, 0x2f801184u},
    {263u, 0x2f801188u},
    {264u, 0x2f801124u},
    {265u, 0x2f801190u},
    {266u, 0x2f80118cu},
    {267u, 0x2f80113cu},
    {268u, 0x2f8011bcu},
    {269u, 0x2f801128u},
    {270u, 0x2f8011a4u},
    {271u, 0x2f8011acu},
    {272u, 0x2f8011b0u},
    {273u, 0x2f8011b4u},
    {274u, 0x2f8011a0u},
    {275u, 0x2f8011a8u},
    {276u, 0x4017c8d4u},
    {277u, 0x2f8011b8u},
    {278u, 0x2f800d48u},
    {279u, 0x2f800ef8u},
    {280u, 0x40159514u},
    {281u, 0x2f800ee4u},
    {282u, 0x40155d6cu},
    {283u, 0x2f800ee8u},
    {284u, 0x2f800f44u},
    {285u, 0x2f800f48u},
    {286u, 0x2f800eb8u},
    {287u, 0x2f800ff4u},
    {288u, 0x2f800ff8u},
    {289u, 0x2f800e48u},
    {290u, 0x2f800e4cu},
    {291u, 0x2f800df4u},
    {292u, 0x2f801078u},
    {293u, 0x2f800df8u},
    {294u, 0x2f801150u},
    {295u, 0x2f800dfcu},
    {296u, 0x2f8010b8u},
    {297u, 0x2f800d60u},
    {298u, 0x2f800d64u},
    {299u, 0x2f800d7cu},
    {300u, 0x2f800d80u},
    {301u, 0x2f800f0cu},
    {302u, 0x2f01f7ccu},
    {303u, 0x2f801100u},
    {304u, 0x4014014cu},
    {305u, 0x2f01c010u},
    {306u, 0x2f01f6d4u},
    {307u, 0x2f01f758u},
    {308u, 0x2f800f08u},
    {309u, 0x2f800f14u},
    {310u, 0x2f800d88u},
    {311u, 0x2f8011d8u},
    {312u, 0x2f800d84u},
    {313u, 0x2f800d78u},
    {314u, 0x2f800f10u},
    {315u, 0x2f800eecu},
    {316u, 0x2f800ef0u},
    {317u, 0x2f01e39au},
    {318u, 0x2f800d68u},
    {319u, 0x4017cb38u},
    {320u, 0x4017caf8u},
    {321u, 0x2f02134cu},
    {322u, 0x2f0214eau},
    {323u, 0x2f021316u},
    {324u, 0x2f01cab0u},
    {325u, 0x2f01dde0u},
    {326u, 0x40159724u},
    {327u, 0x40159770u},
    {328u, 0x2f800f1cu},
    {329u, 0x40159750u},
    {330u, 0x2f01f81eu},
    {331u, 0x2f800ebcu},
    {332u, 0x2f800ee0u},
    {333u, 0x2f800d38u},
    {334u, 0x40155374u},
    {335u, 0x401401c8u},
    {336u, 0x2f800dd4u},
    {337u, 0x2f800e34u},
    {338u, 0x2f800dc8u},
    {339u, 0x2f800dccu},
    {340u, 0x2f800dd0u},
    {341u, 0x2f801110u},
    {342u, 0x2f801114u},
    {343u, 0x2f801118u},
    {344u, 0x2f80111cu},
    {345u, 0x2f800f24u},
    {346u, 0x2f800f28u},
    {347u, 0x2f800f2cu},
    {348u, 0x2f800f30u},
    {349u, 0x2f800f34u},
    {350u, 0x2f01de7eu},
    {351u, 0x2f800f3cu},
    {352u, 0x2f800f40u},
    {353u, 0x2f800e60u},
    {354u, 0x401406ccu},
    {355u, 0x2f020ff6u},
    {356u, 0x2f01dd6eu},
    {357u, 0x2f02102eu},
    {358u, 0x2f01d5c8u},
    {359u, 0x401598bcu},
    {360u, 0x2f01fb20u},
    {361u, 0x2f01dc56u},
    {362u, 0x2f01daf6u},
    {363u, 0x2f01da30u},
    {364u, 0x2f01f9ecu},
    {365u, 0x2f01f9a0u},
    {366u, 0x2f800d50u},
    {367u, 0x40155bd4u},
    {368u, 0x40157630u},
    {369u, 0x1fffffffu},
    {370u, 0x1fffffffu},
};

/* Guarded pm_tx_data_process: the connect-time inner scan reaches
 * pm_on_data_tx (a tbl[317] trampoline) with a null pm instance on
 * this bring-up (a0=0 crashes the real fn's struct reads, killing the
 * wifi task and wedging the whole connect). Skip the call for null
 * pointers - before association there is no pm data traffic anyway. */
static uint8_t llgo_pm_tx_data_guard(uint32_t inst) {
    if (inst < 0x2f000000u || inst >= 0x2f080000u) return 0;
    extern uint8_t pm_tx_data_process(uint32_t inst);
    return pm_tx_data_process(inst);
}

/* IDF-diff fixes: fill the whole high-slot ops region (tbl[134..370])
 * plus the MAC rx-accumulate config registers
 * (0x40a8/0x40ac = 0x240ffff / 0xdf000000 in the IDF working state).
 * Idempotent: entries already holding the target value are skipped. */
int32_t llgo_wifi_idf_diff_fix(void) {
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    if (tbl < 0x2f000000u || tbl >= 0x2f080000u) return -1;
    for (uint32_t i = 0; i < sizeof(llgo_wifi_hislot) / sizeof(llgo_wifi_hislot[0]); i++) {
        uint32_t slot = llgo_wifi_hislot[i][0];
        uint32_t val = llgo_wifi_hislot[i][1];
        if (val == LLGO_EMPTY_FN) val = (uint32_t)(uintptr_t)llgo_wifi_empty_fn;
        volatile uint32_t *cell = (volatile uint32_t *)(uintptr_t)(tbl + slot * 4u);
        if (*cell != val) *cell = val;
    }
    /* tbl[317] carries the guard instead of the raw symbol */
    *(volatile uint32_t *)(uintptr_t)(tbl + 317u * 4u) =
        (uint32_t)(uintptr_t)llgo_pm_tx_data_guard;
    *(volatile uint32_t *)(uintptr_t)0x201040a8u = 0x240ffffu;
    *(volatile uint32_t *)(uintptr_t)0x201040acu = 0xdf000000u;
    return 0;
}

/* VIF-mask fix: the reference build runs STA with exactly one vif
 * registered (wDevCtrl byte49 = 0x01); our bring-up ends at 0x07
 * (promiscuous-cycle and nan vifs stay registered). The extra vifs
 * route frames through the nan/promis plumbing instead of the direct
 * tx path - the auth frame parks. Trim to station-only before
 * connecting. */
int32_t llgo_wifi_vif_fix(void) {
    extern uint8_t wDevCtrl[];
    volatile uint8_t *mask = (volatile uint8_t *)(uintptr_t)((uint32_t)(uintptr_t)wDevCtrl + 49u);
    uint8_t old = *mask;
    *mask = 0x01u;
    return (int32_t)old;
}

/* Board restart: the rx-config activation is a per-boot lottery
 * (~50%); a deaf boot reboots itself and draws again. */
int32_t llgo_wifi_reboot(void) {
    esp_restart();
    return 0;
}

/* Kick the ROM's rx config into the proper BSS mode: our bare bring-up
 * leaves the rx path half-configured (every frame sniffer-routes to
 * sig13 and dies). The esp_wifi_set_promiscuous(false) restore path
 * applies the full station config; the ON leg is required so there is
 * something to restore. No callback is registered - the prom-cb state
 * stays clean. */
int32_t llgo_wifi_prom_cycle(void) {
    esp_wifi_set_promiscuous(true);
    esp_wifi_set_promiscuous(false);
    return 0;
}

/* Forced prom cycle: wifi_set_promis_process latches g_ic+503 and
 * becomes a no-op once the state matches, so the plain cycle only
 * ever does work once per boot. Zeroing the latch re-arms the full
 * wifi_hw_start + ic_set_vif sequence - the only verified rx reviver
 * - for repeat use inside the connect window. */
int32_t llgo_wifi_prom_cycle_force(void) {
    extern uint8_t g_ic[];
    volatile uint8_t *latch = (volatile uint8_t *)(uintptr_t)((uint32_t)(uintptr_t)g_ic + 503u);
    *latch = 0u;
    esp_wifi_set_promiscuous(true);
    *latch = 0u;
    esp_wifi_set_promiscuous(false);
    return 0;
}

int32_t llgo_wifi_prom_probe(int32_t en) {
    /* pTxRx is a pointer variable: the cb slot lives at its VALUE + 1028
     * (ppRegisterPromisRxCallback loads the value, then stores +1028) */
    uint32_t ptxrx = *(volatile uint32_t *)(uintptr_t)0x2f07ff58u;
    volatile uint32_t *slot = (volatile uint32_t *)(uintptr_t)(ptxrx + 1028u);
    if (en) {
        s_prom_bcn = 0;
        s_prom_seen_n = 0;
        s_prom_saved_cb = *slot;
        esp_wifi_set_promiscuous_rx_cb(s31_prom_cb);
    } else {
        esp_wifi_set_promiscuous(false);
        *slot = s_prom_saved_cb; /* hand the dispatcher back to the blob */
        return 0;
    }
    esp_wifi_set_promiscuous(true);
    uint8_t mac[6];
    if (esp_wifi_get_mac(WIFI_IF_STA, mac) == 0)
        printf("PROM own-mac=%02x:%02x:%02x:%02x:%02x:%02x\n",
               mac[0], mac[1], mac[2], mac[3], mac[4], mac[5]);
    return 0;
}

/* ---- TX liveness probe ----
 * RX is provably fine (every beacon reaches the promiscuous tap), so the
 * missing unicast traffic must mean our requests never leave the chip.
 * This probe crafts a raw probe request carrying our own MAC and hands
 * it to the blob's esp_wifi_80211_tx: if the TX engine works, the AP
 * answers with a unicast probe response that the tap reports as
 * UNICAST-TO-US, closing the loop with one board. */
int32_t llgo_wifi_tx_probe(void) {
    uint8_t own[6];
    if (esp_wifi_get_mac(WIFI_IF_STA, own) != 0) return -1;
    uint8_t fr[64];
    memset(fr, 0, sizeof(fr));
    fr[0] = 0x40; fr[1] = 0x00;               /* mgmt, subtype 4, probe req */
    memset(fr + 4, 0xff, 6);                  /* a1 = broadcast */
    memcpy(fr + 10, own, 6);                  /* a2 = us */
    memcpy(fr + 16, own, 6);                  /* a3 = us */
    int n = 24;
    fr[n++] = 0x00; fr[n++] = 1; fr[n++] = 'h'; /* SSID IE */
    fr[n++] = 0x01; fr[n++] = 8;              /* supported rates */
    fr[n++] = 0x82; fr[n++] = 0x84; fr[n++] = 0x8b; fr[n++] = 0x96;
    fr[n++] = 0x0c; fr[n++] = 0x12; fr[n++] = 0x18; fr[n++] = 0x24;
    esp_wifi_80211_tx(WIFI_IF_STA, fr, n, false);
    return n;
}

/* ---- TX-engine state dump ----
 * ROM lmacSetTxFrame requires, before handing a frame to the MAC: the
 * desc word0 (P[0]) with bit3 set and bit7 clear, byte134 of the
 * wait-eb's +44 struct equal to 1, and pp_wdev_funcs slots 41/61/62
 * resolvable. Dump all of those plus the per-queue instance entries so
 * one connect attempt pinpoints exactly which precondition fails. */
static void s31_dump_word(const char *tag, uint32_t a) {
    volatile uint32_t *p = (volatile uint32_t *)(uintptr_t)a;
    ets_printf("[txst] %s=%08x %08x %08x %08x\n", tag,
               (unsigned)p[0], (unsigned)p[1], (unsigned)p[2], (unsigned)p[3]);
}

extern uint32_t llgo_osal_isr_ring_count(uint32_t handle);
extern volatile uint32_t llgo_osal_ring_put_fail;

/* pp_sig_cnt is the pp_post pending-signal counter array (2f01bfe8).
 * sig6 saturated at 0xff in the dumps: every further sig6 post (the RX
 * path) merges into the stuck counter and never reaches the pp task,
 * which strands every RX eb - the ty2 leak. Expose the byte and a
 * one-shot clear for the ladder. */
extern volatile uint32_t llgo_osal_free_hist[8];
void llgo_osal_free_hist_dump(void);

/* ROM lmacIsIdle (via its 2f800da4 thunk): the pp task's ppProcessTxQ
 * bails with "not idle" without clearing the pp_post pending counter -
 * a stuck-not-idle MAC wedges the sig6 counter at 255 and with it the
 * whole TX path. The prime suspect for the stuck state is the
 * desc-reset marker wifi_reset_mac writes through
 * g_wdev_last_desc_reset_ptr at init. */
extern int is_lmac_idle(void);
int32_t llgo_wifi_lmac_idle(void) {
    return (int32_t)is_lmac_idle();
}
int32_t llgo_wifi_desc_reset_flag(void) {
    uint32_t p = *(volatile uint32_t *)(uintptr_t)0x2f84ffdcu;
    if (p < 0x2f000000u || p >= 0x2f080000u) return -1;
    return (int32_t)*(volatile uint8_t *)(uintptr_t)p;
}

/* ic_interface_enabled reads wDevCtrl+0x31 (the per-interface enabled
 * byte array). If the STA byte is 0 the rx handlers drop every frame
 * before any processing - matching "frames arrive, no records, no
 * frees" - while the promiscuous sniffer path bypasses the check
 * (which is why the tap saw beacons). */
int32_t llgo_wifi_iface_bytes(void) {
    volatile uint8_t *w = (volatile uint8_t *)(uintptr_t)(0x2f01c7d0u + 0x31u);
    return (int32_t)((w[0] << 16) | (w[1] << 8) | w[2]);
}
/* ppTask's sig6 handler: if (g_config_func) pp_wdev_funcs[89](param).
 * g_config_func (2f07fec0) is the pp_register_config_cb slot - NULL
 * means every sig6 item (the rx/scan-frame deliveries) is consumed and
 * dropped without processing. Also report the real pending-counter
 * array (pp_sig_cnt_ptr @2f07ff34 points at the live copy, not the
 * linked static at 2f01bfe8). */
int32_t llgo_wifi_config_func(void) {
    uint32_t cf = *(volatile uint32_t *)(uintptr_t)0x2f07fec0u;
    ets_printf("[cfgf] g_config_func=%08x\n", (unsigned)cf);
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    uint32_t f89 = 0, scp = 0;
    if (tbl >= 0x2f000000u && tbl < 0x2f080000u) {
        f89 = *(volatile uint32_t *)(uintptr_t)(tbl + 356u);
    }
    uint32_t pp = *(volatile uint32_t *)(uintptr_t)0x2f07ff34u;
    if (pp >= 0x2f000000u && pp < 0x2f080000u) {
        scp = *(volatile uint32_t *)(uintptr_t)pp; /* counts 0..7 */
    }
    uint32_t f116 = 0, f261 = 0, f208 = 0, f126 = 0;
    if (tbl >= 0x2f000000u && tbl < 0x2f080000u) {
        f116 = *(volatile uint32_t *)(uintptr_t)(tbl + 464u);
        f261 = *(volatile uint32_t *)(uintptr_t)(tbl + 1044u);
        f208 = *(volatile uint32_t *)(uintptr_t)(tbl + 832u);
        uint32_t f179 = *(volatile uint32_t *)(uintptr_t)(tbl + 716u);
        uint32_t f90 = *(volatile uint32_t *)(uintptr_t)(tbl + 360u);
        f126 = *(volatile uint32_t *)(uintptr_t)(tbl + 504u);
        ets_printf("[cfgf] cfgf=%08x t126=%08x t116=%08x t261=%08x t208=%08x t179=%08x t90=%08x\n",
                   (unsigned)cf, (unsigned)f126, (unsigned)f116, (unsigned)f261,
                   (unsigned)f208, (unsigned)f179, (unsigned)f90);
    }
    uint32_t tinf = *(volatile uint32_t *)(uintptr_t)0x2f07fc7cu;
    ets_printf("[tinfo] ptr=%08x\n", (unsigned)tinf);
    if (tinf >= 0x2f000000u && tinf < 0x2f080000u) {
        volatile uint8_t *ti = (volatile uint8_t *)(uintptr_t)tinf;
        for (int i = 0; i < 16; i++) {
            uint32_t id = ti[i * 8u];
            uint32_t fn = *(volatile uint32_t *)(uintptr_t)(tinf + i * 8u + 4u);
            if (id || fn) {
                ets_printf("[tinfo] slot%d id=%u fn=%08x\n", i,
                           (unsigned)id, (unsigned)fn);
            }
        }
    }
    return (int32_t)((cf == 0 ? 1u : 0u) | (f116 << 2));
}
/* ppTask sig7 handler: if (g_timer_func @2f07feb8) call
 * pp_wdev_funcs[89] with the item param - and 13 sig7 items were
 * consumed, exactly the number of RX ebs the scan allocated. A NULL
 * g_timer_func drops every one of them unprocessed. */
/* wDev_IndicateFrame success path: len = tbl[116](wDevCtrl->4)
 * (wdev_csi_len_align); len==0 skips the whole frame-copy delivery.
 * tbl[119](eb) is the final handoff. Probe both live. */
int32_t llgo_wifi_indicate_gates(void) {
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    if (tbl < 0x2f000000u || tbl >= 0x2f080000u) return -1;
    uint32_t f116 = *(volatile uint32_t *)(uintptr_t)(tbl + 464u);
    uint32_t f119 = *(volatile uint32_t *)(uintptr_t)(tbl + 476u);
    uint32_t wc = *(volatile uint32_t *)(uintptr_t)0x2f07ff40u;
    if (wc < 0x2f000000u || wc >= 0x2f080000u) return -2;
    uint32_t arg = *(volatile uint32_t *)(uintptr_t)(wc + 4u);
    /* slots 300-308: tbl[304] (byte 1216) is the ROM's "want this
     * frame?" gate - its verdict (s9) skips the whole IndicateFrame
     * delivery and DiscardFrames everything back into the DMA ring */
    ets_printf("[tbl] 300=%08x 302=%08x 303=%08x 304=%08x 305=%08x 306=%08x 307=%08x 308=%08x\n",
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 1200u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 1208u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 1212u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 1216u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 1220u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 1224u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 1228u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 1232u));
    /* byte 1216: the s9 gate fn read by ProcessRxSucData 0x2f8397e2
     * (bnez s9 -> DiscardFrame tail). */
    ets_printf("[tbl] b1216=%08x\n",
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 1216u));
    /* sig13 handler = tbl[92] (byte 368), sig17 = tbl[90] (byte 360) -
     * the ROM ppTask dispatch jumps through these; dump the neighborhood */
    ets_printf("[tbl] 88=%08x 89=%08x 90=%08x 91=%08x 92=%08x 93=%08x 94=%08x 95=%08x\n",
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 352u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 356u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 360u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 364u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 368u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 372u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 376u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 380u));
    /* ppRxPkt's main processor = tbl[102] (byte 408); the tail region */
    ets_printf("[tbl] 100=%08x 101=%08x 102=%08x 103=%08x 104=%08x 105=%08x 106=%08x\n",
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 400u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 404u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 408u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 412u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 416u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 420u),
               (unsigned)*(volatile uint32_t *)(uintptr_t)(tbl + 424u));
    uint32_t f111 = *(volatile uint32_t *)(uintptr_t)(tbl + 444u);
    int32_t (*fn116)(uint32_t) = (int32_t (*)(uint32_t))(uintptr_t)f116;
    uint32_t len = (uint32_t)fn116(arg);
    ets_printf("[gate] tbl116=%08x tbl119=%08x tbl111=%08x wc4=%08x len=%u\n",
               (unsigned)f116, (unsigned)f119, (unsigned)f111,
               (unsigned)arg, (unsigned)len);
    /* live rx-list + pp_post pending-counter state: the ROM enqueues rx
     * ebs into pTxRx+916/+920 and knocks with pp_post(17, 0); if the
     * live pp_sig_cnt_ptr[17] is stuck nonzero, every later knock merges
     * out and the list grows unbounded - the ty2 leak verbatim */
    uint32_t ptx = *(volatile uint32_t *)(uintptr_t)0x2f07ff58u;
    uint32_t pscp = *(volatile uint32_t *)(uintptr_t)0x2f07ff34u;
    if (ptx >= 0x2f000000u && ptx < 0x2f080000u) {
        uint32_t head = *(volatile uint32_t *)(uintptr_t)(ptx + 916u);
        uint32_t tail = *(volatile uint32_t *)(uintptr_t)(ptx + 920u);
        uint32_t c17 = 0, c6 = 0, c7 = 0;
        if (pscp >= 0x2f000000u && pscp < 0x2f080000u) {
            volatile uint8_t *cc = (volatile uint8_t *)(uintptr_t)pscp;
            c6 = cc[6]; c7 = cc[7]; c17 = cc[17];
        }
        ets_printf("[rxq] head=%08x tail=%08x sig6=%u sig7=%u sig17=%u\n",
                   (unsigned)head, (unsigned)tail,
                   (unsigned)c6, (unsigned)c7, (unsigned)c17);
    }
    return (int32_t)len;
}
/* lmacRxDone (tbl[119]) calls tbl[111] (= ppSelectNextQueue) before its
 * tail pp_post(17, 0); sig17 = zero in every consumption histogram, so
 * either lmacRxDone never runs or tbl[111] derails it. Report both. */
int32_t llgo_wifi_lmac_rxdone_gates(void) {
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    uint32_t f111 = *(volatile uint32_t *)(uintptr_t)(tbl + 444u);
    uint32_t f119 = *(volatile uint32_t *)(uintptr_t)(tbl + 476u);
    ets_printf("[rxd] tbl111=%08x tbl119=%08x\n", (unsigned)f111, (unsigned)f119);
    return (int32_t)f111;
}
/* {rx-list head, live pp_sig_cnt[17], ty2 alloc count} packed for the
 * ladder's fail path - printed BEFORE the flood so it survives UART */
/* wDevCtrl->49 = per-interface enable bitmask consumed by
 * ic_interface_enabled inside the ROM rx classifier: if the STA iface
 * bit is clear, every beacon is DiscardFramed back into the DMA ring
 * (empty BSS table -> reason 201). Probe + optional force-enable. */
extern volatile uint32_t llgo_osal_1004_allocs;
extern volatile uint32_t llgo_osal_1004_frees;
/* The promiscuous/sniffer callback slot (pTxRx value + 1028): the ROM
 * routes scan-time frames to this callback and its handler posts sig13
 * to the pp task. If it reads zero during the connect's internal scan,
 * frames have nowhere to go - exactly the empty-BSS-table symptom. */
/* Counting shims over the ROM's rx-path function table: rxdone (the
 * eb handoff that posts sig17), the pp_post entry itself (count only
 * sig==17 knocks) and DiscardFrame. Disambiguates where frames die:
 * patched after wifi init, read from the ladder. */
volatile uint32_t llgo_rx_rxdone_calls;
volatile uint32_t llgo_rx_post17_calls;
volatile uint32_t llgo_rx_discard_calls;
static uint32_t s_orig_tbl119, s_orig_tbl1, s_orig_tbl115;

/* Frame census for the connect window: the first rxdone dump the eb
 * words (to locate the payload pointer), then every beacon-class
 * frame contributes {bssid[3..5], ssid_len} to a 4-bucket census
 * (our target 00:e0:4c:81:96:d2 vs others), so the ladder can tell
 * "target beacon never arrives" from "arrives but the collector
 * drops it". */
volatile uint32_t llgo_rx_census_other;
volatile uint32_t llgo_rx_census_target;
volatile uint32_t llgo_rx_census_len;
static uint8_t s_eb_probed;
static const uint8_t s_target_bssid[6] = {0x00, 0xe0, 0x4c, 0x81, 0x96, 0xd2};

static void shim_rxdone(uint32_t eb) {
    llgo_rx_rxdone_calls++;
    if (!s_eb_probed && eb >= 0x2f000000u && eb < 0x2f080000u) {
        s_eb_probed = 1;
        ets_printf("[ebprobe]");
        for (int i = 0; i < 16; i++) {
            ets_printf(" %08x",
                       (unsigned)*(volatile uint32_t *)(uintptr_t)(eb + 4u * (unsigned)i));
        }
        ets_printf("\n");
        uint32_t d = *(volatile uint32_t *)(uintptr_t)(eb + 16u);
        if (d >= 0x2f000000u && d < 0x2f080000u) {
            ets_printf("[descprobe] @%08x:", (unsigned)d);
            for (int i = 0; i < 12; i++) {
                ets_printf(" %08x",
                           (unsigned)*(volatile uint32_t *)(uintptr_t)(d + 4u * (unsigned)i));
            }
            ets_printf("\n");
        }
    }
    if (eb >= 0x2f000000u && eb < 0x2f080000u) {
        uint32_t pp = *(volatile uint32_t *)(uintptr_t)(eb + 8u);
        if (pp >= 0x2f000000u && pp < 0x2f080000u) {
            volatile uint8_t *pl = (volatile uint8_t *)(uintptr_t)pp;
            if (pl[0] == 0x80) { /* beacon */
                uint8_t slen = pl[39];
                if (memcmp((const void *)(pl + 16), s_target_bssid, 6) == 0) {
                    llgo_rx_census_target++;
                    llgo_rx_census_len = slen;
                } else {
                    llgo_rx_census_other++;
                }
            } else if ((pl[0] & 0x0cu) == 0u) {
                /* management frame that is not a beacon: auth (0xb0),
                 * assoc resp (0x10), deauth (0xc0), probe resp (0x50)...
                 * dump it so the assoc response handoff is visible. */
                ets_printf("[rxmg] fc=%02x%02x", (unsigned)pl[0], (unsigned)pl[1]);
                for (int i = 2; i < 48; i++) ets_printf(" %02x", (unsigned)pl[i]);
                ets_printf("\n");
            } else if ((pl[0] & 0x0cu) == 0x08u) {
                /* data frame: look for a server-port-67 UDP datagram
                 * (the DHCP offer path). Header is 24 bytes, +2 for
                 * QoS data (subtype bit 7 in fc byte 0). */
                uint32_t h = (pl[0] & 0x80u) ? 26u : 24u;
                if (pl[h] == 0xaau && pl[h + 1u] == 0xaau && pl[h + 2u] == 0x03u &&
                    pl[h + 6u] == 0x88u && pl[h + 7u] == 0x8eu) {
                    /* EAPOL (802.1X) frame: 4-way handshake M1/M3 from the AP. */
                    uint32_t e = h + 8u;
                    ets_printf("[rxeap] type=%u len=%u\n",
                               (unsigned)pl[e + 1u], (unsigned)pl[e + 2u]);
                }
                if (pl[h] == 0xaau && pl[h + 1u] == 0xaau && pl[h + 2u] == 0x03u &&
                    pl[h + 6u] == 0x08u && pl[h + 7u] == 0x00u) {
                    uint32_t ip = h + 8u;
                    uint32_t ihl = (uint32_t)(pl[ip] & 0x0fu) * 4u;
                    if (pl[ip + 9u] == 17u && ihl >= 20u) {
                        uint32_t u = ip + ihl;
                        uint32_t sp = ((uint32_t)pl[u] << 8) | pl[u + 1u];
                        uint32_t dp = ((uint32_t)pl[u + 2u] << 8) | pl[u + 3u];
                        if (sp == 67u || dp == 67u) {
                            ets_printf("[rxdhcp] sp=%u dp=%u len=%u\n",
                                       (unsigned)sp, (unsigned)dp,
                                       (unsigned)pl[ip + 2u] << 8 | pl[ip + 3u]);
                        }
                    }
                }
            }
        }
    }
    ((void (*)(uint32_t))(uintptr_t)s_orig_tbl119)(eb);
}
volatile uint32_t llgo_post_hist[40];
volatile uint32_t llgo_post_total;
static int32_t shim_post(int32_t sig, void *param) {
    if (sig == 17) llgo_rx_post17_calls++;
    if (sig >= 0 && sig < 40) {
        llgo_post_hist[sig]++;
    }
    llgo_post_total++;
    return ((int32_t (*)(int32_t, void *))(uintptr_t)s_orig_tbl1)(sig, param);
}

/* Packed post-count report: {sig5, sig6, sig8, sig13} in nibble pairs
 * (low half = sig5+sig13, high = sig6+sig8), full 40-entry histogram
 * printed via the [posth] line. */
void llgo_post_hist_dump(void) {
    ets_printf("[posth] ");
    for (int i = 0; i < 40; i++) {
        if (llgo_post_hist[i]) {
            ets_printf("%d=%u ", i, (unsigned)llgo_post_hist[i]);
        }
    }
    ets_printf("tot=%u\n", (unsigned)llgo_post_total);
}
int32_t llgo_wifi_post5(void) {
    return (int32_t)((llgo_post_hist[5] & 0xffffu) | ((llgo_post_total & 0xffffu) << 16));
}
static int32_t shim_discard(uint32_t desc, int32_t type) {
    llgo_rx_discard_calls++;
    return ((int32_t (*)(uint32_t, int32_t))(uintptr_t)s_orig_tbl115)(desc, type);
}
/* wDev_DiscardFrame (ROM) tail-jumps into wdev_funcs[110] (byte 440).
 * Count those to see whether discarded RX frames go through it and
 * whether that path recycles the descriptor's eb. */
static uint32_t s_orig_tbl110;
volatile uint32_t llgo_discardframe_calls;
static void shim_discardframe(uint32_t a0, uint32_t a1, uint32_t a2) {
    llgo_discardframe_calls++;
    ((void (*)(uint32_t, uint32_t, uint32_t))(uintptr_t)s_orig_tbl110)(a0, a1, a2);
}

/* lmacProcessTxComplete (pp_wdev_funcs[94], the ppTask sig23 handler
 * target): count entries and record the txq-state word (0x20104cbc)
 * it is about to read, and whether it changed after the call. */
static uint32_t s_orig_tbl94;
static uint32_t s_txc_last_in;
volatile uint32_t llgo_txcomplete_calls;
static void shim_txcomplete(void) {
    uint32_t a = *(volatile uint32_t *)(uintptr_t)0x20104cbcu;
    if (a != s_txc_last_in) {
        s_txc_last_in = a;
        ets_printf("[txci] cbc=%08x n=%u\n", (unsigned)a,
                   (unsigned)llgo_txcomplete_calls);
    }
    llgo_txcomplete_calls++;
    ((void (*)(void))(uintptr_t)s_orig_tbl94)();
    uint32_t b = *(volatile uint32_t *)(uintptr_t)0x20104cbcu;
    if (b != a) {
        ets_printf("[txco] cbc=%08x->%08x n=%u\n", (unsigned)a, (unsigned)b,
                   (unsigned)llgo_txcomplete_calls);
    }
}

/* sta_recv_mgmt (net80211_funcs +120) is the blob's management-frame
 * classifier: it logs "recv assoc: type=0x%x" only when the cnx state
 * (ctx+152) is 3 and the subtype is 0x10/0x30, and "not auth state,
 * ignore" for auth frames (0xb0) when state != 2.  Failing boots never
 * log "recv assoc" even though the AP reports the station associated,
 * so hook the classifier to see which subtypes actually reach it and
 * what the state word is at that moment. */
static uint32_t s_orig_srm;
static uint32_t s_orig_rxeap;
static uint32_t s_orig_smrx;
static uint32_t s_orig_staconn;
static int32_t shim_wpa_sta_connect(uint32_t a0, uint32_t a1) {
    ets_printf("[wstaconn] a0=%08x a1=%08x\n", (unsigned)a0, (unsigned)a1);
    return ((int32_t (*)(uint32_t, uint32_t))(uintptr_t)s_orig_staconn)(a0, a1);
}
static int32_t shim_wpa_sm_rx_eapol(uint32_t a0, uint32_t a1, uint32_t a2, uint32_t a3) {
    int32_t r = ((int32_t (*)(uint32_t, uint32_t, uint32_t, uint32_t))(uintptr_t)s_orig_smrx)(a0, a1, a2, a3);
    ets_printf("[smrx] a0=%08x a1=%08x a2=%08x a3=%08x ret=%d\n",
               (unsigned)a0, (unsigned)a1, (unsigned)a2, (unsigned)a3, (int)r);
    if (a1 >= 0x2f000000u && a1 < 0x2f080000u) {
        volatile uint8_t *b1 = (volatile uint8_t *)(uintptr_t)a1;
        ets_printf("[smrxa1]");
        for (int i = 0; i < 80; i++) ets_printf(" %02x", (unsigned)b1[i]);
        ets_printf("\n");
    }
    {
        extern uint8_t gWpaSm[];
        volatile uint8_t *smb = (volatile uint8_t *)(uintptr_t)gWpaSm;
        ets_printf("[smb] 548:");
        for (int i = 0; i < 6; i++) ets_printf(" %02x", (unsigned)smb[548 + i]);
        ets_printf(" 554:");
        for (int i = 0; i < 6; i++) ets_printf(" %02x", (unsigned)smb[554 + i]);
        ets_printf(" ptk:");
        for (int i = 0; i < 48; i++) ets_printf(" %02x", (unsigned)smb[172 + i]);
        ets_printf(" 260=%08x\n", (unsigned)*(volatile uint32_t *)(uintptr_t)(gWpaSm + 260));
    }
    return r;
}
static int32_t shim_sta_rx_eapol(uint32_t a0, uint32_t a1, uint32_t a2, uint32_t a3) {
    ets_printf("[rxeap2] a0=%08x a1=%08x a2=%08x a3=%08x\n",
               (unsigned)a0, (unsigned)a1, (unsigned)a2, (unsigned)a3);
    if (a2 >= 0x2f000000u && a2 < 0x2f080000u) {
        uint32_t p1 = *(volatile uint32_t *)(uintptr_t)(a2 + 4u);
        if (p1 >= 0x2f000000u && p1 < 0x2f080000u) {
            uint32_t p2 = *(volatile uint32_t *)(uintptr_t)(p1 + 4u);
            ets_printf("[rxeap2b] p1=%08x p2=%08x:", (unsigned)p1, (unsigned)p2);
            if (p2 >= 0x2f000000u && p2 < 0x2f080000u) {
                volatile uint8_t *f = (volatile uint8_t *)(uintptr_t)p2;
                for (int i = 0; i < 40; i++) ets_printf(" %02x", (unsigned)f[i]);
            }
            ets_printf("\n");
        }
    }
    return ((int32_t (*)(uint32_t, uint32_t, uint32_t, uint32_t))(uintptr_t)s_orig_rxeap)(a0, a1, a2, a3);
}
static uint32_t s_last_ctx;
static int32_t shim_sta_recv_mgmt(uint32_t ctx, uint32_t desc, int32_t sub,
                                  int32_t a3, int32_t a4) {
    s_last_ctx = ctx;
    uint32_t st = (ctx >= 0x2f000000u && ctx < 0x2f080000u)
                      ? *(volatile uint32_t *)(uintptr_t)(ctx + 152u) : 0xffffffffu;
    ets_printf("[srm] sub=%d state=%u\n", (int)sub, (unsigned)st);
    if (sub == 176 && st == 2u) {
        if (desc >= 0x2f000000u && desc < 0x2f080000u) {
            ets_printf("[srmd] desc=%08x:", (unsigned)desc);
            for (int i = 0; i < 16; i++)
                ets_printf(" %08x", (unsigned)*(volatile uint32_t *)(uintptr_t)(desc + 4u * (unsigned)i));
            ets_printf("\n");
        }
        ets_printf("[srm] pre-assoc rxpol %08x %08x %08x %08x %08x %08x\n",
                   (unsigned)*(volatile uint32_t *)0x20104004u,
                   (unsigned)*(volatile uint32_t *)0x2010400cu,
                   (unsigned)*(volatile uint32_t *)0x20104014u,
                   (unsigned)*(volatile uint32_t *)0x201040d8u,
                   (unsigned)*(volatile uint32_t *)0x201040dcu,
                   (unsigned)*(volatile uint32_t *)0x201040e0u);
    }
    if (sub == 128 && desc >= 0x2f000000u && desc < 0x2f080000u) {
        /* Dump one beacon from the target AP (h) to read its RSN IE. */
        static int s_bcn_dumped;
        if (!s_bcn_dumped) {
            uint32_t q1 = *(volatile uint32_t *)(uintptr_t)(desc + 4u);
            if (q1 >= 0x2f000000u && q1 < 0x2f080000u) {
                uint32_t q2 = *(volatile uint32_t *)(uintptr_t)(q1 + 4u);
                if (q2 >= 0x2f000000u && q2 < 0x2f080000u) {
                    volatile uint8_t *bb = (volatile uint8_t *)(uintptr_t)q2;
                    if (bb[16] == 0x00 && bb[17] == 0xe0 && bb[18] == 0x4c &&
                        bb[19] == 0x81 && bb[20] == 0x96 && bb[21] == 0xd2) {
                        s_bcn_dumped = 1;
                        ets_printf("[bcnh]");
                        for (int i = 0; i < 160; i++)
                            ets_printf(" %02x", (unsigned)bb[i]);
                        ets_printf("\n");
                    }
                }
            }
        }
    }
    if (sub != 128 && desc >= 0x2f000000u && desc < 0x2f080000u) {
        uint32_t p1 = *(volatile uint32_t *)(uintptr_t)(desc + 4u);
        if (p1 >= 0x2f000000u && p1 < 0x2f080000u) {
            uint32_t p2 = *(volatile uint32_t *)(uintptr_t)(p1 + 4u);
            uint32_t len = *(volatile uint16_t *)(uintptr_t)(desc + 22u);
            ets_printf("[srmf] p1=%08x p2=%08x len=%u:", (unsigned)p1,
                       (unsigned)p2, (unsigned)len);
            if (p2 >= 0x2f000000u && p2 < 0x2f080000u) {
                volatile uint8_t *b = (volatile uint8_t *)(uintptr_t)p2;
                for (int i = 0; i < 40; i++) ets_printf(" %02x", (unsigned)b[i]);
            }
            ets_printf("\n");
        }
    }
    int32_t rv = ((int32_t (*)(uint32_t, uint32_t, int32_t, int32_t, int32_t))
                (uintptr_t)s_orig_srm)(ctx, desc, sub, a3, a4);
    /* The accepted auth response (sub 176, state 2) flips the state to
     * assoc. From that moment the assoc response should arrive but the
     * classifier never sees sub 16. Arm the sniffer tap for the assoc
     * window to see whether the frame reaches the chip at all, and dump
     * the rx-policy registers to compare with the pre-assoc shape. */
    if (sub == 176 && st == 2u) {
        uint32_t st2 = (ctx >= 0x2f000000u && ctx < 0x2f080000u)
                           ? *(volatile uint32_t *)(uintptr_t)(ctx + 152u) : 0xffffffffu;
        ets_printf("[srm] auth accepted -> state=%u, rxpol %08x %08x %08x %08x %08x %08x\n",
                   (unsigned)st2,
                   (unsigned)*(volatile uint32_t *)0x20104004u,
                   (unsigned)*(volatile uint32_t *)0x2010400cu,
                   (unsigned)*(volatile uint32_t *)0x20104014u,
                   (unsigned)*(volatile uint32_t *)0x201040d8u,
                   (unsigned)*(volatile uint32_t *)0x201040dcu,
                   (unsigned)*(volatile uint32_t *)0x201040e0u);
        /* (promiscuous arming removed: it changes RX behaviour; v166-v169
         * showed the tap only saw a few beacons anyway) */
    }
    return rv;
}

int32_t llgo_rxpath_arm(void) {
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    if (tbl < 0x2f000000u || tbl >= 0x2f080000u) return -1;
    s_orig_tbl119 = *(volatile uint32_t *)(uintptr_t)(tbl + 476u);
    s_orig_tbl1 = *(volatile uint32_t *)(uintptr_t)(tbl + 4u);
    s_orig_tbl115 = *(volatile uint32_t *)(uintptr_t)(tbl + 460u);
    s_orig_tbl94 = *(volatile uint32_t *)(uintptr_t)(tbl + 376u);
    s_orig_tbl110 = *(volatile uint32_t *)(uintptr_t)(tbl + 440u);
    if (!s_orig_tbl119 || !s_orig_tbl1 || !s_orig_tbl115 || !s_orig_tbl94) return -2;
    *(volatile uint32_t *)(uintptr_t)(tbl + 476u) = (uint32_t)(uintptr_t)shim_rxdone;
    *(volatile uint32_t *)(uintptr_t)(tbl + 4u) = (uint32_t)(uintptr_t)shim_post;
    *(volatile uint32_t *)(uintptr_t)(tbl + 460u) = (uint32_t)(uintptr_t)shim_discard;
    *(volatile uint32_t *)(uintptr_t)(tbl + 376u) = (uint32_t)(uintptr_t)shim_txcomplete;
    if (s_orig_tbl110) {
        *(volatile uint32_t *)(uintptr_t)(tbl + 440u) = (uint32_t)(uintptr_t)shim_discardframe;
    }
    {
        extern uint32_t net80211_funcs;
        uint32_t nf = *(volatile uint32_t *)(uintptr_t)&net80211_funcs;
        if (nf >= 0x2f000000u && nf < 0x2f080000u) {
            uint32_t orig = *(volatile uint32_t *)(uintptr_t)(nf + 120u);
            if (orig) {
                s_orig_srm = orig;
                *(volatile uint32_t *)(uintptr_t)(nf + 120u) =
                    (uint32_t)(uintptr_t)shim_sta_recv_mgmt;
            }
            uint32_t orig104 = *(volatile uint32_t *)(uintptr_t)(nf + 104u);
            if (orig104) {
                s_orig_rxeap = orig104;
                *(volatile uint32_t *)(uintptr_t)(nf + 104u) =
                    (uint32_t)(uintptr_t)shim_sta_rx_eapol;
            }
            {
                extern void *wpa_cb;
                uint32_t cb = (uint32_t)(uintptr_t)wpa_cb;
                if (cb >= 0x2f000000u && cb < 0x2f080000u) {
                    uint32_t o8 = *(volatile uint32_t *)(uintptr_t)(cb + 8u);
                    if (o8) {
                        s_orig_staconn = o8;
                        *(volatile uint32_t *)(uintptr_t)(cb + 8u) =
                            (uint32_t)(uintptr_t)shim_wpa_sta_connect;
                    }
                    uint32_t o = *(volatile uint32_t *)(uintptr_t)(cb + 20u);
                    if (o) {
                        s_orig_smrx = o;
                        *(volatile uint32_t *)(uintptr_t)(cb + 20u) =
                            (uint32_t)(uintptr_t)shim_wpa_sm_rx_eapol;
                    }
                }
            }
        }
    }
    return 0;
}

/* Second-stage counters: ProcessRxSucDataAll entry (sig25 handler),
 * the FIQ-side record allocator tbl[207] and the IndicateFrame entry
 * tbl[114]. Zero 207/114 with nonzero All = the frames die silently
 * between the All loop and the classifier. */
volatile uint32_t llgo_rx_all_calls;
volatile uint32_t llgo_rx_207_calls;
volatile uint32_t llgo_rx_if_calls;
static uint32_t s_orig_tbl96, s_orig_tbl207, s_orig_tbl114;

static void shim_all(uint32_t p) {
    llgo_rx_all_calls++;
    ((void (*)(uint32_t))(uintptr_t)s_orig_tbl96)(p);
}
static int32_t shim_207(uint32_t a, uint32_t b, uint32_t c, int32_t d) {
    llgo_rx_207_calls++;
    return ((int32_t (*)(uint32_t, uint32_t, uint32_t, int32_t))(uintptr_t)s_orig_tbl207)(a, b, c, d);
}
static int32_t shim_if(uint32_t a, uint32_t b, uint32_t c, int32_t d, uint32_t e) {
    llgo_rx_if_calls++;
    return ((int32_t (*)(uint32_t, uint32_t, uint32_t, int32_t, uint32_t))(uintptr_t)s_orig_tbl114)(a, b, c, d, e);
}

int32_t llgo_rxpath_arm2(void) {
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    if (tbl < 0x2f000000u || tbl >= 0x2f080000u) return -1;
    s_orig_tbl96 = *(volatile uint32_t *)(uintptr_t)(tbl + 384u);
    s_orig_tbl207 = *(volatile uint32_t *)(uintptr_t)(tbl + 828u);
    s_orig_tbl114 = *(volatile uint32_t *)(uintptr_t)(tbl + 456u);
    if (!s_orig_tbl96 || !s_orig_tbl207 || !s_orig_tbl114) return -2;
    *(volatile uint32_t *)(uintptr_t)(tbl + 384u) = (uint32_t)(uintptr_t)shim_all;
    *(volatile uint32_t *)(uintptr_t)(tbl + 828u) = (uint32_t)(uintptr_t)shim_207;
    *(volatile uint32_t *)(uintptr_t)(tbl + 456u) = (uint32_t)(uintptr_t)shim_if;
    return 0;
}

int32_t llgo_rx_census_get(void) {
    return (int32_t)((llgo_rx_census_target & 0xfffu) |
                     ((llgo_rx_census_other & 0xfffu) << 12) |
                     ((llgo_rx_census_len & 0xffu) << 24));
}

int32_t llgo_rxpath_counts2(void) {
    return (int32_t)(((llgo_rx_all_calls & 0x3ffu) << 20) |
                     ((llgo_rx_207_calls & 0x3ffu) << 10) |
                     (llgo_rx_if_calls & 0x3ffu));
}

int32_t llgo_rxpath_counts(void) {
    /* rxdone (12b) | post17 (10b) | discard (10b) */
    uint32_t r = llgo_rx_rxdone_calls & 0xfffu;
    uint32_t p = llgo_rx_post17_calls & 0x3ffu;
    uint32_t d = llgo_rx_discard_calls & 0x3ffu;
    return (int32_t)((r << 20) | (p << 10) | d);
}

int32_t llgo_wifi_prom_slot(void) {
    uint32_t ptx = *(volatile uint32_t *)(uintptr_t)0x2f07ff58u;
    if (ptx < 0x2f000000u || ptx >= 0x2f080000u) return -1;
    uint32_t v = *(volatile uint32_t *)(uintptr_t)(ptx + 1028u);
    return (int32_t)(v & 0x7fffffffu);
}
int32_t llgo_wifi_scan1004(void) {
    return (int32_t)((llgo_osal_1004_allocs & 0xffffu) |
                     ((llgo_osal_1004_frees & 0xffffu) << 16));
}
int32_t llgo_wifi_iface_gate(int32_t setbits) {
    uint32_t wc = *(volatile uint32_t *)(uintptr_t)0x2f07ff40u;
    if (wc < 0x2f000000u || wc >= 0x2f080000u) return -1;
    volatile uint8_t *b48 = (volatile uint8_t *)(uintptr_t)(wc + 48u);
    volatile uint8_t *b49 = (volatile uint8_t *)(uintptr_t)(wc + 49u);
    uint8_t old48 = *b48, old49 = *b49;
    if (setbits) {
        /* byte 48 = the station-active flag the ROM rx classifier
         * requires for the delivery branch (ProcessRxSucData 0x2f8395fe:
         * only "b48==1 && desc->3 bit7" reaches IndicateFrame); byte 49
         * = the per-iface enable bits for ic_interface_enabled. The
         * reference build runs 0x01 (station only) - raising the nan/
         * prom vif bits here re-poisons the routing every poll, so
         * only the station bit goes in. */
        *b48 = 1u;
        *b49 = (uint8_t)(old49 | 0x01u);
    }
    return (int32_t)((old48 & 0xff) | ((uint32_t)(*b49) << 8));
}
int32_t llgo_wifi_rxq_state(void) {
    uint32_t ptx = *(volatile uint32_t *)(uintptr_t)0x2f07ff58u;
    uint32_t pscp = *(volatile uint32_t *)(uintptr_t)0x2f07ff34u;
    uint32_t head = 0, c17 = 0;
    if (ptx >= 0x2f000000u && ptx < 0x2f080000u) {
        head = *(volatile uint32_t *)(uintptr_t)(ptx + 916u);
    }
    if (pscp >= 0x2f000000u && pscp < 0x2f080000u) {
        c17 = *(volatile uint8_t *)(uintptr_t)(pscp + 17u);
    }
    return (int32_t)((head & 0x1FFFFF) | ((c17 & 0xff) << 21));
}
int32_t llgo_wifi_indicate_len(void) {
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    uint32_t f116 = *(volatile uint32_t *)(uintptr_t)(tbl + 464u);
    uint32_t wc = *(volatile uint32_t *)(uintptr_t)0x2f07ff40u;
    uint32_t arg = *(volatile uint32_t *)(uintptr_t)(wc + 4u);
    int32_t (*fn116)(uint32_t) = (int32_t (*)(uint32_t))(uintptr_t)f116;
    return (int32_t)fn116(arg);
}
int32_t llgo_wifi_timer_func(void) {
    return (int32_t)*(volatile uint32_t *)(uintptr_t)0x2f07feb8u;
}
static volatile uint8_t *llgo_pp_sig(void) {
    uint32_t p = *(volatile uint32_t *)(uintptr_t)0x2f07ff34u;
    if (p < 0x2f000000u || p >= 0x2f080000u) return 0;
    return (volatile uint8_t *)(uintptr_t)p;
}

static uint32_t llgo_cnt23_now(void) {
    volatile uint8_t *s = llgo_pp_sig();
    return s ? (uint32_t)s[23] : 0xffu;
}
uint32_t llgo_cnt23_get(void) { return llgo_cnt23_now(); }

/* Probe: count osi queue_recv results so the run-state tx-complete stall
 * can be attributed to "pp task never dequeues sig23" vs "dequeues but the
 * dispatch does not reach lmacProcessTxComplete". */
volatile uint32_t llgo_qrecv_calls, llgo_qrecv_ok, llgo_qrecv_23;
int32_t llgo_qrecv_probe(void *queue, void *item, uint32_t ticks) {
    int32_t rc = llgo_osal_queue_recv(queue, item, ticks);
    llgo_qrecv_calls++;
    if (rc == 1) {
        llgo_qrecv_ok++;
        if (item && *(uint8_t *)item == 23u) llgo_qrecv_23++;
    }
    return rc;
}
int32_t llgo_wifi_ppsig6(void) {
    volatile uint8_t *sig = llgo_pp_sig();
    return sig ? (int32_t)sig[6] : -1;
}
int32_t llgo_wifi_ppsig_clear(void) {
    volatile uint8_t *sig = llgo_pp_sig();
    if (!sig) return -1;
    for (int i = 0; i < 36; i++) {
        sig[i] = 0;
    }
    return 0;
}

int32_t llgo_wifi_txstate_dump(void) {
    extern int ets_printf(const char *, ...);
    extern uint32_t pp_wdev_funcs;   /* 2f07ff48 table ptr */
    extern uint32_t our_wait_eb;     /* 2f07ff50 */
    extern uint32_t our_instances_ptr; /* blob global */
    /* pp event path: pp_post stages into xphyQueue through the OSAL ring;
     * ring depth > 0 with a quiet consumer, or put drops, or stuck
     * pp_post merge-flag bytes all mean events are not reaching the pp
     * task */
    {
        uint32_t wf2 = *(volatile uint32_t *)(uintptr_t)0x2f07ff44u;
        if (wf2 >= 0x2f000000u && wf2 < 0x2f080000u) {
            ets_printf("[wf2] b0=%08x 54=%08x 58=%08x 158=%08x\n",
                (unsigned)*(volatile uint32_t *)(uintptr_t)(wf2 + 0xb0u),
                (unsigned)*(volatile uint32_t *)(uintptr_t)(wf2 + 0x54u),
                (unsigned)*(volatile uint32_t *)(uintptr_t)(wf2 + 0x58u),
                (unsigned)*(volatile uint32_t *)(uintptr_t)(wf2 + 0x158u));
        }
    }
    {
        uint32_t wf = pp_wdev_funcs;
        if (wf >= 0x2f000000u && wf < 0x2f080000u) {
            ets_printf("[wf] b0=%08x 54=%08x 58=%08x 158=%08x\n",
                (unsigned)*(volatile uint32_t *)(uintptr_t)(wf + 0xb0u),
                (unsigned)*(volatile uint32_t *)(uintptr_t)(wf + 0x54u),
                (unsigned)*(volatile uint32_t *)(uintptr_t)(wf + 0x58u),
                (unsigned)*(volatile uint32_t *)(uintptr_t)(wf + 0x158u));
        }
    }
    uint32_t xq = *(volatile uint32_t *)(uintptr_t)0x2f07ff0cu;
    uint32_t staged = llgo_osal_isr_ring_count(xq & 0x0FFFFFFFu);
    ets_printf("[evp] xphyQueue=%08x staged=%u put_fail=%u\n",
               (unsigned)xq, (unsigned)staged,
               (unsigned)llgo_osal_ring_put_fail);
    {
        volatile uint8_t *sig = llgo_pp_sig();
        if (!sig) sig = (volatile uint8_t *)(uintptr_t)0x2f01bfe8u;
        ets_printf("[evp] sig region %02x %02x %02x %02x %02x %02x %02x %02x\n",
                   (unsigned)sig[0], (unsigned)sig[1], (unsigned)sig[2],
                   (unsigned)sig[3], (unsigned)sig[4], (unsigned)sig[5],
                   (unsigned)sig[6], (unsigned)sig[7]);
    }
    llgo_osal_free_hist_dump();
    {
        extern int32_t llgo_osal_sig_hist_dump(void);
        llgo_osal_sig_hist_dump();
    }
    uint32_t tbl = pp_wdev_funcs;
    if (tbl < 0x2f000000u || tbl >= 0x2f080000u) {
        ets_printf("[txst] pp_wdev_funcs=%08x BAD\n", (unsigned)tbl);
        return -1;
    }
    volatile uint32_t *t = (volatile uint32_t *)(uintptr_t)tbl;
    ets_printf("[txst] tbl[0]=%08x [8]=%08x [16]=%08x [32]=%08x\n",
               (unsigned)t[0], (unsigned)t[8], (unsigned)t[16], (unsigned)t[32]);
    ets_printf("[txst] tbl[41]=%08x [61]=%08x [62]=%08x [63]=%08x\n",
               (unsigned)t[41], (unsigned)t[61], (unsigned)t[62], (unsigned)t[63]);
    ets_printf("[txst] tbl[136]=%08x [176]=%08x [202]=%08x [232]=%08x\n",
               (unsigned)t[136], (unsigned)t[176], (unsigned)t[202], (unsigned)t[232]);
    ets_printf("[txst] tbl[317]=%08x [334]=%08x [350]=%08x [369]=%08x\n",
               (unsigned)t[317], (unsigned)t[334], (unsigned)t[350], (unsigned)t[369]);
    uint32_t instp = our_instances_ptr;
    ets_printf("[txst] instances_ptr=%08x\n", (unsigned)instp);
    if (instp >= 0x2f000000u && instp < 0x2f080000u) {
        volatile uint32_t *inst = (volatile uint32_t *)(uintptr_t)instp;
        for (uint32_t q = 0; q < 6; q++) {
            volatile uint32_t *e = inst + (q * 56u / 4u);
            uint32_t d = e[13];   /* entry+52 = desc chain P */
            ets_printf("[txst] q%u w0=%08x b8=%02x w16=%08x P=%08x\n",
                       (unsigned)q, (unsigned)e[0],
                       *(volatile uint8_t *)(uintptr_t)((uint32_t)e + 8u),
                       (unsigned)e[4], (unsigned)d);
            if (d >= 0x2f000000u && d < 0x2f080000u) {
                volatile uint32_t *P = (volatile uint32_t *)(uintptr_t)d;
                ets_printf("[txst] q%u P0=%08x P1=%08x P2=%08x P4=%08x b18=%02x\n",
                           (unsigned)q, (unsigned)P[0], (unsigned)P[1],
                           (unsigned)P[2], (unsigned)P[4],
                           *(volatile uint8_t *)(uintptr_t)(d + 18u));
                ets_printf("[txst] q%u P6=%08x P8=%08x P16=%08x P24=%08x\n",
                           (unsigned)q, (unsigned)P[6], (unsigned)P[8],
                           (unsigned)P[16], (unsigned)P[24]);
            }
        }
    }
    /* esf_buf_alloc takes ebs from g_eb_list_desc_ptr (2f07ff30): an
     * empty free list means every TX allocation fails and the frame is
     * dropped before ever reaching the pp queues - exactly the observed
     * "queues always empty" state */
    uint32_t ebl = *(volatile uint32_t *)(uintptr_t)0x2f07ff30u;
    ets_printf("[txst] eb_list=%08x menucfg=%08x\n", (unsigned)ebl,
               (unsigned)*(volatile uint32_t *)(uintptr_t)0x2f07fef0u);
    if (ebl >= 0x2f000000u && ebl < 0x2f080000u) {
        /* per-type free lists: g_eb_list_desc + t*20 {head,flag,..},
         * and the alloc/exhaust counters g_lmac_cnt[t*12] */
        volatile uint32_t *ld = (volatile uint32_t *)(uintptr_t)ebl;
        volatile uint32_t *lc = (volatile uint32_t *)(uintptr_t)0x2f07ff38u;
        lc = (volatile uint32_t *)(uintptr_t)*(volatile uint32_t *)(uintptr_t)0x2f07ff38u;
        for (uint32_t ty = 0; ty < 10; ty++) {
            volatile uint32_t *L = (volatile uint32_t *)(uintptr_t)(ebl + ty * 20u);
            uint32_t head = L[0];
            uint32_t n = 0;
            uint32_t cur = head;
            while (cur >= 0x2f000000u && cur < 0x2f080000u && n < 600u) {
                cur = *(volatile uint32_t *)(uintptr_t)(cur + 48u);
                n++;
            }
            ets_printf("[txst] ty%u head=%08x free=%u cnt=%u ex=%u\n",
                       (unsigned)ty, (unsigned)head, (unsigned)n,
                       (unsigned)lc[ty * 3u], (unsigned)lc[ty * 3u + 1u]);
        }
    } else if (ebl != 0) {
        ets_printf("[txst] eb_list OUT OF RAM RANGE\n");
    } else {
        ets_printf("[txst] eb_list EMPTY ptr\n");
    }
    /* g_wifi_menuconfig: the esp_wifi_init cfg lands here and sizes the
     * eb pools; zeroed buffer fields = empty pools = TX dead */
    {
        extern uint8_t g_wifi_menuconfig[];
        volatile uint32_t *mc = (volatile uint32_t *)(uintptr_t)g_wifi_menuconfig;
        ets_printf("[txst] mc00=%08x %08x %08x %08x\n",
                   (unsigned)mc[0], (unsigned)mc[1], (unsigned)mc[2], (unsigned)mc[3]);
        ets_printf("[txst] mc04=%08x %08x %08x %08x\n",
                   (unsigned)mc[4], (unsigned)mc[5], (unsigned)mc[6], (unsigned)mc[7]);
        ets_printf("[txst] mc08=%08x %08x %08x %08x\n",
                   (unsigned)mc[8], (unsigned)mc[9], (unsigned)mc[10], (unsigned)mc[11]);
        ets_printf("[txst] mc12=%08x %08x %08x %08x\n",
                   (unsigned)mc[12], (unsigned)mc[13], (unsigned)mc[14], (unsigned)mc[15]);
    }
    uint32_t lmac_cnt = *(volatile uint32_t *)(uintptr_t)0x2f07ff38u;
    if (lmac_cnt >= 0x2f000000u && lmac_cnt < 0x2f080000u) {
        volatile uint32_t *c = (volatile uint32_t *)(uintptr_t)lmac_cnt;
        ets_printf("[txst] lmac_cnt=%08x %08x %08x %08x %08x %08x\n",
                   (unsigned)c[0], (unsigned)c[1], (unsigned)c[2],
                   (unsigned)c[3], (unsigned)c[4], (unsigned)c[5]);
    }
    uint32_t web = our_wait_eb;
    ets_printf("[txst] wait_eb=%08x\n", (unsigned)web);
    if (web >= 0x2f000000u && web < 0x2f080000u) {
        volatile uint32_t *w = (volatile uint32_t *)(uintptr_t)web;
        uint32_t s44 = w[11];    /* +44 */
        uint32_t d = w[13];      /* +52 */
        ets_printf("[txst] eb w0=%08x s44=%08x next=%08x P=%08x\n",
                   (unsigned)w[0], (unsigned)s44, (unsigned)w[12], (unsigned)d);
        if (s44 >= 0x2f000000u && s44 < 0x2f080000u) {
            ets_printf("[txst] eb s44[134]=%02x\n",
                       *(volatile uint8_t *)(uintptr_t)(s44 + 134u));
        }
        if (d >= 0x2f000000u && d < 0x2f080000u) {
            volatile uint32_t *P = (volatile uint32_t *)(uintptr_t)d;
            ets_printf("[txst] ebP0=%08x P4=%08x P8=%08x P16=%08x\n",
                       (unsigned)P[0], (unsigned)P[4], (unsigned)P[8], (unsigned)P[16]);
        }
    }
    return 0;
}

/* ---- pp config-cb recon ----
 * pp_register_config_cb installs a single-slot callback that pp invokes on
 * its TX path. Signature unknown from the stripped objects, so this recon
 * callback just prints the raw arguments plus the first bytes at a0: if
 * a0 is the esf buffer or the tx descriptor, a0[4] should carry the rate
 * nibble (0x2x for the 5.5M default) and a later revision rewrites it to
 * 1M DSSS for auth/probe frames. Prints are capped to keep the flood
 * visible but bounded. */
static volatile uint32_t s_ratecb_n;

static void s31_rate_config_cb(uint32_t a0, uint32_t a1, uint32_t a2, uint32_t a3) {
    extern int ets_printf(const char *, ...);
    uint32_t n = s_ratecb_n++;
    if (n < 8) {
        ets_printf("[ratecb] n=%u a0=%08x a1=%08x a2=%08x m=%02x %02x %02x %02x %02x\n",
                   (unsigned)n, (unsigned)a0, (unsigned)a1, (unsigned)a2,
                   *(volatile uint8_t *)a0, *(volatile uint8_t *)(a0 + 1),
                   *(volatile uint8_t *)(a0 + 4), *(volatile uint8_t *)(a0 + 5),
                   *(volatile uint8_t *)(a0 + 52));
    }
}

extern void pp_register_config_cb(void *cb); /* blob archive symbol */

int32_t llgo_wifi_ratecb_install(void) {
    pp_register_config_cb((void *)s31_rate_config_cb);
    return 0;
}

/* ---- pp tx-done recon ----
 * ic_register_pp_tx_done_cb registers the callback pp fires when a
 * transmitted frame completes (or times out). If it fires for the auth
 * attempt, the frame reached the RF engine and the question moves to the
 * air side; silence means the frame never got handed to the PHY. Same
 * capped-prints recon shape as the config cb. */
static volatile uint32_t s_txdone_n;

static void s31_txdone_cb(uint32_t a0, uint32_t a1) {
    uint32_t n = s_txdone_n++;
    if (n < 8) {
        extern int ets_printf(const char *, ...);
        ets_printf("[txdone] n=%u a0=%08x a1=%08x\n",
                   (unsigned)n, (unsigned)a0, (unsigned)a1);
    }
}

extern void ic_register_pp_tx_done_cb(void *cb); /* blob archive symbol */

int32_t llgo_wifi_txdone_install(void) {
    ic_register_pp_tx_done_cb((void *)s31_txdone_cb);
    return 0;
}

/* ---- the formal TXQ pump entry ----
 * Called from the radio glue's idle poll path (the event pump's own
 * cadence). Guarded on all sides: the TX engine must report idle, only
 * FRESH frames are touched (desc[0] bit16 clear - bit16 means the
 * wait-path re-parked it and the blob owns it), one pull each, the
 * desc template patched, and a stuck pp_sig_cnt[17] merge marker is
 * cleared and re-posted so a received frame actually reaches the CNX
 * state machine. This is what services the assoc frame after the auth
 * response and every DHCP/data frame afterwards. */
/* Manual FIQ service from the poll path (C3 parity): C3's schedOnce() calls
 * espradio_call_wifi_isr() from a 2 ms scheduler tick, so the blob's
 * wDev_ProcessFiq body gets run even without a hardware interrupt. The S31
 * path relies on the CLIC interrupt -> llgo_osal_clic_dispatch ->
 * s_rom_slots[1] (wDev_ProcessFiq) chain alone, and the trap counter only
 * moves at attempt boundaries - no TX-completion interrupt ever reaches it.
 * Run the blob's FIQ body here under the same is-from-isr contract (nest++)
 * with the WiFi line masked, to see whether tx-done gets enqueued and the
 * instance busy flag (inst[q].18) clears. */
int32_t llgo_wifi_fiq_poll(void) {
    extern void wDev_ProcessFiq(void);
    extern void llgo_osal_ints_off(uint32_t mask);
    extern void llgo_osal_ints_on(uint32_t mask);
    extern volatile uint32_t llgo_osal_isr_nest;
    extern uint32_t our_instances_ptr;
    extern uint32_t g_wdev_is_nan_pkt_in_valid_slot_cb[];
    static volatile int32_t in_fiq;
    static uint32_t calls;
    static uint32_t s_lmacpost_calls;
    static uint32_t s_post23;
    if (in_fiq) return -1;
    in_fiq = 1;
    /* Sample the status words BEFORE the FIQ body: wDev_ProcessFiq acks the
     * pending bits itself (write to 0x20104c44), so a post-call read only
     * ever sees the cleared value. */
    uint32_t r0 = *(volatile uint32_t *)(uintptr_t)0x20104c48u;
    uint32_t r1 = *(volatile uint32_t *)(uintptr_t)0x20104c34u;
    uint32_t r2 = *(volatile uint32_t *)(uintptr_t)0x2010d8bcu;
    uint32_t r3 = *(volatile uint32_t *)(uintptr_t)0x20104c40u; /* int enable? */
    uint32_t r4 = *(volatile uint32_t *)(uintptr_t)0x20104c44u; /* int clear  */
    uint32_t r5 = *(volatile uint32_t *)(uintptr_t)0x2010d8b8u; /* pwr raw signal */
    /* txq state words read by hal_mac_get_txq_state: q2 (a0=2) reads
     * 0x20104cbc, q0/q1 read 0x20104cb4. lmacProcessTxComplete posts
     * sig23 and bails out when get_txq_state(2)&0xf == 0. */
    uint32_t t0 = *(volatile uint32_t *)(uintptr_t)0x20104cbcu;
    uint32_t t1 = *(volatile uint32_t *)(uintptr_t)0x20104cb4u;
    /* sig23 pending counter BEFORE this poll's own lmacPostTxComplete
     * post: 0 means the previous post was consumed by the pp task, a
     * stuck 1 means the pp_post merge gate swallowed it. */
    uint32_t pre23 = 0xeeu;
    {
        volatile uint8_t *sp = llgo_pp_sig();
        if (sp) pre23 = sp[23];
    }
    static uint32_t acc[6];
    acc[0] |= r0; acc[1] |= r1; acc[2] |= r2; acc[3] |= r3; acc[4] |= r4;
    acc[5] |= r5;
    llgo_osal_ints_off(2u); /* CPU int 1 = the WiFi line */
    llgo_osal_isr_nest++;
    wDev_ProcessFiq();
    llgo_osal_isr_nest--;
    llgo_osal_ints_on(2u);
    {
        static uint32_t s_mid_last = 0xffffffffu;
        uint32_t mid23 = llgo_cnt23_now();
        if (mid23 != s_mid_last) {
            s_mid_last = mid23;
            ets_printf("[b23] mid=%u calls=%u\n", (unsigned)mid23,
                       (unsigned)(calls + 1u));
        }
    }
    /* The FIQ's 0x80 branch (lmacPostTxComplete) never fires because the MAC
     * status word stays 0. lmacPostTxComplete itself is just a dispatcher
     * call: pp_wdev_funcs[1](23, 0). Inject it only while inst[0].18 is
     * set - a per-poll flood after the gate has already cleared could keep
     * the pp task busy and stall the connect flow (the first v66 boot
     * cleared the gate but then never saw the auth timeout). */
    {
        uint32_t ib2 = our_instances_ptr;
        uint32_t g2 = (ib2 >= 0x2f000000u && ib2 < 0x2f080000u)
                          ? *(volatile uint8_t *)(uintptr_t)(ib2 + 18u) : 0xffu;
        if (g2 == 1u) {
            extern void lmacPostTxComplete(void);
            lmacPostTxComplete();
            s_lmacpost_calls++;
            {
                volatile uint8_t *sx = llgo_pp_sig();
                s_post23 = sx ? sx[23] : 0xffu;
            }
        }
        static uint32_t lastg = 0xffffffffu;
        if (g2 != lastg) {
            lastg = g2;
            ets_printf("[inst] inst0_18=%u calls=%u\n", (unsigned)g2, (unsigned)calls + 1u);
        }
    }
    in_fiq = 0;
    calls++;
    {
        /* sig-pending probe: ROM pp_post(sig>17) merges when the byte
         * pp_sig_cnt_ptr[sig] is already nonzero (pp_post 2f82fdce). If
         * the 23 counter is stuck, every lmacPostTxComplete dispatch
         * (pp_wdev_funcs[1](23,0)) but the first is silently dropped and
         * the tx-done path never runs again. */
        static uint32_t s_pr, s_sig23;
        volatile uint8_t *sg = llgo_pp_sig();
        if (!s_pr) {
            s_pr = 1;
            uint32_t wf = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
            uint32_t e1 = (wf >= 0x2f000000u && wf < 0x2f080000u)
                              ? *(volatile uint32_t *)(uintptr_t)(wf + 4u) : 0u;
            ets_printf("[sigp] wdev1=%08x sig16..25:", (unsigned)e1);
            if (sg) {
                for (int i = 16; i < 26; i++)
                    ets_printf(" %02x", (unsigned)sg[i]);
            }
            ets_printf("\n");
            {
                uint32_t f217 = (wf >= 0x2f000000u && wf < 0x2f080000u)
                                    ? *(volatile uint32_t *)(uintptr_t)(wf + 868u) : 0u;
                uint32_t h23 = *(volatile uint32_t *)(uintptr_t)(0x2f84df5cu + 23u * 4u);
                uint32_t f94 = (wf >= 0x2f000000u && wf < 0x2f080000u)
                                   ? *(volatile uint32_t *)(uintptr_t)(wf + 376u) : 0u;
                uint32_t f220 = (wf >= 0x2f000000u && wf < 0x2f080000u)
                                    ? *(volatile uint32_t *)(uintptr_t)(wf + 880u) : 0u;
                ets_printf("[wdf] f217=%08x h23=%08x f94=%08x f220=%08x\n",
                           (unsigned)f217, (unsigned)h23, (unsigned)f94,
                           (unsigned)f220);
            }
        }
        {
            static uint32_t lt0, lt1;
            if (t0 != lt0 || t1 != lt1) {
                lt0 = t0; lt1 = t1;
                ets_printf("[txq] cbc=%08x cb4=%08x calls=%u\n",
                           (unsigned)t0, (unsigned)t1, (unsigned)calls);
            }
        }
        if (sg && (uint32_t)sg[23] != s_sig23) {
            s_sig23 = sg[23];
            ets_printf("[sigp] sig23=%u calls=%u\n",
                       (unsigned)sg[23], (unsigned)calls);
        }
        {
            static uint32_t s_pre23_last = 0xffffffffu;
            if (pre23 != s_pre23_last) {
                s_pre23_last = pre23;
                ets_printf("[sigpre] pre23=%u calls=%u\n",
                           (unsigned)pre23, (unsigned)calls);
            }
        }
    }
    {
        static uint32_t lastclr;
        if (r4 != lastclr) {
            lastclr = r4;
            ets_printf("[clrm] clr=%08x calls=%u\n", (unsigned)r4, (unsigned)calls);
        }
    }
    if ((calls & 255u) == 1u) {
        extern uint8_t g_ic[];
        uint32_t ib = our_instances_ptr;
        uint32_t g = (ib >= 0x2f000000u && ib < 0x2f080000u)
                         ? *(volatile uint8_t *)(uintptr_t)(ib + 18u) : 0xffu;
        ets_printf("[fiq] calls=%u i208=%u i209=%u inst0_18=%u st=%08x,%08x,%08x en=%08x clr=%08x pwr=%08x acc=%08x,%08x,%08x,%08x,%08x,%08x cb=%08x\n",
                   (unsigned)calls,
                   (unsigned)(uint8_t)g_ic[0x208], (unsigned)(uint8_t)g_ic[0x209],
                   (unsigned)g, (unsigned)r0, (unsigned)r1,
                   (unsigned)r2, (unsigned)r3, (unsigned)r4, (unsigned)r5,
                   (unsigned)acc[0], (unsigned)acc[1], (unsigned)acc[2],
                   (unsigned)acc[3], (unsigned)acc[4], (unsigned)acc[5],
                   (unsigned)*(volatile uint32_t *)(uintptr_t)
                       g_wdev_is_nan_pkt_in_valid_slot_cb);
    }
    if ((calls & 15u) == 0u) {
        volatile uint8_t *sg2 = llgo_pp_sig();
        uint32_t ib4 = our_instances_ptr;
        uint32_t g4 = (ib4 >= 0x2f000000u && ib4 < 0x2f080000u)
                          ? *(volatile uint8_t *)(uintptr_t)(ib4 + 18u) : 0xffu;
        ets_printf("[txp] calls=%u post=%u txc=%u qr=%u qrok=%u qr23=%u cnt23=%u post23=%u g=%u cbc=%08x\n",
                   (unsigned)calls, (unsigned)s_lmacpost_calls,
                   (unsigned)llgo_txcomplete_calls,
                   (unsigned)llgo_qrecv_calls, (unsigned)llgo_qrecv_ok,
                   (unsigned)llgo_qrecv_23,
                   (unsigned)(sg2 ? sg2[23] : 0xff),
                   (unsigned)s_post23,
                   (unsigned)g4,
                   (unsigned)*(volatile uint32_t *)(uintptr_t)0x20104cbcu);
        {
            extern volatile uint32_t llgo_rxcb_calls, llgo_rxcb_ebs, llgo_rxcb_freed;
            ets_printf("[rxcb] calls=%u ebs=%u freed=%u\n",
                       (unsigned)llgo_rxcb_calls, (unsigned)llgo_rxcb_ebs,
                       (unsigned)llgo_rxcb_freed);
            {
                extern volatile uint32_t llgo_discardframe_calls;
                ets_printf("[df] calls=%u orig=%08x\n", (unsigned)llgo_discardframe_calls,
                           (unsigned)s_orig_tbl110);
            }
            extern volatile uint32_t llgo_sz1848_req, llgo_sz1848_fail,
                llgo_sz1014_req, llgo_sz1014_fail;
            ets_printf("[szc] r1848=%u f1848=%u r1014=%u f1014=%u\n",
                       (unsigned)llgo_sz1848_req, (unsigned)llgo_sz1848_fail,
                       (unsigned)llgo_sz1014_req, (unsigned)llgo_sz1014_fail);
            {
                uint32_t lcp = *(volatile uint32_t *)(uintptr_t)0x2f07ff38u;
                if (lcp >= 0x2f000000u && lcp < 0x2f080000u) {
                    volatile uint8_t *b = (volatile uint8_t *)(uintptr_t)lcp;
                    volatile uint32_t *lc = (volatile uint32_t *)(uintptr_t)lcp;
                    ets_printf("[lmac] ty7 a=%u r=%u e=%u | ty8 a=%u r=%u e=%u | ty1 a=%u r=%u e=%u\n",
                               (unsigned)lc[7*3], (unsigned)lc[7*3+1],
                               (unsigned)*(volatile uint16_t *)(uintptr_t)(b + 7*12 + 10),
                               (unsigned)lc[8*3], (unsigned)lc[8*3+1],
                               (unsigned)*(volatile uint16_t *)(uintptr_t)(b + 8*12 + 10),
                               (unsigned)lc[1*3], (unsigned)lc[1*3+1],
                               (unsigned)*(volatile uint16_t *)(uintptr_t)(b + 1*12 + 10));
                    uint32_t ebl = *(volatile uint32_t *)(uintptr_t)0x2f07ff30u;
                    if (ebl >= 0x2f000000u && ebl < 0x2f080000u) {
                        volatile uint8_t *eb = (volatile uint8_t *)(uintptr_t)ebl;
                        ets_printf("[ebl] ty7 d8=%u d10=%u d12=%u d14=%u d16=%u | ty8 d8=%u d10=%u d12=%u d14=%u d16=%u | ty1 d14=%u d16=%u\n",
                                   (unsigned)eb[7*20+8], (unsigned)*(volatile uint16_t *)(uintptr_t)(eb+7*20+10),
                                   (unsigned)eb[7*20+12], (unsigned)*(volatile uint16_t *)(uintptr_t)(eb+7*20+14),
                                   (unsigned)*(volatile uint16_t *)(uintptr_t)(eb+7*20+16),
                                   (unsigned)eb[8*20+8], (unsigned)*(volatile uint16_t *)(uintptr_t)(eb+8*20+10),
                                   (unsigned)eb[8*20+12], (unsigned)*(volatile uint16_t *)(uintptr_t)(eb+8*20+14),
                                   (unsigned)*(volatile uint16_t *)(uintptr_t)(eb+8*20+16),
                                   (unsigned)*(volatile uint16_t *)(uintptr_t)(eb+1*20+14),
                                   (unsigned)*(volatile uint16_t *)(uintptr_t)(eb+1*20+16));
                    }
                }
            }
            {
                extern uint32_t pp_wdev_funcs;
                uint32_t tb = pp_wdev_funcs;
                if (tb >= 0x2f000000u && tb < 0x2f080000u) {
                    volatile uint32_t *tp = (volatile uint32_t *)(uintptr_t)tb;
                    ets_printf("[wvt] 76=%08x 98=%08x 110=%08x 111=%08x 115=%08x 119=%08x\n",
                               (unsigned)tp[76], (unsigned)tp[98], (unsigned)tp[110],
                               (unsigned)tp[111], (unsigned)tp[115], (unsigned)tp[119]);
                }
            }
        }
    }
    return 0;
}

/* State-3 RX watchdog: while the cnx state is 3 (assoc), sample the MAC
 * register window 0x20104000..0x20104200 and the rxdone counter every
 * ~500 ms and print only what changed. The failing boots stop receiving
 * ~100 ms after entering assoc; this shows which register moves at that
 * moment and whether the stop is a config change or an empty air. */
extern uint32_t llgo_osal_log_timestamp(void);
static void rxstate_probe(void) {
    static uint32_t s_prev_ms;
    static uint32_t s_snap[128];
    static int s_have;
    static uint32_t s_rxprev, s_discprev, s_p17prev;
    static int s_printed_state = -1;
    {
        /* wpa_sm version/key_mgmt watch: does our forced 468/472 survive
         * until the EAPOL is built? */
        static uint32_t s468 = 0xffffffffu, s472 = 0xffffffffu, s476 = 0xffffffffu, s560 = 0xffffffffu, s16 = 0xffffffffu;
        extern uint8_t gWpaSm[];
        volatile uint32_t *sm = (volatile uint32_t *)(uintptr_t)gWpaSm;
        if (sm[468u / 4u] != s468 || sm[472u / 4u] != s472 || sm[476u / 4u] != s476 ||
            sm[560u / 4u] != s560 || sm[564u / 4u] != s16) {
            s468 = sm[468u / 4u]; s472 = sm[472u / 4u]; s476 = sm[476u / 4u];
            s560 = sm[560u / 4u]; s16 = sm[564u / 4u];
            ets_printf("[smp] wstate=%u 468=%u 472=%u 476=%08x 560=%u 496=%08x 280=%u 592=%u 348=%u 276=%08x\n",
                       (unsigned)s16, (unsigned)s468, (unsigned)s472,
                       (unsigned)s476, (unsigned)s560,
                       (unsigned)sm[496u / 4u], (unsigned)sm[280u / 4u],
                       (unsigned)sm[592u / 4u], (unsigned)sm[348u / 4u],
                       (unsigned)sm[276u / 4u]);
        }
    }
    uint32_t st = 0xffffffffu;
    if (s_last_ctx >= 0x2f000000u && s_last_ctx < 0x2f080000u) {
        st = *(volatile uint32_t *)(uintptr_t)(s_last_ctx + 152u);
    }
    if (st != (uint32_t)s_printed_state) {
        s_printed_state = (int)st;
        ets_printf("[rxst] state=%u rxdone=%u disc=%u p17=%u\n", (unsigned)st,
                   (unsigned)llgo_rx_rxdone_calls,
                   (unsigned)llgo_rx_discard_calls,
                   (unsigned)llgo_rx_post17_calls);
    }
    if (st != 3u) { s_have = 0; return; }
    uint32_t now = llgo_osal_log_timestamp();
    if (now - s_prev_ms < 500u) return;
    s_prev_ms = now;
    if (!s_have) {
        for (uint32_t i = 0; i < 128u; i++) {
            s_snap[i] = *(volatile uint32_t *)(uintptr_t)(0x20104000u + 4u * i);
        }
        s_rxprev = llgo_rx_rxdone_calls;
        s_discprev = llgo_rx_discard_calls;
        s_p17prev = llgo_rx_post17_calls;
        s_have = 1;
        ets_printf("[rxst] state3 snap t=%u rxdone=%u\n", (unsigned)now,
                   (unsigned)llgo_rx_rxdone_calls);
        return;
    }
    ets_printf("[rxst] state3 t=%u rxdone=%u(+%u) disc=%u(+%u) p17=%u(+%u)\n",
               (unsigned)now, (unsigned)llgo_rx_rxdone_calls,
               (unsigned)(llgo_rx_rxdone_calls - s_rxprev),
               (unsigned)llgo_rx_discard_calls,
               (unsigned)(llgo_rx_discard_calls - s_discprev),
               (unsigned)llgo_rx_post17_calls,
               (unsigned)(llgo_rx_post17_calls - s_p17prev));
    s_rxprev = llgo_rx_rxdone_calls;
    s_discprev = llgo_rx_discard_calls;
    s_p17prev = llgo_rx_post17_calls;
    for (uint32_t i = 0; i < 128u; i++) {
        uint32_t v = *(volatile uint32_t *)(uintptr_t)(0x20104000u + 4u * i);
        if (v != s_snap[i]) {
            ets_printf("[rxst] +%03x %08x -> %08x\n", (unsigned)(4u * i),
                       (unsigned)s_snap[i], (unsigned)v);
            s_snap[i] = v;
        }
    }
}

int32_t llgo_txq_pump_poll(void) {
    extern int32_t llgo_wifi_fiq_poll(void);
    rxstate_probe();
    uint32_t b0 = llgo_cnt23_now();
    llgo_wifi_fiq_poll();
    uint32_t b1 = llgo_cnt23_now();
    static volatile uint32_t s_pump_drains;
    /* NOTE: no lmacIsIdle gate - the idle flag never clears in this
     * bare-metal boot and the guard blocked the pump forever (assoc
     * frames sat unpulled through their whole window, dc12). The poll
     * context is the pp task's own service cadence; the fresh-only
     * frame check is the safety net. */
    uint32_t ptx = *(volatile uint32_t *)(uintptr_t)0x2f07ff58u;
    if (ptx < 0x2f000000u || ptx >= 0x2f080000u) {
        return -2;
    }
    extern int32_t ppProcessTxQ(int32_t);
    int32_t kicked = 0;
    static uint32_t s_last_head[5u];
    for (uint32_t q = 0; q < 5u; q++) {
        uint32_t head = *(volatile uint32_t *)(uintptr_t)(ptx + q * 52u + 36u);
        /* Empty-list heads are self pointers inside pTxRx, so both sides
         * of the list need the guard: head < ptx would wrap the unsigned
         * subtraction to a huge value and slip past the "head - ptx" test. */
        if (head < 0x2f000000u || head >= 0x2f080000u) {
            continue;
        }
        if (head < ptx || head - ptx < 400u) {
            continue;
        }
        if (head != s_last_head[q]) {
            s_last_head[q] = head;
            uint32_t tx0 = *(volatile uint32_t *)(uintptr_t)0x20104d70u;
            uint32_t tx1 = *(volatile uint32_t *)(uintptr_t)0x20104d60u;
            uint32_t tx2 = *(volatile uint32_t *)(uintptr_t)0x20104d50u;
            uint32_t tx3 = *(volatile uint32_t *)(uintptr_t)0x20104d40u;
            uint32_t tx4 = *(volatile uint32_t *)(uintptr_t)0x20104d30u;
            ets_printf("[pumpprobe] q%u head=%08x txop=%08x,%08x,%08x,%08x,%08x\n",
                       (unsigned)q, (unsigned)head, (unsigned)tx0, (unsigned)tx1,
                       (unsigned)tx2, (unsigned)tx3, (unsigned)tx4);
        }
        volatile uint32_t *e = (volatile uint32_t *)(uintptr_t)(head - 48u);
        uint32_t P = e[13];
        if (P < 0x2f000000u || P >= 0x2f080000u) {
            continue;
        }
        volatile uint32_t *d = (volatile uint32_t *)(uintptr_t)P;
        if (d[0] & 0x10000u) {
            continue;
        }
        ets_printf("[pumpdesc] q%u e0=%08x e11=%08x e12=%08x P=%08x\n",
                   (unsigned)q, (unsigned)e[0], (unsigned)e[11],
                   (unsigned)e[12], (unsigned)P);
        for (uint32_t w = 0; w < 16u; w += 4u) {
            ets_printf("[pumpdsc+%02u] %08x %08x %08x %08x\n", (unsigned)w,
                       (unsigned)d[w], (unsigned)d[w + 1u],
                       (unsigned)d[w + 2u], (unsigned)d[w + 3u]);
        }
        s31_eb_dump("pump", e);
        {
            /* If this frame is EAPOL (0x888e), snapshot gWpaSm at the
             * exact moment the frame is pulled: is the sm instance the
             * same one we forced (468=2)? */
            volatile uint8_t *eb8 = (volatile uint8_t *)(uintptr_t)e;
            int eapol = 0;
            for (uint32_t i = 0; i + 1u < 384u; i++) {
                if (eb8[i] == 0x88u && eb8[i + 1u] == 0x8eu) { eapol = 1; break; }
            }
            if (eapol) {
                extern uint8_t gWpaSm[];
            volatile uint32_t *sm = (volatile uint32_t *)(uintptr_t)gWpaSm;
                ets_printf("[eapols] sm468=%u sm472=%u sm476=%08x sm480=%08x sm560=%u pmk0=%08x %08x\n",
                           (unsigned)sm[468u / 4u], (unsigned)sm[472u / 4u],
                           (unsigned)sm[476u / 4u], (unsigned)sm[480u / 4u],
                           (unsigned)sm[560u / 4u],
                           (unsigned)sm[0], (unsigned)sm[1]);
                {
                    uint32_t i0 = 0;
                    for (uint32_t i = 0; i + 1u < 384u; i++) {
                        if (eb8[i] == 0x88u && eb8[i + 1u] == 0x8eu) { i0 = i; break; }
                    }
                    ets_printf("[eapolf] i=%u v=%02x t=%02x len=%02x%02x dt=%02x ki=%02x%02x kl=%02x%02x\n",
                               (unsigned)i0, (unsigned)eb8[i0 + 2u], (unsigned)eb8[i0 + 3u],
                               (unsigned)eb8[i0 + 4u], (unsigned)eb8[i0 + 5u],
                               (unsigned)eb8[i0 + 6u], (unsigned)eb8[i0 + 7u],
                               (unsigned)eb8[i0 + 8u], (unsigned)eb8[i0 + 9u],
                               (unsigned)eb8[i0 + 10u]);
                    for (uint32_t w = i0 >= 24u ? i0 - 24u : 0u; w < i0 + 176u; w += 16u) {
                        ets_printf("[eapolh] %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x\n",
                                   (unsigned)eb8[w], (unsigned)eb8[w+1], (unsigned)eb8[w+2], (unsigned)eb8[w+3],
                                   (unsigned)eb8[w+4], (unsigned)eb8[w+5], (unsigned)eb8[w+6], (unsigned)eb8[w+7],
                                   (unsigned)eb8[w+8], (unsigned)eb8[w+9], (unsigned)eb8[w+10], (unsigned)eb8[w+11],
                                   (unsigned)eb8[w+12], (unsigned)eb8[w+13], (unsigned)eb8[w+14], (unsigned)eb8[w+15]);
                    }
                }
            }
        }
        {
            extern int32_t wDev_isNANPktInValidSlot(void *);
            extern uint32_t g_wdev_is_nan_pkt_in_valid_slot_cb[];
            void *ebp = (void *)(uintptr_t)(head - 48u);
            int32_t pre = wDev_isNANPktInValidSlot(ebp);
            ets_printf("[nanchk] q%u d4=%08x cb=%08x pre=%d\n", (unsigned)q,
                       (unsigned)d[4],
                       (unsigned)*(volatile uint32_t *)(uintptr_t)g_wdev_is_nan_pkt_in_valid_slot_cb,
                       (int)pre);
        }
        /* A/B: leave the blob's own assoc desc untouched (the
         * 0x408/0x800000 patch was tuned for the auth frame; the
         * assoc frame the blob builds may already be right). */
        ets_printf("[nopatch] q%u d0=%08x d4=%08x\n", (unsigned)q,
                   (unsigned)d[0], (unsigned)d[4]);
        /* arm the txop grant bits (30:31) of the queue being pulled:
         * the DirectConnect kick only armed q3/q4, no grant on q0 means
         * the MAC engine never picks the assoc frame up. */
        {
            volatile uint32_t *txop =
                (volatile uint32_t *)(uintptr_t)(0x20104d70u - q * 16u);
            uint32_t before = *txop;
            *txop = before | 0xc0000000u;
            ets_printf("[pump_arm] q%u %08x -> %08x\n", (unsigned)q,
                       (unsigned)before, (unsigned)*txop);
            /* The successful assoc boots had q4's txop still armed
             * (0x20104d30 = 0xc0000000) when the assoc frame was pulled;
             * the failing ones had it cleared (0) after the DirectConnect
             * kick. Re-arm q4 alongside the q0 pull so the MAC sees the
             * same state as the working boots. */
            if (q == 0u) {
                volatile uint32_t *t4 = (volatile uint32_t *)0x20104d30u;
                uint32_t b4 = *t4;
                *t4 = b4 | 0xc0000000u;
                ets_printf("[pump_arm4] %08x -> %08x\n", (unsigned)b4,
                           (unsigned)*t4);
            }
        }
        s31_macstat_dump("pump-pre");
        int32_t rc = ppProcessTxQ((int32_t)q);
        if (q == 4u) {
            static uint32_t s_q4cnt;
            if (s_q4cnt < 8u) {
                uint32_t base2 = ptx + 2u * 52u, base4 = ptx + 4u * 52u;
                uint32_t h2 = *(volatile uint32_t *)(uintptr_t)(base2 + 32u);
                uint32_t h4 = *(volatile uint32_t *)(uintptr_t)(base4 + 32u);
#define S31_QB(p, o) ((unsigned)*(volatile uint8_t *)(uintptr_t)((p) + (o)))
#define S31_QW(p, o) ((unsigned)*(volatile uint32_t *)(uintptr_t)((p) + (o)))
                s_q4cnt++;
                ets_printf("[q4st] rc=%d h2=%08x h4=%08x ac=%u,%u,%u,%u bm0=%08x bm=%08x,%08x,%08x,%08x | q2=[%u %u %u %u %u] q4=[%u %u %u %u %u]\n",
                           (int)rc, h2, h4,
                           S31_QB(ptx, 24u), S31_QB(ptx, 25u), S31_QB(ptx, 26u), S31_QB(ptx, 27u),
                           S31_QW(ptx, 0u),
                           S31_QW(ptx, 4u), S31_QW(ptx, 8u), S31_QW(ptx, 12u), S31_QW(ptx, 16u),
                           S31_QB(base2, 44u), S31_QB(base2, 45u), S31_QB(base2, 46u), S31_QB(base2, 48u), S31_QB(base2, 49u),
                           S31_QB(base4, 44u), S31_QB(base4, 45u), S31_QB(base4, 46u), S31_QB(base4, 48u), S31_QB(base4, 49u));
                if (h4) {
                    ets_printf("[q4h] h4=%08x w0=%08x w4=%08x w16=%08x w44=%08x w48=%08x w52=%08x\n",
                               h4, S31_QW(h4, 0u), S31_QW(h4, 4u), S31_QW(h4, 16u),
                               S31_QW(h4, 44u), S31_QW(h4, 48u), S31_QW(h4, 52u));
                }
#undef S31_QB
#undef S31_QW
            }
        }
        s31_macstat_dump("pump-post");
        static int32_t s_last_rc[5u];
        if (rc != s_last_rc[q]) {
            s_last_rc[q] = rc;
            ets_printf("[pumprc] q%u rc=%d drains=%u\n", (unsigned)q,
                       (int)rc, (unsigned)s_pump_drains);
        }
        kicked++;
        if ((s_pump_drains & 31u) == 0u) {
            ets_printf("[pumppull] q%u drains=%u\n", (unsigned)q,
                       (unsigned)s_pump_drains);
        }
    }
    {
        /* pTxRx index and the ppProcessTxQ class argument are different
         * namespaces: AC0's queue lives at pTxRx[4] (ac cache
         * pTxRx[24..27]=4,7,10,13) while its descriptors classify as
         * q=0 (desc[4] low nibble 7 -> class 0). The loop above only
         * calls ppProcessTxQ(q) when pTxRx[q] looks non-empty, so class
         * 0 never ran while only pTxRx[4] held the M4 frame. */
        extern int32_t ppProcessTxQ(int32_t);
        static int32_t s_last_rc0 = 0x7fffffff;
        int32_t rc0 = ppProcessTxQ(0);
        if (rc0 != s_last_rc0) {
            s_last_rc0 = rc0;
            ets_printf("[ppq0] class0 rc=%d\n", (int)rc0);
        }
    }
    /* No sig17 re-post here: the pump runs from the very first poll
     * (scan/prescan phase included), and clearing the merge marker then
     * changes the RX/CNX state machine before DirectConnect can arm the
     * connect - the v50 build ran cnx_connect_to_bss into a dead end
     * (anchor left set, no init->auth) and the kick then faulted in
     * ppGetTxframe. The connect flow keeps the one rxkick that matters
     * (after kick2 inside DirectConnect). */
    /* TX completion: the tx-done chain (pTxRx+908) is consumed by the
     * ROM's ppProcTxDone, which the interrupt -> pp task path never
     * reaches in this bare-metal boot. Until it runs the frame-exchange
     * end never clears instances[q].18 (the lmacIsIdle gate), so after
     * the first frame leaves ppProcessTxQ refuses every later one
     * (rc=-1). Drive the ROM's own processor whenever the chain is
     * non-empty and report what it changes. */
    uint32_t b2 = llgo_cnt23_now();
    {
        static uint32_t s_td_last, s_td_calls, s_td_gate_last;
        uint32_t tdhead = *(volatile uint32_t *)(uintptr_t)(ptx + 908u);
        if (tdhead >= 0x2f000000u && tdhead < 0x2f080000u) {
            if (tdhead != s_td_last) {
                s_td_last = tdhead;
                ets_printf("[txd] head=%08x calls=%u\n",
                           (unsigned)tdhead, (unsigned)s_td_calls);
            }
            extern void ppProcTxDone(void);
            s_td_calls++;
            ppProcTxDone();
            extern uint32_t our_instances_ptr;
            uint32_t instb = our_instances_ptr;
            uint32_t gate = (instb >= 0x2f000000u && instb < 0x2f080000u)
                                ? *(volatile uint8_t *)(uintptr_t)(instb + 18u)
                                : 0xffu;
            if (gate != s_td_gate_last) {
                s_td_gate_last = gate;
                ets_printf("[txd] proc=%u inst0_18=%u\n",
                           (unsigned)s_td_calls, (unsigned)gate);
            }
        }
    }
    s_pump_drains += (uint32_t)kicked;
    {
        uint32_t b3 = llgo_cnt23_now();
        static uint32_t lb0 = 0xffffffffu, lb1 = 0xffffffffu, lb2 = 0xffffffffu, lb3 = 0xffffffffu;
        if (b0 != lb0 || b1 != lb1 || b2 != lb2 || b3 != lb3) {
            lb0 = b0; lb1 = b1; lb2 = b2; lb3 = b3;
            ets_printf("[b23] top=%u afterfiq=%u afterpump=%u end=%u\n",
                       (unsigned)b0, (unsigned)b1, (unsigned)b2, (unsigned)b3);
        }
    }
    return kicked;
}
