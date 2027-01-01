//go:build llgo && baremetal && (esp32c3flash || esp32s3)
#if !defined(ESPRADIO_S31)

#if defined(__riscv) || defined(__XTENSA__)
#include "espradio.h"
#include <string.h>

extern esp_err_t esp_wifi_internal_reg_rxcb(wifi_interface_t ifx, esp_err_t (*fn)(void *, uint16_t, void *));
extern int esp_wifi_internal_tx(wifi_interface_t wifi_if, void *buffer, uint16_t len);
extern void esp_wifi_internal_free_rx_buffer(void *buffer);
extern esp_err_t esp_wifi_get_mac(wifi_interface_t ifx, uint8_t mac[6]);

/* The blob calls through s_netstack_ref / s_netstack_free function-pointer
 * variables after TX to manage upper-layer buffers.  We use copy semantics
 * (esp_wifi_internal_tx), so no-ops are correct.  Register via the blob's own
 * API so both pointers are written inside the blob. */
extern esp_err_t esp_wifi_internal_reg_netstack_buf_cb(
    void (*ref)(void *), void (*free)(void *));

static void netstack_buf_ref_noop(void *buf)  { (void)buf; }
static void netstack_buf_free_noop(void *buf)  { (void)buf; }

/* Several blob-internal function-pointer variables live at fixed DRAM
 * addresses (assigned in the linker script).  They start as zero.  If the
 * blob calls through any of them before someone writes a valid address,
 * we get pc:nil.  Write a safe no-op into every callback-shaped variable
 * that the blob might call unconditionally. */
extern void (*g_config_func)(void);
extern void (*g_net80211_tx_func)(void);
extern void (*g_timer_func)(void);
extern void (*s_michael_mic_failure_cb)(void);
extern void (*wifi_sta_rx_probe_req)(void);
extern void (*g_tx_done_cb_func)(void);
extern void (*s_encap_amsdu_func)(void);
extern void (*mesh_rxcb)(void);

static void blob_cb_noop(void) { }

/* DMA-corruption workaround tables: relocate heap-allocated function-pointer
 * tables to static .bss where DMA cannot reach.  Only needed on ESP32-C3/S3;
 * on the original ESP32 and the ESP32-C6 the blob manages these tables itself
 * and the entry counts differ, so these are compiled out there. */
#define ESPRADIO_RELOCATE_BLOB_TABLES (!CONFIG_IDF_TARGET_ESP32 && !CONFIG_IDF_TARGET_ESP32C6)
#define PP_WDEV_FUNCS_ENTRIES  196
#define NET80211_FUNCS_MAX_ENTRIES  128
#define PHY_FUNCS_TABLE_WORDS  166
#if ESPRADIO_RELOCATE_BLOB_TABLES
/* Restore-path saves park in the PSRAM NOLOAD section: read from CPU0
 * only, never DMA targets (coex SRAM budget). */
static uint32_t s_pp_wdev_save[PP_WDEV_FUNCS_ENTRIES] __attribute__((section(".psram_bss.radiosave")));
static uint32_t s_net80211_funcs_save[NET80211_FUNCS_MAX_ENTRIES] __attribute__((section(".psram_bss.radiosave")));
static uint32_t s_phyFuns_save[PHY_FUNCS_TABLE_WORDS] __attribute__((section(".psram_bss.radiosave")));
#endif
extern void *g_phyFuns;

/* ppCheckTxConnTrafficIdle is called only by PM timer callbacks (pm_dream,
 * pm_go_to_wake, pm_send_probe_stop, pm_update_params, etc.).  It walks
 * TX frame descriptors in the lmac/pTxRx pools, which live in SRAM2 and
 * may be in an inconsistent state under cooperative scheduling (the blob
 * expects ppTask to run preemptively and finalise frame descriptors before
 * PM callbacks access them).  With WIFI_PS_NONE the return value is
 * irrelevant — wrap it to always return 0 ("idle") and avoid the crash. */
int __wrap_ppCheckTxConnTrafficIdle(void) { return 0; }

/* ROM-fixed pointer variables in the 0x3fcef9xx region that are critical for
 * TX operations.  WiFi DMA can corrupt these the same way it corrupts
 * pp_wdev_funcs.  We snapshot them after the blob finishes init and restore
 * before every schedOnce / TX to prevent stale-DMA-induced crashes. */
