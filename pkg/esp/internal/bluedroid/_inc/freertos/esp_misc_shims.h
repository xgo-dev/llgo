/* Aggregated shims for the small esp-system headers the wrapper set names:
 * esp_mac/esp_random/esp_system/esp_pm/esp_partition/nvs/esp_etm/esp_sleep/
 * esp_ipc/esp_nimble_hci. Prototypes only where the compiled set calls the
 * function; everything else is present so unguarded includes resolve. */
#ifndef ESP_MISC_SHIMS_H
#define ESP_MISC_SHIMS_H
#include <stdint.h>
#include <stdbool.h>
#include <stddef.h>
#include "esp_err.h"
#include "heap_caps.h"

/* esp_mac.h */
#define ESP_MAC_BT 3
int esp_read_mac(uint8_t *mac, unsigned int type);
int esp_efuse_mac_get_default(uint8_t *mac);

/* esp_random.h */
uint32_t esp_random(void);

/* esp_system.h */
void esp_restart(void) __attribute__((noreturn));
static inline uint32_t esp_get_free_heap_size(void) { return (uint32_t)heap_caps_get_free_size(0); }
typedef void (*shutdown_handler_t)(void);
int esp_register_shutdown_handler(shutdown_handler_t fn);
int esp_unregister_shutdown_handler(shutdown_handler_t fn);

/* esp_intr_alloc.h (prototypes; implemented in bt_stack.c over the OSAL
 * interrupt framework) */
typedef void (*intr_handler_t)(void *);
typedef struct intr_handle_data_t *intr_handle_t;
#define ESP_INTR_FLAG_LEVEL3 (3 << 1)
#define ESP_INTR_FLAG_IRAM   (1 << 8)
int esp_intr_alloc(int source, int flags, intr_handler_t handler, void *arg, intr_handle_t *ret_handle);
int esp_intr_free(intr_handle_t *handle);

/* esp_ipc.h - single-hart build: IPC calls run inline. */
typedef void (*esp_ipc_func_t)(void *);
static inline int esp_ipc_call_blocking(unsigned cpu, esp_ipc_func_t fn, void *arg) {
    (void)cpu; fn(arg); return 0;
}

/* esp_pm.h / esp_sleep.h - PM is compiled out; the types satisfy guards
 * and the modem clock's lpclk power-domain bookkeeping. */
typedef enum {
    ESP_PD_DOMAIN_RC_FAST,
    ESP_PD_DOMAIN_XTAL,
    ESP_PD_DOMAIN_RC32K,
    ESP_PD_DOMAIN_XTAL32K,
    ESP_PD_DOMAIN_MAX,
} esp_sleep_pd_domain_t;
typedef enum { ESP_PD_OPTION_ON, ESP_PD_OPTION_OFF, ESP_PD_OPTION_AUTO } esp_sleep_pd_option_t;
int esp_sleep_pd_config(esp_sleep_pd_domain_t domain, esp_sleep_pd_option_t option);
typedef struct esp_pm_lock *esp_pm_lock_handle_t;
#define ESP_PM_CPU_FREQ_MAX 1
int esp_pm_lock_create(int, int, const char *, esp_pm_lock_handle_t *);
static inline int esp_pm_lock_acquire(esp_pm_lock_handle_t l) { (void)l; return 0; }
static inline int esp_pm_lock_release(esp_pm_lock_handle_t l) { (void)l; return 0; }
#define ESP_SLEEP_WAKEUP_BT 8
uint32_t esp_sleep_get_wakeup_causes(void);
void esp_sleep_enable_bt_wakeup(void);
void esp_sleep_disable_bt_wakeup(void);

/* esp_partition.h / nvs.h - store paths are compiled out in this build;
 * only the enums some headers reference exist. */
#define ESP_PARTITION_TYPE_DATA 1
#define ESP_PARTITION_SUBTYPE_ANY 0
#define ESP_PARTITION_MMAP_DATA 0
typedef struct esp_partition_iterator *esp_partition_iterator_t;

/* esp_etm.h - ETM paths compiled out; channel types satisfy btdm_lp.c's
 * (disabled) branches. */
typedef struct esp_etm_channel esp_etm_channel_t;
typedef struct { int event_id; void *del; int trig_periph; } esp_etm_event_t;
typedef struct { int task_id; void *del; int trig_periph; } esp_etm_task_t;
typedef struct { int flags; } esp_etm_channel_config_t;
#define MODEM_EVT_G0 12
#define REGDMA_TASK_START0 0
#define ETM_TRIG_PERIPH_MODEM 3
static inline int esp_etm_new_channel(esp_etm_channel_config_t *c, esp_etm_channel_t **out) { (void)c; (void)out; return -1; }
static inline int esp_etm_channel_connect(esp_etm_channel_t *ch, esp_etm_event_t *ev, esp_etm_task_t *tk) { (void)ch; (void)ev; (void)tk; return -1; }
static inline int esp_etm_channel_enable(esp_etm_channel_t *ch) { (void)ch; return -1; }
static inline int esp_etm_channel_disable(esp_etm_channel_t *ch) { (void)ch; return -1; }
static inline int esp_etm_del_channel(esp_etm_channel_t *ch) { (void)ch; return -1; }
static inline int esp_etm_del_event(esp_etm_event_t *ev) { (void)ev; return -1; }
static inline int esp_etm_del_task(esp_etm_task_t *tk) { (void)tk; return -1; }

/* esp_nimble_hci.h - the SOC_ESP_NIMBLE_CONTROLLER build never calls these
 * (nimble_port.c's esp_nimble_hci_init is behind the non-controller branch);
 * declarations exist so the include resolves. */
int esp_nimble_hci_init(void);
int esp_nimble_hci_deinit(void);

/* esp_timer inline shims used by vendored callout paths (when not routed
 * through the OSAL callout overrides). */
static inline int64_t esp_timer_get_time(void) { extern int64_t llgo_osal_esp_timer_us(void); return llgo_osal_esp_timer_us(); }

/* newlib lock type (phy.h and the OSI layer name it) */
typedef int _lock_t;
static inline void _lock_acquire(_lock_t *lock) { (void)lock; }
static inline void _lock_release(_lock_t *lock) { (void)lock; }
static inline void _lock_init(_lock_t *lock) { if (lock) *lock = 0; }
static inline void _lock_close(_lock_t *lock) { (void)lock; }
#endif

/* MIN/MAX (bredr.c and the OSI layer use them; the IDF header that used to
 * carry them is gone from the pinned image) */
#ifndef MIN
#define MIN(a, b) ((a) < (b) ? (a) : (b))
#endif
#ifndef MAX
#define MAX(a, b) ((a) > (b) ? (a) : (b))
#endif

/* the FreeRTOS shim API surface (this header is force-included in every TU;
 * the vendored sources call FreeRTOS objects from files whose IDF include
 * chain used to carry them transitively) */
#include "FreeRTOS.h"
