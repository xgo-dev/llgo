/* BT stack glue for the bare-metal S31 link: everything the vendored
 * wrapper sources (bt.c / btdm_lp.c / nimble_port.c / ...) reference that is
 * neither blob nor OSAL, implemented over the OSAL primitives the WiFi demo
 * already proved on this runtime.
 *
 * Sections:
 *   - console (ESP_LOG shim target)
 *   - interrupt allocation (esp_intr_alloc semantics over the OSAL CLIC
 *     framework the WiFi MAC ISR uses)
 *   - modem clock (forwards to the vendored esp_hw_support modem_clock.c +
 *     esp32s31 modem_clock_impl.c, with the tiny shims they need)
 *   - PHY / btbb (esp_phy_enable(PHY_MODEM_BT) path over the WiFi demo's
 *     PHY bring-up, esp_btbb_enable = baseband clock + init)
 *   - MAC address / entropy
 *   - esp system stubs (restart, error check)
 *   - host glue: the NimBLE port entry points this build's sdkconfig keeps,
 *     plus the bt_osal function-table stubs nimble_port.c initializes.
 */
#include <stdint.h>
#include <stddef.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdarg.h>
#include <string.h>

#include "sdkconfig.h"
#include "soc/soc_caps.h" /* esp_bt.h's bare SOC_* gates read this */
#include "esp_err.h"
#include "esp_bt.h"
#include "esp_misc_shims.h"
#include "esp_private/esp_modem_clock.h"
#include "private/esp_coexist_internal.h"
#include "hal/modem_clock_types.h"
#include "FreeRTOS.h"

/* ---- OSAL exports ---- */
extern void llgo_osal_crit_enter(void);
extern void llgo_osal_crit_exit(void);
extern int32_t llgo_osal_is_from_isr_context(void);
extern void llgo_osal_intr_init(void);
extern void llgo_osal_set_intr(int32_t cpu_no, uint32_t intr_source, uint32_t intr_num, int32_t intr_prio);
extern void llgo_osal_set_isr(int32_t n, void *f, void *arg);
extern void llgo_osal_ints_on(uint32_t mask);
extern int32_t llgo_osal_task_create(uintptr_t fn, uintptr_t name, uint32_t stack,
                                     uintptr_t param, uint32_t prio, uintptr_t handleOut);

/* ROM intc (same helpers the WiFi OSAL routes through) */
extern void intr_matrix_set(int cpu_no, uint32_t model_num, uint32_t intr_num);

/* ---- wifi demo PHY bring-up (osi_osal.c side) ---- */
extern void llgo_osal_phy_enable(void); /* full calibration, wifi+bt shared */
static int llgo_wifi_phy_is_enabled_var;
static int llgo_wifi_phy_is_enabled(void) { return llgo_wifi_phy_is_enabled_var; }

/* ==========================================================================
 * console
 * ========================================================================== */

void llgo_bt_ets_printf(const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    /* The llgo console printf is newlib's vfprintf on stdout (USB-Serial
     * JTAG device path). */
    vprintf(fmt, ap);
    va_end(ap);
}

/* ==========================================================================
 * interrupt allocation: esp_intr_alloc semantics over the OSAL framework.
 * The BT controller allocates its MAC/BB interrupts through
 * wr_btdm_osal_intr_alloc -> here. Handles are the CLIC CPU line numbers
 * (1-based like the wifi framework's ints_on masks).
 * ========================================================================== */

#define BT_INTR_LINE_FIRST 2 /* line 1 is the WiFi MAC line in the wifi demo */
#define BT_INTR_LINE_LAST  9
static uint8_t btdm_line_used[BT_INTR_LINE_LAST + 1];

typedef void (*bt_intr_fn)(void *);

int llgo_bt_intr_alloc(int src, int flags, bt_intr_fn fn, void *arg, void **handle_out);

int llgo_bt_intr_alloc(int src, int flags, bt_intr_fn fn, void *arg, void **handle_out) {
    (void)flags;
    if (!handle_out) {
        return -1;
    }
    for (int line = BT_INTR_LINE_FIRST; line <= BT_INTR_LINE_LAST; line++) {
        if (btdm_line_used[line]) continue;
        btdm_line_used[line] = 1;
        /* route + CLIC attrs (level, prio 1, vectored) + handler table */
        llgo_osal_set_intr(0, (uint32_t)src, line, 1);
        llgo_osal_set_isr(line, (void *)fn, arg);
        llgo_osal_ints_on(1u << line);
        *handle_out = (void *)(uintptr_t)line;
        llgo_bt_ets_printf("btdm: intr src=%d -> line %d\n", src, line);
        return 0;
    }
    return -1;
}

