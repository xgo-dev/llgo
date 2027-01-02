//go:build llgo && baremetal && esp32s31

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
extern void llgo_osal_ints_off(uint32_t mask);
extern int32_t llgo_osal_task_create(uintptr_t fn, uintptr_t name, uint32_t stack,
                                     uintptr_t param, uint32_t prio, uintptr_t handleOut);

/* ROM intc (same helpers the WiFi OSAL routes through) */
extern void intr_matrix_set(int cpu_no, uint32_t model_num, uint32_t intr_num);

/* ---- wifi demo PHY bring-up (osi_osal.c side) ---- */
extern void llgo_osal_phy_enable(void); /* full calibration, wifi+bt shared */
static int llgo_wifi_phy_is_enabled_var;
static int llgo_wifi_phy_is_enabled(void) { return llgo_wifi_phy_is_enabled_var; }

/* Robust osi_thread_post_event for the S31 dual-hart port.
 *
 * The upstream implementation guards event->is_queued with an OSI mutex. On
 * this port the host receive callback can preempt a holder on the same hart
 * or arrive from the other hart while the bounded mutex mirror silently
 * fails its take; the is_queued update then races the handler's clear,
 * leaving is_queued stuck at 1 with no queued work and stranding the RX
 * queue. Guard is_queued with a small hardware-spinlock table (shared by
 * both harts, local interrupts masked while held) and post the work item
 * outside the critical section. */
typedef void (*wrap_thread_func_t)(void *);
extern int osi_thread_post(void *thread, wrap_thread_func_t func, void *context, int queue_idx, uint32_t timeout);
struct wrap_osi_event {
    wrap_thread_func_t func;
    void *context;
    void *lock;
    uint16_t is_queued;
    uint16_t queue_idx;
    void *thread;
};
/* Mirror of IDF's private struct osi_event
 * (components/bt/common/osi/thread.c:54-60): work_item{func,context}, lock,
 * is_queued, queue_idx, thread. Keep the layout pinned here because the
 * wrapper receives osi_event pointers allocated by the IDF sources. */
struct wrap_osi_event_ref {
    struct { wrap_thread_func_t func; void *context; } item;
    void *lock;
    uint16_t is_queued;
    uint16_t queue_idx;
    void *thread;
};
_Static_assert(sizeof(struct wrap_osi_event) == sizeof(struct wrap_osi_event_ref),
               "osi_event layout changed: update wrap_osi_event");
_Static_assert(offsetof(struct wrap_osi_event, func) ==
                   offsetof(struct wrap_osi_event_ref, item.func),
               "osi_event func offset changed");
_Static_assert(offsetof(struct wrap_osi_event, context) ==
                   offsetof(struct wrap_osi_event_ref, item.context),
               "osi_event context offset changed");
_Static_assert(offsetof(struct wrap_osi_event, lock) ==
                   offsetof(struct wrap_osi_event_ref, lock),
               "osi_event lock offset changed");
_Static_assert(offsetof(struct wrap_osi_event, is_queued) ==
                   offsetof(struct wrap_osi_event_ref, is_queued),
               "osi_event is_queued offset changed");
_Static_assert(offsetof(struct wrap_osi_event, queue_idx) ==
                   offsetof(struct wrap_osi_event_ref, queue_idx),
               "osi_event queue_idx offset changed");
_Static_assert(offsetof(struct wrap_osi_event, thread) ==
                   offsetof(struct wrap_osi_event_ref, thread),
               "osi_event thread offset changed");
