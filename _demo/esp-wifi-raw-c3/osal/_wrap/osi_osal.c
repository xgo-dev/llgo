/* wifi_osi_funcs_t (OS adapter v0x9) for the S31 blob on the llgo fiber
 * runtime.
 *
 * The table matches idfparts/include/esp_wifi/esp_private/wifi_os_adapter.h
 * from the pinned blob build (espressif/idf:latest, IDF ad20ded62a2, see
 * idfparts/MANIFEST.md); the S31 #if blocks resolve as: no phy_common_clock
 * (ESP32/S2 only), has slowclk_cal_get, has the S31 regdma/sleep-retention
 * and coex_configure_preemption_end_cb blocks, has wifi_disable_ac_ax
 * (CONFIG_SOC_WIFI_HE_SUPPORT=1).
 *
 * Entry mapping rules (espradio's osi.c is the reference for the pitfalls):
 *
 *   - blocking primitives (sem/mutex/queue/event-group/task-delay/timer)
 *     point at Go exports: they park the calling goroutine on fiber-runtime
 *     primitives and preserve the goroutine-identity variable across the
 *     park (the package comment in osal.go).
 *   - everything reachable from the MAC/BB ISRs stays in C: int masking,
 *     _is_from_isr, _queue_send_from_isr, _task_yield_from_isr. ISRs never
 *     touch the Go scheduler; see _wrap/osal_intr.c for the trap machinery.
 *   - memory entries are newlib allocator passthroughs - the blob also
 *     calls malloc/free directly (outside the table), so one allocator
 *     serves both worlds and pointers may cross in either direction.
 *   - coex/sleep-retention/NVS entries are stubs: no BT coexistence, no
 *     modem power management, and PHY calibration is not persisted (P1).
 *     Their stub return values follow the IDF adapter's CONFIG=n branches
 *     (verified in esp32s31/esp_adapter.c of the pinned IDF).
 *
 * ISR staging rings: _queue_send_from_isr may run on the MAC ISR (pp_post
 * -> xphyQueue). It stages the item into a C-owned lock-free ring (one per
 * queue) and the task-side _queue_recv drains it before each park, which is
 * how an ISR-posted item wakes a parked goroutine without any scheduler
 * access from interrupt context (espradio solves this with the same shape:
 * wifi_isr.go's lock-free ring plus drain-on-entry).
 */

#include <stdarg.h>
#include <stdbool.h>
/* ROM slot variables the debug/trace paths peek at. The C3 ROM ld defines
 * them as data symbols in the ROM data region (esp32c3.rom.ld); the S31
 * literals (0x2f07ffxx) are unmapped here. Reading the symbol reads the
 * slot the way the blob does. */
extern void *coexist_funcs;
extern void *net80211_funcs;
extern void *pp_wdev_funcs;
extern char g_chm[];
extern char g_ic[];
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <malloc.h>
#include <unistd.h>

#include "esp_private/wifi_os_adapter.h"

/* Allocation accounting (forward decls; defined near the memory section). */
extern volatile uint32_t llgo_osal_alloc_count;
extern volatile uint32_t llgo_osal_alloc_fail;
extern volatile uint32_t llgo_osal_alloc_max;
extern volatile uint32_t llgo_osal_alloc_bytes;
void *osal_counted_malloc_r(void *reent, size_t size);
#include "esp_phy_init.h"   /* esp_phy_init_data_t, esp_phy_calibration_data_t */
#include "phy_init_data.h"  /* phy_init_data default table (phy_init_data.c) */

/* ---- Go exports referenced by the table (exported.go) ---- */

extern bool llgo_osal_env_is_chip(void);

extern void *llgo_osal_semphr_create(uint32_t max, uint32_t init);
extern void llgo_osal_semphr_delete(void *sem);
extern int32_t llgo_osal_semphr_take(void *sem, uint32_t tick);
extern void *llgo_osal_mutex_create(void);
extern void *llgo_osal_recursive_mutex_create(void);
extern void llgo_osal_mutex_delete(void *m);
extern void *llgo_osal_queue_create(uint32_t len, uint32_t item_size);
extern void llgo_osal_queue_delete(void *q);
extern void *llgo_osal_event_group_create(void);
extern void llgo_osal_event_group_delete(void *e);
extern uint32_t llgo_osal_event_group_clear_bits(void *e, uint32_t bits);
extern int32_t llgo_osal_task_get_max_priority(void);
extern int32_t llgo_osal_semphr_give(void *sem);
extern void *llgo_osal_wifi_thread_semphr_get(void);
extern int32_t llgo_osal_mutex_lock(void *m, uint32_t tick);
extern int32_t llgo_osal_mutex_unlock(void *m);
extern int32_t llgo_osal_queue_send(void *q, void *item, uint32_t tick);
extern int32_t llgo_osal_queue_send_to_back(void *q, void *item, uint32_t tick);
extern int32_t llgo_osal_queue_send_to_front(void *q, void *item, uint32_t tick);
extern int32_t llgo_osal_queue_recv(void *q, void *item, uint32_t tick);
extern uint32_t llgo_osal_queue_msg_waiting(void *q);
extern uint32_t llgo_osal_event_group_set_bits(void *e, uint32_t bits);
extern uint32_t llgo_osal_event_group_wait_bits(void *e, uint32_t bits, int32_t clear, int32_t all, uint32_t tick);
extern int32_t llgo_osal_task_create_pinned_to_core(void *fn, const char *name, uint32_t stack, void *param, uint32_t prio, void *handle_out, uint32_t core);
extern int32_t llgo_osal_task_create(void *fn, const char *name, uint32_t stack, void *param, uint32_t prio, void *handle_out);
extern void llgo_osal_task_delete(void *h);
extern void llgo_osal_task_delay(uint32_t tick);
extern int32_t llgo_osal_task_ms_to_tick(uint32_t ms);
extern void *llgo_osal_task_get_current_task(void);
extern int32_t llgo_osal_event_post(const char *base, int32_t id, void *data, size_t size, uint32_t tick);
extern void llgo_osal_timer_arm(void *t, uint32_t ms, int32_t repeat);
extern void llgo_osal_timer_arm_us(void *t, uint32_t us, int32_t repeat);

/* The OSI mutex entries carry no tick parameter (IDF adapters take the
 * mutex without timeout); the Go exports keep the tick shape for queue-recv
 * parity, normalized through these shims. */
static int32_t osal_mutex_lock_c(void *m) {
    return llgo_osal_mutex_lock(m, OSI_FUNCS_TIME_BLOCKING);
}
static int32_t osal_mutex_unlock_c(void *m) {
    return llgo_osal_mutex_unlock(m);
}

/* bool is a 1-byte ABI type; the Go side reads a full word, so normalize
 * through these shims instead of casting the table entry. */
static void osal_timer_arm_c(void *t, uint32_t ms, bool repeat) {
    llgo_osal_timer_arm(t, ms, repeat ? 1 : 0);
}
static void osal_timer_arm_us_c(void *t, uint32_t us, bool repeat) {
    llgo_osal_timer_arm_us(t, us, repeat ? 1 : 0);
}
extern void llgo_osal_timer_disarm(void *t);
extern void llgo_osal_timer_setfn(void *t, void *fn, void *arg);
extern void llgo_osal_timer_done(void *t);
extern void llgo_osal_crit_enter(void);
extern void llgo_osal_crit_exit(void);

/* ---- interrupt machinery (osal_intr.c) ---- */

extern bool llgo_osal_is_from_isr_context(void);
extern void llgo_osal_set_intr(int32_t cpu, uint32_t source, uint32_t num, int32_t prio);
extern void llgo_osal_clear_intr(uint32_t source, uint32_t num);
extern void llgo_osal_set_isr(int32_t n, void *f, void *arg);
extern void llgo_osal_ints_on(uint32_t mask);
extern void llgo_osal_ints_off(uint32_t mask);
extern uint32_t llgo_osal_wifi_int_disable(void *mux);
extern void llgo_osal_wifi_int_restore(void *mux, uint32_t prev);
extern void *llgo_osal_spin_lock_create(void);
extern void llgo_osal_spin_lock_delete(void *lock);
extern void llgo_osal_task_yield_from_isr(void);

/* ---- ISR staging rings ---- */

/* One ring per queue handle. The blob's queues are small (the pp task queue
 * is created via _wifi_create_queue; pp_post stages into xphyQueue which is
 * one of them), so 8 slots at the create-time item size covers the real
 * producer (MAC ISR posts pp events) with slack. A full ring drops and
 * counts - the same observable failure shape as espradio's QueueSendFull.
 */
#define OSAL_ISR_RING_SLOTS 8

typedef struct {
    uint32_t item_size;
    volatile uint32_t head; /* writer index (ISR side) */
    volatile uint32_t tail; /* reader index (task side) */
    uint32_t drops;
    uint8_t slots[OSAL_ISR_RING_SLOTS][64];
} osal_isr_ring_t;

#define OSAL_ISR_RING_MAX 16
static osal_isr_ring_t *s_isr_rings[OSAL_ISR_RING_MAX];

/* Task-side helpers shared with queue_recv (called from Go via linkname). */
static void alloc_big_trace(const char *tag, size_t size, void *ra);

/* Diagnostic: total ISR-staged posts since boot (timing-window forensics;
 * a bare increment, no locks/logs, negligible perturbation). */
volatile uint32_t llgo_osal_isr_put_count;
volatile uint32_t llgo_osal_isr_put_last_line;
/* Ring-full drops across all rings: the RX-backpressure detector (if the pp
 * task starves, the MAC ISR posts until the ring fills and this climbs). */
volatile uint32_t llgo_osal_isr_drop_count;