int llgo_bt_intr_free(void *handle) {
    uintptr_t line = (uintptr_t)handle;
    if (line >= BT_INTR_LINE_FIRST && line <= BT_INTR_LINE_LAST) {
        btdm_line_used[line] = 0;
    }
    return 0;
}

/* esp_intr_alloc / esp_intr_free as named by any stray include path */
int esp_intr_alloc(int source, int flags, intr_handler_t handler, void *arg, intr_handle_t *ret_handle) {
    return llgo_bt_intr_alloc(source, flags, (bt_intr_fn)handler, arg, (void **)ret_handle);
}
int esp_intr_free(intr_handle_t *handle) { return llgo_bt_intr_free((void *)handle); }

/* ==========================================================================
 * esp_read_mac / entropy
 * ========================================================================== */

/* The BT address: base MAC from the eFuse, +2 like IDF's ESP_MAC_BT deriv
 * for this family. Read via the ROM's efuse helper when present; the emu
 * also intercepts `read_mac_wrapper` (BLE: Read_BD_ADDR note in its log). */
/* The S31 ROM export (also intercepted by esp-emu); if a build's ROM
 * script lacks it the weak fallback below reads the eFuse MAC words. */
extern int read_mac_wrapper(uint8_t *mac);
__attribute__((weak)) int read_mac_wrapper(uint8_t *mac) {
    /* EFUSE block2 (MAC) registers: 0x2010E000 + 0x44/0x40 (per the S31
     * efuse_reg.h layout the chip headers carry) */
    uint32_t w0 = *(volatile uint32_t *)0x2010E044u;
    uint32_t w1 = *(volatile uint32_t *)0x2010E040u;
    mac[0] = (uint8_t)(w0 >> 0);
    mac[1] = (uint8_t)(w0 >> 8);
    mac[2] = (uint8_t)(w0 >> 16);
    mac[3] = (uint8_t)(w0 >> 24);
    mac[4] = (uint8_t)(w1 >> 0);
    mac[5] = (uint8_t)(w1 >> 8);
    return 0;
}

static uint8_t btdm_base_mac[6];
static int btdm_mac_read;

int esp_efuse_mac_get_default(uint8_t *mac) {
    if (!btdm_mac_read) {
        if (read_mac_wrapper(btdm_base_mac) != 0) {
            return -1;
        }
        btdm_mac_read = 1;
    }
    memcpy(mac, btdm_base_mac, 6);
    return 0;
}

int esp_read_mac(uint8_t *mac, unsigned int type) {
    if (esp_efuse_mac_get_default(mac) != 0) {
        return -1;
    }
    if (type == ESP_MAC_BT) {
        /* universal MAC +2, matching the IDF efuse derivation for BT */
        for (int i = 5; i >= 0; i--) {
            if (++mac[i]) break;
        }
    }
    return 0;
}

/* Hardware RNG: the S31 RNG data register (S31 TRM; also emu-modeled). */
#define RNG_DATA_REG 0x20110010u
static inline uint32_t rng_read(void) {
    return *(volatile uint32_t *)(uintptr_t)RNG_DATA_REG;
}

static uint32_t btdm_prng_state;

uint32_t esp_random(void) {
    /* Hardware RNG sampled at call time; a residual LCG term keeps output
     * moving even if a host build serves a constant register. */
    btdm_prng_state = btdm_prng_state * 1664525u + 1013904223u;
    return rng_read() ^ btdm_prng_state;
}

int llgo_bt_read_efuse_mac(uint8_t *mac) { return esp_read_mac(mac, ESP_MAC_BT); }

int llgo_bt_srand(uint32_t seed) {
    btdm_prng_state = seed;
    return 0;
}

int llgo_bt_rand(void) { return (int)esp_random(); }

/* ==========================================================================
 * esp system stubs
 * ========================================================================== */

/* Idle the core until the next interrupt. The emulator's radio model hands
 * over HCI events from this core's idle context, so every wait loop that
 * expects controller traffic must reach a wfi. */
void llgo_bt_idle(void) { __asm__ volatile ("wfi"); }

void esp_restart(void) {
    llgo_bt_ets_printf("btdm: esp_restart called - halting\n");
    for (;;) {
        __asm__ volatile ("wfi");
    }
}

/* ==========================================================================
 * bt_osal function table (nimble_port.c initializes it; nothing in this
 * build's host config consumes the entries - profiles/blufi are compiled
 * out - so the table registers nothing and the calls stay no-ops).
 * ========================================================================== */

int bt_osal_freertos_funcs_init(void) { return 0; }
int bt_osal_freertos_funcs_deinit(void) { return 0; }