extern volatile uint32_t *pTxRx;       /* 0x3fcef954 – set by pp_attach */
extern volatile uint32_t *our_tx_eb;   /* 0x3fcef948 */
extern volatile uint32_t *our_wait_eb; /* 0x3fcef94c */
extern volatile uint32_t *lmacConfMib_ptr; /* 0x3fcef950 */
extern wifi_osi_funcs_t *g_osi_funcs_p;   /* 0x3fcef940 */

static uint32_t s_saved_pTxRx;
static uint32_t s_saved_our_tx_eb;
static uint32_t s_saved_our_wait_eb;
static uint32_t s_saved_lmacConfMib_ptr;
static uint32_t s_saved_g_osi_funcs_p;
static int      s_rom_ptrs_saved;

/* Forward declaration — defined below. */
static esp_err_t espradio_sta_rxcb(void *buffer, uint16_t len, void *eb);
static esp_err_t espradio_ap_rxcb(void *buffer, uint16_t len, void *eb);

/* Proper-signature TX-done callback (matches wifi_tx_done_cb_t). */
typedef void (*wifi_tx_done_cb_t)(uint8_t ifidx, uint8_t *data,
                                  uint16_t *data_len, bool txStatus);
extern esp_err_t esp_wifi_set_tx_done_cb(wifi_tx_done_cb_t cb);

/* The blob calls this once it is done with a transmitted frame, which is also
 * when it releases the TX buffer.  Latching it is what lets a future TX retry
 * wait on evidence the blob ran, rather than on a capacity query that reads true
 * immediately and proves nothing. */
static volatile uint32_t s_tx_done_cb_count;

static void espradio_tx_done_noop(uint8_t ifidx, uint8_t *data,
                                  uint16_t *data_len, bool txStatus) {
    (void)ifidx; (void)data; (void)data_len; (void)txStatus;
    s_tx_done_cb_count++;
}

static void espradio_patch_blob_cb_vars(void) {
    /* Patch all callback-shaped blob variables that might still be NULL. */
    if (!g_config_func)             g_config_func = blob_cb_noop;
    if (!g_net80211_tx_func)        g_net80211_tx_func = blob_cb_noop;
    if (!g_timer_func)              g_timer_func = blob_cb_noop;
    if (!s_michael_mic_failure_cb)  s_michael_mic_failure_cb = blob_cb_noop;
    if (!wifi_sta_rx_probe_req)     wifi_sta_rx_probe_req = blob_cb_noop;
    if (!g_tx_done_cb_func)         g_tx_done_cb_func = blob_cb_noop;
    if (!s_encap_amsdu_func)        s_encap_amsdu_func = blob_cb_noop;
    if (!mesh_rxcb)                 mesh_rxcb = blob_cb_noop;
}

void espradio_netif_init_netstack_cb(void) {
    esp_wifi_internal_reg_netstack_buf_cb(netstack_buf_ref_noop,
                                          netstack_buf_free_noop);
    espradio_patch_blob_cb_vars();

    /* Missing initialization steps required before esp_wifi_start() */
    esp_wifi_set_mode(WIFI_MODE_NULL);
    esp_wifi_set_tx_done_cb(espradio_tx_done_noop);
    esp_wifi_internal_reg_rxcb(WIFI_IF_STA, espradio_sta_rxcb);
    esp_wifi_internal_reg_rxcb(WIFI_IF_AP, espradio_ap_rxcb);
}

/* Called after esp_wifi_start(): re-patch any DRAM variables that
 * the blob may have reset, register the TX-done callback via the
 * official API, and register an AP-mode RX callback. */
