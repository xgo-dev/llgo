//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

/* Bare-metal ESP32-S3 BLE controller driver (ESP-IDF v6.1.1 libbtdm_app_flash.a).
 *
 * Implements the BTDM OSI v1.0.11 function table, ISR-safe C primitives, BT
 * power/clock/reset, PHY/Coex handoff, and VHCI exports consumed by NimBLE.
 *
 * The S3 port has no hardware interrupt dispatch (every Xtensa interrupt level
 * traps into the halt loop), so the controller's interrupt handler is installed
 * in the radio package's cooperative ISR slot table and run from the scheduler
 * pump (espradio_call_wifi_isr) - the same path the S3 WiFi blob ISR uses.
 */

#include <stdint.h>
#include <stdbool.h>
#include <stddef.h>
#include <string.h>
#include <stdio.h>

#include "sdkconfig.h"
#include "esp_err.h"
#include "esp_bt.h"
#include "esp_phy_init.h"
#include "esp_coexist_internal.h"
#include "soc/interrupts.h"

/* External symbols from pkg/esp/internal/radio */
extern uint32_t espradio_c3_int_disable(void);
extern void espradio_c3_int_restore(uint32_t prev);
extern void espradio_c3_check_rtc_exc(void);
extern void espradio_c3_enable_global_mie(void);
extern void espradio_c3_set_kick(void);
extern bool espradio_is_from_isr(void);
extern void espradio_set_isr(int32_t n, void *f, void *arg);
extern void espradio_mark_wifi_isr_slot(int32_t n);
extern void espradio_clear_wifi_isr_slot(int32_t n);
extern void espradio_mark_bt_isr_slot(int32_t n);
extern void espradio_clear_bt_isr_slot(int32_t n);
extern uint32_t espradio_wifi_isr_slots(void);
extern uint32_t espradio_wifi_isr_installed(void);
extern void espradio_bt_sched_start(void);
extern uint64_t espradio_time_us_now(void);
extern void espradio_task_yield_go(void);
static void bt_wait_park(void);
static bool s_bt_phy_on;
static bool s_bt_sleep_enabled;
extern int32_t espradio_task_create_pinned_to_core(void *task_func, const char *name,
    uint32_t stack_depth, void *param, uint32_t prio, void *task_handle, uint32_t core_id);
extern void espradio_task_delete(void *task_handle);
extern void *llgo_current_task(void);
extern int espradio_hal_read_mac_go(unsigned char *mac, unsigned int iftype);
extern void espradio_hal_init_clocks_go(void);
extern void espradio_hal_disable_clocks_go(void);
extern void espradio_rom_hooks_init(void);
extern void espradio_coex_adapter_init(void);
extern void esp_phy_modem_init(void);
extern void esp_phy_modem_deinit(void);
extern void esp_phy_enable(esp_phy_modem_t modem);
extern void esp_phy_disable(esp_phy_modem_t modem);
extern uint32_t esp_random(void);
extern void ets_delay_us(uint32_t us);

/* External symbols from bt_arena.c */
extern void *llgo_bt_malloc(size_t size);
extern void *llgo_bt_calloc(size_t n, size_t size);
extern void llgo_bt_free(void *ptr);

/* External symbols from libbtdm_app_flash.a / libcoexist.a / C3 ROM */
extern void btdm_controller_rom_data_init(void);
extern int btdm_osi_funcs_register(void *osi_funcs);
extern int btdm_controller_init(esp_bt_controller_config_t *config_opts);
extern void btdm_controller_deinit(void);
extern int btdm_controller_enable(esp_bt_mode_t mode);
extern void btdm_controller_disable(void);
extern void btdm_controller_enable_sleep(bool enable);
extern int btdm_controller_get_sleep_mode(void);
extern bool btdm_power_state_active(void);
extern void btdm_in_wakeup_requesting_set(bool in_wakeup_requesting);
extern uint8_t btdm_controller_get_mode(void);
extern const char *btdm_controller_get_compile_version(void);
extern bool btdm_lpclk_select_src(uint32_t sel);
extern bool btdm_lpclk_set_div(uint32_t div);
extern void sdk_config_extend_set_pll_track(bool enable);
extern void scan_stack_enableAdvFlowCtrlVsCmd(bool en);
extern void adv_stack_enableClearLegacyAdvVsCmd(bool en);
extern void advFilter_stack_enableDupExcListVsCmd(bool en);
extern void chanSel_stack_enableSetCsaVsCmd(bool en);

extern esp_err_t coex_pre_init(void);
extern esp_err_t coex_init(void);
extern esp_err_t coex_enable(void);
extern void coex_disable(void);
extern void coex_pti_v2(void);
extern void coex_update_lpclk_interval(void);

typedef struct vhci_host_callback {
    void (*notify_host_send_available)(void);
    int (*notify_host_recv)(uint8_t *data, uint16_t len);
} vhci_host_callback_t;

extern bool API_vhci_host_check_send_available(void);
extern void API_vhci_host_send_packet(uint8_t *data, uint16_t len);
extern int API_vhci_host_register_callback(const vhci_host_callback_t *callback);

/* Hardware registers (ESP32-S3, IDF v6.1.1 soc/esp32s3) */
#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

