/* __wrap_heap_caps_* + _lock_* shims for the bare-metal wake-word link.
 *
 * The blobs world already wraps the plain heap_caps_malloc/free/calloc
 * onto the OSAL blob arena (bluedroid's freertos_shim + --wrap). The
 * engine needs the rest of the surface - aligned_alloc/aligned_calloc/
 * aligned_free and the free-block queries - which that wrap set does not
 * carry, and routing them into libidf_heap's real allocator would drag
 * libidf_libc's lock family into collision with llgo's newlib (both libcs
 * live on this link line; the wake-word engine is the first guest to pull
 * both). So this shim defines the wrapped variants itself:
 *
 *   - MALLOC_CAP_SPIRAM-tagged blocks come from a 192 KiB bump pool in the
 *     linker's .psram_bss window (the model's activation blobs);
 *   - everything else (SIMD, scratch, internal RAM) from a 64 KiB pool in
 *     the same window - the engine's working set goes through the data
 *     cache either way, and the s31 SRAM window is already spoken for by
 *     the runtime, blobs and the Go heap.
 *
 * The pools keep a reuse list; the engine's create/destroy cycles allocate
 * the same block sizes every time, so blocks recycle cleanly. dl_fft's
 * _lock_t guards compile to macros (freertos-stubs/sys/lock.h); the
 * function definitions at the bottom serve the prebuilt callers
 * (libidf_log's timestamp path).
 */
#include <stdint.h>
#include <stddef.h>
#include <string.h>

#define HC_ALIGN 16u
/* MALLOC_CAP_SPIRAM in ESP-IDF heap_caps.h is bit 10 (older IDFs used bit 7). */
#define HC_CAP_SPIRAM (1u << 10)

/* Both pools live in the linker's .psram_bss window
 * (targets/esp32s31-f-flash.memory.ld, 512 KiB at the PSRAM top): the
 * SRAM window is fully spoken for by the runtime, blobs and the Go heap,
 * and the engine's working set goes through the data cache either way -
 * PSRAM costs latency, not correctness. The split keeps the two
 * allocation families from fragmenting one arena. Sizing: the wn9 C
 * kernels' activation + working buffers (the model container itself is a
 * separate Go-owned RAM block). */
static uint8_t hc_int_pool[64 * 1024]
    __attribute__((section(".psram_bss"), aligned(32)));
static uint8_t hc_psram_pool[192 * 1024]
    __attribute__((section(".psram_bss"), aligned(32)));

#define HC_MAX_BLOCKS 128

typedef struct {
    uint8_t *base;
    uint32_t size;
} hc_block_t;

typedef struct {
    uint8_t *base;
    uint32_t size;
    uint32_t used;
    hc_block_t blocks[HC_MAX_BLOCKS];
    int nblocks;
} hc_pool_t;

static hc_pool_t hc_pools[2] = {
    { hc_int_pool, sizeof(hc_int_pool), 0, {{0}}, 0 },
    { hc_psram_pool, sizeof(hc_psram_pool), 0, {{0}}, 0 },
};

static void *hc_alloc(hc_pool_t *p, uint32_t size) {
    size = (size + HC_ALIGN - 1) & ~(HC_ALIGN - 1u);
    if (size == 0) {
        size = HC_ALIGN;
    }
    for (int i = 0; i < p->nblocks; i++) {
        if (p->blocks[i].size >= size) {
            void *ret = p->blocks[i].base;
            p->blocks[i] = p->blocks[p->nblocks - 1];
            p->nblocks--;
            memset(ret, 0, size);
            return ret;
        }
    }
    if (p->used + size > p->size) {
        return NULL;
    }
    void *ret = p->base + p->used;
    p->used += size;
    memset(ret, 0, size);
    return ret;
}

/* Blocks carry a 16-byte header so free() can find the right pool and
 * hand the block back. */
typedef struct {
    uint32_t size;
    uint32_t pool;
} hc_head_t;

static hc_pool_t *hc_pick(uint32_t caps) {
    return (caps & HC_CAP_SPIRAM) ? &hc_pools[1] : &hc_pools[0];
}

/* The static pools above are sized for the engine's working buffers; the
 * WakeNet10 model load additionally copies its ~780 KiB flatbuffer out of
 * the srmodels container through heap_caps_aligned_alloc(MALLOC_CAP_DEFAULT),
 * which the internal-RAM pool cannot carry. Requests the pools cannot serve
 * fall back to the collector heap (__wrap_malloc -> tinygogc Alloc, which
 * parks large blocks in PSRAM): the returned block starts at the Go object,
 * so both heap_caps_aligned_free and plain free() release it correctly
 * (the plain free path goes through the runtime's __wrap_free -> Free).
 * Only 16-byte-aligned requests can use that path. */
extern void *__wrap_malloc(size_t size);
extern void llgo_gc_free_unhooked(void *ptr);

