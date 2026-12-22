/* Trace wrappers: one shim per wifi_osi_funcs slot. Each prints the slot
 * name, then forwards to the real OSAL implementation. The console sequence
 * is the blob's exact call order - the last entry before the 258 exit names
 * the failing interaction. Generated; hand-edit only to fix a signature. */
#include <stdint.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdio.h>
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
int llgo_osal_coex_schm_register_cb(int, int (* cb)(int));
int llgo_osal_coex_register_start_cb(int (* cb)(void));
void llgo_osal_regdma_link_set_write_wait_content(void *, uint32_t, uint32_t);
int llgo_osal_coex_configure_preemption_end_cb(bool is_register, int(*cb)(uint32_t));
int32_t llgo_osal_wifi_bb_sleep_retention_attach(void);
int32_t llgo_osal_wifi_bb_sleep_retention_detach(void);
int32_t llgo_osal_wifi_mac_sleep_retention_attach(void);
int32_t llgo_osal_wifi_mac_sleep_retention_detach(void);



/* forwarder targets (bodies in osi_osal.c; the copied decl block ends before these) */
extern void *llgo_osal_sleep_retention_find_link_by_id(int id);
extern int32_t llgo_osal_coex_schm_flexible_period_set(uint8_t period);
extern void *llgo_osal_coex_schm_get_phase_by_idx(int idx);
extern int llgo_osal_coex_configure_preemption_end_cb(bool is_register, int (*cb)(uint32_t));
extern bool llgo_osal_wifi_disable_ac_ax(void);
extern uint8_t llgo_osal_coex_schm_flexible_period_get(void);
extern void *llgo_osal_coex_schm_get_phase_by_idx(int idx);

static int trace_ix;
static int trace_gate;
#define TRACE(name) do { if (trace_gate) printf("[t%02d] %s\n", ++trace_ix, name); } while (0)
void s31_trace_gate_set(int on) { trace_gate = on; }
int s31_trace_ix_get(void) { return trace_ix; }