int32_t llgo_osal_isr_ring_put(uint32_t handle, void *item, uint32_t item_size) {
    llgo_osal_isr_put_count++;
    if (handle == 0 || handle > OSAL_ISR_RING_MAX) {
        return 0;
    }
    osal_isr_ring_t *r = s_isr_rings[handle - 1];
    if (r == 0) {
        return 0;
    }
    /* Same-hart producer/consumer: the mask only guards against re-entrant
     * pushes from nested interrupts. */
    uint32_t head = r->head;
    uint32_t next = (head + 1u) % OSAL_ISR_RING_SLOTS;
    if (next == r->tail) {
        r->drops++;
        llgo_osal_isr_drop_count++;
        return 0;
    }
    memcpy(r->slots[head], item, r->item_size);
    (void)item_size;
    r->head = next;
    return 1;
}

int32_t llgo_osal_isr_ring_get(uint32_t handle, void *out) {
    if (handle == 0 || handle > OSAL_ISR_RING_MAX) {
        return 0;
    }
    osal_isr_ring_t *r = s_isr_rings[handle - 1];
    if (r == 0 || r->tail == r->head) {
        return 0;
    }
    memcpy(out, r->slots[r->tail], r->item_size);
    r->tail = (r->tail + 1u) % OSAL_ISR_RING_SLOTS;
    return 1;
}

/* _queue_send_from_isr: stage into the C ring, never touch Go state. */
int32_t llgo_osal_queue_send_from_isr(void *q, void *item, void *hptw) {
    (void)hptw; /* FreeRTOS high-priority-task wake marker; no preemption here */
    uintptr_t h = (uintptr_t)q;
    return llgo_osal_isr_ring_put(h, item, 0);
}

/* ---- queue create/delete: Go registry + C ring, both keyed by the handle ---- */


/* _wifi_create_queue contract (pinned IDF esp32s31/esp_adapter.c:
 * wifi_create_queue): the return value is a wifi_static_queue_t* - the blob
 * dereferences it (pp_create_task reads the handle at offset 0 and publishes
 * it to the ROM xphyQueue slot), so this cannot be an opaque integer like
 * the plain _os_queue_create handles. The wrapper carries our opaque queue
 * id in the handle field and no storage (our Go queue owns its buffer). */
typedef struct {
    uintptr_t handle; /* our opaque queue id, at the offset the blob reads */
    void *storage;    /* FreeRTOS static-storage slot; unused here */
} osal_wifi_queue_t;

void *llgo_osal_wifi_create_queue(int queue_len, int item_size) {
    uintptr_t h = (uintptr_t)llgo_osal_queue_create((uint32_t)queue_len, (uint32_t)item_size);
    if (h == 0 || h > OSAL_ISR_RING_MAX) {
        return 0;
    }
    uint32_t ring_slot = (uint32_t)h - 1;
    if (s_isr_rings[ring_slot] == 0) {
        osal_isr_ring_t *r = malloc(sizeof(osal_isr_ring_t));
        if (r != 0) {
            memset(r, 0, sizeof(*r));
            r->item_size = item_size > 64 ? 64 : (uint32_t)item_size;
            s_isr_rings[ring_slot] = r;
        }
    }
    osal_wifi_queue_t *w = malloc(sizeof(osal_wifi_queue_t));
    if (w == 0) {
        return 0;
    }
    w->handle = h;
    w->storage = 0;
    return w;
}

void llgo_osal_wifi_delete_queue(void *q) {
    osal_wifi_queue_t *w = (osal_wifi_queue_t *)q;
    if (w == 0) {
        return;
    }
    uintptr_t h = w->handle;
    if (h >= 1 && h <= OSAL_ISR_RING_MAX) {
        free(s_isr_rings[h - 1]);
        s_isr_rings[h - 1] = 0;
    }
    llgo_osal_queue_delete((void *)h);
    free(w);
}

/* ---- queue_recv with ISR-ring drain (Go owns the park; this is the C
 * wrapper the table points at) ---- */

int32_t llgo_osal_queue_recv_wrap(void *q, void *item, uint32_t tick) {
    /* Drain staged ISR items first so an ISR post wakes the parked recv on
     * its next bounded-park tick. */
    if (llgo_osal_isr_ring_get((uintptr_t)q, item)) {
        return 1;
    }
    return llgo_osal_queue_recv(q, item, tick);
}


/* ---- blob-facing helpers ---- */

/* ---- ROM newlib syscall table ----
 * The ESP32-S31 ROM's newlib entries are table-jump stubs: they load
 * `syscall_table_ptr` (ROM BSS at 0x2f07ffc8, zero-initialized here - the
 * emu's ROM model does not run the ROM's own init) and jump through a slot
 * (observed: __getreent slot 0, _malloc_r slot 4, _printf_float slot 0x88,
 * __sinit slot 0x94). Any call reaching such a stub with the pointer still
 * NULL faults on the slot dereference. This device has strong newlib
 * implementations of everything the ROM table routes to, so install a
 * static table that pins every slot used by ROM entries to a safe target:
 * the known slots to the matching strong symbols, everything else to a
 * logging abort stub. */
extern void **syscall_table_ptr;

/* The strong device-libc implementations the table routes to. malloc.h /
 * stdlib.h (included above) already carry the _r allocator prototypes;
 * reent/stdio prototypes come from the same headers, so only the entries
 * without a usable declaration are spelled out here. */
extern struct _reent *__getreent(void);
extern int _fstat_r(struct _reent *, int, void *);
extern void *_sbrk_r(struct _reent *, int);
/* Internal newlib stdio initializer - no public header declares it. */
extern void __sinit(struct _reent *);

/* Newlib stdio retarget locks (syscall table slots 0x74/0x84). The ROM stdio
 * paths (the blob's direct printf calls land there) take and release these
 * around every FILE operation. Single-hart cooperative fibers never observe
 * concurrent stdio, and no OSAL entry yields inside a stdio call, so no-op
 * bodies are sufficient for P1. */
static void osal_lock_noop(void) {}

/* Single reent for every caller: the ROM stdio path resolves per-thread
 * reentrancy through this slot, and blob-task contexts (the wifi/pp task
 * goroutines) have no newlib thread registration - the default
 * __getreent then hands back a struct whose _stdout was never sinit-ed and
 * fwrite faults. All cooperative fibers share one console, so handing the
 * global impure reent to everyone is exactly right here. */
extern struct _reent *_impure_ptr;
static struct _reent *osal_global_getreent(void) { return _impure_ptr; }

static void *s_rom_syscall_table[42]; /* covers slot 0x98 and a little more */

/* Slot-catch-all: called when a ROM stub jumps through a slot we did not
 * route deliberately. The slot-jump stubs tail into the table entry, so the
 * return address is the ROM stub itself - print it so a new ROM caller shows
 * up as an identifiable address instead of a bare fault. Manual hex (no
 * newlib stdio in this path). */
static void osal_print_hex(uintptr_t v) {
    char buf[11];
    buf[0] = '0';
    buf[1] = 'x';
    for (int i = 9; i >= 2; i--) {
        unsigned d = (unsigned)(v & 0xfu);
        buf[i] = d < 10 ? ('0' + d) : ('a' + d - 10);
        v >>= 4;
    }
    buf[10] = '\n';
    write(1, buf, sizeof(buf));
}

static void *llgo_osal_rom_slot_miss(void) {
    static const char msg[] = "osal: ROM syscall slot miss, stub=";
    uintptr_t ra;
    __asm__ volatile ("mv %0, ra" : "=r"(ra));
    write(1, msg, sizeof(msg) - 1);
    osal_print_hex(ra);
    return 0;
}

void llgo_osal_boot_install(void) {
    /* The C3 ROM carries no newlib table-stub family in this link: the
     * esp32c3.rom.libc/newlib scripts (whose plain assignments divert the
     * blob's libc calls into the half-initialized ROM newlib) are not
     * linked at all, and every libc reference resolves to the device
     * newlib instead. There is no syscall_table_ptr to install and no
     * stub table to seed - unlike the S31 demo, whose ROM does route
     * newlib through one. The C3 also has no FPU, so there is no FS bit
     * to set for ROM float prologues. */
    static const char ok[] = "osal: boot install (C3: no ROM newlib stubs)\n";
    write(1, ok, sizeof(ok) - 1);
}

/* Run from crt0's __libc_init_array (the same hook the device file uses for
 * its WDT/trap setup) - before main and before Go package inits, i.e. before
 * anything can reach a ROM newlib entry. */
__attribute__((constructor)) static void osal_boot_early(void) {
    static const char hi[] = "osal: constructor\n";
    write(1, hi, sizeof(hi) - 1);
    llgo_osal_boot_install();
}

/* Goroutine trampoline for _task_create: enter a library task body through
 * its raw C function pointer (espradio's espradio_run_task shape; the Go
 * trampoline calls this from its goroutine). */
void llgo_osal_run_task(void (*fn)(void *), void *arg) {
    fn(arg);
}

/* ets_timer callback entry: void (*)(void *). Records which timer
 * callback the OSAL fires, so the periodic dump shows whether the schm
 * period timer walks through our timerService. */
volatile uint32_t llgo_osal_sp_min = 0xffffffffu;
volatile uint32_t llgo_osal_sp_base;
uint32_t llgo_osal_sp_now(void) {
    uint32_t v;
    __asm__ volatile("mv %0, sp" : "=r"(v));
    return v;
}
void llgo_osal_sp_note(void) {
    uint32_t v = llgo_osal_sp_now();
    if (v < llgo_osal_sp_min) {
        llgo_osal_sp_min = v;
    }
}