#define S3_RTC_DIG_PWC_REG  0x60008090u
#define S3_RTC_DIG_ISO_REG  0x60008094u
#define S3_WIFI_CLK_EN_REG  0x60026014u
#define S3_WIFI_RST_EN_REG  0x60026018u
#define S3_DIG_PWC_BT_FORCE_PD  (1u << 11)
#define S3_DIG_ISO_FORCE_OFF    (1u << 7)
#define S3_DIG_ISO_BT_FORCE_ISO (1u << 22)
/* SYSTEM_WIFI_CLK_WIFI_BT_COMMON_M | SYSTEM_BT_BASEBAND_EN | SYSTEM_BT_LC_EN */
#define S3_BT_CLK_EN_MASK       (0x78078Fu | (1u << 11) | (1u << 16) | (1u << 17))
#define S3_BT_RST_MASK          ((1u << 3) | (1u << 9) | (1u << 10) | (1u << 11) | (1u << 12) | (1u << 13))

#define OSI_FUNCS_TIME_BLOCKING 0xffffffffu
#define OSI_VERSION             0x0001000Bu
#define OSI_MAGIC_VALUE         0xFADEBEADu

typedef void (*bt_intr_handler_t)(void *arg);

/* Exact ABI layout matching ESP-IDF v6.1.1 components/bt/controller/esp32c3/bt.c */
struct btdm_osi_funcs_t {
    uint32_t _magic;
    uint32_t _version;
    int (*_interrupt_alloc)(int cpu_id, int source, bt_intr_handler_t handler, void *arg, void **ret_handle);
    int (*_interrupt_free)(void *handle);
    void (*_interrupt_handler_set_rsv)(int interrupt_no, bt_intr_handler_t fn, void *arg);
    void (*_global_intr_disable)(void);
    void (*_global_intr_restore)(void);
    void (*_task_yield)(void);
    void (*_task_yield_from_isr)(void);
    void *(*_semphr_create)(uint32_t max, uint32_t init);
    void (*_semphr_delete)(void *semphr);
    int (*_semphr_take_from_isr)(void *semphr, void *hptw);
    int (*_semphr_give_from_isr)(void *semphr, void *hptw);
    int (*_semphr_take)(void *semphr, uint32_t block_time_ms);
    int (*_semphr_give)(void *semphr);
    void *(*_mutex_create)(void);
    void (*_mutex_delete)(void *mutex);
    int (*_mutex_lock)(void *mutex);
    int (*_mutex_unlock)(void *mutex);
    void *(*_queue_create)(uint32_t queue_len, uint32_t item_size);
    void (*_queue_delete)(void *queue);
    int (*_queue_send)(void *queue, void *item, uint32_t block_time_ms);
    int (*_queue_send_from_isr)(void *queue, void *item, void *hptw);
    int (*_queue_recv)(void *queue, void *item, uint32_t block_time_ms);
    int (*_queue_recv_from_isr)(void *queue, void *item, void *hptw);
    int (*_task_create)(void *task_func, const char *name, uint32_t stack_depth, void *param, uint32_t prio, void *task_handle, uint32_t core_id);
    void (*_task_delete)(void *task_handle);
    bool (*_is_in_isr)(void);
    int (*_cause_sw_intr_to_core)(int core_id, int intr_no);
    void *(*_malloc)(size_t size);
    void *(*_malloc_internal)(size_t size);
    void (*_free)(void *p);
    int (*_read_efuse_mac)(uint8_t mac[6]);
    void (*_srand)(unsigned int seed);
    int (*_rand)(void);
    uint32_t (*_btdm_lpcycles_2_hus)(uint32_t cycles, uint32_t *error_corr);
    uint32_t (*_btdm_hus_2_lpcycles)(uint32_t hus);
    bool (*_btdm_sleep_check_duration)(int32_t *slot_cnt);
    void (*_btdm_sleep_enter_phase1)(uint32_t lpcycles);
    void (*_btdm_sleep_enter_phase2)(void);
    void (*_btdm_sleep_exit_phase1)(void);
    void (*_btdm_sleep_exit_phase2)(void);
    void (*_btdm_sleep_exit_phase3)(void);
    void (*_coex_wifi_sleep_set)(bool sleep);
    int (*_coex_core_ble_conn_dyn_prio_get)(bool *low, bool *high);
    int (*_coex_schm_register_btdm_callback)(void *callback);
    void (*_coex_schm_status_bit_set)(uint32_t type, uint32_t status);
    void (*_coex_schm_status_bit_clear)(uint32_t type, uint32_t status);
    uint32_t (*_coex_schm_interval_get)(void);
    uint8_t (*_coex_schm_curr_period_get)(void);
    void *(*_coex_schm_curr_phase_get)(void);
    int (*_interrupt_enable)(void *handle);
    int (*_interrupt_disable)(void *handle);
    void (*_esp_hw_power_down)(void);
    void (*_esp_hw_power_up)(void);
    void (*_ets_backup_dma_copy)(uint32_t reg, uint32_t mem_addr, uint32_t num, bool to_rem);
    void *(*_malloc_retention)(size_t size);
    void (*_ets_delay_us)(uint32_t us);
    void (*_btdm_rom_table_ready)(void);
    bool (*_coex_bt_wakeup_request)(void);
    void (*_coex_bt_wakeup_request_end)(void);
    int64_t (*_get_time_us)(void);
    void (*_assert)(void);
};