#define WRAP_EV_LOCKS 8
static volatile uint32_t wrap_ev_locks[WRAP_EV_LOCKS];
static inline uint32_t wrap_ev_irq_save(void) {
    uint32_t m;
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(m) :: "memory");
    return m;
}
static inline void wrap_ev_irq_restore(uint32_t m) {
    if ((m & 8u) != 0u) {
        __asm__ volatile("csrsi mstatus, 8" ::: "memory");
    }
}
static inline volatile uint32_t *wrap_ev_slot(struct wrap_osi_event *ev) {
    uintptr_t v = (uintptr_t)ev;
    return &wrap_ev_locks[((v >> 4) ^ (v >> 10)) & (WRAP_EV_LOCKS - 1)];
}
static inline void wrap_ev_spin_lock(volatile uint32_t *p) {
    for (;;) {
        uint32_t old;
        __asm__ volatile("amoswap.w.aq %0, %1, (%2)"
                         : "=r"(old) : "r"(1u), "r"(p) : "memory");
        if (old == 0u) {
            return;
        }
    }
}
static inline void wrap_ev_spin_unlock(volatile uint32_t *p) {
    __asm__ volatile("amoswap.w.rl zero, zero, (%0)" :: "r"(p) : "memory");
}
static void wrap_event_handler(void *ctx) {
    struct wrap_osi_event *ev = (struct wrap_osi_event *)ctx;
    uint32_t m = wrap_ev_irq_save();
    volatile uint32_t *slot = wrap_ev_slot(ev);
    wrap_ev_spin_lock(slot);
    ev->is_queued = 0;
    wrap_ev_spin_unlock(slot);
    wrap_ev_irq_restore(m);
    if (ev->func != NULL) {
        ev->func(ev->context);
    }
}
int __wrap_osi_thread_post_event(struct wrap_osi_event *ev, uint32_t timeout) {
    if (ev == NULL || ev->thread == NULL) {
        return 0;
    }
    int ret = 0;
    uint32_t m = wrap_ev_irq_save();
    volatile uint32_t *slot = wrap_ev_slot(ev);
    wrap_ev_spin_lock(slot);
    int queued = ev->is_queued != 0;
    if (!queued) {
        ev->is_queued = 1;
    }
    wrap_ev_spin_unlock(slot);
    wrap_ev_irq_restore(m);
    if (queued) {
        return 0;
    }
    ret = osi_thread_post(ev->thread, wrap_event_handler, ev, ev->queue_idx, timeout);
    if (!ret) {
        m = wrap_ev_irq_save();
        wrap_ev_spin_lock(slot);
        ev->is_queued = 0;
        wrap_ev_spin_unlock(slot);
        wrap_ev_irq_restore(m);
    }
    return ret;
}

/* ==========================================================================
 * console
 * ========================================================================== */

/* the BT stack's routed log entry (esp_log_write from bt_common.h's
 * BT_PRINTx): the format already carries IDF's level prefix. */
void llgo_bt_esp_log_write(unsigned int level, const char *tag, const char *fmt, ...) {
    (void)level;
    (void)tag;
    va_list ap;
    va_start(ap, fmt);
    vprintf(fmt, ap);
    va_end(ap);
    printf("\n");
}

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
        return 0;
    }
    return -1;
}

int llgo_bt_intr_free(void *handle) {
    uintptr_t line = (uintptr_t)handle;
    if (line >= BT_INTR_LINE_FIRST && line <= BT_INTR_LINE_LAST) {
        llgo_osal_ints_off(1u << line);
        btdm_line_used[line] = 0;
    }
    return 0;
}

/* esp_intr_alloc / esp_intr_free as named by any stray include path */
int esp_intr_alloc(int source, int flags, intr_handler_t handler, void *arg, intr_handle_t *ret_handle) {
    return llgo_bt_intr_alloc(source, flags, (bt_intr_fn)handler, arg, (void **)ret_handle);
}
int esp_intr_free(intr_handle_t handle) { return llgo_bt_intr_free((void *)handle); }

/* ==========================================================================
 * esp_read_mac / entropy
 * ========================================================================== */

/* The BT address: base MAC from the eFuse, +2 like IDF's ESP_MAC_BT deriv
 * for this family. Read via the ROM's efuse helper when present; the emu
 * also intercepts `read_mac_wrapper` (BLE: Read_BD_ADDR note in its log). */
/* The S31 ROM export (also intercepted by esp-emu); if a build's ROM
 * script lacks it the weak fallback below reads the eFuse MAC words. */
static int s31_read_efuse_mac(uint8_t *mac) {
    /* ESP32-S31 EFUSE_RD_MAC_SYS0_REG (0x20715050, low 32 bits) and
     * EFUSE_RD_MAC_SYS1_REG (0x20715054, high 16 bits). */
    uint32_t mac0 = *(volatile uint32_t *)0x20715050u;
    uint32_t mac1 = *(volatile uint32_t *)0x20715054u;
    mac[0] = (uint8_t)(mac1 >> 8);
    mac[1] = (uint8_t)(mac1 >> 0);
    mac[2] = (uint8_t)(mac0 >> 24);
    mac[3] = (uint8_t)(mac0 >> 16);
    mac[4] = (uint8_t)(mac0 >> 8);
    mac[5] = (uint8_t)(mac0 >> 0);
    return (mac0 | (mac1 & 0xFFFFu)) ? 0 : -1;
}

