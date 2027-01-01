//go:build llgo && baremetal && ((esp32s31 && esp32s31.f) || esp32s3)

/*
 * Dev-runtime shims for the prebuilt esp-sr archives.
 *
 * S31 (RV32 hard-float) lacks the standalone shim_s3.o that the S3 archive
 * carries: it depended on the old bluedroid/runtime wrappers for plain
 * heap_caps, esp_log, FreeRTOS queues, pthread and PSA symbols. Include the
 * same weak stand-ins here for S31; S3 already has them in libespsr_cpp_llgo.
 * Both targets get the allocation fallback names the old tinygogc link
 * exported (__wrap_malloc / llgo_gc_free_unhooked), plus weak _sbrk wrappers
 * so newlib malloc cannot walk into the Go GC heap below a no-radio link.
 */

#if defined(__riscv)
/* Weak stand-ins for the IDF surfaces the prebuilt esp-sr archives
 * reference on the bare-metal esp32s3 link:
 *
 *   - esp_log_write / esp_log_timestamp / esp_log_level_get /
 *     esp_log_level_set: the engine's log path (the esp_log shim header
 *     only covers the sources compiled here);
 *   - Cache_Start_DCache_Preload / Cache_DCache_Preload_Done: ROM cache
 *     preload helpers (optimization only);
 *   - xQueueCreateMutex / xQueueGenericSend / xQueueSemaphoreTake /
 *     vQueueDelete: hufzip's model-lock path - single-threaded here, so
 *     every take/send succeeds;
 *   - __wrap_heap_caps_malloc/calloc/free: the plain heap_caps trio, routed
 *     into the aligned pool shim in shim_heapcaps.c;
 *   - pthread mutex/once/cond/key primitives: the C++
 *     runtime's static-init guard (__cxa_guard_acquire) takes a mutex
 *     through __gnu_cxx::mutex_wrapper, which throws
 *     __gnu_cxx::__concurrence_lock_error when pthread_mutex_lock fails.
 *     xtensa newlib's weak stubs in unwind-dw2-fde.o return -1, so these
 *     strong single-threaded definitions override them.
 *
 * Every symbol except the pthread group is weak: a firmware that also links
 * the bluedroid shims (which define the same names strongly) keeps its own
 * definitions.
 */
#include <stdint.h>
#include <stddef.h>
#include <stdarg.h>
#include <stdio.h>

void *__wrap_heap_caps_aligned_alloc(size_t alignment, size_t size, uint32_t caps);
void *__wrap_heap_caps_aligned_calloc(size_t alignment, size_t n, size_t size, uint32_t caps);
void __wrap_heap_caps_aligned_free(void *ptr);

__attribute__((weak)) void *__wrap_heap_caps_malloc(unsigned long size, unsigned int caps) {
    return __wrap_heap_caps_aligned_alloc(16, (size_t)size, (uint32_t)caps);
}

__attribute__((weak)) void *__wrap_heap_caps_calloc(unsigned long n, unsigned long size, unsigned int caps) {
    return __wrap_heap_caps_aligned_calloc(16, (size_t)n, (size_t)size, (uint32_t)caps);
}

__attribute__((weak)) void __wrap_heap_caps_free(void *p) {
    __wrap_heap_caps_aligned_free(p);
}

__attribute__((weak)) void esp_log_write(uint32_t level, const char *tag, const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    printf("%c %s: ", "EWIDV"[level < 5 ? level : 4], tag ? tag : "?");
    vprintf(fmt, ap);
    printf("\n");
    va_end(ap);
}

__attribute__((weak)) uint32_t esp_log_timestamp(void) { return 0; }

__attribute__((weak)) int esp_log_level_get(const char *tag) { (void)tag; return 0; }

__attribute__((weak)) void esp_log_level_set(const char *tag, int level) {
    (void)tag; (void)level;
}

__attribute__((weak)) void Cache_Start_DCache_Preload(uint32_t addr, uint32_t size, uint32_t offset) {
    (void)addr; (void)size; (void)offset;
}

__attribute__((weak)) void Cache_DCache_Preload_Done(void) {}

__attribute__((weak)) void *xQueueCreateMutex(uint8_t recursive) {
    (void)recursive;
    return (void *)1;
}

__attribute__((weak)) int xQueueGenericSend(void *q, const void *item, uint32_t ticks, int pos) {
    (void)q; (void)item; (void)ticks; (void)pos;
    return 1;
}

__attribute__((weak)) int xQueueSemaphoreTake(void *q, uint32_t ticks) {
    (void)q; (void)ticks;
    return 1;
}

__attribute__((weak)) void vQueueDelete(void *q) { (void)q; }

/* PSA crypto surface fbs_loader's encrypted-model path references; the
 * board's models are plaintext and this archive does not link mbedtls.
 * Weak so a firmware that also links libmbedtls_llgo.a keeps the real
 * implementation. */