static bool tr_env_is_chip(void) {
    TRACE("env_is_chip");
    return llgo_osal_env_is_chip();
}
static void tr_set_intr(int32_t cpu_no, uint32_t intr_source, uint32_t intr_num, int32_t intr_prio) {
    TRACE("set_intr");
    llgo_osal_set_intr(cpu_no, intr_source, intr_num, intr_prio);
}
static void tr_clear_intr(uint32_t intr_source, uint32_t intr_num) {
    TRACE("clear_intr");
    llgo_osal_clear_intr(intr_source, intr_num);
}
static void tr_set_isr(int32_t n, void *f, void *arg) {
    TRACE("set_isr");
    llgo_osal_set_isr(n, f, arg);
}
static void tr_ints_on(uint32_t mask) {
    TRACE("ints_on");
    llgo_osal_ints_on(mask);
}
static void tr_ints_off(uint32_t mask) {
    TRACE("ints_off");
    llgo_osal_ints_off(mask);
}
static bool tr_is_from_isr(void) {
    TRACE("is_from_isr");
    return llgo_osal_is_from_isr_context();
}
static void * tr_spin_lock_create(void) {
    TRACE("spin_lock_create");
    return llgo_osal_spin_lock_create();
}
static void tr_spin_lock_delete(void *lock) {
    TRACE("spin_lock_delete");
    llgo_osal_spin_lock_delete(lock);
}
static uint32_t tr_wifi_int_disable(void *wifi_int_mux) {
    TRACE("wifi_int_disable");
    return llgo_osal_wifi_int_disable(wifi_int_mux);
}
static void tr_wifi_int_restore(void *wifi_int_mux, uint32_t tmp) {
    TRACE("wifi_int_restore");
    llgo_osal_wifi_int_restore(wifi_int_mux, tmp);
}
static void tr_task_yield_from_isr(void) {
    TRACE("task_yield_from_isr");
    llgo_osal_task_yield_from_isr();
}
static void * tr_semphr_create(uint32_t max, uint32_t init) {
    TRACE("semphr_create");
    return llgo_osal_semphr_create(max, init);
}
static void tr_semphr_delete(void *semphr) {
    TRACE("semphr_delete");
    llgo_osal_semphr_delete(semphr);
}
static int32_t tr_semphr_take(void *semphr, uint32_t block_time_tick) {
    TRACE("semphr_take");
    return llgo_osal_semphr_take(semphr, block_time_tick);
}
static int32_t tr_semphr_give(void *semphr) {
    TRACE("semphr_give");
    return llgo_osal_semphr_give(semphr);
}
static void * tr_wifi_thread_semphr_get(void) {
    TRACE("wifi_thread_semphr_get");
    return llgo_osal_wifi_thread_semphr_get();
}
static void * tr_mutex_create(void) {
    TRACE("mutex_create");
    return llgo_osal_mutex_create();
}
static void * tr_recursive_mutex_create(void) {
    TRACE("recursive_mutex_create");
    return llgo_osal_recursive_mutex_create();
}
static void tr_mutex_delete(void *mutex) {
    TRACE("mutex_delete");
    llgo_osal_mutex_delete(mutex);
}
static int32_t tr_mutex_lock(void *mutex) {
    TRACE("mutex_lock");
    return llgo_osal_mutex_lock(mutex);
}
static int32_t tr_mutex_unlock(void *mutex) {
    TRACE("mutex_unlock");
    return llgo_osal_mutex_unlock(mutex);
}
static void * tr_queue_create(uint32_t queue_len, uint32_t item_size) {
    TRACE("queue_create");
    return llgo_osal_queue_create(queue_len, item_size);
}
static void tr_queue_delete(void *queue) {
    TRACE("queue_delete");
    llgo_osal_queue_delete(queue);
}
static int32_t tr_queue_send(void *queue, void *item, uint32_t block_time_tick) {
    TRACE("queue_send");
    return llgo_osal_queue_send(queue, item, block_time_tick);
}
static int32_t tr_queue_send_from_isr(void *queue, void *item, void *hptw) {
    TRACE("queue_send_from_isr");
    return llgo_osal_queue_send_from_isr(queue, item, hptw);
}
static int32_t tr_queue_send_to_back(void *queue, void *item, uint32_t block_time_tick) {
    TRACE("queue_send_to_back");
    return llgo_osal_queue_send_to_back(queue, item, block_time_tick);
}
static int32_t tr_queue_send_to_front(void *queue, void *item, uint32_t block_time_tick) {
    TRACE("queue_send_to_front");
    return llgo_osal_queue_send_to_front(queue, item, block_time_tick);
}
static int32_t tr_queue_recv(void *queue, void *item, uint32_t block_time_tick) {
    TRACE("queue_recv");
    return llgo_osal_queue_recv(queue, item, block_time_tick);
}
static uint32_t tr_queue_msg_waiting(void *queue) {
    TRACE("queue_msg_waiting");
    return llgo_osal_queue_msg_waiting(queue);
}
static void * tr_event_group_create(void) {
    TRACE("event_group_create");
    return llgo_osal_event_group_create();
}
static void tr_event_group_delete(void *event) {
    TRACE("event_group_delete");
    llgo_osal_event_group_delete(event);
}
static uint32_t tr_event_group_set_bits(void *event, uint32_t bits) {
    TRACE("event_group_set_bits");
    return llgo_osal_event_group_set_bits(event, bits);
}
static uint32_t tr_event_group_clear_bits(void *event, uint32_t bits) {
    TRACE("event_group_clear_bits");
    return llgo_osal_event_group_clear_bits(event, bits);
}
static uint32_t tr_event_group_wait_bits(void *event, uint32_t bits_to_wait_for, int clear_on_exit, int wait_for_all_bits, uint32_t block_time_tick) {
    TRACE("event_group_wait_bits");
    return llgo_osal_event_group_wait_bits(event, bits_to_wait_for, clear_on_exit, wait_for_all_bits, block_time_tick);
}
static int32_t tr_task_create_pinned_to_core(void *task_func, const char *name, uint32_t stack_depth, void *param, uint32_t prio, void *task_handle, uint32_t core_id) {
    TRACE("task_create_pinned_to_core");
    return llgo_osal_task_create_pinned_to_core(task_func, name, stack_depth, param, prio, task_handle, core_id);
}
static int32_t tr_task_create(void *task_func, const char *name, uint32_t stack_depth, void *param, uint32_t prio, void *task_handle) {
    TRACE("task_create");
    return llgo_osal_task_create(task_func, name, stack_depth, param, prio, task_handle);
}
static void tr_task_delete(void *task_handle) {
    TRACE("task_delete");
    llgo_osal_task_delete(task_handle);
}
static void tr_task_delay(uint32_t tick) {
    TRACE("task_delay");
    llgo_osal_task_delay(tick);
}
static int32_t tr_task_ms_to_tick(uint32_t ms) {
    TRACE("task_ms_to_tick");
    return llgo_osal_task_ms_to_tick(ms);
}
static void * tr_task_get_current_task(void) {
    TRACE("task_get_current_task");
    return llgo_osal_task_get_current_task();
}
static int32_t tr_task_get_max_priority(void) {
    TRACE("task_get_max_priority");
    return llgo_osal_task_get_max_priority();
}
static void * tr_malloc(size_t size) {
    TRACE("malloc");
    return llgo_osal_malloc(size);
}
static void tr_free(void *p) {
    TRACE("free");
    llgo_osal_free(p);
}
static int32_t tr_event_post(const char* event_base, int32_t event_id, void* event_data, size_t event_data_size, uint32_t ticks_to_wait) {
    TRACE("event_post");
    return llgo_osal_event_post(event_base, event_id, event_data, event_data_size, ticks_to_wait);
}
static uint32_t tr_get_free_heap_size(void) {
    TRACE("get_free_heap_size");
    return llgo_osal_get_free_heap_size();
}
static uint32_t tr_rand(void) {
    TRACE("rand");
    return llgo_osal_rand();
}
static void tr_dport_access_stall_other_cpu_start_wrap(void) {
    TRACE("dport_access_stall_other_cpu_start_wrap");
    llgo_osal_dport_start_wrap();
}
static void tr_dport_access_stall_other_cpu_end_wrap(void) {
    TRACE("dport_access_stall_other_cpu_end_wrap");
    llgo_osal_dport_end_wrap();
}
static void tr_wifi_pm_sleep_lock_acquire(void) {
    TRACE("wifi_pm_sleep_lock_acquire");
    llgo_osal_wifi_pm_sleep_lock_acquire();
}
static void tr_wifi_pm_sleep_lock_release(void) {
    TRACE("wifi_pm_sleep_lock_release");
    llgo_osal_wifi_pm_sleep_lock_release();
}
static void tr_phy_disable(void) {
    TRACE("phy_disable");
    llgo_osal_phy_disable();
}
static void tr_phy_enable(void) {
    TRACE("phy_enable");
    llgo_osal_phy_enable();
}
static int tr_phy_update_country_info(const char* country) {
    TRACE("phy_update_country_info");
    return llgo_osal_phy_update_country_info(country);
}
static int tr_read_mac(uint8_t* mac, unsigned int type) {
    TRACE("read_mac");
    return llgo_osal_read_mac(mac, type);
}
static void tr_timer_arm(void *timer, uint32_t tmout, bool repeat) {
    TRACE("timer_arm");
    llgo_osal_timer_arm(timer, tmout, repeat);
}
static void tr_timer_disarm(void *timer) {
    TRACE("timer_disarm");
    llgo_osal_timer_disarm(timer);
}
static void tr_timer_done(void *ptimer) {
    TRACE("timer_done");
    llgo_osal_timer_done(ptimer);
}
static void tr_timer_setfn(void *ptimer, void *pfunction, void *parg) {
    TRACE("timer_setfn");
    llgo_osal_timer_setfn(ptimer, pfunction, parg);
}
static void tr_timer_arm_us(void *ptimer, uint32_t us, bool repeat) {
    TRACE("timer_arm_us");
    llgo_osal_timer_arm_us(ptimer, us, repeat);
}
static void tr_wifi_reset_mac(void) {
    TRACE("wifi_reset_mac");
    llgo_osal_wifi_reset_mac();
}
static void tr_wifi_clock_enable(void) {
    TRACE("wifi_clock_enable");
    llgo_osal_wifi_clock_enable();
}
static void tr_wifi_clock_disable(void) {
    TRACE("wifi_clock_disable");
    llgo_osal_wifi_clock_disable();
}
static void tr_wifi_rtc_enable_iso(void) {
    TRACE("wifi_rtc_enable_iso");
    llgo_osal_wifi_rtc_enable_iso();
}
static void tr_wifi_rtc_disable_iso(void) {
    TRACE("wifi_rtc_disable_iso");
    llgo_osal_wifi_rtc_disable_iso();
}
static int64_t tr_esp_timer_get_time(void) {
    TRACE("esp_timer_get_time");
    return llgo_osal_esp_timer_get_time();
}
static int tr_nvs_set_i8(uint32_t handle, const char* key, int8_t value) {
    TRACE("nvs_set_i8");
    return llgo_osal_nvs_set_i8(handle, key, value);
}
static int tr_nvs_get_i8(uint32_t handle, const char* key, int8_t* out_value) {
    TRACE("nvs_get_i8");
    return llgo_osal_nvs_get_i8(handle, key, out_value);
}
static int tr_nvs_set_u8(uint32_t handle, const char* key, uint8_t value) {
    TRACE("nvs_set_u8");
    return llgo_osal_nvs_set_u8(handle, key, value);
}
static int tr_nvs_get_u8(uint32_t handle, const char* key, uint8_t* out_value) {
    TRACE("nvs_get_u8");
    return llgo_osal_nvs_get_u8(handle, key, out_value);
}
static int tr_nvs_set_u16(uint32_t handle, const char* key, uint16_t value) {
    TRACE("nvs_set_u16");
    return llgo_osal_nvs_set_u16(handle, key, value);
}
static int tr_nvs_get_u16(uint32_t handle, const char* key, uint16_t* out_value) {
    TRACE("nvs_get_u16");
    return llgo_osal_nvs_get_u16(handle, key, out_value);
}
static int tr_nvs_open(const char* name, unsigned int open_mode, uint32_t *out_handle) {
    TRACE("nvs_open");
    return llgo_osal_nvs_open(name, open_mode, out_handle);
}
static void tr_nvs_close(uint32_t handle) {
    TRACE("nvs_close");
    llgo_osal_nvs_close(handle);
}
static int tr_nvs_commit(uint32_t handle) {
    TRACE("nvs_commit");
    return llgo_osal_nvs_commit(handle);
}
static int tr_nvs_set_blob(uint32_t handle, const char* key, const void* value, size_t length) {
    TRACE("nvs_set_blob");
    return llgo_osal_nvs_set_blob(handle, key, value, length);
}
static int tr_nvs_get_blob(uint32_t handle, const char* key, void* out_value, size_t* length) {
    TRACE("nvs_get_blob");
    return llgo_osal_nvs_get_blob(handle, key, out_value, length);
}
static int tr_nvs_erase_key(uint32_t handle, const char* key) {
    TRACE("nvs_erase_key");
    return llgo_osal_nvs_erase_key(handle, key);
}
static int tr_get_random(uint8_t *buf, size_t len) {
    TRACE("get_random");
    return llgo_osal_get_random(buf, len);
}
static int tr_get_time(void *t) {
    TRACE("get_time");
    return llgo_osal_get_time(t);
}
static unsigned long tr_random(void) {
    TRACE("random");
    return llgo_osal_random();
}
static uint32_t tr_slowclk_cal_get(void) {
    TRACE("slowclk_cal_get");
    return llgo_osal_slowclk_cal_get();
}
static void tr_log_write(unsigned int level, const char* tag, const char* format, ...) {
    TRACE("log_write");
    /* variadic: drop, trace only */
}
static void tr_log_writev(unsigned int level, const char* tag, const char* format, va_list args) {
    TRACE("log_writev");
    llgo_osal_log_writev(level, tag, format, args);
}
static uint32_t tr_log_timestamp(void) {
    TRACE("log_timestamp");
    return llgo_osal_log_timestamp();
}
static void * tr_malloc_internal(size_t size) {
    TRACE("malloc_internal");
    return llgo_osal_malloc_internal(size);
}
static void * tr_realloc_internal(void *ptr, size_t size) {
    TRACE("realloc_internal");
    return llgo_osal_realloc_internal(ptr, size);
}
static void * tr_calloc_internal(size_t n, size_t size) {
    TRACE("calloc_internal");
    return llgo_osal_calloc_internal(n, size);
}
static void * tr_zalloc_internal(size_t size) {
    TRACE("zalloc_internal");
    return llgo_osal_zalloc_internal(size);
}
static void * tr_wifi_malloc(size_t size) {
    TRACE("wifi_malloc");
    return llgo_osal_wifi_malloc(size);
}
static void * tr_wifi_realloc(void *ptr, size_t size) {
    TRACE("wifi_realloc");
    return llgo_osal_wifi_realloc(ptr, size);
}
static void * tr_wifi_calloc(size_t n, size_t size) {
    TRACE("wifi_calloc");
    return llgo_osal_wifi_calloc(n, size);
}
static void * tr_wifi_zalloc(size_t size) {
    TRACE("wifi_zalloc");
    return llgo_osal_wifi_zalloc(size);
}
static void * tr_wifi_create_queue(int queue_len, int item_size) {
    TRACE("wifi_create_queue");
    return llgo_osal_wifi_create_queue(queue_len, item_size);
}
static void tr_wifi_delete_queue(void * queue) {
    TRACE("wifi_delete_queue");
    llgo_osal_wifi_delete_queue(queue);
}
static int tr_coex_init(void) {
    TRACE("coex_init");
    return llgo_osal_coex_init();
}
static void tr_coex_deinit(void) {
    TRACE("coex_deinit");
    llgo_osal_coex_deinit();
}
static int tr_coex_enable(void) {
    TRACE("coex_enable");
    return llgo_osal_coex_enable();
}
static void tr_coex_disable(void) {
    TRACE("coex_disable");
    llgo_osal_coex_disable();
}
static uint32_t tr_coex_status_get(void) {
    TRACE("coex_status_get");
    return llgo_osal_coex_status_get();
}
static void tr_coex_condition_set(uint32_t type, bool dissatisfy) {
    TRACE("coex_condition_set");
    llgo_osal_coex_condition_set(type, dissatisfy);
}
static int tr_coex_wifi_request(uint32_t event, uint32_t latency, uint32_t duration) {
    TRACE("coex_wifi_request");
    return llgo_osal_coex_wifi_request(event, latency, duration);
}
static int tr_coex_wifi_release(uint32_t event) {
    TRACE("coex_wifi_release");
    return llgo_osal_coex_wifi_release(event);
}
static int tr_coex_wifi_channel_set(uint8_t primary, uint8_t secondary) {
    TRACE("coex_wifi_channel_set");
    return llgo_osal_coex_wifi_channel_set(primary, secondary);
}
static int tr_coex_event_duration_get(uint32_t event, uint32_t *duration) {
    TRACE("coex_event_duration_get");
    return llgo_osal_coex_event_duration_get(event, duration);
}
static int tr_coex_pti_get(uint32_t event, uint8_t *pti) {
    TRACE("coex_pti_get");
    return llgo_osal_coex_pti_get(event, pti);
}
static void tr_coex_schm_status_bit_clear(uint32_t type, uint32_t status) {
    TRACE("coex_schm_status_bit_clear");
    llgo_osal_coex_schm_status_bit_clear(type, status);
}
static void tr_coex_schm_status_bit_set(uint32_t type, uint32_t status) {
    TRACE("coex_schm_status_bit_set");
    llgo_osal_coex_schm_status_bit_set(type, status);
}
static int tr_coex_schm_interval_set(uint32_t interval) {
    TRACE("coex_schm_interval_set");
    return llgo_osal_coex_schm_interval_set(interval);
}
static uint32_t tr_coex_schm_interval_get(void) {
    TRACE("coex_schm_interval_get");
    return llgo_osal_coex_schm_interval_get();
}
static uint8_t tr_coex_schm_curr_period_get(void) {
    TRACE("coex_schm_curr_period_get");
    return llgo_osal_coex_schm_curr_period_get();
}
static void * tr_coex_schm_curr_phase_get(void) {
    TRACE("coex_schm_curr_phase_get");
    return llgo_osal_coex_schm_curr_phase_get();
}
static int tr_coex_schm_process_restart(void) {
    TRACE("coex_schm_process_restart");
    return llgo_osal_coex_schm_process_restart();
}
static int tr_coex_schm_register_cb(int p1, int (* cb)(int)) {
    TRACE("coex_schm_register_cb");
    return llgo_osal_coex_schm_register_cb(p1, cb);
}
static int tr_coex_register_start_cb(int (* cb)(void)) {
    TRACE("coex_register_start_cb");
    return llgo_osal_coex_register_start_cb(cb);
}
static void tr_regdma_link_set_write_wait_content(void * p1, uint32_t p2, uint32_t p3) {
    TRACE("regdma_link_set_write_wait_content");
    llgo_osal_regdma_link_set_write_wait_content(p1, p2, p3);
}
static void * tr_sleep_retention_find_link_by_id(int p1) {
    TRACE("sleep_retention_find_link_by_id");
    return llgo_osal_sleep_retention_find_link_by_id(p1);
}
static int tr_coex_schm_flexible_period_set(uint8_t p1) {
    TRACE("coex_schm_flexible_period_set");
    return llgo_osal_coex_schm_flexible_period_set(p1);
}
static uint8_t tr_coex_schm_flexible_period_get(void) {
    TRACE("coex_schm_flexible_period_get");
    return llgo_osal_coex_schm_flexible_period_get();
}
static void * tr_coex_schm_get_phase_by_idx(int p1) {
    TRACE("coex_schm_get_phase_by_idx");
    return llgo_osal_coex_schm_get_phase_by_idx(p1);
}
static int tr_coex_configure_preemption_end_cb(bool is_register, int(*cb)(uint32_t)) {
    TRACE("coex_configure_preemption_end_cb");
    return llgo_osal_coex_configure_preemption_end_cb(is_register, cb);
}
static bool tr_wifi_disable_ac_ax(void) {
    TRACE("wifi_disable_ac_ax");
    return llgo_osal_wifi_disable_ac_ax();
}
static int32_t tr_wifi_bb_sleep_retention_attach(void) {
    TRACE("wifi_bb_sleep_retention_attach");
    return llgo_osal_wifi_bb_sleep_retention_attach();
}
static int32_t tr_wifi_bb_sleep_retention_detach(void) {
    TRACE("wifi_bb_sleep_retention_detach");
    return llgo_osal_wifi_bb_sleep_retention_detach();
}
static int32_t tr_wifi_mac_sleep_retention_attach(void) {
    TRACE("wifi_mac_sleep_retention_attach");
    return llgo_osal_wifi_mac_sleep_retention_attach();
}
static int32_t tr_wifi_mac_sleep_retention_detach(void) {
    TRACE("wifi_mac_sleep_retention_detach");
    return llgo_osal_wifi_mac_sleep_retention_detach();
}
wifi_osi_funcs_t s31_wifi_trace_funcs = {
    ._version = ESP_WIFI_OS_ADAPTER_VERSION,
    ._env_is_chip = tr_env_is_chip,
    ._set_intr = tr_set_intr,
    ._clear_intr = tr_clear_intr,
    ._set_isr = tr_set_isr,
    ._ints_on = tr_ints_on,
    ._ints_off = tr_ints_off,
    ._is_from_isr = tr_is_from_isr,
    ._spin_lock_create = tr_spin_lock_create,
    ._spin_lock_delete = tr_spin_lock_delete,
    ._wifi_int_disable = tr_wifi_int_disable,
    ._wifi_int_restore = tr_wifi_int_restore,
    ._task_yield_from_isr = tr_task_yield_from_isr,
    ._semphr_create = tr_semphr_create,
    ._semphr_delete = tr_semphr_delete,
    ._semphr_take = tr_semphr_take,
    ._semphr_give = tr_semphr_give,
    ._wifi_thread_semphr_get = tr_wifi_thread_semphr_get,
    ._mutex_create = tr_mutex_create,
    ._recursive_mutex_create = tr_recursive_mutex_create,
    ._mutex_delete = tr_mutex_delete,
    ._mutex_lock = tr_mutex_lock,
    ._mutex_unlock = tr_mutex_unlock,
    ._queue_create = tr_queue_create,
    ._queue_delete = tr_queue_delete,
    ._queue_send = tr_queue_send,
    ._queue_send_from_isr = tr_queue_send_from_isr,
    ._queue_send_to_back = tr_queue_send_to_back,
    ._queue_send_to_front = tr_queue_send_to_front,
    ._queue_recv = tr_queue_recv,
    ._queue_msg_waiting = tr_queue_msg_waiting,
    ._event_group_create = tr_event_group_create,
    ._event_group_delete = tr_event_group_delete,
    ._event_group_set_bits = tr_event_group_set_bits,
    ._event_group_clear_bits = tr_event_group_clear_bits,
    ._event_group_wait_bits = tr_event_group_wait_bits,
    ._task_create_pinned_to_core = tr_task_create_pinned_to_core,
    ._task_create = tr_task_create,
    ._task_delete = tr_task_delete,
    ._task_delay = tr_task_delay,
    ._task_ms_to_tick = tr_task_ms_to_tick,
    ._task_get_current_task = tr_task_get_current_task,
    ._task_get_max_priority = tr_task_get_max_priority,
    ._malloc = tr_malloc,
    ._free = tr_free,
    ._event_post = tr_event_post,
    ._get_free_heap_size = tr_get_free_heap_size,
    ._rand = tr_rand,
    ._dport_access_stall_other_cpu_start_wrap = tr_dport_access_stall_other_cpu_start_wrap,
    ._dport_access_stall_other_cpu_end_wrap = tr_dport_access_stall_other_cpu_end_wrap,
    ._wifi_pm_sleep_lock_acquire = tr_wifi_pm_sleep_lock_acquire,
    ._wifi_pm_sleep_lock_release = tr_wifi_pm_sleep_lock_release,
    ._phy_disable = tr_phy_disable,
    ._phy_enable = tr_phy_enable,
    ._phy_update_country_info = tr_phy_update_country_info,
    ._read_mac = tr_read_mac,
    ._timer_arm = tr_timer_arm,
    ._timer_disarm = tr_timer_disarm,
    ._timer_done = tr_timer_done,
    ._timer_setfn = tr_timer_setfn,
    ._timer_arm_us = tr_timer_arm_us,
    ._wifi_reset_mac = tr_wifi_reset_mac,
    ._wifi_clock_enable = tr_wifi_clock_enable,
    ._wifi_clock_disable = tr_wifi_clock_disable,
    ._wifi_rtc_enable_iso = tr_wifi_rtc_enable_iso,
    ._wifi_rtc_disable_iso = tr_wifi_rtc_disable_iso,
    ._esp_timer_get_time = tr_esp_timer_get_time,
    ._nvs_set_i8 = tr_nvs_set_i8,
    ._nvs_get_i8 = tr_nvs_get_i8,
    ._nvs_set_u8 = tr_nvs_set_u8,
    ._nvs_get_u8 = tr_nvs_get_u8,
    ._nvs_set_u16 = tr_nvs_set_u16,
    ._nvs_get_u16 = tr_nvs_get_u16,
    ._nvs_open = tr_nvs_open,
    ._nvs_close = tr_nvs_close,
    ._nvs_commit = tr_nvs_commit,
    ._nvs_set_blob = tr_nvs_set_blob,
    ._nvs_get_blob = tr_nvs_get_blob,
    ._nvs_erase_key = tr_nvs_erase_key,
    ._get_random = tr_get_random,
    ._get_time = tr_get_time,
    ._random = tr_random,
    ._slowclk_cal_get = tr_slowclk_cal_get,
    ._log_write = tr_log_write,
    ._log_writev = tr_log_writev,
    ._log_timestamp = tr_log_timestamp,
    ._malloc_internal = tr_malloc_internal,
    ._realloc_internal = tr_realloc_internal,
    ._calloc_internal = tr_calloc_internal,
    ._zalloc_internal = tr_zalloc_internal,
    ._wifi_malloc = tr_wifi_malloc,
    ._wifi_realloc = tr_wifi_realloc,
    ._wifi_calloc = tr_wifi_calloc,
    ._wifi_zalloc = tr_wifi_zalloc,
    ._wifi_create_queue = tr_wifi_create_queue,
    ._wifi_delete_queue = tr_wifi_delete_queue,
    ._coex_init = tr_coex_init,
    ._coex_deinit = tr_coex_deinit,
    ._coex_enable = tr_coex_enable,
    ._coex_disable = tr_coex_disable,
    ._coex_status_get = tr_coex_status_get,
    ._coex_condition_set = tr_coex_condition_set,
    ._coex_wifi_request = tr_coex_wifi_request,
    ._coex_wifi_release = tr_coex_wifi_release,
    ._coex_wifi_channel_set = tr_coex_wifi_channel_set,
    ._coex_event_duration_get = tr_coex_event_duration_get,
    ._coex_pti_get = tr_coex_pti_get,
    ._coex_schm_status_bit_clear = tr_coex_schm_status_bit_clear,
    ._coex_schm_status_bit_set = tr_coex_schm_status_bit_set,
    ._coex_schm_interval_set = tr_coex_schm_interval_set,
    ._coex_schm_interval_get = tr_coex_schm_interval_get,
    ._coex_schm_curr_period_get = tr_coex_schm_curr_period_get,
    ._coex_schm_curr_phase_get = tr_coex_schm_curr_phase_get,
    ._coex_schm_process_restart = tr_coex_schm_process_restart,
    ._coex_schm_register_cb = tr_coex_schm_register_cb,
    ._coex_register_start_cb = tr_coex_register_start_cb,
    ._regdma_link_set_write_wait_content = tr_regdma_link_set_write_wait_content,
    ._sleep_retention_find_link_by_id = tr_sleep_retention_find_link_by_id,
    ._coex_schm_flexible_period_set = tr_coex_schm_flexible_period_set,
    ._coex_schm_flexible_period_get = tr_coex_schm_flexible_period_get,
    ._coex_schm_get_phase_by_idx = tr_coex_schm_get_phase_by_idx,
    ._coex_configure_preemption_end_cb = tr_coex_configure_preemption_end_cb,
    ._wifi_disable_ac_ax = tr_wifi_disable_ac_ax,
    ._wifi_bb_sleep_retention_attach = tr_wifi_bb_sleep_retention_attach,
    ._wifi_bb_sleep_retention_detach = tr_wifi_bb_sleep_retention_detach,
    ._wifi_mac_sleep_retention_attach = tr_wifi_mac_sleep_retention_attach,
    ._wifi_mac_sleep_retention_detach = tr_wifi_mac_sleep_retention_detach,
    ._magic = ESP_WIFI_OS_ADAPTER_MAGIC,
};
/* gap declarations (slots whose OSAL bodies are C-side, not Go) */
extern void *llgo_osal_sleep_retention_find_link_by_id(int id);
extern int32_t llgo_osal_coex_schm_flexible_period_set(uint8_t period);
extern void *llgo_osal_coex_schm_get_phase_by_idx(int idx);
extern int llgo_osal_coex_configure_preemption_end_cb(bool is_register, int (*cb)(uint32_t));
extern bool llgo_osal_wifi_disable_ac_ax(void);
extern uint8_t llgo_osal_coex_schm_flexible_period_get(void);
extern void *llgo_osal_coex_schm_get_phase_by_idx(int idx);