extern int read_mac_wrapper(uint8_t *mac);
__attribute__((weak)) int read_mac_wrapper(uint8_t *mac) {
    return s31_read_efuse_mac(mac);
}

static uint8_t btdm_base_mac[6];
static int btdm_mac_read;

int esp_efuse_mac_get_default(uint8_t *mac) {
    if (!btdm_mac_read) {
        uint8_t tmp[6] = {0};
        if (s31_read_efuse_mac(tmp) != 0) {
            if (read_mac_wrapper(tmp) != 0) {
                return -1;
            }
        }
        memcpy(btdm_base_mac, tmp, 6);
        btdm_mac_read = 1;
    }
    memcpy(mac, btdm_base_mac, 6);
    return 0;
}

int esp_read_mac(uint8_t *mac, unsigned int type) {
    if (esp_efuse_mac_get_default(mac) != 0) {
        return -1;
    }
    unsigned int add = 0u;
    if (type == 1u) { /* ESP_MAC_WIFI_SOFTAP */
        add = 1u;
    } else if (type == ESP_MAC_BT) { /* ESP_MAC_BT = 2 */
        /* The S31 sdkconfig is a two-universe split (WIFI STA + BT), where
         * IDF's ESP_MAC_BT derivation adds 1 to the base MAC's last byte -
         * captured from the IDF working state (1c:29:04:d1:f9:fd on the
         * same efuse this firmware reads). +2 was the four-universe rule. */
        add = 1u;
    }
    if (add > 0u) {
        unsigned int carry = add;
        for (int i = 5; i >= 0 && carry > 0u; i--) {
            unsigned int sum = (unsigned int)mac[i] + carry;
            mac[i] = (uint8_t)sum;
            carry = sum >> 8;
        }
    }
    return 0;
}

/* All S31 random draws, including the WPA supplicant's os_get_random path
 * (os_get_random -> esp_fill_random -> esp_random), go through the trusted LP
 * TRNG provider.  A missing/failed source aborts instead of returning a
 * software PRNG. */
extern uint32_t espradio_entropy_u32(void);

uint32_t esp_random(void) {
    return espradio_entropy_u32();
}

int llgo_bt_read_efuse_mac(uint8_t *mac) { return esp_read_mac(mac, ESP_MAC_BT); }

int llgo_bt_srand(uint32_t seed) {
    /* Kept for the BT stack ABI; draws are sourced from hardware entropy. */
    (void)seed;
    return 0;
}

int llgo_bt_rand(void) { return (int)esp_random(); }

/* ==========================================================================
 * esp system stubs
 * ========================================================================== */

/* Idle the core until the next interrupt. The emulator's radio model hands
 * over HCI events from this core's idle context, so every wait loop that
 * expects controller traffic must reach a wfi. */
void llgo_bt_idle(void) {
    uint32_t mac0 = *(volatile uint32_t *)0x20715050u;
    uint32_t mac1 = *(volatile uint32_t *)0x20715054u;
    if ((mac0 | (mac1 & 0xFFFFu)) == 0 ||
        ((mac1 & 0xFFFFu) == 0x240au && (mac0 >> 8) == 0xc40000u)) {
        __asm__ volatile("wfi");
    }
}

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

/* esp_btbb_enable/disable (btbb_init.c shape, retention paths compiled
 * out): refcount-guarded bt_bb_v2_init_cmplx - a libbtbb.a entry the emu
 * also intercepts. */
extern void bt_bb_v2_init_cmplx(int version_print);
#define BTBB_ENABLE_VERSION_PRINT 1
static uint8_t s_btbb_ref;