/* ---- Global interrupt nesting lock (ISR + task safe) ---- */
static volatile uint32_t s_bt_intr_nest;
static volatile uint32_t s_bt_intr_saved;

static void bt_global_intr_disable(void) {
    uint32_t prev = espradio_c3_int_disable();
    if (s_bt_intr_nest == 0u) {
        s_bt_intr_saved = prev;
    }
    s_bt_intr_nest++;
}

static void bt_global_intr_restore(void) {
    if (s_bt_intr_nest == 0u) return;
    s_bt_intr_nest--;
    if (s_bt_intr_nest == 0u) {
        espradio_c3_int_restore(s_bt_intr_saved);
    }
}

/* ---- Pure-C ISR-safe Semaphores ---- */
typedef struct {
    volatile uint32_t count;
    uint32_t max;
    uint8_t used;
} bt_sem_t;

#define BT_SEM_MAX 16
static bt_sem_t s_bt_sems[BT_SEM_MAX];

static void *bt_sem_create(uint32_t max, uint32_t init) {
    uint32_t s = espradio_c3_int_disable();
    for (int i = 0; i < BT_SEM_MAX; i++) {
        if (!s_bt_sems[i].used) {
            s_bt_sems[i].used = 1;
            s_bt_sems[i].max = max ? max : 1u;
            s_bt_sems[i].count = init;
            espradio_c3_int_restore(s);
            return &s_bt_sems[i];
        }
    }
    espradio_c3_int_restore(s);
    return NULL;
}

static void bt_sem_delete(void *h) {
    bt_sem_t *sem = (bt_sem_t *)h;
    if (!sem) return;
    uint32_t s = espradio_c3_int_disable();
    sem->used = 0;
    sem->count = 0;
    espradio_c3_int_restore(s);
}

static int bt_sem_take_isr(void *h, void *hptw) {
    bt_sem_t *sem = (bt_sem_t *)h;
    if (hptw) *(int *)hptw = 0;
    if (!sem) return 0;
    uint32_t s = espradio_c3_int_disable();
    int ok = 0;
    if (sem->count > 0u) {
        sem->count--;
        ok = 1;
    }
    espradio_c3_int_restore(s);
    return ok;
}

static int bt_sem_give_isr(void *h, void *hptw) {
    bt_sem_t *sem = (bt_sem_t *)h;
    if (hptw) *(int *)hptw = 0;
    if (!sem) return 0;
    uint32_t s = espradio_c3_int_disable();
    int ok = 0;
    if (sem->count < sem->max) {
        sem->count++;
        ok = 1;
    }
    espradio_c3_int_restore(s);
    if (ok) {
        espradio_c3_set_kick();
    }
    return ok;
}

static int bt_sem_take(void *h, uint32_t block_time_ms) {
    bt_sem_t *sem = (bt_sem_t *)h;
    if (!sem) return 0;
    uint64_t start = espradio_time_us_now();
    uint64_t limit = (block_time_ms == OSI_FUNCS_TIME_BLOCKING)
        ? UINT64_MAX : ((uint64_t)block_time_ms * 1000ULL);
    for (;;) {
        uint32_t s = espradio_c3_int_disable();
        if (sem->count > 0u) {
            sem->count--;
            espradio_c3_int_restore(s);
            return 1;
        }
        espradio_c3_int_restore(s);
        if (block_time_ms == 0u || (espradio_time_us_now() - start) >= limit) {
            return 0;
        }
        if (espradio_is_from_isr() || s_bt_intr_nest > 0u) {
            return 0;
        }
        bt_wait_park();
    }
}

static int bt_sem_give(void *h) {
    return bt_sem_give_isr(h, NULL);
}

/* ---- Pure-C Mutexes ---- */
typedef struct {
    void *owner;
    uint32_t count;
    uint8_t used;
} bt_mutex_t;

#define BT_MUTEX_MAX 16
static bt_mutex_t s_bt_mutexes[BT_MUTEX_MAX];

static void *bt_mutex_create(void) {
    uint32_t s = espradio_c3_int_disable();
    for (int i = 0; i < BT_MUTEX_MAX; i++) {
        if (!s_bt_mutexes[i].used) {
            s_bt_mutexes[i].used = 1;
            s_bt_mutexes[i].owner = NULL;
            s_bt_mutexes[i].count = 0;
            espradio_c3_int_restore(s);
            return &s_bt_mutexes[i];
        }
    }
    espradio_c3_int_restore(s);
    return NULL;
}

static void bt_mutex_delete(void *h) {
    bt_mutex_t *m = (bt_mutex_t *)h;
    if (!m) return;
    uint32_t s = espradio_c3_int_disable();
    m->used = 0;
    m->owner = NULL;
    m->count = 0;
    espradio_c3_int_restore(s);
}