/* [S31-RX probe] regi2c analog-block sweep at SCAN_DONE: the same eleven
 * blocks (ids/bits from artifacts/s31-rf/jtag_ana.py) read through the
 * I2C master control registers, so the output diffs word-for-word against
 * artifacts/s31-rf/idf-ana-full.txt. The RF analog domain is the one
 * surface never yet compared in WiFi form. Native C: the readback must
 * spin volatile so the busy-wait is not optimized away. */
/* [S31-RX probe] regi2c analog-block sweep at SCAN_DONE: the same eleven
 * blocks (ids/bits from artifacts/s31-rf/jtag_ana.py) read through the
 * I2C master control registers, so the output diffs word-for-word against
 * artifacts/s31-rf/idf-ana-full.txt. The RF analog domain is the one
 * surface never yet compared in WiFi form. Native C: the readback must
 * spin volatile so the busy-wait is not optimized away. Follows the IDF
 * regi2c_impl protocol exactly: LPCON clk_i2c_mst_en set, CONF1 enable
 * write, busy-wait idle, issue, busy-wait done, sample DATA. */
extern int ets_printf(const char *, ...);

#define ANA_CTRL(n)   (*(volatile uint32_t *)(0x2010f800u + (n) * 4u))
#define ANA_CONF1     (*(volatile uint32_t *)0x2010f81cu)
#define ANA_CONF2     (*(volatile uint32_t *)0x2010f820u)
#define RTC_BUSY      (1u << 25)
#define RTC_DATA_OFST 16