/* esp_nimble_hci: never called on the SOC_ESP_NIMBLE_CONTROLLER path. */
int esp_nimble_hci_init(void) { return 0; }

/* esp_btbb_enable/disable (btbb_init.c shape, retention paths compiled
 * out): refcount-guarded bt_bb_v2_init_cmplx - a libbtbb.a entry the emu
 * also intercepts. */
extern void bt_bb_v2_init_cmplx(int version_print);
#define BTBB_ENABLE_VERSION_PRINT 1
static uint8_t s_btbb_ref;

void esp_btbb_enable(void) {
    llgo_osal_crit_enter();
    if (s_btbb_ref == 0) {
        bt_bb_v2_init_cmplx(BTBB_ENABLE_VERSION_PRINT);
    }
    s_btbb_ref++;
    llgo_osal_crit_exit();
}

void esp_btbb_disable(void) {
    llgo_osal_crit_enter();
    if (s_btbb_ref && --s_btbb_ref == 0) {
        /* upstream keeps the bb clocked until disable; no blob uninit call
         * exists on this path */
    }
    llgo_osal_crit_exit();
}

/* esp_phy_enable/disable(PHY_MODEM_BT): the shared PHY comes up through
 * the wifi OSAL's proven full-calibration path; disable keeps it on. */
void esp_phy_enable(int module) {
    (void)module;
    if (!llgo_wifi_phy_is_enabled_var) {
        llgo_osal_phy_enable();
        llgo_wifi_phy_is_enabled_var = 1;
    }
}

void esp_phy_disable(int module) {
    (void)module; /* shared PHY stays enabled for the life of the demo */
}

/* shutdown handlers: no shutdown path exists in this build; the registry
 * stays empty and the register call just succeeds. */
typedef void (*shutdown_handler_t)(void);
static shutdown_handler_t s_shutdown_handler;
int esp_register_shutdown_handler(shutdown_handler_t fn) {
    s_shutdown_handler = fn;
    return 0;
}
int esp_unregister_shutdown_handler(shutdown_handler_t fn) {
    if (s_shutdown_handler == fn) {
        s_shutdown_handler = NULL;
    }
    return 0;
}

void llgo_btdm_broker_step(const char *name) {
    llgo_bt_ets_printf("btdm: broker selfcheck %s\n", name);
}

/* ble_store_config_init: no NVS in this build; the host's RAM store only
 * (ble_store_ram.c) persists nothing, which the central demo does not need
 * (no bonding). */
void ble_store_config_init(void) {}

/* bt_osi_mem_* (porting/mem/bt_osi_mem.c in upstream): plain heap wrappers;
 * the internal variants use the same single SRAM heap in this build. */
#include <stdlib.h>
#include <string.h>
void *bt_osi_mem_malloc(size_t size) { return malloc(size); }
void *bt_osi_mem_calloc(size_t n, size_t size) { return calloc(n, size); }
void bt_osi_mem_free(void *ptr) { free(ptr); }
void *bt_osi_mem_realloc(void *ptr, size_t size) { return realloc(ptr, size); }
void *bt_osi_mem_malloc_internal(size_t size) { return malloc(size); }
void *bt_osi_mem_calloc_internal(size_t n, size_t size) { return calloc(n, size); }
void bt_osi_mem_free_internal(void *ptr) { free(ptr); }

/* esp_security crypto lock API (esp_crypto_lock.c): one global recursive
 * lock is the upstream shape; the periph clock enable is a no-op because the
 * ECC block clock is always on in this build. */
void esp_crypto_ecc_lock_acquire(void);
void esp_crypto_ecc_lock_release(void);
void esp_crypto_ecc_enable_periph_clk(bool enable);
static int s_crypto_ecc_lock;
void esp_crypto_ecc_lock_acquire(void) {
    llgo_osal_crit_enter();
    while (s_crypto_ecc_lock) {
        llgo_osal_crit_exit();
        __asm__ volatile ("nop");
        llgo_osal_crit_enter();
    }
    s_crypto_ecc_lock = 1;
}
void esp_crypto_ecc_lock_release(void) {
    s_crypto_ecc_lock = 0;
    llgo_osal_crit_exit();
}
void esp_crypto_ecc_enable_periph_clk(bool enable) { (void)enable; }

/* esp_clk_tree queries btdm_lp.c uses to size the BT LP timer: the S31
 * RC_SLOW source is the 136 kHz RC oscillator (btdm_lp.c's own log text),
 * and the LP clock selected for BT is the main XTAL in this build. */