static int hc_in_pools(const void *ptr) {
    const uint8_t *p = (const uint8_t *)ptr;
    return (p >= hc_int_pool && p < hc_int_pool + sizeof(hc_int_pool)) ||
           (p >= hc_psram_pool && p < hc_psram_pool + sizeof(hc_psram_pool));
}

static void *hc_head_alloc(hc_pool_t *p, size_t size, size_t alignment) {
    uint32_t need = (uint32_t)size + (uint32_t)sizeof(hc_head_t) + (uint32_t)alignment;
    uint32_t total = (need + HC_ALIGN - 1) & ~(HC_ALIGN - 1u);
    uint8_t *raw = NULL;
    if (p != NULL) {
        raw = hc_alloc(p, total);
    }
    if (raw == NULL) {
        if (alignment > HC_ALIGN || size == 0) {
            return NULL;
        }
        return __wrap_malloc(size);
    }
    uintptr_t addr = ((uintptr_t)raw + sizeof(hc_head_t) + alignment - 1) &
                     ~(uintptr_t)(alignment - 1);
    hc_head_t *h = (hc_head_t *)(addr - sizeof(hc_head_t));
    h->size = total;
    h->pool = (p == &hc_pools[1]) ? 1u : 0u;
    return (void *)addr;
}

void *__wrap_heap_caps_aligned_alloc(size_t alignment, size_t size, uint32_t caps) {
    if (alignment < HC_ALIGN) {
        alignment = HC_ALIGN;
    }
    return hc_head_alloc(hc_pick(caps), size, alignment);
}

void *__wrap_heap_caps_aligned_calloc(size_t alignment, size_t n, size_t size, uint32_t caps) {
    void *ret = __wrap_heap_caps_aligned_alloc(alignment, n * size, caps);
    if (ret != NULL) {
        memset(ret, 0, n * size);
    }
    return ret;
}

void __wrap_heap_caps_aligned_free(void *ptr) {
    if (ptr == NULL) {
        return;
    }
    if (!hc_in_pools(ptr)) {
        llgo_gc_free_unhooked(ptr);
        return;
    }
    hc_head_t *h = (hc_head_t *)((uint8_t *)ptr - sizeof(hc_head_t));
    uint32_t total = h->size;
    hc_pool_t *p = &hc_pools[h->pool & 1u];
    for (int i = 0; i < p->nblocks; i++) {
        if (p->blocks[i].base == (uint8_t *)h) {
            return; /* double free guard */
        }
    }
    if (p->nblocks < HC_MAX_BLOCKS) {
        p->blocks[p->nblocks].base = (uint8_t *)h;
        p->blocks[p->nblocks].size = total;
        p->nblocks++;
    }
}

size_t __wrap_heap_caps_get_largest_free_block(uint32_t caps) {
    hc_pool_t *p = hc_pick(caps);
    return p->size - p->used;
}

size_t __wrap_heap_caps_get_free_size(uint32_t caps) {
    return __wrap_heap_caps_get_largest_free_block(caps);
}

size_t __wrap_heap_caps_get_minimum_free_size(uint32_t caps) {
    return __wrap_heap_caps_get_free_size(caps);
}

/* ---- single-threaded _lock_t surface ----
 * Two consumers need real symbol definitions here:
 *   - libidf_log's timestamp path calls _lock_acquire/_lock_release; its
 *     reference would otherwise pull libidf_libc's locks.c.obj, whose
 *     __retarget_* definitions collide with llgo's newlib (both libcs
 *     live on this link line - the wake-word engine is the first guest
 *     to load both lock families).
 *   - dl_fft_table.c's table cache calls them through the sys/lock.h
 *     macros, which keep the prebuilt dl_fft sources compiling without
 *     any lock reference reaching the blob libc.
 * This file needs the FUNCTION definitions though, so the header macros
 * go first. The engine runs serialized on the core-1 work slot: the
 * locks are bookkeeping counters, not synchronization. */
#undef _lock_init
#undef _lock_init_recursive
#undef _lock_close
#undef _lock_close_recursive
#undef _lock_acquire
#undef _lock_acquire_recursive
#undef _lock_try_acquire
#undef _lock_try_acquire_recursive
#undef _lock_release
#undef _lock_release_recursive
typedef long _lock_t;

void _lock_init(_lock_t *plock) { *plock = 0; }
void _lock_init_recursive(_lock_t *plock) { *plock = 0; }
void _lock_close(_lock_t *plock) { (void)plock; }
void _lock_close_recursive(_lock_t *plock) { (void)plock; }
void _lock_acquire(_lock_t *plock) { *plock += 1; }
void _lock_acquire_recursive(_lock_t *plock) { *plock += 1; }
int _lock_try_acquire(_lock_t *plock) { *plock += 1; return 1; }
int _lock_try_acquire_recursive(_lock_t *plock) { *plock += 1; return 1; }
void _lock_release(_lock_t *plock) { *plock -= 1; }
void _lock_release_recursive(_lock_t *plock) { *plock -= 1; }