void s31_ana_dump(void) {
    static const struct { const char *name; unsigned sid; unsigned bit; } blk[] = {
        {"bb", 0x67, 0}, {"txrf", 0x6b, 1}, {"sdm", 0x63, 2}, {"rfpll", 0x62, 3},
        {"bias", 0x6a, 4}, {"bbpll", 0x66, 5}, {"ulp", 0x61, 6}, {"perif", 0x69, 9},
        {"cpll", 0x0a, 11}, {"mpll", 0x0b, 12}, {"digreg", 0x6d, 13},
    };
    /* IDF keeps LPCON.clk_conf.clk_i2c_mst_en asserted for the whole
     * access (regi2c_ctrl_ll_master_enable_clock) - LPCON+0x14 bit2. */
    volatile uint32_t *lpclk = (volatile uint32_t *)0x2010f014u;
    *lpclk |= (1u << 2);
    ets_printf("[ana] lpcon_clk_conf=%08x\n", *lpclk);
    for (unsigned b = 0; b < sizeof(blk) / sizeof(blk[0]); b++) {
        unsigned mask = 1u << blk[b].bit;
        /* enable_block(): sel 0 when the CONF2 sel bit is set, else 1. */
        unsigned n = (ANA_CONF2 & (mask << 4)) ? 0u : 1u;
        ANA_CONF1 = ~((mask << 2) & 0xffffffu);
        ets_printf("[ana] %s:", blk[b].name);
        for (unsigned addr = 0; addr < 16; addr++) {
            uint32_t guard = 0;
            while ((ANA_CTRL(n) & RTC_BUSY) && ++guard < 100000u) {
            }
            ANA_CTRL(n) = blk[b].sid | (addr << 8);
            guard = 0;
            while ((ANA_CTRL(n) & RTC_BUSY) && ++guard < 100000u) {
            }
            ets_printf(" %02x", (unsigned)((ANA_CTRL(n) >> RTC_DATA_OFST) & 0xffu));
        }
        ets_printf("\n");
    }
}