__attribute__((weak)) int psa_import_key(const void *attributes, const void *data,
                                         unsigned long data_length, void *key) {
    (void)attributes; (void)data; (void)data_length; (void)key;
    return -1;
}

__attribute__((weak)) void psa_reset_key_attributes(void *attributes) { (void)attributes; }

__attribute__((weak)) int psa_cipher_encrypt_setup(void *operation, unsigned int key,
                                                   unsigned int alg) {
    (void)operation; (void)key; (void)alg;
    return -1;
}

__attribute__((weak)) int psa_cipher_set_iv(void *operation, const void *iv,
                                            unsigned long iv_length) {
    (void)operation; (void)iv; (void)iv_length;
    return -1;
}

__attribute__((weak)) int psa_cipher_update(void *operation, const void *input,
                                            unsigned long input_length, void *output,
                                            unsigned long output_size,
                                            unsigned long *output_length) {
    (void)operation; (void)input; (void)input_length; (void)output;
    (void)output_size; (void)output_length;
    return -1;
}

__attribute__((weak)) int psa_cipher_finish(void *operation, void *output,
                                            unsigned long output_size,
                                            unsigned long *output_length) {
    (void)operation; (void)output; (void)output_size; (void)output_length;
    return -1;
}

__attribute__((weak)) int psa_destroy_key(unsigned int key) {
    (void)key;
    return 0;
}

#include <pthread.h>

int pthread_mutexattr_init(pthread_mutexattr_t *attr) {
    (void)attr;
    return 0;
}

int pthread_mutexattr_destroy(pthread_mutexattr_t *attr) {
    (void)attr;
    return 0;
}

int pthread_mutexattr_settype(pthread_mutexattr_t *attr, int kind) {
    (void)attr;
    (void)kind;
    return 0;
}

int pthread_mutex_init(pthread_mutex_t *mutex, const pthread_mutexattr_t *attr) {
    (void)mutex;
    (void)attr;
    return 0;
}

int pthread_mutex_destroy(pthread_mutex_t *mutex) {
    (void)mutex;
    return 0;
}

int pthread_mutex_lock(pthread_mutex_t *mutex) {
    (void)mutex;
    return 0;
}

int pthread_mutex_trylock(pthread_mutex_t *mutex) {
    (void)mutex;
    return 0;
}

int pthread_mutex_unlock(pthread_mutex_t *mutex) {
    (void)mutex;
    return 0;
}

int pthread_cond_init(pthread_cond_t *cond, const pthread_condattr_t *attr) {
    (void)cond;
    (void)attr;
    return 0;
}

int pthread_cond_destroy(pthread_cond_t *cond) {
    (void)cond;
    return 0;
}

int pthread_cond_broadcast(pthread_cond_t *cond) {
    (void)cond;
    return 0;
}

int pthread_cond_signal(pthread_cond_t *cond) {
    (void)cond;
    return 0;
}

int pthread_cond_wait(pthread_cond_t *cond, pthread_mutex_t *mutex) {
    (void)cond;
    (void)mutex;
    return 0;
}

int pthread_once(pthread_once_t *once, void (*init)(void)) {
    if (once->init_executed == 0) {
        once->init_executed = 1;
        init();
    }
    return 0;
}

int pthread_key_create(pthread_key_t *key, void (*destructor)(void *)) {
    (void)destructor;
    if (key != NULL) {
        *key = 0;
    }
    return 0;
}

int pthread_key_delete(pthread_key_t key) {
    (void)key;
    return 0;
}

void *pthread_getspecific(pthread_key_t key) {
    (void)key;
    return NULL;
}

int pthread_setspecific(pthread_key_t key, const void *value) {
    (void)key;
    (void)value;
    return 0;
}

int pthread_cancel(pthread_t thread) {
    (void)thread;
    return 0;
}

/* newlib's internal allocation entry points (_malloc_r and friends) bypass
 * the link-time --wrap=malloc: strdup -> _strdup_r -> _malloc_r pulls the
 * block from newlib's sbrk heap right after _end, and the matching free()
 * lands on the wrapped __wrap_free -> tinygogc.Free, which rejects the
 * pointer as outside the collector heap. The espsr link flags wrap the
 * reentrant names as well (--wrap=_malloc_r ...), and these targets route
 * them onto the wrapped malloc family so every C allocation lives on the
 * collector heap. */
#include <stdlib.h>
#include <sys/reent.h>

void *__wrap__malloc_r(struct _reent *reent, size_t size) {
    (void)reent;
    return malloc(size);
}

void *__wrap__calloc_r(struct _reent *reent, size_t n, size_t size) {
    (void)reent;
    return calloc(n, size);
}

void *__wrap__realloc_r(struct _reent *reent, void *ptr, size_t size) {
    (void)reent;
    return realloc(ptr, size);
}

void __wrap__free_r(struct _reent *reent, void *ptr) {
    (void)reent;
    free(ptr);
}