void espradio_post_start_cb(void) {
    espradio_patch_blob_cb_vars();
    esp_wifi_set_tx_done_cb(espradio_tx_done_noop);
    /* Disable power save — the blob's PM code (pm_tbtt_process) calls through
     * OSI function pointers in ways that can crash without a full FreeRTOS
     * environment.  Matches the Rust esp-wifi approach. */
    esp_wifi_set_ps(WIFI_PS_NONE);
    /* Register AP rxcb (keep AP RX routed to espradio_ap_rxcb). */
    esp_wifi_internal_reg_rxcb(WIFI_IF_AP, espradio_ap_rxcb);

    /* Check whether the blob moved g_osi_funcs_p away from our table. */
    extern wifi_osi_funcs_t espradio_osi_funcs;
    extern wifi_osi_funcs_t g_wifi_osi_funcs;
    extern wifi_osi_funcs_t *s_heap_osi_funcs;

    /* If blob reset g_osi_funcs_p to &g_wifi_osi_funcs, redirect to heap copy. */
    if (s_heap_osi_funcs) {
        memcpy(s_heap_osi_funcs, &espradio_osi_funcs, sizeof(wifi_osi_funcs_t));
        memcpy(&g_wifi_osi_funcs, &espradio_osi_funcs, sizeof(wifi_osi_funcs_t));
        g_osi_funcs_p = s_heap_osi_funcs;
    }

#if ESPRADIO_RELOCATE_BLOB_TABLES
    /* The following table relocations are DMA-corruption workarounds calibrated
     * for the ESP32-S3/C3 blobs (fixed entry counts and the g_phyFuns table
     * size/location).  On the original ESP32 the blob's table layouts differ,
     * so copying S3-sized tables over-reads adjacent heap memory and captures
     * garbage pointers — ppTask then jumps into the arena (InstructionFetchError
     * at a DRAM address).  Skip them for ESP32; the blob manages these tables
     * itself. */

    /* Relocate pp_wdev_funcs from the heap (DMA-corruptible) to a static
     * .bss buffer where DMA cannot reach. */
    {
        extern volatile uint32_t *pp_wdev_funcs;
        if (pp_wdev_funcs) {
            volatile uint32_t *heap_buf = pp_wdev_funcs;
            for (int i = 0; i < PP_WDEV_FUNCS_ENTRIES; i++)
                s_pp_wdev_save[i] = heap_buf[i];
            pp_wdev_funcs = (volatile uint32_t *)s_pp_wdev_save;
        }
    }

    /* Relocate net80211_funcs from the heap to static .bss. */
    {
        extern uint32_t *net80211_funcs;
        if (net80211_funcs) {
            uint32_t *heap_buf = net80211_funcs;
            for (int i = 0; i < NET80211_FUNCS_MAX_ENTRIES; i++)
                s_net80211_funcs_save[i] = heap_buf[i];
            net80211_funcs = s_net80211_funcs_save;
        }
    }

    /* Relocate g_phyFuns table from fixed DRAM to static .bss. */
    if (g_phyFuns) {
        uint32_t *rom_table = (uint32_t *)g_phyFuns;
        for (int i = 0; i < PHY_FUNCS_TABLE_WORDS; i++)
            s_phyFuns_save[i] = rom_table[i];
        g_phyFuns = s_phyFuns_save;
    }
#endif /* ESPRADIO_RELOCATE_BLOB_TABLES */
}

/* ROM pointer snapshot / restore.
 *
 * These five pointers live at fixed addresses the blob sets during START
 * processing (pp_attach sets pTxRx, lmacInit sets lmacConfMib_ptr, ...) and that
 * WiFi DMA can corrupt afterwards, so they are snapshotted once and rewritten on
 * every scheduler pass and before every TX.
 *
 * The snapshot used to be unconditional, taken after a fixed number of scheduler
 * passes on the assumption that the blob was done by then.  Measured on hardware,
 * it is not: on ESP32-C3 and ESP32-S3 at least one pointer is still NULL after
 * all 40 passes (ESP32 has them after one).  The snapshot then captured that NULL
 * and the restore faithfully wrote it back over whatever the blob had since set,
 * tens of thousands of times a second.
 *
 * So each pointer is now latched independently, and only once it is non-NULL.
 * NULL is never captured and never restored.  That makes the pump length a
 * performance question rather than a correctness one: a short pump just means a
 * pointer gets latched by a later call instead of the first.  s_rom_ptrs_valid
 * records which have been latched, so "which pointer is late" is answerable
 * rather than inferred. */
#define ROM_PTR_TXRX       (1u << 0)
#define ROM_PTR_TX_EB      (1u << 1)
#define ROM_PTR_WAIT_EB    (1u << 2)
#define ROM_PTR_LMAC_MIB   (1u << 3)
#define ROM_PTR_OSI_FUNCS  (1u << 4)
#define ROM_PTR_ALL        (ROM_PTR_TXRX | ROM_PTR_TX_EB | ROM_PTR_WAIT_EB | \
                            ROM_PTR_LMAC_MIB | ROM_PTR_OSI_FUNCS)

static volatile uint32_t s_rom_ptrs_valid;

/* True once every pointer has been latched. */
int espradio_rom_ptrs_ready(void) {
    return (s_rom_ptrs_valid & ROM_PTR_ALL) == ROM_PTR_ALL;
}