extern int32_t llgo_osal_cur_task_id(void);
void llgo_osal_call_void_ptrptr(void (*fn)(void *), void *arg) {
    extern void llgo_osal_schm_rec_pub(uint8_t tag, uint32_t a0, uint32_t a1, int32_t ret);
    llgo_osal_schm_rec_pub(4, (uint32_t)(uintptr_t)fn,
                           (uint32_t)(uintptr_t)arg,
                           llgo_osal_cur_task_id());
    /* The chm op watchdog is the timer that keeps refiring while the
     * connect scan stalls. Dump the whole chm op block plus scanflags
     * on every fire so the op lifecycle is visible. */
    uint32_t g_chmp = *(uint32_t *)(void *)g_chm;
    if (g_chmp) {
        uint8_t *p = (uint8_t *)g_chmp;
        static char hb[130];
        int n = snprintf(hb, sizeof hb, "wifi-raw: chmdump fn=%p sf=%08x",
                         fn, 0u /* S31 g_ic debug word, dropped on C3 */);
        for (int i = 0; i < 0x30; i++) {
            n += snprintf(hb + n, sizeof hb - n, " %02x", p[i]);
        }
        hb[n++] = '\n';
        write(1, hb, (size_t)n);
    }
    fn(arg);
}

/* esp_event handler entry: void (*)(void *arg, esp_event_base_t base,
 * int32_t id, void *data). */
void llgo_osal_call_event_handler(void *fn, void *arg, const char *base, int32_t id, void *data) {
    ((void (*)(void *, const char *, int32_t, void *))fn)(arg, base, id, data);
}

/* hexstr2bin: the blob references it directly (wpa_supplicant's converter;
 * llgo's newlib does not carry it). Returns bytes written, -1 on odd input
 * length, matching the upstream contract closely enough for the library's
 * uses (IE parsing). */