/* Extra S31-only libwakenet references not present in the S3 shim. */
__attribute__((weak)) int psa_crypto_init(void) { return -1; }
__attribute__((weak)) int psa_hash_setup(void *op, unsigned int alg) {
    (void)op; (void)alg; return -1;
}
__attribute__((weak)) int psa_hash_update(void *op, const void *in, unsigned long len) {
    (void)op; (void)in; (void)len; return -1;
}
__attribute__((weak)) int psa_hash_finish(void *op, void *out, unsigned long size, unsigned long *outlen) {
    (void)op; (void)out; (void)size; (void)outlen; return -1;
}
__attribute__((weak)) int psa_hash_abort(void *op) { (void)op; return -1; }
__attribute__((weak)) void *xQueueGenericCreate(unsigned long len, unsigned long item_size, uint8_t type) {
    (void)len; (void)item_size; (void)type; return (void *)1;
}
__attribute__((weak)) void esp_log(const char *fmt, ...) { (void)fmt; }
#endif /* __riscv */

/* Newlib's malloc uses _sbrk_r -> _sbrk. Keep a small SRAM pool so the
 * standalone wake-word link does not overlap the Go heap; radio links provide
 * strong wrappers and drop this one. */
#include <stddef.h>
#include <stdint.h>
#ifndef LLGO_ESPSR_SBRK_BYTES
#if defined(__XTENSA__)
/* The S3 bootloader keeps its stack in the top of SRAM1 and the app's static
 * RAM must end below the bootloader iram_loader region (0x403CB700 IRAM
 * view).  The 256 KiB espsr pools already cover the engine's working set, so
 * a small newlib sbrk pool is enough for model_path's bookkeeping and keeps
 * .bss under that limit. */
#define LLGO_ESPSR_SBRK_BYTES (8u * 1024u)
#else
#define LLGO_ESPSR_SBRK_BYTES (64u * 1024u)
#endif
#endif
static unsigned char s_espsr_sbrk_pool[LLGO_ESPSR_SBRK_BYTES]
    __attribute__((aligned(16), section(".bss.llgo_espsr_sbrk")));
static size_t s_espsr_sbrk_off;

/* On PSRAM targets give newlib's malloc (model_path, cJSON, the engine's
 * C++ objects) a fixed arena after the 1 MiB wakenet model window instead of
 * exhausting the tiny internal SRAM sbrk pool.  [1 MiB, 5 MiB) is reserved
 * for this arena; the Go collector heap starts at 5 MiB (see
 * os_baremetal.go bmInitPsram).  Targets without PSRAM fall back to the SRAM
 * pool. */
extern uintptr_t llgo_psram_heap_start(void) __attribute__((weak));
extern uintptr_t llgo_psram_heap_end(void) __attribute__((weak));
static uintptr_t s_psram_sbrk_base, s_psram_sbrk_end;
static size_t s_psram_sbrk_off;
static int s_psram_sbrk_tried;

static int psram_sbrk_init(void) {
    if (!s_psram_sbrk_tried) {
        s_psram_sbrk_tried = 1;
        if (llgo_psram_heap_start && llgo_psram_heap_end) {
            uintptr_t start = llgo_psram_heap_start();
            uintptr_t end = llgo_psram_heap_end();
            uintptr_t base = start + 1u * 1024u * 1024u;
            uintptr_t limit = start + 5u * 1024u * 1024u;
            if (limit < end) {
                end = limit;
            }
            if (start != 0 && end > base) {
                s_psram_sbrk_base = base;
                s_psram_sbrk_end = end;
            }
        }
    }
    return s_psram_sbrk_base != 0;
}

__attribute__((weak)) void *__wrap__sbrk(ptrdiff_t incr) {
    if (incr < 0) {
        return (void *)-1;
    }
    if (psram_sbrk_init()) {
        if ((size_t)incr > s_psram_sbrk_end - (s_psram_sbrk_base + s_psram_sbrk_off)) {
            return (void *)-1;
        }
        void *p = (void *)(s_psram_sbrk_base + s_psram_sbrk_off);
        s_psram_sbrk_off += (size_t)incr;
        return p;
    }
    if ((size_t)incr > sizeof(s_espsr_sbrk_pool) - s_espsr_sbrk_off) {
        return (void *)-1;
    }
    void *p = &s_espsr_sbrk_pool[s_espsr_sbrk_off];
    s_espsr_sbrk_off += (size_t)incr;
    return p;
}

__attribute__((weak)) void *__wrap__sbrk_r(void *reent, ptrdiff_t incr) {
    (void)reent;
    return __wrap__sbrk(incr);
}

extern void *malloc(size_t);
extern void free(void *);
extern void *__real_malloc(size_t) __attribute__((weak));
extern void __real_free(void *) __attribute__((weak));

__attribute__((weak)) void *__wrap_malloc(size_t size) {
    if (__real_malloc) {
        return __real_malloc(size);
    }
    return malloc(size);
}

__attribute__((weak)) void llgo_gc_free_unhooked(void *ptr) {
    if (__real_free) {
        __real_free(ptr);
    } else {
        free(ptr);
    }
}
