//go:build llgo && baremetal && esp32s31

#if defined(__riscv) && defined(ESPRADIO_S31)
/* The wifi_osi_funcs v9 table for the S31 WiFi link.
 *
 * Every slot forwards to the bluedroid OSAL implementation the board's
 * radio blobs already run through (osi_osal.c / freertos_shim.c) - the same
 * bodies the BT path uses. The blob's wifi_osi_funcs_register demands
 * _version == ESP_WIFI_OS_ADAPTER_VERSION (9) and answers
 * ESP_ERR_INVALID_ARG otherwise, which is why the {0} placeholder table
 * made esp_wifi_init_internal fail with 258 on the board (disassembly:
 * ieee80211_api.o lw a2,0(a0); li a4,9; beq). */
#include "esp_private/wifi_os_adapter.h"

/* The implementations live in bluedroid/_wrap (osi_osal.c / freertos_shim.c);
 * these are their signatures, taken verbatim from the adapter header. */
bool llgo_osal_env_is_chip(void);
void llgo_osal_set_intr(int32_t cpu_no, uint32_t intr_source, uint32_t intr_num, int32_t intr_prio);
void llgo_osal_clear_intr(uint32_t intr_source, uint32_t intr_num);
void llgo_osal_set_isr(int32_t n, void *f, void *arg);
void llgo_osal_ints_on(uint32_t mask);
void llgo_osal_ints_off(uint32_t mask);
void * llgo_osal_spin_lock_create(void);
void llgo_osal_spin_lock_delete(void *lock);
uint32_t llgo_osal_wifi_int_disable(void *wifi_int_mux);
void llgo_osal_wifi_int_restore(void *wifi_int_mux, uint32_t tmp);
void llgo_osal_task_yield_from_isr(void);
void * llgo_osal_semphr_create(uint32_t max, uint32_t init);
void llgo_osal_semphr_delete(void *semphr);
int32_t llgo_osal_semphr_take(void *semphr, uint32_t block_time_tick);
int32_t llgo_osal_semphr_give(void *semphr);
void * llgo_osal_wifi_thread_semphr_get(void);
void * llgo_osal_mutex_create(void);
void * llgo_osal_recursive_mutex_create(void);
void llgo_osal_mutex_delete(void *mutex);
int32_t llgo_osal_mutex_lock(void *mutex);
int32_t llgo_osal_mutex_unlock(void *mutex);
void * llgo_osal_queue_create(uint32_t queue_len, uint32_t item_size);
void llgo_osal_queue_delete(void *queue);
int32_t llgo_osal_queue_send(void *queue, void *item, uint32_t block_time_tick);
int32_t llgo_osal_queue_send_from_isr(void *queue, void *item, void *hptw);
int32_t llgo_osal_queue_send_to_back(void *queue, void *item, uint32_t block_time_tick);
int32_t llgo_osal_queue_send_to_front(void *queue, void *item, uint32_t block_time_tick);
int32_t llgo_osal_queue_recv(void *queue, void *item, uint32_t block_time_tick);
int32_t llgo_qrecv_probe(void *queue, void *item, uint32_t ticks);
uint32_t llgo_osal_queue_msg_waiting(void *queue);
void * llgo_osal_event_group_create(void);
void llgo_osal_event_group_delete(void *event);
uint32_t llgo_osal_event_group_set_bits(void *event, uint32_t bits);
uint32_t llgo_osal_event_group_clear_bits(void *event, uint32_t bits);
uint32_t llgo_osal_event_group_wait_bits(void *event, uint32_t bits_to_wait_for, int clear_on_exit, int wait_for_all_bits, uint32_t block_time_tick);
int32_t llgo_osal_task_create_pinned_to_core(void *task_func, const char *name, uint32_t stack_depth, void *param, uint32_t prio, void *task_handle, uint32_t core_id);
int32_t llgo_osal_task_create(void *task_func, const char *name, uint32_t stack_depth, void *param, uint32_t prio, void *task_handle);
void llgo_osal_task_delete(void *task_handle);
void llgo_osal_task_delay(uint32_t tick);
int32_t llgo_osal_task_ms_to_tick(uint32_t ms);
void * llgo_osal_task_get_current_task(void);
int32_t llgo_osal_task_get_max_priority(void);
void * llgo_osal_malloc(size_t size);
void llgo_osal_free(void *p);
int32_t llgo_osal_event_post(const char* event_base, int32_t event_id, void* event_data, size_t event_data_size, uint32_t ticks_to_wait);
uint32_t llgo_osal_get_free_heap_size(void);
uint32_t llgo_osal_rand(void);
void llgo_osal_dport_start_wrap(void);
void llgo_osal_dport_end_wrap(void);
void llgo_osal_wifi_pm_sleep_lock_acquire(void);
void llgo_osal_wifi_pm_sleep_lock_release(void);
void llgo_osal_phy_disable(void);
void llgo_osal_phy_enable(void);
void llgo_osal_wifi_clock_enable(void);
void llgo_osal_wifi_clock_disable(void);
int llgo_osal_phy_update_country_info(const char* country);
int llgo_osal_read_mac(uint8_t* mac, unsigned int type);
void llgo_osal_timer_arm(void *timer, uint32_t tmout, bool repeat);
void llgo_osal_timer_disarm(void *timer);
void llgo_osal_timer_done(void *ptimer);
void llgo_osal_timer_setfn(void *ptimer, void *pfunction, void *parg);
void llgo_osal_timer_arm_us(void *ptimer, uint32_t us, bool repeat);
void llgo_osal_wifi_reset_mac(void);
void llgo_osal_wifi_clock_enable(void);
void llgo_osal_wifi_clock_disable(void);
void llgo_osal_wifi_rtc_enable_iso(void);
void llgo_osal_wifi_rtc_disable_iso(void);
int64_t llgo_osal_esp_timer_get_time(void);
int llgo_osal_nvs_set_i8(uint32_t handle, const char* key, int8_t value);
int llgo_osal_nvs_get_i8(uint32_t handle, const char* key, int8_t* out_value);
int llgo_osal_nvs_set_u8(uint32_t handle, const char* key, uint8_t value);
int llgo_osal_nvs_get_u8(uint32_t handle, const char* key, uint8_t* out_value);
int llgo_osal_nvs_set_u16(uint32_t handle, const char* key, uint16_t value);
int llgo_osal_nvs_get_u16(uint32_t handle, const char* key, uint16_t* out_value);
int llgo_osal_nvs_open(const char* name, unsigned int open_mode, uint32_t *out_handle);
void llgo_osal_nvs_close(uint32_t handle);
int llgo_osal_nvs_commit(uint32_t handle);
int llgo_osal_nvs_set_blob(uint32_t handle, const char* key, const void* value, size_t length);
int llgo_osal_nvs_get_blob(uint32_t handle, const char* key, void* out_value, size_t* length);
int llgo_osal_nvs_erase_key(uint32_t handle, const char* key);
int llgo_osal_get_random(uint8_t *buf, size_t len);
int llgo_osal_get_time(void *t);
unsigned long llgo_osal_random(void);
uint32_t llgo_osal_slowclk_cal_get(void);
void llgo_osal_log_write(unsigned int level, const char* tag, const char* format, ...);
void llgo_osal_log_writev(unsigned int level, const char* tag, const char* format, va_list args);
uint32_t llgo_osal_log_timestamp(void);
void * llgo_osal_malloc_internal(size_t size);
void * llgo_osal_realloc_internal(void *ptr, size_t size);
void * llgo_osal_calloc_internal(size_t n, size_t size);
void * llgo_osal_zalloc_internal(size_t size);
void * llgo_osal_wifi_malloc(size_t size);
void * llgo_osal_wifi_realloc(void *ptr, size_t size);
void * llgo_osal_wifi_calloc(size_t n, size_t size);
void * llgo_osal_wifi_zalloc(size_t size);
void * llgo_osal_wifi_create_queue(int queue_len, int item_size);