static int osal_hexval(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

int hexstr2bin(const char *hex, uint8_t *buf, size_t len) {
    size_t i;
    for (i = 0; i < len * 2; i += 2) {
        int a = osal_hexval(hex[i]);
        int b = osal_hexval(hex[i + 1]);
        if (a < 0 || b < 0) {
            return -1;
        }
        buf[i / 2] = (uint8_t)((a << 4) | b);
    }
    return (int)(len * 2);
}

/* Library debug printfs (lib_printf.c equivalents): straight console
 * passthrough - the wlog level filtering is the blob's own business. */
/* One shared body: vsnprintf into a stack buffer, one write. */
#include <unistd.h>
uint32_t llgo_osal_log_timestamp(void);
static int osal_lib_printf(const char *format, va_list args) {
    char buf[256];
    int n = vsnprintf(buf, sizeof(buf), format, args);
    if (n > 0) {
        if ((size_t)n >= sizeof(buf)) {
            n = (int)sizeof(buf) - 1;
        }
        write(1, buf, (size_t)n);
    }
    return n;
}

int pp_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

int net80211_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

int sc_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

int mesh_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

/* phy_printf: libphy's logging entry (referenced by register_chipv7_phy and
 * friends once the PHY calibration member joins the link). */
int phy_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

/* coexist_printf: libcoexist's logging entry. */
int coexist_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

/* rtc_clk_xtal_freq_get: the hal clock query register_chipv7_phy and the
 * coex adapter need. The C3 ROM carries no ets_clk_get_xtal_freq (the S31
 * ROM does); the C3 crystal is a fixed 40 MHz, the value the vendor
 * firmware's clock tree also assumes. */
unsigned int rtc_clk_xtal_freq_get(void) {
    return 40u;
}

/* ---- log ---- */

/* Library debug printfs, redirected to the llgo console. Everything stays
 * in C: Go exports cannot be variadic, and the output rides the device's
 * retargeted write() (fd 1) rather than stdio FILE* machinery, whose
 * defining newlib member is not pulled into this link (stdout stays weakly
 * undefined; printf would dereference it).
 */
#include <unistd.h>

static void osal_console_line(const char *tag, const char *body, unsigned ts) {
    char buf[288];
    int n = snprintf(buf, sizeof(buf), "[%u][%s] %s\n", ts, tag ? tag : "?", body);
    if (n > 0) {
        if ((size_t)n >= sizeof(buf)) {
            n = (int)sizeof(buf) - 1;
        }
        write(1, buf, (size_t)n);
    }
}

void llgo_osal_log_write(unsigned int level, const char *tag, const char *format, ...) {
    char buf[256];
    va_list args;
    va_start(args, format);
    vsnprintf(buf, sizeof(buf), format, args);
    va_end(args);
    osal_console_line(tag, buf, (unsigned)llgo_osal_log_timestamp());
}

void llgo_osal_log_writev(unsigned int level, const char *tag, const char *format, va_list args) {
    char buf[256];
    va_list copy;
    va_copy(copy, args);
    vsnprintf(buf, sizeof(buf), format, copy);
    va_end(copy);
    osal_console_line(tag, buf, (unsigned)llgo_osal_log_timestamp());
}

/* Stub observability: one console line per distinct stub name, then silent
 * counters, so bring-up sees which unimplemented paths the blob touches
 * without flooding the log.
 */
void llgo_osal_note_stub(const char *what) {
    static const char *s_seen[16];
    static int s_count[16];
    static int s_n;
    char buf[64];
    for (int i = 0; i < s_n; i++) {
        if (s_seen[i] == what) {
            s_count[i]++;
            if (s_count[i] == 100 || s_count[i] == 10000) {
                snprintf(buf, sizeof(buf), "[osal-stub] %s x%d\n", what, s_count[i]);
                write(1, buf, strlen(buf));
            }
            return;
        }
    }
    if (s_n < 16) {
        s_seen[s_n] = what;
        s_count[s_n] = 1;
        s_n++;
    }
    snprintf(buf, sizeof(buf), "[osal-stub] %s\n", what);
    write(1, buf, strlen(buf));
}

uint32_t llgo_osal_log_timestamp(void) {
    extern int64_t llgo_osal_esp_timer_get_time(void);
    return (uint32_t)(llgo_osal_esp_timer_get_time() / 1000);
}

/* ---- memory: newlib passthroughs ---- */

/* Allocation accounting: the blob stores allocation results into g_ic
 * fields during init, so a NULL from the allocator later faults in scan.
 * Two plain counters plus the largest request make that visible without a
 * breakpoint: alloc_fail should stay 0. */
volatile uint32_t llgo_osal_alloc_count;
volatile uint32_t llgo_osal_alloc_bytes;

/* Counts every ROM-side allocation (slot 0x04) - the blob's only malloc
 * path, since it has no direct newlib calls. A NULL result here ends up
 * stored into g_ic fields and faults later in scan. */
void *osal_counted_malloc_r(void *reent, size_t size) {
    (void)reent;
    void *p = malloc(size);
    llgo_osal_alloc_count++;
    llgo_osal_alloc_bytes += (uint32_t)size;
    if ((uint32_t)size > llgo_osal_alloc_max) llgo_osal_alloc_max = (uint32_t)size;
    if (p == 0) llgo_osal_alloc_fail++;
    return p;
}

volatile uint32_t llgo_osal_alloc_fail;
volatile uint32_t llgo_osal_alloc_max;

void *llgo_osal_malloc(size_t size) {
    if (size >= 2048) {
        char b[48];
        int n = snprintf(b, sizeof b, "wifi-raw: BIG _malloc %u ra=%x\n",
                         (unsigned)size,
                         (unsigned)(uintptr_t)__builtin_return_address(0));
        write(1, b, (size_t)n);
    }
    void *p = malloc(size);
    llgo_osal_alloc_count++;
    if ((uint32_t)size > llgo_osal_alloc_max) llgo_osal_alloc_max = (uint32_t)size;
    if (p == 0) llgo_osal_alloc_fail++;
    return p;
}
/* Free-path forensics: the coexist dispatch table (0x38 bytes, allocated
 * by coex_rom_osi_funcs_init via _malloc_internal and published at ROM slot
 * 0x2f07ff9c) must stay valid for the whole radio session - the blob's
 * grant-protect path dispatches through it on every channel switch. Record
 * the return address of any free() that targets it, plus ring-buffer the
 * table's dispatch slots so a recycle between the 1 Hz stats dumps shows up
 * with its exact ordering. */
volatile uint32_t llgo_osal_coextbl_snap_n;
volatile uint32_t llgo_osal_slot_free_n[3];
volatile uint32_t llgo_osal_slot_free_ra[3];
#define COEXTBL_SNAP 64
static volatile uint32_t s_coextbl_snap[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_val[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_nf[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_nfv[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_wf[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_sig[COEXTBL_SNAP];
void llgo_osal_coextbl_note(void) {
    uint32_t slot = *(volatile uint32_t *)(void *)&coexist_funcs;
    uint32_t v = (slot >= 0x3fc80000u && slot < 0x3fd00000u)
                     ? *(volatile uint32_t *)(slot + 0x30) : 0;
    uint32_t nf = *(volatile uint32_t *)(void *)&net80211_funcs;
    uint32_t nfv = (nf >= 0x3fc80000u && nf < 0x3fd00000u)
                       ? *(volatile uint32_t *)(nf + 0x134) : 0;
    uint32_t wf = *(volatile uint32_t *)(void *)&pp_wdev_funcs;
    uint32_t sig = slot ^ (v << 1) ^ (nf << 3) ^ (nfv << 5) ^ (wf << 7);
    uint32_t n = llgo_osal_coextbl_snap_n;
    if (n < 0x80000000u && (n == 0 || s_coextbl_sig[(n - 1) % COEXTBL_SNAP] != sig)) {
        s_coextbl_snap[n % COEXTBL_SNAP] = slot;
        s_coextbl_val[n % COEXTBL_SNAP] = v;
        s_coextbl_nf[n % COEXTBL_SNAP] = nf;
        s_coextbl_nfv[n % COEXTBL_SNAP] = nfv;
        s_coextbl_wf[n % COEXTBL_SNAP] = wf;
        s_coextbl_sig[n % COEXTBL_SNAP] = sig;
        llgo_osal_coextbl_snap_n = n + 1;
    }
}
void llgo_osal_coextbl_dump(void) {
    char b[96];
    {
        extern uint32_t coex_schm_status_bitmap_get(void);
        extern void *coex_schm_curr_phase_get(void);
        int n2 = snprintf(b, sizeof b,
                          "wifi-raw: coex live bitmap=%x phase=%p\n",
                          (unsigned)coex_schm_status_bitmap_get(),
                          coex_schm_curr_phase_get());
        write(1, b, (size_t)n2);
    }
    {
        /* ieee80211_timer_process dispatch table: sig -> cb for non-NULL
         * entries. The GROUP base pointer for sig=8 stays raw: the table
         * is only partially populated, so no field walks. */
        static char tb[240];
        int n2 = 0;
        n2 += snprintf(tb, sizeof tb, "wifi-raw: tdisp");
        for (int i = 0; i < 0x2e; i++) {
            void *cb = 0; /* S31 coex-table debug walk, dropped on C3 */
            if (cb) {
                n2 += snprintf(tb + n2, sizeof tb - n2, " %d:%p", i, cb);
            }
        }
        n2 += snprintf(tb + n2, sizeof tb - n2, "\n");
        write(1, tb, (size_t)n2);
        void **grp8 = 0; /* S31 coex-table debug walk, dropped on C3 */ (void)grp8;
        n2 = snprintf(b, sizeof b, "wifi-raw: tdisp grp8 base=%p cb=%p\n",
                      grp8[0], grp8[1]);
        write(1, b, (size_t)n2);
    }
    uint32_t total = llgo_osal_coextbl_snap_n;
    uint32_t start = total > COEXTBL_SNAP ? total - COEXTBL_SNAP : 0;
    int n = snprintf(b, sizeof b,
                     "wifi-raw: coextbl snaps=%u free=[%u/%x %u/%x %u/%x]\n",
                     (unsigned)total,
                     (unsigned)llgo_osal_slot_free_n[0],
                     (unsigned)llgo_osal_slot_free_ra[0],
                     (unsigned)llgo_osal_slot_free_n[1],
                     (unsigned)llgo_osal_slot_free_ra[1],
                     (unsigned)llgo_osal_slot_free_n[2],
                     (unsigned)llgo_osal_slot_free_ra[2]);
    write(1, b, (size_t)n);
    for (; start < total; start++) {
        uint32_t i = start % COEXTBL_SNAP;
        n = snprintf(b, sizeof b,
                     "wifi-raw:  coextbl[%u] tbl=%x s30=%x nf=%x n134=%x wf=%x\n",
                     (unsigned)start, (unsigned)s_coextbl_snap[i],
                     (unsigned)s_coextbl_val[i], (unsigned)s_coextbl_nf[i],
                     (unsigned)s_coextbl_nfv[i], (unsigned)s_coextbl_wf[i]);
        write(1, b, (size_t)n);
    }
}
/* ROM slot pointers whose targets must live for the whole radio session;
 * a free() hitting any of them invalidates a dispatch table the blob keeps
 * calling through (coexist_funcs / net80211_funcs / pp_wdev_funcs). */
static const volatile uint32_t *const s_live_slots[3] = {
    (const volatile uint32_t *)(void *)&coexist_funcs,
    (const volatile uint32_t *)(void *)&net80211_funcs,
    (const volatile uint32_t *)(void *)&pp_wdev_funcs,
};
/* Defined with the _malloc_internal prefix allocator below. */
#define LLGO_OSAL_MINTERNAL_PREFIX 0x300u
extern volatile uint32_t llgo_osal_mi_ring[64][3];
static int mi_ring_find(uint32_t q);
void llgo_osal_free(void *p) {
    if (p != 0 && (uintptr_t)p >= 0x3fc80000u && (uintptr_t)p < 0x3fd00000u) {
        for (int i = 0; i < 3; i++) {
            if ((uint32_t)(uintptr_t)p == *s_live_slots[i]) {
                llgo_osal_slot_free_ra[i] = (uint32_t)__builtin_return_address(0);
                llgo_osal_slot_free_n[i]++;
            }
        }
        uint32_t mbase = 0;
        int mi = mi_ring_find((uint32_t)(uintptr_t)p);
        if (mi >= 0) {
            mbase = llgo_osal_mi_ring[mi][2] - LLGO_OSAL_MINTERNAL_PREFIX;
            llgo_osal_mi_ring[mi][2] = 0; /* freed: stale entries must not map again */
        }
        if (mbase != 0) {
            free((void *)(uintptr_t)mbase);
            return;
        }
    }
    free(p);
}
volatile uint32_t llgo_osal_minternal_n;
volatile uint32_t llgo_osal_minternal_fail;
volatile uint32_t llgo_osal_minternal_last;
/* Allocation ring: every C-heap malloc/calloc/zalloc through the osi shims
 * records (return-address, size, result) so a corrupted allocation (e.g. the
 * RX descriptor ring overlapping its buffer pool) can be traced to the exact
 * call site and size. */
#define ALLOC_RING_N 64
volatile uint32_t llgo_osal_alloc_ring_n;
volatile uint32_t llgo_osal_alloc_ring[ALLOC_RING_N][3];
static void alloc_ring_note(uint32_t ra, uint32_t size, void *p) {
    uint32_t i = llgo_osal_alloc_ring_n++ % ALLOC_RING_N;
    llgo_osal_alloc_ring[i][0] = ra;
    llgo_osal_alloc_ring[i][1] = size;
    llgo_osal_alloc_ring[i][2] = (uint32_t)(uintptr_t)p;
}
/* The S31 ROM treats _malloc_internal results as chunk_start+0x300: the RX
 * descriptor ring's buf field is derived as (ret - 0x300) and the RX DMA
 * writes received frames there. With a plain heap that address lands before
 * the chunk start, corrupting whatever was allocated immediately before it
 * (with our heap layout that is the descriptor array itself; the same ROM
 * build works on the IDF heap only because its layout keeps them apart).
 * Reserve the 0x300 prefix so ret - 0x300 is the real chunk start; callers
 * that use ret raw still land inside the chunk, so both conventions work. */
#define LLGO_OSAL_MINTERNAL_PREFIX 0x300u
#define MI_RING_N 64
volatile uint32_t llgo_osal_mi_ring_n;
volatile uint32_t llgo_osal_mi_ring[MI_RING_N][3];
static void mi_ring_note(uint32_t ra, uint32_t size, void *ret) {
    uint32_t i = llgo_osal_mi_ring_n++ % MI_RING_N;
    llgo_osal_mi_ring[i][0] = ra;
    llgo_osal_mi_ring[i][1] = size;
    llgo_osal_mi_ring[i][2] = (uint32_t)(uintptr_t)ret;
}
/* Find the mi_ring entry the ROM is handing back: the pointer may be either
 * the returned ret or the ret-0x300 base. Returns the entry index, or -1 when
 * the pointer did not come from _malloc_internal/_realloc_internal. */
static int mi_ring_find(uint32_t q) {
    for (unsigned i = 0; i < MI_RING_N; i++) {
        uint32_t r = llgo_osal_mi_ring[i][2];
        if (r != 0 && (r == q || r - LLGO_OSAL_MINTERNAL_PREFIX == q)) {
            return (int)i;
        }
    }
    return -1;
}
void *llgo_osal_malloc_internal(size_t size) {
    if (size >= 2048) {
        char b[48];
        int n = snprintf(b, sizeof b, "wifi-raw: BIG _malloc_internal %u ra=%x\n",
                         (unsigned)size,
                         (unsigned)(uintptr_t)__builtin_return_address(0));
        write(1, b, (size_t)n);
    }
    void *base = malloc(size + LLGO_OSAL_MINTERNAL_PREFIX);
    void *ret = base ? (void *)((uintptr_t)base + LLGO_OSAL_MINTERNAL_PREFIX) : NULL;
    alloc_ring_note((uint32_t)(uintptr_t)__builtin_return_address(0), (uint32_t)size, ret);
    mi_ring_note((uint32_t)(uintptr_t)__builtin_return_address(0), (uint32_t)size, ret);
    llgo_osal_minternal_n++;
    llgo_osal_minternal_last = (uint32_t)size;
    if (!base) llgo_osal_minternal_fail++;
    return ret;
}
void *llgo_osal_realloc_internal(void *p, size_t size) {
    alloc_big_trace("_realloc_internal", size, __builtin_return_address(0));
    if (p != 0) {
        int i = mi_ring_find((uint32_t)(uintptr_t)p);
        if (i >= 0) {
            void *base = (void *)(uintptr_t)(llgo_osal_mi_ring[i][2] - LLGO_OSAL_MINTERNAL_PREFIX);
            void *nb = realloc(base, size + LLGO_OSAL_MINTERNAL_PREFIX);
            if (nb != NULL) {
                llgo_osal_mi_ring[i][2] = (uint32_t)(uintptr_t)nb + LLGO_OSAL_MINTERNAL_PREFIX;
                return (void *)((uintptr_t)nb + LLGO_OSAL_MINTERNAL_PREFIX);
            }
            return NULL;
        }
    }
    return realloc(p, size);
}
void *llgo_osal_calloc_internal(size_t n, size_t size) {
    alloc_big_trace("_calloc_internal", n * size, __builtin_return_address(0));
    return calloc(n, size);
}
void *llgo_osal_zalloc_internal(size_t size) {
    alloc_big_trace("_zalloc_internal", size, __builtin_return_address(0));
    void *p = calloc(1, size);
    alloc_ring_note((uint32_t)(uintptr_t)__builtin_return_address(0), (uint32_t)size, p);
    llgo_osal_alloc_count++;
    if ((uint32_t)size > llgo_osal_alloc_max) llgo_osal_alloc_max = (uint32_t)size;
    if (p == 0) llgo_osal_alloc_fail++;
    return p;
}
/* Bring-up trace: name the requester of any large allocation (the C3
 * 250 KiB heap fragments under the wifi frame churn; the last line before
 * an OOM abort identifies the caller whose request did not fit). */
static void alloc_big_trace(const char *tag, size_t size, void *ra) {
    if (size < 2048) {
        return;
    }
    char b[64];
    int n = snprintf(b, sizeof b, "wifi-raw: BIG %s %u ra=%x\n", tag,
                     (unsigned)size, (unsigned)(uintptr_t)ra);
    write(1, b, (size_t)n);
}

void *llgo_osal_wifi_malloc(size_t size) {
    if (size >= 4096) {
        /* Bring-up trace: the requester of a large allocation (the C3
         * 250 KiB heap fragments under the frame churn, so an OOM names
         * the RA right before the abort). */
        char b[48];
        int n = snprintf(b, sizeof b, "wifi-raw: BIG malloc %u ra=%x\n",
                         (unsigned)size,
                         (unsigned)(uintptr_t)__builtin_return_address(0));
        write(1, b, (size_t)n);
    }
    void *p = malloc(size);
    alloc_ring_note((uint32_t)(uintptr_t)__builtin_return_address(0), (uint32_t)size, p);
    return p;
}
void *llgo_osal_wifi_realloc(void *p, size_t size) {
    alloc_big_trace("_wifi_realloc", size, __builtin_return_address(0));
    return realloc(p, size);
}
void *llgo_osal_wifi_calloc(size_t n, size_t size) {
    alloc_big_trace("_wifi_calloc", n * size, __builtin_return_address(0));
    return calloc(n, size);
}
void *llgo_osal_wifi_zalloc(size_t size) {
    alloc_big_trace("_wifi_zalloc", size, __builtin_return_address(0));
    void *p = calloc(1, size);
    llgo_osal_alloc_count++;
    if (p == 0) llgo_osal_alloc_fail++;
    return p;
}

/* _get_free_heap_size: newlib heap view (blob uses it for flow control). */
uint32_t llgo_osal_get_free_heap_size(void) {
    struct mallinfo mi = mallinfo();
    return (uint32_t)mi.fordblks;
}

/* Console line write for the Go side: the runtime println path drops bytes
 * when the USB-Serial/JTAG ep1 FIFO saturates under concurrent output (gate
 * markers vanished mid-run); the device write() drains properly, so the Go
 * prints go through here. */
void llgo_osal_con_puts(const char *s, uint32_t n) {
    if (s != 0 && n != 0) {
        write(1, s, (size_t)n);
    }
}

/* ---- time ---- */

/* _esp_timer_get_time: 64-bit microseconds. See the comment inside for the
 * clock source and the wrap discipline. */
int64_t llgo_osal_esp_timer_get_time(void) {
    /* The cycle read goes through llgoRiscv32Cycle, which the esp32c3-flash
     * device file overrides with a SYSTIMER unit 0 read at 16 MHz: the emu's
     * C3 core implements no cycle CSR (csrr cycle traps as an illegal
     * instruction - exactly how the first scan-path timer call died before
     * this went through the device hook). The 32-bit counter wraps every
     * 268 s at 16 MHz; the wrap folds into a base accumulator whenever this
     * function observes the counter go backwards, so callers must hit it at
     * least once per wrap period - the blob calls it at timer and poll
     * granularity, far above that. */
    extern unsigned int llgoRiscv32Cycle(void);
    static uint32_t s_last_lo;
    static int64_t s_base_us;
    uint32_t lo = llgoRiscv32Cycle();
    if (lo < s_last_lo) {
        s_base_us += (int64_t)4294967296u / 16;
    }
    s_last_lo = lo;
    return s_base_us + (int64_t)lo / 16; /* 16 MHz -> us */
}

/* _get_time: wall-clock seconds; no RTC on the baremetal target, so 0. The
 * only caller (net80211) uses it for timestamps in optional logs. */
int llgo_osal_get_time(void *t) {
    (void)t;
    return 0;
}

/* _slowclk_cal_get: RTC-slow-clock calibration (light-sleep timing). No
 * light sleep on P1: 0, the value IDF produces before the first calibration.
 */
uint32_t llgo_osal_slowclk_cal_get(void) {
    return 0;
}

/* ---- random ---- */

/* TRNG data register (DR_REG_TRNG_BASE + 0x0, pinned IDF reg_base.h
 * SYSCON_RND_DATA at 0x600260B0). Each read yields entropy once the TRNG
 * stack calls these around PHY enable, whose clock gates ride the PHY port
 * (see the phy_enable stub note). The emu synthesizes TRNG data.
 */
#define OSAL_REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))



uint32_t llgo_osal_rand(void) {
    return OSAL_REG32(0x600260B0u); /* SYSCON_RND_DATA */
}

unsigned long llgo_osal_random(void) {
    return llgo_osal_rand();
}

int llgo_osal_get_random(uint8_t *buf, size_t len) {
    for (size_t i = 0; i < len; i += 4) {
        uint32_t w = llgo_osal_rand();
        for (size_t j = 0; j < 4 && i + j < len; j++) {
            buf[i + j] = (uint8_t)(w >> (8 * j));
        }
    }
    return 0;
}

/* ---- MAC ---- */

/* _read_mac: P1 uses a fixed locally-administered base MAC. The efuse read
 * (esp_efuse_mac_get_default path in IDF) needs the efuse component's block
 * machinery; the blob and the emu accept any unicast MAC, and the demo
 * prints what it uses. Types follow esp_mac_type_t: 0/1 = base/STA, 2 = AP
 * (locally-administered flip), 3+ fall back to base.
 */
static const uint8_t s_osal_base_mac[6] = {0x42, 0xf0, 0x07, 0x31, 0x00, 0x01};

int llgo_osal_read_mac(uint8_t *mac, unsigned int type) {
    if (mac == 0) {
        return -1;
    }
    memcpy(mac, s_osal_base_mac, 6);
    if (type == 2) { /* ESP_MAC_WIFI_SOFTAP */
        mac[5] |= 0x40;
    }
    return 0;
}

/* ---- PHY / modem clock / low power ---- */

/* _phy_enable drives esp_phy_enable reduced to the hardware-independent
 * core (phy_init.c): param table install + first-time full RF calibration
 * via register_chipv7_phy, then phy_wakeup_init on later enables. The emu
 * models the RF/I2C hardware the ROM PHY code drives, so the real
 * calibration flow runs against it. No PMU/REGDMA/sleep-retention branches
 * (all off in this sdkconfig), and no modem clock gating (emu clocks are
 * always on). */
extern void llgo_osal_note_stub(const char *what);

extern int register_chipv7_phy(const esp_phy_init_data_t *init_data,
                               esp_phy_calibration_data_t *cal_data,
                               esp_phy_calibration_mode_t mode);
extern void phy_wakeup_init(void);

static bool s_phy_calibrated;

/* IDF's esp_phy_enable_wrapper (pinned esp32c3/esp_adapter.c) is
 *   esp_phy_enable(PHY_MODEM_WIFI);
 *   phy_wifi_enable_set(1);
 * phy_wifi_enable_set gates the PHY front-end (ROM symbol). The BB idle
 * watchdog config (set_bb_wdg) that the S31 adapter layers on top exists
 * only on esp32c5/c61/s31 - esp-radio gates it out for the C3, and the C3
 * blob exports no such symbol. */

void llgo_osal_phy_enable(void) {
    phy_init_param_set(1);
    if (!s_phy_calibrated) {
        /* No NVS (P1 stubs): no stored calibration data -> full calibration,
         * exactly IDF's first-boot path. The cal record is dropped instead of
         * persisted; every boot recalibrates. */
        esp_phy_calibration_data_t *cal = calloc(1, sizeof(esp_phy_calibration_data_t));
        if (cal != 0) {
            register_chipv7_phy(&phy_init_data, cal, PHY_RF_CAL_FULL);
            free(cal);
        }
        s_phy_calibrated = true;
    } else {
        phy_wakeup_init();
    }
    phy_wifi_enable_set(1);
}

void llgo_osal_phy_disable(void) {
    phy_wifi_enable_set(0);
    llgo_osal_note_stub("phy_disable");
}

int llgo_osal_phy_update_country_info(const char *country) {
    (void)country;
    llgo_osal_note_stub("phy_update_country_info");
    return 1; /* IDF: true unless the power table update failed */
}

void llgo_osal_wifi_reset_mac_impl(void);  /* clocks_ll::reset_wifi_mac */

void llgo_osal_wifi_reset_mac(void) {
    llgo_osal_wifi_reset_mac_impl();
}

/* wifi_clock_enable = periph_ctrl wifi_module_enable reduced to the modem
 * clock bring-up, mirrored from the working IDF firmware's idle state (gdb
 * dump, artifacts wifi-osal/logs/idf-gdb-dump.txt):
 *   - HP_SYS_CLKRST.modem_conf: apb+core clk on, out of reset;
 *   - MODEM_SYSCON.clk_conf_force_on (+0x0c): the wifi/bt/fe keep-clock
 *     bytes IDF leaves at 0x64 each;
 *   - MODEM_SYSCON.clk_conf_power_st maps (+0x14): raw value 0x0038e7ff;
 * The C3 has no modem_syscon/modem_lpcon blocks at all: the WiFi MAC/BB
 * clocks hang off SYSCON (the "APB_CTRL" legacy name) and stay powered by
 * default - esp-hal's esp32c3 radio_clocks implements enable_wifi() as a
 * no-op precisely because SYSTEM_WIFI_CLK_WIFI_EN_M is 0 on this chip.
 * What the vendor firmware does do once is esp_perip_clk_init's modem
 * bring-up: un-isolate/un-power the WiFi domain (RTC_CNTL dig_iso/dig_pwc)
 * and set SYSCON_WIFI_CLK_EN bits (0x00FB9FCF, keeping the I2C bit clear).
 */
#define OSAL_SYSCON_BASE      0x60026000u /* DR_REG_APB_CTRL_BASE */
#define OSAL_WIFI_CLK_EN_REG  (OSAL_SYSCON_BASE + 0x014u)
#define OSAL_WIFI_RST_EN_REG  (OSAL_SYSCON_BASE + 0x018u)
#define OSAL_RND_DATA_REG     (OSAL_SYSCON_BASE + 0x0B0u)
#define OSAL_RTC_CNTL_BASE    0x60008000u
#define OSAL_RTC_DIG_ISO_REG  (OSAL_RTC_CNTL_BASE + 0xD8u)  /* RTC_CNTL_DIG_ISO_REG */
#define OSAL_RTC_DIG_PWC_REG  (OSAL_RTC_CNTL_BASE + 0xDCu)  /* RTC_CNTL_DIG_PWC_REG */

void llgo_osal_wifi_clock_enable(void) {
    /* Idempotent modem bring-up, transcribed from esp-hal esp-radio's
     * esp32c3 radio_clocks::init_clocks (the reference that works on this
     * chip): clear the WiFi force-iso and force-pd bits, then raise the
     * modem clock-enable mask without the I2C bit. */
    OSAL_REG32(OSAL_RTC_DIG_ISO_REG) &= ~((1u << 26) | (1u << 27)); /* wifi_force_iso | bt_force_iso */
    OSAL_REG32(OSAL_RTC_DIG_PWC_REG) &= ~((1u << 26) | (1u << 27)); /* wifi_force_pd  | bt_force_pd */
    OSAL_REG32(OSAL_WIFI_CLK_EN_REG) |= 0x00FB9FCFu;
}

/* wifi_reset_mac, same reference (reset_wifi_mac): pulse
 * SYSCON_WIFI_RST_EN bit 2 (SYSTEM_WIFIMAC_RST). */
void llgo_osal_wifi_reset_mac_impl(void) {
    OSAL_REG32(OSAL_WIFI_RST_EN_REG) |= (1u << 2);
    for (volatile int i = 0; i < 100; i++) {
    }
    OSAL_REG32(OSAL_WIFI_RST_EN_REG) &= ~(1u << 2);
}

void llgo_osal_wifi_clock_disable(void) {
    /* esp-hal esp32c3 deinit_clocks leaves the WiFi clock mask alone (its
     * deinit comment: the IDF disable mask is 0 on this chip). */
}

void llgo_osal_wifi_rtc_enable_iso(void) {
    /* C3 IDF glue: CONFIG_MAC_BB_PD off by default; empty function */
}

void llgo_osal_wifi_rtc_disable_iso(void) {
    /* C3 IDF glue: CONFIG_MAC_BB_PD off by default; empty function */
}

/* _wifi_pm_sleep_lock_acquire/release: CONFIG_PM only; stubs (IDF returns
 * ESP_OK-shaped no-ops with PM off).
 */
void llgo_osal_wifi_pm_sleep_lock_acquire(void) {}
void llgo_osal_wifi_pm_sleep_lock_release(void) {}

/* ---- NVS: stubs that fail like a missing NVS partition ---- */

/* PHY calibration data is not persisted on P1: every boot recalibrates (the
 * blob treats nvs failures as "no stored data" and uses defaults). Wired to
 * the llgo NVS port only when a demo needs persisted calibration.
 */
/* The IDF adapter (esp32s31/esp_adapter.c) forwards the blob's NVS entries
 * straight to nvs_flash, so the blob sees real nvs_flash return codes:
 * ESP_OK (0) for opens/sets/commits, ESP_ERR_NVS_NOT_FOUND (0x1102) for a
 * missing key. The blob distinguishes them (config readers branch on
 * NOT_FOUND and use defaults), so the values must be exact. */
#define OSAL_NVS_OK 0
#define OSAL_NVS_NOT_FOUND 0x1102 /* ESP_ERR_NVS_NOT_FOUND */

int llgo_osal_nvs_set_i8(uint32_t h, const char *k, int8_t v) { (void)h; (void)k; (void)v; return OSAL_NVS_OK; }
int llgo_osal_nvs_get_i8(uint32_t h, const char *k, int8_t *v) { (void)h; (void)k; (void)v; return OSAL_NVS_NOT_FOUND; }
int llgo_osal_nvs_set_u8(uint32_t h, const char *k, uint8_t v) { (void)h; (void)k; (void)v; return OSAL_NVS_OK; }
int llgo_osal_nvs_get_u8(uint32_t h, const char *k, uint8_t *v) { (void)h; (void)k; (void)v; return OSAL_NVS_NOT_FOUND; }
int llgo_osal_nvs_set_u16(uint32_t h, const char *k, uint16_t v) { (void)h; (void)k; (void)v; return OSAL_NVS_OK; }
int llgo_osal_nvs_get_u16(uint32_t h, const char *k, uint16_t *v) { (void)h; (void)k; (void)v; return OSAL_NVS_NOT_FOUND; }
/* nvs_open must SUCCEED even with no storage behind it: wifi_init_process
 * aborts its attach chain (wifi_lmac_init and the scan-object setup the
 * beacon path dereferences) when wifi_nvs_init reports failure, and the
 * vendor IDF run only works because its NVS partition opens. Reads still
 * return NOT_FOUND so the blob falls back to defaults / full calibration;
 * writes succeed into the void (P1 does not persist). */
int llgo_osal_nvs_open(const char *name, unsigned int mode, uint32_t *out) {
    (void)name;
    (void)mode;
    *out = 1; /* fake handle */
    return 0;
}
void llgo_osal_nvs_close(uint32_t h) { (void)h; }
int llgo_osal_nvs_commit(uint32_t h) { (void)h; return OSAL_NVS_OK; }
int llgo_osal_nvs_set_blob(uint32_t h, const char *k, const void *v, size_t l) { (void)h; (void)k; (void)v; (void)l; return OSAL_NVS_OK; }
int llgo_osal_nvs_get_blob(uint32_t h, const char *k, void *v, size_t *l) { (void)h; (void)k; (void)v; (void)l; return OSAL_NVS_NOT_FOUND; }
int llgo_osal_nvs_erase_key(uint32_t h, const char *k) { (void)h; (void)k; return OSAL_NVS_NOT_FOUND; }

/* ---- COEX: the blob was built with CONFIG_ESP_COEX_SW_COEXIST_ENABLE=y
 * (pinned sdkconfig.h line 603), so these forward to the real libcoexist
 * scheduler instead of stubs - the wifi pm module registers ROM callbacks
 * that dereference the coex state, and stubbing init left that state NULL
 * (crash inside pm_coex_recalculate_wifi_time_slice on the first scan). */

#include "private/esp_coexist_adapter.h"
#include "private/esp_coexist_internal.h"

/* The coex os-adapter table (the ESP-IDF esp_coex_adapter.c shape, every
 * function resolved to this OSAL's primitives). llgo does not run the IDF
 * ESP_SYSTEM_INIT_FN(init_coexist) constructor that registers it, so the
 * demo's esp_wifi_init does it by hand. */
static void osal_coex_task_yield_from_isr(void) { llgo_osal_task_yield_from_isr(); }
static void *osal_coex_semphr_create(uint32_t max, uint32_t init) { return llgo_osal_semphr_create(max, init); }
static void osal_coex_semphr_delete(void *sem) { llgo_osal_semphr_delete(sem); }
/* espradio parity (ref/espradio_osi.c): _semphr_take_from_isr is a
 * non-blocking take (tick 0), _semphr_give_from_isr a real give. These coex
 * callbacks run from task context (coex scheduling), never the MAC HW ISR,
 * so the Go-backed semaphore primitives are safe here. */
static int32_t osal_coex_semphr_take_from_isr(void *sem, void *hptw) { (void)hptw; return llgo_osal_semphr_take(sem, 0); }
static int32_t osal_coex_semphr_give_from_isr(void *sem, void *hptw) { (void)hptw; return llgo_osal_semphr_give(sem); }
static int32_t osal_coex_semphr_take(void *sem, uint32_t tick) { return llgo_osal_semphr_take(sem, tick); }
static int32_t osal_coex_semphr_give(void *sem) { return llgo_osal_semphr_give(sem); }
static int osal_coex_is_in_isr(void) { return llgo_osal_is_from_isr_context(); }
static void *osal_coex_malloc_internal(size_t size) { return malloc(size); }
static void osal_coex_free(void *p) { free(p); }
static int64_t osal_coex_esp_timer_get_time(void) { return llgo_osal_esp_timer_get_time(); }
static bool osal_coex_env_is_chip(void) { return llgo_osal_env_is_chip(); }
static void osal_coex_timer_disarm(void *t) { llgo_osal_timer_disarm(t); }
static void osal_coex_timer_done(void *t) { llgo_osal_timer_done(t); }
static void osal_coex_timer_setfn(void *t, void *fn, void *arg) { llgo_osal_timer_setfn(t, fn, arg); }
static void osal_coex_timer_arm_us(void *t, uint32_t us, bool repeat) { llgo_osal_timer_arm_us(t, us, repeat ? 1 : 0); }
static int osal_coex_debug_matrix_init(int event, int signal, bool rev) { (void)event; (void)signal; (void)rev; return 0; }
static int osal_coex_xtal_freq_get(void) { return (int)rtc_clk_xtal_freq_get(); }

/* Every field the C3 adapter struct declares is filled: unlike the S31
 * blob, whose wifi init leaves coex un-armed unless the demo arms it, the
 * C3 blob arms coex itself during esp_wifi_init and dereferences this
 * table - any NULL slot (the S31 initializer omitted _semphr_take_from_isr
 * and friends) is called through and dies. */
coex_adapter_funcs_t g_coex_adapter_funcs = {
    ._version = COEX_ADAPTER_VERSION,
    ._task_yield_from_isr = osal_coex_task_yield_from_isr,
    ._semphr_create = osal_coex_semphr_create,
    ._semphr_delete = osal_coex_semphr_delete,
    ._semphr_take_from_isr = osal_coex_semphr_take_from_isr,
    ._semphr_give_from_isr = osal_coex_semphr_give_from_isr,
    ._semphr_take = osal_coex_semphr_take,
    ._semphr_give = osal_coex_semphr_give,
    ._is_in_isr = osal_coex_is_in_isr,
    ._malloc_internal = osal_coex_malloc_internal,
    ._free = osal_coex_free,
    ._esp_timer_get_time = osal_coex_esp_timer_get_time,
    ._env_is_chip = osal_coex_env_is_chip,
    ._timer_disarm = osal_coex_timer_disarm,
    ._timer_done = osal_coex_timer_done,
    ._timer_setfn = osal_coex_timer_setfn,
    ._timer_arm_us = osal_coex_timer_arm_us,
    ._debug_matrix_init = osal_coex_debug_matrix_init,
    ._xtal_freq_get = osal_coex_xtal_freq_get,
    ._magic = COEX_ADAPTER_MAGIC,
};

extern int coex_init(void);
extern void coex_disable(void);
extern int coex_enable(void);
extern void coex_deinit(void);
extern uint32_t coex_status_get(uint8_t bitmap);
extern int coex_schm_register_callback(coex_schm_callback_type_t type, void *callback);

extern void coex_condition_set(uint32_t type, bool dissatisfy);
extern int coex_wifi_request(uint32_t event, uint32_t latency, uint32_t duration);
extern int coex_wifi_release(uint32_t event);
extern int coex_wifi_channel_set(uint8_t primary, uint8_t secondary);
extern int coex_event_duration_get(uint32_t event, uint32_t *duration);
extern int coex_pti_get(uint32_t event, uint8_t *pti);
extern void coex_schm_status_bit_clear(uint32_t type, uint32_t status);
extern void coex_schm_status_bit_set(uint32_t type, uint32_t status);
extern int coex_schm_interval_set(uint32_t interval);
extern uint32_t coex_schm_interval_get(void);
extern uint8_t coex_schm_curr_period_get(void);
extern void *coex_schm_curr_phase_get(void);
extern int coex_schm_process_restart(void);

extern int coex_register_start_cb(int (*cb)(void));
extern int coex_schm_flexible_period_set(uint8_t period);
extern uint8_t coex_schm_flexible_period_get(void);
extern void *coex_schm_get_phase_by_idx(int idx);
/* coex_condition_set / coex_configure_preemption_end_cb exist only with a
 * BT side present; the WiFi-only P1 build has no caller that observes them,
 * so they stay local no-ops. */
void coex_condition_set(uint32_t type, bool dissatisfy) { (void)type; (void)dissatisfy; }
int coex_configure_preemption_end_cb(bool is_register, int (*cb)(uint32_t)) { (void)is_register; (void)cb; return 0; }

/* IDF-parity note: the golden control firmware runs scan with the coex
 * environment completely un-armed - its ROM slots (coexist_funcs,
 * coex_schm_env_ptr, coex_env_ptr) read zero through the scan window and
 * its log never prints the coex_init version banner. Arming coex here
 * (calling coex_init()) made the schm periodic dispatch walk into the
 * BT/I154 NULL callbacks and crash the timer task. The blob skips coex
 * when these entries answer as un-armed, so mirror that. */
/* Firmware-internal schm trace: a small ring of (tag, a0, a1, ret) for
 * every schm and status entry, printed by the periodic stats
 * hook (llgo_osal_schm_trace_dump). This makes the phase rotation and the
 * callback selection visible without gdb. */
#define SCHMTRACE_N 32
static uint8_t s_schm_tag[SCHMTRACE_N];
static uint32_t s_schm_a0[SCHMTRACE_N];
static uint32_t s_schm_a1[SCHMTRACE_N];
static int32_t s_schm_ret[SCHMTRACE_N];
static volatile uint32_t s_schm_n;
void llgo_osal_schm_rec_pub(uint8_t tag, uint32_t a0, uint32_t a1, int32_t ret);
static void schm_rec(uint8_t tag, uint32_t a0, uint32_t a1, int32_t ret) {
    uint32_t i = s_schm_n % SCHMTRACE_N;
    s_schm_tag[i] = tag;
    s_schm_a0[i] = a0;
    s_schm_a1[i] = a1;
    s_schm_ret[i] = ret;
    s_schm_n++;
}
void llgo_osal_schm_rec_pub(uint8_t tag, uint32_t a0, uint32_t a1, int32_t ret) {
    schm_rec(tag, a0, a1, ret);
}

/* 1 ms-granularity wdev sampler: called from the Go 1 ms tick. Records
 * (pp_wdev_funcs, its 0x4d0 field) whenever either changes, into a ring,
 * so the transient NULL window around the deinit/init rebuild is visible
 * after the fact. */
#define WDEVRING_N 64
static uint32_t s_wdev_wf[WDEVRING_N];
static uint32_t s_wdev_f4d0[WDEVRING_N];
static volatile uint32_t s_wdev_n;
static uint32_t s_wdev_last_wf;
static uint32_t s_wdev_last_f4d0 = 0xdeadbeefu;
void llgo_osal_wdev_ring_note(void) {
    llgo_osal_coextbl_note();
    extern void *pp_wdev_funcs;
    volatile unsigned *pp = (volatile unsigned *)(void *)&pp_wdev_funcs;
    unsigned wf = *pp;
    unsigned f = 0xdeadbeefu;
    if (wf >= 0x3fc80000u && wf < 0x3fd00000u) {
        f = ((volatile unsigned *)wf)[0x4d0 / 4];
    }
    if (wf != s_wdev_last_wf || f != s_wdev_last_f4d0) {
        uint32_t i = s_wdev_n % WDEVRING_N;
        s_wdev_wf[i] = wf;
        s_wdev_f4d0[i] = f;
        s_wdev_n++;
        s_wdev_last_wf = wf;
        s_wdev_last_f4d0 = f;
    }
}
void llgo_osal_wdev_ring_dump(void) {
    char b[96];
    uint32_t total = s_wdev_n;
    uint32_t start = total > WDEVRING_N ? total - WDEVRING_N : 0;
    int n = snprintf(b, sizeof b, "wifi-raw: wdevring total=%u\n", (unsigned)total);
    write(1, b, (size_t)n);
    for (; start < total; start++) {
        uint32_t i = start % WDEVRING_N;
        n = snprintf(b, sizeof b, "wifi-raw:  wdevring[%u] wf=%x f4d0=%x\n",
                     (unsigned)start, (unsigned)s_wdev_wf[i],
                     (unsigned)s_wdev_f4d0[i]);
        write(1, b, (size_t)n);
    }
}

void llgo_osal_schm_trace_dump(void) {
    char b[112];
    uint32_t total = s_schm_n;
    uint32_t show = SCHMTRACE_N > 24 ? 24 : SCHMTRACE_N;
    uint32_t start = total > show ? total - show : 0;
    int n = snprintf(b, sizeof b, "wifi-raw: schm ops total=%u\n", (unsigned)total);
    write(1, b, (size_t)n);
    for (; start < total; start++) {
        uint32_t i = start % SCHMTRACE_N;
        n = snprintf(b, sizeof b, "wifi-raw:  schm[%u] t%u a0=%x a1=%x ret=%x\n",
                     (unsigned)start, s_schm_tag[i], (unsigned)s_schm_a0[i],
                     (unsigned)s_schm_a1[i], (unsigned)s_schm_ret[i]);
        write(1, b, (size_t)n);
    }
    /* live schm env: [0]=wifi cb, [1]/[2]=bt/i154, +0x10=guard/scheme.
     * The linked coex_schm_env symbol is the coexist blob's env struct
     * (S31 read it off the S31 heap). */
    extern unsigned char coex_schm_env[];
    volatile unsigned *env = (volatile unsigned *)(void *)coex_schm_env;
    n = snprintf(b, sizeof b,
                 "wifi-raw:  schm_env cb0=%x cb1=%x cb2=%x f10=%x f14=%x\n",
                 (unsigned)env[0], (unsigned)env[1], (unsigned)env[2],
                 (unsigned)env[4], (unsigned)env[5]);
    write(1, b, (size_t)n);
}

int llgo_osal_coex_init(void) { return 0; }
void llgo_osal_coex_deinit(void) {}
int llgo_osal_coex_enable(void) { return 0; }
void llgo_osal_coex_disable(void) { coex_disable(); }
/* With coex un-armed (IDF parity: the golden firmware never calls
 * coex_init) the schm state must report idle, or scan_op_end restarts the
 * schm cycle (pm_on_coex_schm_process_restart) and the phase rotation
 * dispatches into the static-zero BT/I154 callbacks. The libcoexist
 * forward would answer from half-initialized state here, so answer the
 * idle bitmap directly. */
uint32_t llgo_osal_coex_status_get(void) {
    uint32_t ret = coex_status_get(COEX_STATUS_GET_WIFI_BITMAP);
    schm_rec(3, COEX_STATUS_GET_WIFI_BITMAP, 0, (int32_t)ret);
    return ret;
}
void llgo_osal_coex_condition_set(uint32_t type, bool dissatisfy) { (void)type; (void)dissatisfy; }
int llgo_osal_coex_wifi_request(uint32_t event, uint32_t latency, uint32_t duration) {
    int ret = coex_wifi_request(event, latency, duration);
    schm_rec(5, event, duration, (int32_t)ret);
    return ret;
}
int llgo_osal_coex_wifi_release(uint32_t event) {
    int ret = coex_wifi_release(event);
    schm_rec(6, event, 0, (int32_t)ret);
    return ret;
}
int llgo_osal_coex_wifi_channel_set(uint8_t primary, uint8_t secondary) { return coex_wifi_channel_set(primary, secondary); }
int llgo_osal_coex_event_duration_get(uint32_t event, uint32_t *duration) { return coex_event_duration_get(event, duration); }
int llgo_osal_coex_pti_get(uint32_t event, uint8_t *pti) { return coex_pti_get(event, pti); }
void llgo_osal_coex_schm_status_bit_clear(uint32_t type, uint32_t status) { coex_schm_status_bit_clear(type, status); }
void llgo_osal_coex_schm_status_bit_set(uint32_t type, uint32_t status) { coex_schm_status_bit_set(type, status); }
int llgo_osal_coex_schm_interval_set(uint32_t interval) { return coex_schm_interval_set(interval); }
uint32_t llgo_osal_coex_schm_interval_get(void) { return coex_schm_interval_get(); }
uint8_t llgo_osal_coex_schm_curr_period_get(void) { return coex_schm_curr_period_get(); }
void *llgo_osal_coex_schm_curr_phase_get(void) { return coex_schm_curr_phase_get(); }
/* Forwarded to libcoexist now that coex_init arms it (wifi_api.c): the
 * schm callback table is populated by coex_schm_init, so the phase
 * callback registered here actually dispatches. The record-only stubs
 * this replaces left the connect scan's chm ops without a grant - each
 * op ran out to chm_end_op_timeout and the scan machine bailed. */
int llgo_osal_coex_schm_process_restart(void) {
    int ret = coex_schm_process_restart();
    schm_rec(1, 0, 0, (int32_t)ret);
    return ret;
}
int llgo_osal_coex_schm_register_cb(int kind, int (*cb)(int)) {
    int ret = coex_schm_register_callback(kind, (void *)(uintptr_t)cb);
    schm_rec(2, (uint32_t)kind, (uint32_t)(uintptr_t)cb, (int32_t)ret);
    return ret;
}
int llgo_osal_coex_register_start_cb(int (*cb)(void)) { return coex_register_start_cb(cb); }
int llgo_osal_coex_schm_flexible_period_set(uint8_t period) { return coex_schm_flexible_period_set(period); }
uint8_t llgo_osal_coex_schm_flexible_period_get(void) { return coex_schm_flexible_period_get(); }
void *llgo_osal_coex_schm_get_phase_by_idx(int idx) { return coex_schm_get_phase_by_idx(idx); }
int llgo_osal_coex_configure_preemption_end_cb(bool is_register, int (*cb)(uint32_t)) { return coex_configure_preemption_end_cb(is_register, cb); }

/* ---- sleep retention (S31 REGDMA): modem power management; P1 keeps the
 * modem always on, so every attach/detach reports "skipped" (the IDF
 * CONFIG_MAC_BB_PD=n branch returns 1) ---- */

void llgo_osal_regdma_link_set_write_wait_content(void *a, uint32_t b, uint32_t c) { (void)a; (void)b; (void)c; }
void *llgo_osal_sleep_retention_find_link_by_id(int id) { (void)id; return 0; }
int32_t llgo_osal_wifi_bb_sleep_retention_attach(void) { return 1; }
int32_t llgo_osal_wifi_bb_sleep_retention_detach(void) { return 1; }
int32_t llgo_osal_wifi_mac_sleep_retention_attach(void) { return 1; }
int32_t llgo_osal_wifi_mac_sleep_retention_detach(void) { return 1; }

/* ---- misc ---- */

void llgo_osal_dport_start_wrap(void) {}
void llgo_osal_dport_end_wrap(void) {}

/* _wifi_disable_ac_ax: HE chips; S31 IDF glue returns false (do not
 * disable). */
bool llgo_osal_wifi_disable_ac_ax(void) { return false; }

/* ---- the table ---- */

wifi_osi_funcs_t g_wifi_osi_funcs = {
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
    ._semphr_create = (void *(*)(uint32_t, uint32_t))llgo_osal_semphr_create,
    ._semphr_delete = llgo_osal_semphr_delete,
    ._semphr_take = llgo_osal_semphr_take,
    ._semphr_give = llgo_osal_semphr_give,
    ._wifi_thread_semphr_get = (void *(*)(void))llgo_osal_wifi_thread_semphr_get,
    ._mutex_create = (void *(*)(void))llgo_osal_mutex_create,
    ._recursive_mutex_create = (void *(*)(void))llgo_osal_recursive_mutex_create,
    ._mutex_delete = llgo_osal_mutex_delete,
    ._mutex_lock = osal_mutex_lock_c,
    ._mutex_unlock = osal_mutex_unlock_c,
    ._queue_create = (void *(*)(uint32_t, uint32_t))llgo_osal_queue_create,
    ._queue_delete = llgo_osal_queue_delete,
    ._queue_send = llgo_osal_queue_send,
    ._queue_send_from_isr = llgo_osal_queue_send_from_isr,
    ._queue_send_to_back = llgo_osal_queue_send_to_back,
    ._queue_send_to_front = llgo_osal_queue_send_to_front,
    ._queue_recv = llgo_osal_queue_recv_wrap,
    ._queue_msg_waiting = llgo_osal_queue_msg_waiting,
    ._event_group_create = (void *(*)(void))llgo_osal_event_group_create,
    ._event_group_delete = llgo_osal_event_group_delete,
    ._event_group_set_bits = llgo_osal_event_group_set_bits,
    ._event_group_clear_bits = llgo_osal_event_group_clear_bits,
    ._event_group_wait_bits = llgo_osal_event_group_wait_bits,
    ._task_create_pinned_to_core = llgo_osal_task_create_pinned_to_core,
    ._task_create = llgo_osal_task_create,
    ._task_delete = llgo_osal_task_delete,
    ._task_delay = llgo_osal_task_delay,
    ._task_ms_to_tick = llgo_osal_task_ms_to_tick,
    ._task_get_current_task = (void *(*)(void))llgo_osal_task_get_current_task,
    ._task_get_max_priority = llgo_osal_task_get_max_priority,
    ._malloc = (void *(*)(size_t))llgo_osal_malloc,
    ._free = llgo_osal_free,
    ._event_post = (int32_t (*)(const char *, int32_t, void *, size_t, uint32_t))llgo_osal_event_post,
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
    ._timer_arm = osal_timer_arm_c,
    ._timer_disarm = llgo_osal_timer_disarm,
    ._timer_done = llgo_osal_timer_done,
    ._timer_setfn = llgo_osal_timer_setfn,
    ._timer_arm_us = osal_timer_arm_us_c,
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
    ._random = (unsigned long (*)(void))llgo_osal_random,
    ._slowclk_cal_get = llgo_osal_slowclk_cal_get,
    ._log_write = llgo_osal_log_write,
    ._log_writev = llgo_osal_log_writev,
    ._log_timestamp = llgo_osal_log_timestamp,
    ._malloc_internal = (void *(*)(size_t))llgo_osal_malloc_internal,
    ._realloc_internal = (void *(*)(void *, size_t))llgo_osal_realloc_internal,
    ._calloc_internal = (void *(*)(size_t, size_t))llgo_osal_calloc_internal,
    ._zalloc_internal = (void *(*)(size_t))llgo_osal_zalloc_internal,
    ._wifi_malloc = (void *(*)(size_t))llgo_osal_wifi_malloc,
    ._wifi_realloc = (void *(*)(void *, size_t))llgo_osal_wifi_realloc,
    ._wifi_calloc = (void *(*)(size_t, size_t))llgo_osal_wifi_calloc,
    ._wifi_zalloc = (void *(*)(size_t))llgo_osal_wifi_zalloc,
    ._wifi_create_queue = (void *(*)(int, int))llgo_osal_wifi_create_queue,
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
    ._coex_schm_register_cb = llgo_osal_coex_schm_register_cb,
    ._coex_register_start_cb = llgo_osal_coex_register_start_cb,
    ._coex_schm_flexible_period_set = llgo_osal_coex_schm_flexible_period_set,
    ._coex_schm_flexible_period_get = llgo_osal_coex_schm_flexible_period_get,
    ._coex_schm_get_phase_by_idx = llgo_osal_coex_schm_get_phase_by_idx,
    ._magic = ESP_WIFI_OS_ADAPTER_MAGIC,
};