static int bt_mutex_lock(void *h) {
    bt_mutex_t *m = (bt_mutex_t *)h;
    if (!m) return 0;
    void *me = llgo_current_task();
    for (;;) {
        uint32_t s = espradio_c3_int_disable();
        if (m->count == 0u || m->owner == me) {
            m->owner = me;
            m->count++;
            espradio_c3_int_restore(s);
            return 1;
        }
        espradio_c3_int_restore(s);
        if (espradio_is_from_isr() || s_bt_intr_nest > 0u) return 0;
        bt_wait_park();
    }
}

static int bt_mutex_unlock(void *h) {
    bt_mutex_t *m = (bt_mutex_t *)h;
    if (!m) return 0;
    uint32_t s = espradio_c3_int_disable();
    if (m->count > 0u) {
        m->count--;
        if (m->count == 0u) m->owner = NULL;
        espradio_c3_int_restore(s);
        return 1;
    }
    espradio_c3_int_restore(s);
    return 0;
}

/* ---- Pure-C ISR-safe Queues ---- */
typedef struct {
    uint8_t *buf;
    uint32_t cap;
    uint32_t item_size;
    uint32_t head;
    uint32_t tail;
    volatile uint32_t count;
    uint8_t used;
} bt_queue_t;

#define BT_QUEUE_MAX 16
static bt_queue_t s_bt_queues[BT_QUEUE_MAX];

static void *bt_queue_create(uint32_t queue_len, uint32_t item_size) {
    if (queue_len == 0u || item_size == 0u) return NULL;
    uint8_t *buf = (uint8_t *)llgo_bt_malloc((size_t)queue_len * (size_t)item_size);
    if (!buf) return NULL;
    uint32_t s = espradio_c3_int_disable();
    for (int i = 0; i < BT_QUEUE_MAX; i++) {
        if (!s_bt_queues[i].used) {
            s_bt_queues[i].used = 1;
            s_bt_queues[i].buf = buf;
            s_bt_queues[i].cap = queue_len;
            s_bt_queues[i].item_size = item_size;
            s_bt_queues[i].head = 0;
            s_bt_queues[i].tail = 0;
            s_bt_queues[i].count = 0;
            espradio_c3_int_restore(s);
            return &s_bt_queues[i];
        }
    }
    espradio_c3_int_restore(s);
    llgo_bt_free(buf);
    return NULL;
}

static void bt_queue_delete(void *h) {
    bt_queue_t *q = (bt_queue_t *)h;
    if (!q) return;
    uint32_t s = espradio_c3_int_disable();
    uint8_t *buf = q->buf;
    q->used = 0;
    q->buf = NULL;
    q->count = 0;
    espradio_c3_int_restore(s);
    if (buf) llgo_bt_free(buf);
}

static int bt_queue_send_isr(void *h, void *item, void *hptw) {
    bt_queue_t *q = (bt_queue_t *)h;
    if (hptw) *(int *)hptw = 0;
    if (!q || !item || !q->buf) return 0;
    uint32_t s = espradio_c3_int_disable();
    int ok = 0;
    if (q->count < q->cap) {
        memcpy(q->buf + q->head * q->item_size, item, q->item_size);
        q->head = (q->head + 1u) % q->cap;
        q->count++;
        ok = 1;
    }
    espradio_c3_int_restore(s);
    if (ok) espradio_c3_set_kick();
    return ok;
}

static int bt_queue_recv_isr(void *h, void *item, void *hptw) {
    bt_queue_t *q = (bt_queue_t *)h;
    if (hptw) *(int *)hptw = 0;
    if (!q || !item || !q->buf) return 0;
    uint32_t s = espradio_c3_int_disable();
    int ok = 0;
    if (q->count > 0u) {
        memcpy(item, q->buf + q->tail * q->item_size, q->item_size);
        q->tail = (q->tail + 1u) % q->cap;
        q->count--;
        ok = 1;
    }
    espradio_c3_int_restore(s);
    return ok;
}

static int bt_queue_send(void *h, void *item, uint32_t block_time_ms) {
    bt_queue_t *q = (bt_queue_t *)h;
    if (!q || !item) return 0;
    uint64_t start = espradio_time_us_now();
    uint64_t limit = (block_time_ms == OSI_FUNCS_TIME_BLOCKING)
        ? UINT64_MAX : ((uint64_t)block_time_ms * 1000ULL);
    for (;;) {
        if (bt_queue_send_isr(q, item, NULL)) return 1;
        if (block_time_ms == 0u || (espradio_time_us_now() - start) >= limit) return 0;
        if (espradio_is_from_isr() || s_bt_intr_nest > 0u) return 0;
        bt_wait_park();
    }
}

static int bt_queue_recv(void *h, void *item, uint32_t block_time_ms) {
    bt_queue_t *q = (bt_queue_t *)h;
    if (!q || !item) return 0;
    uint64_t start = espradio_time_us_now();
    uint64_t limit = (block_time_ms == OSI_FUNCS_TIME_BLOCKING)
        ? UINT64_MAX : ((uint64_t)block_time_ms * 1000ULL);
    for (;;) {
        if (bt_queue_recv_isr(q, item, NULL)) return 1;
        if (block_time_ms == 0u || (espradio_time_us_now() - start) >= limit) return 0;
        if (espradio_is_from_isr() || s_bt_intr_nest > 0u) return 0;
        bt_wait_park();
    }
}