/* Bitmask of pointers still not latched, using the ROM_PTR_* bits above.  Zero
 * means all are latched. */
uint32_t espradio_rom_ptrs_missing(void) {
    return (~s_rom_ptrs_valid) & ROM_PTR_ALL;
}

/* Counts calls that could not latch everything, i.e. the blob had not finished. */
static volatile uint32_t s_rom_ptrs_saved_unready;

uint32_t espradio_rom_ptrs_saved_unready(void) { return s_rom_ptrs_saved_unready; }

/* Latch one pointer if it is non-NULL and not already latched. */
static void rom_ptr_latch(uint32_t *slot, uint32_t bit, uint32_t current) {
    if (s_rom_ptrs_valid & bit) return;
    if (current == 0) return;
    *slot = current;
    s_rom_ptrs_valid |= bit;
}

/* Safe to call repeatedly: each pointer latches the first time it is valid. */
void espradio_save_rom_ptrs(void) {
    rom_ptr_latch(&s_saved_pTxRx, ROM_PTR_TXRX,
                  (uint32_t)(uintptr_t)pTxRx);
    rom_ptr_latch(&s_saved_our_tx_eb, ROM_PTR_TX_EB,
                  (uint32_t)(uintptr_t)our_tx_eb);
    rom_ptr_latch(&s_saved_our_wait_eb, ROM_PTR_WAIT_EB,
                  (uint32_t)(uintptr_t)our_wait_eb);
    rom_ptr_latch(&s_saved_lmacConfMib_ptr, ROM_PTR_LMAC_MIB,
                  (uint32_t)(uintptr_t)lmacConfMib_ptr);
    rom_ptr_latch(&s_saved_g_osi_funcs_p, ROM_PTR_OSI_FUNCS,
                  (uint32_t)(uintptr_t)g_osi_funcs_p);

    if (!espradio_rom_ptrs_ready()) s_rom_ptrs_saved_unready++;
    if (s_rom_ptrs_valid) s_rom_ptrs_saved = 1;
}

/* Restore the ROM pointers from snapshot.  Called from schedOnce (Go side)
 * and before every TX to undo any DMA corruption in the ROM data area.
 *
 * Only latched pointers are restored, so a pointer the blob has not set yet is
 * left alone rather than being pinned to NULL. */
void espradio_restore_rom_ptrs(void) {
    if (!s_rom_ptrs_saved) return;
    if ((s_rom_ptrs_valid & ROM_PTR_TXRX) &&
        (uint32_t)(uintptr_t)pTxRx != s_saved_pTxRx)
        pTxRx = (volatile uint32_t *)(uintptr_t)s_saved_pTxRx;
    if ((s_rom_ptrs_valid & ROM_PTR_TX_EB) &&
        (uint32_t)(uintptr_t)our_tx_eb != s_saved_our_tx_eb)
        our_tx_eb = (volatile uint32_t *)(uintptr_t)s_saved_our_tx_eb;
    if ((s_rom_ptrs_valid & ROM_PTR_WAIT_EB) &&
        (uint32_t)(uintptr_t)our_wait_eb != s_saved_our_wait_eb)
        our_wait_eb = (volatile uint32_t *)(uintptr_t)s_saved_our_wait_eb;
    if ((s_rom_ptrs_valid & ROM_PTR_LMAC_MIB) &&
        (uint32_t)(uintptr_t)lmacConfMib_ptr != s_saved_lmacConfMib_ptr)
        lmacConfMib_ptr = (volatile uint32_t *)(uintptr_t)s_saved_lmacConfMib_ptr;
    if ((s_rom_ptrs_valid & ROM_PTR_OSI_FUNCS) &&
        (uint32_t)(uintptr_t)g_osi_funcs_p != s_saved_g_osi_funcs_p)
        g_osi_funcs_p = (wifi_osi_funcs_t *)(uintptr_t)s_saved_g_osi_funcs_p;
    /* esp_phy_enable resets g_phyFuns to the fixed DRAM address on every call.
     * Redirect it back to our static copy (C3/S3 only). */
#if ESPRADIO_RELOCATE_BLOB_TABLES
    if (g_phyFuns != s_phyFuns_save && s_phyFuns_save[0] != 0)
        g_phyFuns = s_phyFuns_save;
#endif
}
#include "netif_pure.c"

#endif

#endif