/* [S31-RX probe] descriptor-ring domain dump at SCAN_DONE: every
 * _malloc_internal result (the ROM derives RX descriptor buffers from
 * these), plus a sweep of the first 1 KiB of the MAC window for any
 * word carrying a PSRAM address - whether the blob ever hands a
 * 0x50xxxxxx pointer to the MAC hardware. */
void s31_miring_dump(void) {
    extern volatile uint32_t llgo_osal_mi_ring_n;
    extern volatile uint32_t llgo_osal_mi_ring[64][3];
    extern volatile uint32_t llgo_osal_alloc_ring_n;
    extern volatile uint32_t llgo_osal_alloc_ring[64][3];
    unsigned n = llgo_osal_mi_ring_n;
    if (n > 64) n = 64;
    ets_printf("[mir] n=%u\n", n);
    for (unsigned i = 0; i < n; i++) {
        ets_printf("[mir] %u ra=%08x size=%u ret=%08x\n",
            i, llgo_osal_mi_ring[i][0], llgo_osal_mi_ring[i][1], llgo_osal_mi_ring[i][2]);
    }
    volatile uint32_t *mac = (volatile uint32_t *)0x20104000u;
    ets_printf("[mac50] scan:");
    unsigned found = 0;
    for (unsigned off = 0; off < 0x400u; off += 4) {
        uint32_t v = mac[off / 4u];
        if ((v & 0xff000000u) == 0x50000000u) {
            ets_printf(" +%03x=%08x", off, v);
            found++;
        }
    }
    ets_printf(" found=%u\n", found);
    /* also: where did the alloc-ring's biggest buffers land (RX pools) */
    unsigned m = llgo_osal_alloc_ring_n;
    if (m > 64) m = 64;
    for (unsigned i = 0; i < m; i++) {
        if (llgo_osal_alloc_ring[i][1] >= 1024u) {
            ets_printf("[big] %u size=%u ptr=%08x\n",
                i, llgo_osal_alloc_ring[i][1], llgo_osal_alloc_ring[i][2]);
        }
    }
}