/* ---- Cooperative ISR slot allocation ----
 *
 * The S3 bare-metal port does not dispatch Xtensa interrupts; blob ISRs are
 * invoked from the scheduler goroutine via espradio_call_wifi_isr(), which
 * walks the radio slot table.  The BT controller's interrupt handler is
 * registered into a free slot of that same table (the WiFi blob occupies its
 * own slots), and enable/disable toggle the slot's bit in the mask. */
extern int espradio_s3_bt_isr_alloc(uint32_t source, void (*fn)(void *), void *arg, uint32_t *out_inum);
extern void espradio_s3_bt_isr_free(uint32_t inum);
extern void espradio_s3_bt_isr_enable(uint32_t inum, int enable);

static int bt_interrupt_alloc(int cpu_id, int source, bt_intr_handler_t handler, void *arg, void **ret_handle) {
    (void)cpu_id;
    uint32_t inum = 0;
    int rc = espradio_s3_bt_isr_alloc((uint32_t)source, (void (*)(void *))handler, arg, &inum);
    if (rc != 0) {
        return rc;
    }
    if (ret_handle) {
        *ret_handle = (void *)(uintptr_t)inum;
    }
    return ESP_OK;
}

static int bt_interrupt_free(void *handle) {
    uint32_t inum = (uint32_t)(uintptr_t)handle;
    if (inum < 19u || inum > 21u) return ESP_ERR_INVALID_ARG;
    espradio_s3_bt_isr_free(inum);
    return ESP_OK;
}

static int bt_interrupt_enable(void *handle) {
    uint32_t inum = (uint32_t)(uintptr_t)handle;
    espradio_s3_bt_isr_enable(inum, 1);
    return ESP_OK;
}

static int bt_interrupt_disable(void *handle) {
    uint32_t inum = (uint32_t)(uintptr_t)handle;
    espradio_s3_bt_isr_enable(inum, 0);
    return ESP_OK;
}

/* ---- Misc OSI callbacks ---- */
static void bt_task_yield(void) {
    if (!espradio_is_from_isr() && s_bt_intr_nest == 0u) {
        espradio_task_yield_go();
    }
}

static void bt_task_yield_from_isr(void) {
    espradio_c3_set_kick();
}

static int bt_task_create(void *task_func, const char *name, uint32_t stack_depth,
                          void *param, uint32_t prio, void *task_handle, uint32_t core_id) {
    /* The S3 controller blob's scan/startup path needs more than the 4096-byte
     * FreeRTOS request once it runs on a dedicated vendor stack. */
    if (stack_depth < 16384u) stack_depth = 16384u;
    return (int)espradio_task_create_pinned_to_core(task_func, name, stack_depth, param, prio, task_handle, core_id);
}

static void bt_task_delete(void *task_handle) {
    espradio_task_delete(task_handle);
}

static bool bt_is_in_isr(void) {
    return espradio_is_from_isr();
}

static int bt_read_efuse_mac(uint8_t mac[6]) {
    if (espradio_hal_read_mac_go(mac, 0) != 0) {
        return ESP_FAIL;
    }
    /* ESP32-S3 BT MAC is base MAC + 2 on the last octet (4 universal MACs). */
    mac[5] = (uint8_t)(mac[5] + 2u);
    return ESP_OK;
}

static uint32_t s_bt_rng_seed = 0x9e3779b9u;
static void bt_srand(unsigned int seed) { s_bt_rng_seed = seed; }
static int bt_rand(void) {
    s_bt_rng_seed ^= esp_random();
    s_bt_rng_seed = s_bt_rng_seed * 1664525u + 1013904223u;
    return (int)(s_bt_rng_seed & 0x7fffffffu);
}

static uint32_t bt_lpcycles_2_hus(uint32_t cycles, uint32_t *error_corr) {
    (void)error_corr;
    return cycles * 2u;
}
static uint32_t bt_hus_2_lpcycles(uint32_t hus) { return hus >> 1; }
/* ---- controller sleep (BTDM sleep mode 1, main XTAL LP clock) ---- */
#define BTDM_MIN_SLEEP_DURATION  24
#define BTDM_MODEM_WAKE_UP_DELAY 8

extern void llgo_nimble_sleep_phase1(uint32_t lpcycles);
extern void llgo_nimble_sleep_phase2(void);
extern void llgo_nimble_sleep_phase3(void);
extern void btdm_wakeup_request(void);
extern uint8_t btdm_sleep_clock_sync(void);
extern void espradio_task_delay(uint32_t ticks);

/* llgo_nimble_sleep_poll is set by the Go sleep bridge while controller
 * sleep is enabled: the OSI blocking waits then park the vendor task for a
 * 4 ms slice instead of yield-spinning, so the scheduler can reach its
 * light-sleep idle wait. */
volatile int llgo_nimble_sleep_poll;
void llgo_nimble_set_sleep_poll(int on) { llgo_nimble_sleep_poll = on; }

static void bt_wait_park(void) {
    if (llgo_nimble_sleep_poll) {
        espradio_task_delay(4u * 16000u); /* 4 ms on the 16 MHz tick base */
        return;
    }
    espradio_task_yield_go();
}