uint32_t esp_clk_tree_lp_slow_get_freq_hz(int precision) {
    (void)precision;
    return 136000;
}

uint32_t esp_clk_tree_src_get_freq_hz(uint32_t src, uint32_t precision, uint32_t *out) {
    (void)precision;
    if (out) {
        *out = (src == 0 /* XTAL */) ? 40000000 : 160000000;
    }
    return 0;
}

/* esp_phy_modem_init/deinit (MODEM_REGDMA retention): no retention domains
 * in this build. */
int esp_phy_modem_init(int modem) { (void)modem; return 0; }
int esp_phy_modem_deinit(int modem) { (void)modem; return 0; }

/* esp_sleep stubs (PM compiled out; declarations in the shims) */
uint32_t esp_sleep_get_wakeup_causes(void) { return 0; }
int esp_sleep_pd_config(esp_sleep_pd_domain_t domain, esp_sleep_pd_option_t option) {
    (void)domain; (void)option; return 0;
}
void esp_sleep_enable_bt_wakeup(void) {}
void esp_sleep_disable_bt_wakeup(void) {}
int esp_nimble_hci_deinit(void) { return 0; }

/* bt_prf_task (CONFIG_BT_PRF_TASK_ENABLED=n): the weak defaults upstream
 * warn and return success; mirror that. */
__attribute__((weak)) int bt_prf_task_init(void) { return 0; }
__attribute__((weak)) int bt_prf_task_deinit(void) { return 0; }
__attribute__((weak)) int bt_prf_task_post(uintptr_t fn, uintptr_t arg) { (void)fn; (void)arg; return -1; }

/* ==========================================================================
 * NimBLE host task glue: nimble_port_freertos_init maps a host task onto an
 * OSAL task whose body runs nimble_port_run (the default eventq loop).
 * ========================================================================== */

typedef void (*host_task_fn)(void);

static host_task_fn s_host_task_fn;
static uintptr_t s_host_task_handle;

static void host_task_trampoline(void *arg) {
    (void)arg;
    if (s_host_task_fn) {
        s_host_task_fn();
    }
}

int nimble_port_freertos_init_shim(host_task_fn fn) {
    s_host_task_fn = fn;
    static char name[] = "nimble_host";
    int rc = llgo_osal_task_create((uintptr_t)host_task_trampoline, (uintptr_t)name,
                                   CONFIG_BT_NIMBLE_HOST_TASK_STACK_SIZE, 0,
                                   configMAX_PRIORITIES - 4, (uintptr_t)&s_host_task_handle);
    return rc == 1 ? 0 : -1;
}

/* ==========================================================================
 * Go-side entry points the demo calls (declared in bridge imports on the Go
 * side, implemented over the C glue here).
 * ========================================================================== */

/* Full BT bring-up: nimble_port_init() flow (controller init+enable, host
 * init) as one C entry so the Go gate code reads like the IDF example. */
int llgo_bt_nimble_port_init(void);

extern int esp_bt_controller_init(esp_bt_controller_config_t *cfg);
extern esp_err_t esp_bt_controller_enable(esp_bt_mode_t mode);
extern int esp_nimble_init(void);

int llgo_bt_nimble_port_init(void) {
    /* Arm coexist exactly like the wifi OSAL proved necessary: the BT
     * controller's coex_core_request dispatches through the ROM coexist hw
     * timer table, which only coex_pre_init/coex_init (libcoexist, fed by
     * the adapter table the library itself exports) fill in. */
    {
        extern coex_adapter_funcs_t g_coex_adapter_funcs;
        int rc_adp = esp_coex_adapter_register(&g_coex_adapter_funcs);
        int rc_pre = coex_pre_init();
        int rc_cx = coex_init();
        llgo_bt_ets_printf("bt-raw: coex arm adp=%d pre=%d init=%d\n", rc_adp, rc_pre, rc_cx);
    }
    esp_bt_controller_config_t cfg = BT_CONTROLLER_INIT_CONFIG_DEFAULT();
    int ret = esp_bt_controller_init(&cfg);
    if (ret != 0) {
        llgo_bt_ets_printf("bt-raw: controller init failed rc=%d\n", ret);
        return ret;
    }
    ret = esp_bt_controller_enable(ESP_BT_MODE_BLE);
    (void)sizeof(esp_err_t);
    if (ret != 0) {
        llgo_bt_ets_printf("bt-raw: controller enable failed rc=%d\n", ret);
        return ret;
    }
    ret = esp_nimble_init();
    if (ret != 0) {
        llgo_bt_ets_printf("bt-raw: nimble host init failed rc=%d\n", ret);
        return ret;
    }
    return 0;
}