/* Slots the official s31 adapter fills that have no backing subsystem in
 * this bare-metal build: sleep retention is absent (return NULL = "no link",
 * which the blob treats as "don't retain"), and the 11ac-ax switch is
 * inert for STA-only operation. They must be non-NULL so blob-side RAM
 * code that calls them unconditionally does not jump to 0. */
static void *s31_sleep_retention_find_link_by_id(int32_t id) { (void)id; return (void *)0; }
static bool s31_wifi_disable_ac_ax(void) { return true; }
void llgo_osal_wifi_delete_queue(void * queue);
int llgo_osal_coex_init(void);
void llgo_osal_coex_deinit(void);
int llgo_osal_coex_enable(void);
void llgo_osal_coex_disable(void);
uint32_t llgo_osal_coex_status_get(void);
void llgo_osal_coex_condition_set(uint32_t type, bool dissatisfy);
int llgo_osal_coex_wifi_request(uint32_t event, uint32_t latency, uint32_t duration);
int llgo_osal_coex_wifi_release(uint32_t event);
int llgo_osal_coex_wifi_channel_set(uint8_t primary, uint8_t secondary);
int llgo_osal_coex_event_duration_get(uint32_t event, uint32_t *duration);
int llgo_osal_coex_pti_get(uint32_t event, uint8_t *pti);
void llgo_osal_coex_schm_status_bit_clear(uint32_t type, uint32_t status);
void llgo_osal_coex_schm_status_bit_set(uint32_t type, uint32_t status);
int llgo_osal_coex_schm_interval_set(uint32_t interval);
uint32_t llgo_osal_coex_schm_interval_get(void);
uint8_t llgo_osal_coex_schm_curr_period_get(void);
void * llgo_osal_coex_schm_curr_phase_get(void);
int llgo_osal_coex_schm_process_restart(void);
int llgo_osal_coex_schm_flexible_period_set(uint8_t period);
uint8_t llgo_osal_coex_schm_flexible_period_get(void);
void *llgo_osal_coex_schm_get_phase_by_idx(int idx);
int llgo_osal_coex_schm_register_cb(int, int (* cb)(int));
int llgo_osal_coex_register_start_cb(int (* cb)(void));
void llgo_osal_regdma_link_set_write_wait_content(void *, uint32_t, uint32_t);
int llgo_osal_coex_configure_preemption_end_cb(bool is_register, int(*cb)(uint32_t));
int32_t llgo_osal_wifi_bb_sleep_retention_attach(void);
int32_t llgo_osal_wifi_bb_sleep_retention_detach(void);
int32_t llgo_osal_wifi_mac_sleep_retention_attach(void);
int32_t llgo_osal_wifi_mac_sleep_retention_detach(void);