static bool bt_sleep_check_duration(int32_t *slot_cnt) {
    if (slot_cnt == NULL || *slot_cnt < BTDM_MIN_SLEEP_DURATION) {
        return false;
    }
    *slot_cnt -= BTDM_MODEM_WAKE_UP_DELAY;
    return true;
}
static void bt_sleep_enter_p1(uint32_t lpcycles) { llgo_nimble_sleep_phase1(lpcycles); }
static void bt_sleep_enter_p2(void) { llgo_nimble_sleep_phase2(); }
static void bt_sleep_exit_p3(void) { llgo_nimble_sleep_phase3(); }

/* C helpers called from the Go sleep bridge (sleep_llgo.go). */
void llgo_nimble_bt_phy_disable(void) {
    if (s_bt_phy_on) {
        esp_phy_disable(PHY_MODEM_BT);
        s_bt_phy_on = false;
    }
}
void llgo_nimble_bt_phy_enable(void) {
    if (!s_bt_phy_on) {
        esp_phy_enable(PHY_MODEM_BT);
        s_bt_phy_on = true;
    }
}
void llgo_nimble_bt_sleep_clock_sync(void) { while (btdm_sleep_clock_sync()) {} }
static void bt_coex_wifi_sleep_set(bool sleep) { (void)sleep; }
static void bt_hw_power_down(void) {}
static void bt_hw_power_up(void) {}
static void bt_backup_dma_copy(uint32_t reg, uint32_t mem_addr, uint32_t num, bool to_rem) {
    (void)reg; (void)mem_addr; (void)num; (void)to_rem;
}
static void bt_rom_table_ready(void) {
    /* CONFIG_BT_CTRL_RUN_IN_FLASH_ONLY=1: flash archive handles all tables. */
}
static bool bt_coex_wakeup_req(void) { return true; }
static void bt_coex_wakeup_req_end(void) {}
static int64_t bt_get_time_us(void) { return (int64_t)espradio_time_us_now(); }
static void bt_assert(void) {
    printf("btdm: CONTROLLER ASSERT!\n");
    fflush(stdout);
    for (;;) { __asm__ volatile("waiti 0"); }
}

static int bt_coex_schm_reg_cb(void *cb) { return coex_schm_register_callback(COEX_SCHM_CALLBACK_TYPE_BT, cb); }
static void bt_coex_schm_bit_set(uint32_t t, uint32_t s) { coex_schm_status_bit_set(t, s); }
static void bt_coex_schm_bit_clr(uint32_t t, uint32_t s) { coex_schm_status_bit_clear(t, s); }
static uint32_t bt_coex_schm_interval(void) { return coex_schm_interval_get(); }
static uint8_t bt_coex_schm_period(void) { return coex_schm_curr_period_get(); }
static void *bt_coex_schm_phase(void) { return coex_schm_curr_phase_get(); }

static const struct btdm_osi_funcs_t s_osi_funcs_ro = {
    ._magic = OSI_MAGIC_VALUE,
    ._version = OSI_VERSION,
    ._interrupt_alloc = bt_interrupt_alloc,
    ._interrupt_free = bt_interrupt_free,
    ._interrupt_handler_set_rsv = NULL,
    ._global_intr_disable = bt_global_intr_disable,
    ._global_intr_restore = bt_global_intr_restore,
    ._task_yield = bt_task_yield,
    ._task_yield_from_isr = bt_task_yield_from_isr,
    ._semphr_create = bt_sem_create,
    ._semphr_delete = bt_sem_delete,
    ._semphr_take_from_isr = bt_sem_take_isr,
    ._semphr_give_from_isr = bt_sem_give_isr,
    ._semphr_take = bt_sem_take,
    ._semphr_give = bt_sem_give,
    ._mutex_create = bt_mutex_create,
    ._mutex_delete = bt_mutex_delete,
    ._mutex_lock = bt_mutex_lock,
    ._mutex_unlock = bt_mutex_unlock,
    ._queue_create = bt_queue_create,
    ._queue_delete = bt_queue_delete,
    ._queue_send = bt_queue_send,
    ._queue_send_from_isr = bt_queue_send_isr,
    ._queue_recv = bt_queue_recv,
    ._queue_recv_from_isr = bt_queue_recv_isr,
    ._task_create = bt_task_create,
    ._task_delete = bt_task_delete,
    ._is_in_isr = bt_is_in_isr,
    ._cause_sw_intr_to_core = NULL,
    ._malloc = llgo_bt_malloc,
    ._malloc_internal = llgo_bt_malloc,
    ._free = llgo_bt_free,
    ._read_efuse_mac = bt_read_efuse_mac,
    ._srand = bt_srand,
    ._rand = bt_rand,
    ._btdm_lpcycles_2_hus = bt_lpcycles_2_hus,
    ._btdm_hus_2_lpcycles = bt_hus_2_lpcycles,
    ._btdm_sleep_check_duration = bt_sleep_check_duration,
    ._btdm_sleep_enter_phase1 = bt_sleep_enter_p1,
    ._btdm_sleep_enter_phase2 = bt_sleep_enter_p2,
    ._btdm_sleep_exit_phase1 = NULL,
    ._btdm_sleep_exit_phase2 = NULL,
    ._btdm_sleep_exit_phase3 = bt_sleep_exit_p3,
    ._coex_wifi_sleep_set = bt_coex_wifi_sleep_set,
    ._coex_core_ble_conn_dyn_prio_get = NULL,
    ._coex_schm_register_btdm_callback = bt_coex_schm_reg_cb,
    ._coex_schm_status_bit_set = bt_coex_schm_bit_set,
    ._coex_schm_status_bit_clear = bt_coex_schm_bit_clr,
    ._coex_schm_interval_get = bt_coex_schm_interval,
    ._coex_schm_curr_period_get = bt_coex_schm_period,
    ._coex_schm_curr_phase_get = bt_coex_schm_phase,
    ._interrupt_enable = bt_interrupt_enable,
    ._interrupt_disable = bt_interrupt_disable,
    ._esp_hw_power_down = bt_hw_power_down,
    ._esp_hw_power_up = bt_hw_power_up,
    ._ets_backup_dma_copy = bt_backup_dma_copy,
    ._malloc_retention = llgo_bt_malloc,
    ._ets_delay_us = ets_delay_us,
    ._btdm_rom_table_ready = bt_rom_table_ready,
    ._coex_bt_wakeup_request = bt_coex_wakeup_req,
    ._coex_bt_wakeup_request_end = bt_coex_wakeup_req_end,
    ._get_time_us = bt_get_time_us,
    ._assert = bt_assert,
};