void esp_btbb_enable(void) {
    llgo_osal_crit_enter();
    if (s_btbb_ref == 0) {
        /* pmu_init state transplant: the bare-metal boot skips esp_hw_support
         * pmu_init(), so the HP regulator/ICG targets stay at reset defaults
         * (dbias 24, ICG_MODEM=0) while IDF runs dbias 26 with the modem
         * clock un-gated - ICG_MODEM=0 gates the modem clock domain off in
         * HP_ACTIVE and the RF never gets its clock. RO readback registers
         * (+0x34) and W1S/W1C cells are deliberately left alone. Values are
         * verbatim from the working IDF reference dump. */
        *(volatile uint32_t *)0x20704014u = 0x80000000u; /* ICG_MODEM */
        *(volatile uint32_t *)0x20704018u = 0x00800000u; /* HP_SYS_CNTL */
        *(volatile uint32_t *)0x2070401Cu = 0x19c00000u; /* HP_CK_POWER */
        *(volatile uint32_t *)0x20704020u = 0x02000000u; /* BIAS */
        *(volatile uint32_t *)0x20704024u = 0x010000a0u; /* BACKUP */
        *(volatile uint32_t *)0x20704030u = 0x08000000u;
        /* REGULATOR0 (+0x34) NOT written here: a raw param-layout write
         * with the dig_dbias_init pulse (0x1A008F9B, p4-t37/t38) hangs the
         * boot inside phy init - the pulse needs the full pmu_init ramp
         * sequence around it. The measured dbias stays 24 vs the
         * reference 26; open item for the pmu_init port. */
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
        /* llgo_osal_phy_enable ends its calibration window by zeroing
         * CLK_CONF_FORCE_ON and restoring the IDF ICG maps. The IDF state
         * works because IDF's power management moves the HP core into the
         * ICG-covered states while the radio runs; this baremetal build has
         * no such management, so the BT clocks programmed above would be
         * gated again by the time the blob's first BB access lands (reads
         * to 0x20102xxx then hang the whole HP bus, CPU0 and CPU1 with it).
         * Keep the BT-domain clocks forced on for the life of the radio. */
        /* Bring-up gates: keep the BT+wifi domain clocks forced on
         * through the bring-up; bluedroid_shared drops to the IDF runtime
         * gate state once esp_bt_controller_enable has returned (the
         * old-tree campaign proved a PERSISTENT force-on kills the radio,
         * while the bare-metal boot needs them until the blob's early
         * register walk is done). */
        *(volatile uint32_t *)0x20109C08u |=
            (1u << 30) | (1u << 29) | (1u << 28) | (1u << 7) | (1u << 6) | (1u << 5) |
            (1u << 2) | (1u << 1) | (1u << 0);

        /* PMU HP_ACTIVE state config, exactly what IDF's pmu_init() programs
         * at boot (this build has no pmu_init). Without it the PMU ICG code
         * stays 0 - the HP_SLEEP code - so every modem domain whose st_map
         * lacks bit 0 (all of ours: bt/peri/zb 0x4, fe/wifi/apb 0x6) is
         * gated at the PMU level no matter what the MODEM_SYSCON maps say;
         * the FORCE_ON bits above only ungate the MODEM_SYSCON-level gates,
         * and the first unforced modem-domain access (the blob's LP/regi2c
         * windows inside bt_bb_v2_init_cmplx) wedges the whole HP bus.
         * All five fields are plain R/W (soc/pmu_reg.h), or-mask only:
         * HP_ACTIVE_DIG_ICG_MODEM_CODE=ACTIVE(2), HP_MODEM_...=MODEM(1),
         * HP_ACTIVE_C_CHANNEL, HP_ACTIVE_XPD_BIAS, HP_ACTIVE_ICG_SYS_CLOCK_EN. */
        *(volatile uint32_t *)0x20704014u |= 2u << 30; /* HP_ACTIVE icg code = ACTIVE */
        *(volatile uint32_t *)0x20704054u |= 1u << 30; /* HP_MODEM icg code = MODEM */
        *(volatile uint32_t *)0x20704018u |= 1u << 23; /* HP_ACTIVE c_channel */
        *(volatile uint32_t *)0x20704020u |= 1u << 25; /* HP_ACTIVE xpd_bias */
        *(volatile uint32_t *)0x20704030u |= 1u << 27; /* HP_ACTIVE icg_sysclk_en */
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

/* bt_osi_mem_* (porting/mem/bt_osi_mem.c in upstream): plain heap wrappers;
 * the internal variants use the same single SRAM heap in this build.
 *
 * These MUST NOT ride the bare-metal malloc(): llgo --wrap=malloc routes it
 * to the Go GC heap, and the Bluedroid host's init-time allocation wave
 * (BTC/BTU queues, BT_HDR pools, GATT caches - IDF measures ~70 KiB for the
 * SPP stack alone) exhausts the SRAM GC window and dies as a Go "out of
 * memory" panic. Route them through the GC-invisible OSAL arena instead,
 * same boundary-tag pool the WiFi/coex blobs already share (llgo_osal_*
 * are the OSI-table entries into osal_arena_malloc). */
#include <stdlib.h>
#include <string.h>

/* S31 controller workaround: Change Connection Packet Type (0x040f) must
 * not reach the controller before the IO Capability Request Reply (0x042b)
 * for an incoming SSP exchange. If it does, the controller never sends the
 * User Confirmation Request and the link times out after 30 s. The two
 * commands are queued by different Bluedroid paths and can race (observed
 * when the remote-features page completes before the IO capability request
 * is processed). Hold 0x040f only until 0x042b has been sent, then flush it
 * immediately; holding it past that point starves the HCI command queue.
 * The hold is cleared on disconnection/authentication completion, on
 * callback re-registration, and after a bounded timeout. */
typedef struct {
    void (*notify_host_send_available)(void);
    int (*notify_host_recv)(uint8_t *data, uint16_t len);
} llgo_vhci_cb_t;
static llgo_vhci_cb_t s_vhci_cb;
static int (*s_vhci_recv)(uint8_t *, uint16_t);
static void (*s_vhci_avail)(void);
static volatile uint32_t s_vhci_lock;
static volatile int s_ssp_hold_040f;
static volatile long long s_ssp_hold_us;
static volatile int s_deferred_count;
static volatile int s_defer_overflow_logged;
typedef struct { uint8_t data[64]; uint16_t len; } llgo_deferred_pkt_t;
static llgo_deferred_pkt_t s_deferred_pkt[4];
extern long long llgo_osal_esp_timer_get_time(void);
extern void __real_esp_vhci_host_send_packet(uint8_t *data, uint16_t len);
static inline void llgo_vhci_lock(void) {
    for (;;) {
        uint32_t old;
        __asm__ volatile("amoswap.w.aq %0, %1, (%2)"
                         : "=r"(old) : "r"(1u), "r"(&s_vhci_lock) : "memory");
        if (old == 0u) return;
    }
}
static inline void llgo_vhci_unlock(void) {
    __asm__ volatile("amoswap.w.rl zero, zero, (%0)" :: "r"(&s_vhci_lock) : "memory");
}
static void llgo_flush_deferred(void) {
    llgo_vhci_lock();
    int n = s_deferred_count;
    s_deferred_count = 0;
    llgo_deferred_pkt_t local[4];
    for (int i = 0; i < n; i++) local[i] = s_deferred_pkt[i];
    llgo_vhci_unlock();
    for (int i = 0; i < n; i++) {
        __real_esp_vhci_host_send_packet(local[i].data, local[i].len);
    }
}
static void llgo_drop_deferred(void) {
    llgo_vhci_lock();
    s_ssp_hold_040f = 0;
    s_deferred_count = 0;
    llgo_vhci_unlock();
}
static int llgo_vhci_recv(uint8_t *data, uint16_t len) {
    int flush = 0;
    if (data && len >= 2 && data[0] == 4) {
        uint8_t ev = data[1];
        if (ev == 0x31) {
            llgo_vhci_lock();
            s_ssp_hold_040f = 1;
            s_ssp_hold_us = llgo_osal_esp_timer_get_time();
            llgo_vhci_unlock();
        } else if (ev == 0x05) {
            /* Disconnection Complete: discard any stale deferred command
             * instead of replaying it after the link is gone. */
            llgo_drop_deferred();
        } else if (ev == 0x06) {
            /* Authentication Complete: flush a pending command on success;
             * drop it on failure. */
            if (len >= 4 && data[3] == 0) {
                llgo_vhci_lock();
                s_ssp_hold_040f = 0;
                llgo_vhci_unlock();
                flush = 1;
            } else {
                llgo_drop_deferred();
            }
        } else if (ev == 0x36) {
            llgo_vhci_lock();
            s_ssp_hold_040f = 0;
            llgo_vhci_unlock();
            flush = 1;
        }
    }
    int ret = s_vhci_recv ? s_vhci_recv(data, len) : 0;
    if (flush) llgo_flush_deferred();
    return ret;
}
static void llgo_vhci_avail(void) {
    if (s_vhci_avail) s_vhci_avail();
}
extern int __real_esp_vhci_host_register_callback(const void *cb);
int __wrap_esp_vhci_host_register_callback(const llgo_vhci_cb_t *cb) {
    if (cb == NULL) {
        s_vhci_recv = NULL;
        s_vhci_avail = NULL;
        llgo_drop_deferred();
        return __real_esp_vhci_host_register_callback(NULL);
    }
    s_vhci_recv = cb->notify_host_recv;
    s_vhci_avail = cb->notify_host_send_available;
    s_vhci_cb.notify_host_send_available = llgo_vhci_avail;
    s_vhci_cb.notify_host_recv = llgo_vhci_recv;
    llgo_drop_deferred();
    return __real_esp_vhci_host_register_callback(&s_vhci_cb);
}
void __wrap_esp_vhci_host_send_packet(uint8_t *data, uint16_t len) {
    if (data && len >= 3 && data[0] == 1) {
        unsigned op = (unsigned)data[1] | ((unsigned)data[2] << 8);
        if (op == 0x040f) {
            int defer = 0;
            llgo_vhci_lock();
            if (s_ssp_hold_040f) {
                long long now = llgo_osal_esp_timer_get_time();
                if (now - s_ssp_hold_us <= 2000000LL) {
                    if (s_deferred_count < 4 && len <= sizeof(s_deferred_pkt[0].data)) {
                        llgo_deferred_pkt_t *d = &s_deferred_pkt[s_deferred_count++];
                        for (unsigned i = 0; i < len; i++) d->data[i] = data[i];
                        d->len = len;
                        defer = 1;
                    } else if (!s_defer_overflow_logged) {
                        extern int ets_printf(const char *, ...);
                        s_defer_overflow_logged = 1;
                        ets_printf("[vhci] 0x040f defer overflow\n");
                    }
                } else {
                    s_ssp_hold_040f = 0;
                }
            }
            llgo_vhci_unlock();
            if (defer) return;
            __real_esp_vhci_host_send_packet(data, len);
            return;
        }
        __real_esp_vhci_host_send_packet(data, len);
        if (op == 0x042b) {
            llgo_vhci_lock();
            s_ssp_hold_040f = 0;
            llgo_vhci_unlock();
            llgo_flush_deferred();
        }
        return;
    }
    __real_esp_vhci_host_send_packet(data, len);
}
extern void *llgo_osal_malloc(size_t size);
extern void *llgo_osal_wifi_calloc(size_t n, size_t size);
extern void llgo_osal_free(void *p);
extern void *llgo_osal_wifi_realloc(void *p, size_t size);
void *bt_osi_mem_malloc(size_t size) { return llgo_osal_malloc(size); }
void *bt_osi_mem_calloc(size_t n, size_t size) { return llgo_osal_wifi_calloc(n, size); }
void bt_osi_mem_free(void *ptr) { llgo_osal_free(ptr); }
void *bt_osi_mem_realloc(void *ptr, size_t size) { return llgo_osal_wifi_realloc(ptr, size); }
void *bt_osi_mem_malloc_internal(size_t size) { return llgo_osal_malloc(size); }
void *bt_osi_mem_calloc_internal(size_t n, size_t size) { return llgo_osal_wifi_calloc(n, size); }
void bt_osi_mem_free_internal(void *ptr) { llgo_osal_free(ptr); }

/* esp_security crypto lock API (esp_crypto_lock.c): one global recursive
 * lock is the upstream shape. The periph-clock call is NOT a no-op: the
 * tinycrypt port offloads secp192r1/secp256r1 point multiplication to the
 * hardware ECC block, and this is the hook that turns its clocks on. With
 * the stubbed version the ECC block stayed unclocked - the first key-pair
 * generation at controller init read a dead peripheral and came back a zero
 * point, which trips the odm_main.c:3126 assert in the blob. The sequence
 * mirrors the upstream always-on path (esp_security/src/esp32s31/
 * esp_crypto_clk.c esp_crypto_clk_always_on + ecc_ll power-up/reset
 * deassert), matching the clock-gate state observed on the working IDF
 * reference build: crypto sys/sec gates on, module resets deasserted. */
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

#define HP_SYS_CLKRST_BASE 0x20587000u
#define HP_SYS_BASE 0x20586000u
#define HP_SYS_CLKRST_CRYPTO_CTRL0 (*(volatile uint32_t *)(HP_SYS_CLKRST_BASE + 0x58))
#define HP_SYS_ECC_MEM_LP_CTRL (*(volatile uint32_t *)(HP_SYS_BASE + 0x218))
/* crypto_ctrl0 fields: [0] sys_clk_en, [1] crypto_rst_en, [2] sec_clk_en,
 * [3] sec_rst_en, [12] ecc_clk_en, [13] ecc_rst_en, [17] ecdsa_rst_en */
#define CRYPTO_SYS_CLK_EN (1u << 0)
#define CRYPTO_CRYPTO_RST (1u << 1)
#define CRYPTO_SEC_CLK_EN (1u << 2)
#define CRYPTO_SEC_RST (1u << 3)
#define CRYPTO_ECC_CLK_EN (1u << 12)
#define CRYPTO_ECC_RST (1u << 13)
#define CRYPTO_ECDSA_RST (1u << 17)

static bool s_crypto_ecc_clk_on;
static void esp_crypto_ecc_clk_bringup_once(void)
{
    if (s_crypto_ecc_clk_on) {
        return;
    }
    uint32_t c = HP_SYS_CLKRST_CRYPTO_CTRL0;
    c |= CRYPTO_SYS_CLK_EN | CRYPTO_SEC_CLK_EN | CRYPTO_ECC_CLK_EN;
    c &= ~(CRYPTO_CRYPTO_RST | CRYPTO_SEC_RST | CRYPTO_ECC_RST | CRYPTO_ECDSA_RST);
    HP_SYS_CLKRST_CRYPTO_CTRL0 = c;
    /* one reset pulse on the ECC module now that its clock is live */
    HP_SYS_CLKRST_CRYPTO_CTRL0 = c | CRYPTO_ECC_RST;
    HP_SYS_CLKRST_CRYPTO_CTRL0 = c;
    /* ECC memory power-up: force control, disable the low-power stage */
    uint32_t m = HP_SYS_ECC_MEM_LP_CTRL;
    m &= ~(1u << 2); /* LP_EN clear */
    m |= (1u << 3);  /* LP_FORCE_CTRL set */
    HP_SYS_ECC_MEM_LP_CTRL = m;
    s_crypto_ecc_clk_on = true;
}
void esp_crypto_ecc_enable_periph_clk(bool enable) {
    (void)enable; /* clocks stay on for the whole session once brought up */
    esp_crypto_ecc_clk_bringup_once();
}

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

/* bt_prf_task (CONFIG_BT_PRF_TASK_ENABLED=n): the weak defaults upstream
 * warn and return success; mirror that. */
__attribute__((weak)) int bt_prf_task_init(void) { return 0; }
__attribute__((weak)) int bt_prf_task_deinit(void) { return 0; }
__attribute__((weak)) int bt_prf_task_post(uintptr_t fn, uintptr_t arg) { (void)fn; (void)arg; return -1; }

/* ==========================================================================
 * C heap guard pool: newlib's _sbrk would grow from _end upward - the same
 * region the llgo GC (tinygogc) carves its blocks from. Bare-metal malloc is
 * wrapped to the Go allocator (--wrap=malloc), so the only _sbrk customer
 * left is newlib stdio metadata; bound it to a small static pool so a stray
 * _sbrk customer can never march into GC blocks. (The Bluedroid allocations
 * that once exhausted the GC window are routed to the OSAL arena above.)
 * ========================================================================== */
/* S31 newlib allocations (mbedTLS, WakeNet's C++ runtime, Opus codec states)
 * all share one _sbrk customer when the radio package links its strong
 * wrapper.  On boards with PSRAM the first 5 MiB of the external heap are
 * reserved by the runtime and WakeNet glue: [0, 1 MiB) holds the srmodels
 * model, [1 MiB, 5 MiB) is this C sbrk arena, and the Go collector starts at
 * 5 MiB.  Keeping the C heap in PSRAM leaves the internal SRAM arena for the
 * WiFi/BT packed-pointer allocations.  A small static fallback covers
 * PSRAM-less profiles; it is not the primary TLS/WakeNet/Opus heap. */
#define C_HEAP_SIZE (8u * 1024u)
static uint8_t s_c_heap[C_HEAP_SIZE] __attribute__((aligned(16)));
static uint8_t *s_c_heap_ptr;

/* linked with --wrap=_sbrk (see build.sh): the libcrt0 syscalls.c member
 * also defines _sbrk; every reference resolves to this one instead. */
void *__wrap__sbrk(int incr); /* self-declaring: no header carries it */

extern uintptr_t llgo_psram_heap_start(void) __attribute__((weak));
extern uintptr_t llgo_psram_heap_end(void) __attribute__((weak));
static uintptr_t s_bt_sbrk_base, s_bt_sbrk_end;
static size_t s_bt_sbrk_off;
static int s_bt_sbrk_tried;

static int bt_psram_sbrk_init(void) {
    if (!s_bt_sbrk_tried) {
        s_bt_sbrk_tried = 1;
        if (llgo_psram_heap_start && llgo_psram_heap_end) {
            uintptr_t start = llgo_psram_heap_start();
            uintptr_t end = llgo_psram_heap_end();
            uintptr_t base = start + 1u * 1024u * 1024u;
            uintptr_t limit = start + 5u * 1024u * 1024u;
            if (limit < end) {
                end = limit;
            }
            if (start != 0 && end > base) {
                s_bt_sbrk_base = base;
                s_bt_sbrk_end = end;
            }
        }
    }
    return s_bt_sbrk_base != 0;
}

uintptr_t llgo_bt_c_heap_used(void);

uintptr_t llgo_bt_c_heap_used(void) {
    if (s_bt_sbrk_base != 0) {
        return (uintptr_t)s_bt_sbrk_off;
    }
    if (s_c_heap_ptr == NULL) {
        return 0;
    }
    return (uintptr_t)(s_c_heap_ptr - s_c_heap);
}

void *__wrap__sbrk(int incr) {
    if (incr < 0) {
        return (void *)-1;
    }
    if (bt_psram_sbrk_init()) {
        if ((size_t)incr > s_bt_sbrk_end - (s_bt_sbrk_base + s_bt_sbrk_off)) {
            llgo_bt_ets_printf("btc: PSRAM C heap exhausted (request %d)\n", incr);
            return (void *)-1;
        }
        void *p = (void *)(s_bt_sbrk_base + s_bt_sbrk_off);
        s_bt_sbrk_off += (size_t)incr;
        return p;
    }
    if (s_c_heap_ptr == NULL) {
        s_c_heap_ptr = s_c_heap;
    }
    uint8_t *prev = s_c_heap_ptr;
    if (incr > 0 && (uintptr_t)(s_c_heap + C_HEAP_SIZE - s_c_heap_ptr) < (uintptr_t)incr) {
        llgo_bt_ets_printf("btc: C heap exhausted (request %d)\n", incr);
        return (void *)-1;
    }
    if (incr < 0 && (uintptr_t)(s_c_heap_ptr - s_c_heap) < (uintptr_t)(-incr)) {
        s_c_heap_ptr = s_c_heap;
        return s_c_heap;
    }
    s_c_heap_ptr += incr;
    return prev;
}

/* NVS: btc_config (common/osi/config.c) and the GATTC cache call nvs_* directly.
 * The strong C-ABI exports from pkg/esp/nvs back them with the bare-metal NVS
 * store; native_esp32s31.go imports that package so they are always linked. */

/* VFS stubs: the SPP profile runs in callback mode (ESP_SPP_MODE_CB), so the
 * VFS registration paths are dead; the stubs keep them linkable. */
typedef int esp_vfs_id_t;
typedef struct esp_vfs_fs_ops_t esp_vfs_fs_ops_t;
int esp_vfs_register_fd(esp_vfs_id_t id, int *fd) {
    (void)id; (void)fd; return ESP_ERR_NOT_SUPPORTED;
}
int esp_vfs_unregister_fd(esp_vfs_id_t id, int fd) {
    (void)id; (void)fd; return ESP_ERR_NOT_SUPPORTED;
}
int esp_vfs_register_fs_with_id(const esp_vfs_fs_ops_t *fs, int flags, void *ctx,
                                esp_vfs_id_t *id) {
    (void)fs; (void)flags; (void)ctx; (void)id; return ESP_ERR_NOT_SUPPORTED;
}
int esp_vfs_unregister_with_id(esp_vfs_id_t id) {
    (void)id; return ESP_ERR_NOT_SUPPORTED;
}

/* osi_thread.c's stop-join loop polls the task state; on this runtime every
 * task the OSAL created tombstones into "suspended" semantics at exit (the
 * goroutine parked forever in vTaskSuspend), so the join loop's first poll
 * sees eSuspended and returns - the same observable state as the FreeRTOS
 * self-suspended task this code was written against. */
eTaskState eTaskGetState(TaskHandle_t h) {
    return h ? eSuspended : eInvalid;
}

/* ==========================================================================
 * Go-side entry points the demo calls (declared in bridge imports on the Go
 * side, implemented over the C glue here).
 * ========================================================================== */