wifi_osi_funcs_t s31_wifi_osi_funcs = {
    ._version = ESP_WIFI_OS_ADAPTER_VERSION,
    ._env_is_chip = (bool (*)(void))llgo_osal_env_is_chip,
    ._set_intr = llgo_osal_set_intr,
    ._clear_intr = llgo_osal_clear_intr,
    ._set_isr = llgo_osal_set_isr,
    ._ints_on = llgo_osal_ints_on,
    ._ints_off = llgo_osal_ints_off,
    ._is_from_isr = (bool (*)(void))llgo_osal_is_from_isr_context,
    ._spin_lock_create = llgo_osal_spin_lock_create,
    ._spin_lock_delete = llgo_osal_spin_lock_delete,
    ._wifi_int_disable = llgo_osal_wifi_int_disable,
    ._wifi_int_restore = llgo_osal_wifi_int_restore,
    ._task_yield_from_isr = llgo_osal_task_yield_from_isr,
    ._semphr_create = llgo_osal_semphr_create,
    ._semphr_delete = llgo_osal_semphr_delete,
    ._semphr_take = llgo_osal_semphr_take,
    ._semphr_give = llgo_osal_semphr_give,
    ._wifi_thread_semphr_get = llgo_osal_wifi_thread_semphr_get,
    ._mutex_create = llgo_osal_mutex_create,
    ._recursive_mutex_create = llgo_osal_recursive_mutex_create,
    ._mutex_delete = llgo_osal_mutex_delete,
    ._mutex_lock = llgo_osal_mutex_lock,
    ._mutex_unlock = llgo_osal_mutex_unlock,
    ._queue_create = llgo_osal_queue_create,
    ._queue_delete = llgo_osal_queue_delete,
    ._queue_send = llgo_osal_queue_send,
    ._queue_send_from_isr = llgo_osal_queue_send_from_isr,
    ._queue_send_to_back = llgo_osal_queue_send_to_back,
    ._queue_send_to_front = llgo_osal_queue_send_to_front,
    ._queue_recv = llgo_qrecv_probe,
    ._queue_msg_waiting = llgo_osal_queue_msg_waiting,
    ._event_group_create = llgo_osal_event_group_create,
    ._event_group_delete = llgo_osal_event_group_delete,
    ._event_group_set_bits = llgo_osal_event_group_set_bits,
    ._event_group_clear_bits = llgo_osal_event_group_clear_bits,
    ._event_group_wait_bits = llgo_osal_event_group_wait_bits,
    ._task_create_pinned_to_core = llgo_osal_task_create_pinned_to_core,
    ._task_create = llgo_osal_task_create,
    ._task_delete = llgo_osal_task_delete,
    ._task_delay = llgo_osal_task_delay,
    ._task_ms_to_tick = llgo_osal_task_ms_to_tick,
    ._task_get_current_task = llgo_osal_task_get_current_task,
    ._task_get_max_priority = llgo_osal_task_get_max_priority,
    ._malloc = llgo_osal_malloc,
    ._free = llgo_osal_free,
    ._event_post = llgo_osal_event_post,
    ._get_free_heap_size = llgo_osal_get_free_heap_size,
    ._rand = llgo_osal_rand,
    ._dport_access_stall_other_cpu_start_wrap = llgo_osal_dport_start_wrap,
    ._dport_access_stall_other_cpu_end_wrap = llgo_osal_dport_end_wrap,
    ._wifi_pm_sleep_lock_acquire = llgo_osal_wifi_pm_sleep_lock_acquire,
    ._wifi_pm_sleep_lock_release = llgo_osal_wifi_pm_sleep_lock_release,
    ._phy_disable = llgo_osal_phy_disable,
    ._phy_enable = llgo_osal_phy_enable,
    ._phy_update_country_info = llgo_osal_phy_update_country_info,
    ._read_mac = llgo_osal_read_mac,
    ._timer_arm = llgo_osal_timer_arm,
    ._timer_disarm = llgo_osal_timer_disarm,
    ._timer_done = llgo_osal_timer_done,
    ._timer_setfn = llgo_osal_timer_setfn,
    ._timer_arm_us = llgo_osal_timer_arm_us,
    ._wifi_reset_mac = llgo_osal_wifi_reset_mac,
    ._wifi_clock_enable = llgo_osal_wifi_clock_enable,
    ._wifi_clock_disable = llgo_osal_wifi_clock_disable,
    ._wifi_rtc_enable_iso = llgo_osal_wifi_rtc_enable_iso,
    ._wifi_rtc_disable_iso = llgo_osal_wifi_rtc_disable_iso,
    ._esp_timer_get_time = llgo_osal_esp_timer_get_time,
    ._nvs_set_i8 = llgo_osal_nvs_set_i8,
    ._nvs_get_i8 = llgo_osal_nvs_get_i8,
    ._nvs_set_u8 = llgo_osal_nvs_set_u8,
    ._nvs_get_u8 = llgo_osal_nvs_get_u8,
    ._nvs_set_u16 = llgo_osal_nvs_set_u16,
    ._nvs_get_u16 = llgo_osal_nvs_get_u16,
    ._nvs_open = llgo_osal_nvs_open,
    ._nvs_close = llgo_osal_nvs_close,
    ._nvs_commit = llgo_osal_nvs_commit,
    ._nvs_set_blob = llgo_osal_nvs_set_blob,
    ._nvs_get_blob = llgo_osal_nvs_get_blob,
    ._nvs_erase_key = llgo_osal_nvs_erase_key,
    ._get_random = llgo_osal_get_random,
    ._get_time = llgo_osal_get_time,
    ._random = llgo_osal_random,
    ._slowclk_cal_get = llgo_osal_slowclk_cal_get,
    ._log_write = llgo_osal_log_write,
    ._log_writev = llgo_osal_log_writev,
    ._log_timestamp = llgo_osal_log_timestamp,
    ._malloc_internal = llgo_osal_malloc_internal,
    ._realloc_internal = llgo_osal_realloc_internal,
    ._calloc_internal = llgo_osal_calloc_internal,
    ._zalloc_internal = llgo_osal_zalloc_internal,
    ._wifi_malloc = llgo_osal_wifi_malloc,
    ._wifi_realloc = llgo_osal_wifi_realloc,
    ._wifi_calloc = llgo_osal_wifi_calloc,
    ._wifi_zalloc = llgo_osal_wifi_zalloc,
    ._wifi_create_queue = llgo_osal_wifi_create_queue,
    ._wifi_delete_queue = llgo_osal_wifi_delete_queue,
    ._coex_init = llgo_osal_coex_init,
    ._coex_deinit = llgo_osal_coex_deinit,
    ._coex_enable = llgo_osal_coex_enable,
    ._coex_disable = llgo_osal_coex_disable,
    ._coex_status_get = llgo_osal_coex_status_get,
    ._coex_condition_set = llgo_osal_coex_condition_set,
    ._coex_wifi_request = llgo_osal_coex_wifi_request,
    ._coex_wifi_release = llgo_osal_coex_wifi_release,
    ._coex_wifi_channel_set = llgo_osal_coex_wifi_channel_set,
    ._coex_event_duration_get = llgo_osal_coex_event_duration_get,
    ._coex_pti_get = llgo_osal_coex_pti_get,
    ._coex_schm_status_bit_clear = llgo_osal_coex_schm_status_bit_clear,
    ._coex_schm_status_bit_set = llgo_osal_coex_schm_status_bit_set,
    ._coex_schm_interval_set = llgo_osal_coex_schm_interval_set,
    ._coex_schm_interval_get = llgo_osal_coex_schm_interval_get,
    ._coex_schm_curr_period_get = llgo_osal_coex_schm_curr_period_get,
    ._coex_schm_curr_phase_get = llgo_osal_coex_schm_curr_phase_get,
    ._coex_schm_process_restart = llgo_osal_coex_schm_process_restart,
    ._sleep_retention_find_link_by_id = s31_sleep_retention_find_link_by_id,
    ._coex_schm_flexible_period_set = llgo_osal_coex_schm_flexible_period_set,
    ._coex_schm_flexible_period_get = llgo_osal_coex_schm_flexible_period_get,
    ._coex_schm_get_phase_by_idx = llgo_osal_coex_schm_get_phase_by_idx,
    ._wifi_disable_ac_ax = s31_wifi_disable_ac_ax,
    ._coex_schm_register_cb = llgo_osal_coex_schm_register_cb,
    ._coex_register_start_cb = llgo_osal_coex_register_start_cb,
    ._regdma_link_set_write_wait_content = llgo_osal_regdma_link_set_write_wait_content,
    ._coex_configure_preemption_end_cb = llgo_osal_coex_configure_preemption_end_cb,
    ._wifi_bb_sleep_retention_attach = llgo_osal_wifi_bb_sleep_retention_attach,
    ._wifi_bb_sleep_retention_detach = llgo_osal_wifi_bb_sleep_retention_detach,
    ._wifi_mac_sleep_retention_attach = llgo_osal_wifi_mac_sleep_retention_attach,
    ._wifi_mac_sleep_retention_detach = llgo_osal_wifi_mac_sleep_retention_detach,
    /* The blob's wifi_osi_funcs_register checks this tail guard
     * (disassembly: lw a2,508(a0); cmp 0xdeadbeaf) after the version. */
    ._magic = ESP_WIFI_OS_ADAPTER_MAGIC,
};

#endif