static struct btdm_osi_funcs_t s_osi_funcs;
static esp_bt_controller_status_t s_bt_status = ESP_BT_CONTROLLER_STATUS_IDLE;

extern void espradio_modem_power_domain_on(void);
extern void espradio_modem_power_domain_off(void);

static void bt_hw_power_and_clock_on(void) {
    /* Shared WiFi/BT modem power-up (settle delay, full modem reset pulse,
     * common clocks), matching IDF esp_bt_power_domain_on(). */
    espradio_modem_power_domain_on();
    espradio_hal_init_clocks_go();
    REG32(S3_WIFI_CLK_EN_REG) |= S3_BT_CLK_EN_MASK;
    /* periph_module_reset(PERIPH_BT_MODULE) equivalent: BT BB/MAC/LP resets. */
    REG32(S3_WIFI_RST_EN_REG) |= S3_BT_RST_MASK;
    __asm__ volatile("memw" ::: "memory");
    REG32(S3_WIFI_RST_EN_REG) &= ~S3_BT_RST_MASK;
    __asm__ volatile("memw" ::: "memory");
}

esp_err_t esp_bt_controller_init(esp_bt_controller_config_t *cfg) {
    if (s_bt_status != ESP_BT_CONTROLLER_STATUS_IDLE) {
        return ESP_ERR_INVALID_STATE;
    }
    if (!cfg) {
        return ESP_ERR_INVALID_ARG;
    }

    espradio_c3_check_rtc_exc();
    espradio_rom_hooks_init();
    espradio_bt_sched_start();
    bt_hw_power_and_clock_on();
    esp_phy_modem_init();

    btdm_controller_rom_data_init();

    memcpy(&s_osi_funcs, &s_osi_funcs_ro, sizeof(s_osi_funcs));
    if (btdm_osi_funcs_register(&s_osi_funcs) != 0) {
        esp_phy_modem_deinit();
        espradio_modem_power_domain_off();
        espradio_hal_disable_clocks_go();
        return ESP_ERR_INVALID_ARG;
    }

    extern esp_err_t espradio_coex_pre_init_once(void);
    (void)espradio_coex_pre_init_once();
    (void)coex_init();

    /* Main 40 MHz XTAL divided by 40 -> 1 MHz BLE low-power clock. */
    btdm_lpclk_select_src(0); /* BTDM_LPCLK_SEL_XTAL */
    btdm_lpclk_set_div(40);
    coex_update_lpclk_interval();

    cfg->magic = ESP_BT_CTRL_CONFIG_MAGIC_VAL;
    int err = btdm_controller_init(cfg);
    if (err != 0) {
        printf("btdm: btdm_controller_init failed=%d\n", err); fflush(stdout);
        esp_phy_modem_deinit();
        espradio_modem_power_domain_off();
        espradio_hal_disable_clocks_go();
        return ESP_ERR_NO_MEM;
    }

    scan_stack_enableAdvFlowCtrlVsCmd(true);
    adv_stack_enableClearLegacyAdvVsCmd(true);
    advFilter_stack_enableDupExcListVsCmd(true);
    chanSel_stack_enableSetCsaVsCmd(true);

    s_bt_status = ESP_BT_CONTROLLER_STATUS_INITED;
    return ESP_OK;
}

esp_err_t esp_bt_controller_enable(esp_bt_mode_t mode) {
    if (s_bt_status != ESP_BT_CONTROLLER_STATUS_INITED) {
        return ESP_ERR_INVALID_STATE;
    }
    if (mode != ESP_BT_MODE_BLE) {
        return ESP_ERR_NOT_SUPPORTED;
    }

    esp_phy_enable(PHY_MODEM_BT);
    s_bt_phy_on = true;
    (void)coex_enable();
    sdk_config_extend_set_pll_track(false);

    /* No hardware interrupt dispatch on S3: the cooperative pump started in
     * esp_bt_controller_init drives the controller ISR. */
    espradio_c3_enable_global_mie();

    /* Low-power mode: enable BTDM sleep mode 1 when the controller config asks
     * for it (cfg.sleep_mode == ESP_BT_SLEEP_MODE_1), as IDF does in
     * esp_bt_controller_enable. The OSI sleep callbacks then drive the host
     * handshake in btdm_s3.c/btdm_c3.c. */
    if (btdm_controller_get_sleep_mode() == ESP_BT_SLEEP_MODE_1) {
        btdm_controller_enable_sleep(true);
        s_bt_sleep_enabled = true;
    }

    if (btdm_controller_enable(mode) != 0) {
        printf("btdm: btdm_controller_enable failed\n"); fflush(stdout);
        btdm_controller_enable_sleep(false);
        s_bt_sleep_enabled = false;
        if (s_bt_phy_on) {
            esp_phy_disable(PHY_MODEM_BT);
            s_bt_phy_on = false;
        }
        return ESP_ERR_INVALID_STATE;
    }
    coex_pti_v2();

    s_bt_status = ESP_BT_CONTROLLER_STATUS_ENABLED;
    return ESP_OK;
}

/* Wait for a controller wake-up with a real-time bound. A yield loop is not
 * a time bound: when the 4 ms sleep park is disabled, 50 yields can finish
 * before the controller's wake latency. */
static void bt_wake_wait(int tries) {
    for (int i = 0; i < tries && !btdm_power_state_active(); i++) {
        espradio_task_delay(16000u); /* 1 ms on the 16 MHz tick base */
    }
}

/* Wake a sleeping controller before disabling it, like IDF's
 * async_wakeup_request(BTDM_ASYNC_WAKEUP_SRC_DISA) + wait for
 * btdm_power_state_active(). The wait is bounded so a controller that never
 * answers cannot hang the host task. */
static void bt_wake_for_disable(void) {
    if (!s_bt_sleep_enabled ||
        btdm_controller_get_sleep_mode() != ESP_BT_SLEEP_MODE_1) {
        return;
    }
    if (btdm_power_state_active()) {
        return;
    }
    btdm_in_wakeup_requesting_set(true);
    btdm_wakeup_request();
    bt_wake_wait(50);
    btdm_in_wakeup_requesting_set(false);
}

esp_err_t esp_bt_controller_disable(void) {
    if (s_bt_status != ESP_BT_CONTROLLER_STATUS_ENABLED) {
        return ESP_ERR_INVALID_STATE;
    }
    bt_wake_for_disable();
    btdm_controller_disable();
    if (s_bt_phy_on) {
        esp_phy_disable(PHY_MODEM_BT);
        s_bt_phy_on = false;
    }
    btdm_controller_enable_sleep(false);
    s_bt_sleep_enabled = false;
    s_bt_status = ESP_BT_CONTROLLER_STATUS_INITED;
    return ESP_OK;
}

esp_err_t esp_bt_controller_deinit(void) {
    if (s_bt_status != ESP_BT_CONTROLLER_STATUS_INITED) {
        return ESP_ERR_INVALID_STATE;
    }
    scan_stack_enableAdvFlowCtrlVsCmd(false);
    adv_stack_enableClearLegacyAdvVsCmd(false);
    advFilter_stack_enableDupExcListVsCmd(false);
    chanSel_stack_enableSetCsaVsCmd(false);
    btdm_controller_deinit();
    esp_phy_modem_deinit();
    espradio_modem_power_domain_off();
    espradio_hal_disable_clocks_go();
    s_bt_status = ESP_BT_CONTROLLER_STATUS_IDLE;
    return ESP_OK;
}

esp_bt_controller_status_t esp_bt_controller_get_status(void) {
    return s_bt_status;
}

const char *llgo_bt_controller_version(void) {
    return btdm_controller_get_compile_version();
}

bool esp_vhci_host_check_send_available(void) {
    return API_vhci_host_check_send_available();
}

void esp_vhci_host_send_packet(uint8_t *data, uint16_t len) {
    /* While the controller sleeps, a host HCI packet must wake it first and
     * hold off re-entering sleep until the packet is queued, like IDF's
     * esp_vhci_host_send_packet wrapper around async_wakeup_request(VHCI).
     * The wait is bounded: a controller that does not answer must not hang
     * the host task. */
    bool waking = false;
    if (s_bt_sleep_enabled &&
        btdm_controller_get_sleep_mode() == ESP_BT_SLEEP_MODE_1 &&
        !btdm_power_state_active()) {
        waking = true;
        btdm_in_wakeup_requesting_set(true);
        btdm_wakeup_request();
        bt_wake_wait(50);
    }
    API_vhci_host_send_packet(data, len);
    if (waking) {
        btdm_in_wakeup_requesting_set(false);
    }
}

esp_err_t esp_vhci_host_register_callback(const esp_vhci_host_callback_t *callback) {
    return API_vhci_host_register_callback((const vhci_host_callback_t *)callback) == 0 ? ESP_OK : ESP_FAIL;
}

#endif /* __XTENSA__ */
