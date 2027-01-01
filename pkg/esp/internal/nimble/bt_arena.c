//go:build llgo && baremetal && esp32c3flash

#if defined(__riscv)
/* Dedicated boundary-tag arena for ESP32-C3 bare-metal BLE (controller + NimBLE).
 *
 * Kept separate from WiFi's 64 KiB arena so BLE and WiFi never starve each other
 * in coexistence mode, and stored in static BSS so the Go GC never reclaims
 * pointers held inside ROM/controller structures. Compiled only when pkg/esp/ble
 * is imported.
 */

#include <stdint.h>
#include <stddef.h>
#include <string.h>

extern uint32_t espradio_c3_int_disable(void);
extern void espradio_c3_int_restore(uint32_t prev);

#define BT_ARENA_SIZE (32 * 1024)
#define ALIGN         8u
#define HDR           sizeof(size_t)
#define FTR           sizeof(size_t)
#define OVERHEAD      (HDR + FTR)
#define MIN_PAYLOAD   (sizeof(void *) > ALIGN ? sizeof(void *) : ALIGN)
#define MIN_BLOCK     (OVERHEAD + MIN_PAYLOAD)
#define ALLOC_BIT     ((size_t)1)

#define BLK_HDR(b)     (*(size_t *)(b))
#define BLK_SIZE(b)    (BLK_HDR(b) & ~ALLOC_BIT)
#define BLK_ALLOC(b)   (BLK_HDR(b) & ALLOC_BIT)
#define BLK_FTR(b)     (*(size_t *)((uint8_t *)(b) + BLK_SIZE(b) - FTR))
#define BLK_PAYLOAD(b) ((void *)((uint8_t *)(b) + HDR))
#define PAYLOAD_BLK(p) ((uint8_t *)(p) - HDR)
#define FREE_NEXT(b)   (*(uint8_t **)((uint8_t *)(b) + HDR))

#if defined(__riscv)
/* ESP32-C3: a dedicated NOLOAD section outside the Go heap. */
static uint8_t s_bt_arena_buf[BT_ARENA_SIZE] __attribute__((section(".wifiarena"), aligned(16)));
#else
/* ESP32-S3: plain .bss, same placement as the radio arena. */
static uint8_t s_bt_arena_buf[BT_ARENA_SIZE] __attribute__((aligned(16)));
#endif
static uint8_t *s_base;
static size_t s_cap;
static uint8_t *s_free;

static void bt_arena_ensure_init(void) {
    if (s_base) return;
    s_base = s_bt_arena_buf;
    s_cap = sizeof(s_bt_arena_buf) & ~(size_t)(ALIGN - 1);
    BLK_HDR(s_base) = s_cap;
    BLK_FTR(s_base) = s_cap;
    FREE_NEXT(s_base) = NULL;
    s_free = s_base;
}

static void *bt_alloc_locked(size_t size) {
    bt_arena_ensure_init();
    if (size == 0) size = 1;
    size = (size + ALIGN - 1) & ~(size_t)(ALIGN - 1);
    size_t need = size + OVERHEAD;
    if (need < MIN_BLOCK) need = MIN_BLOCK;
    if (need > s_cap) return NULL;

    uint8_t **prev = &s_free;
    uint8_t *blk = s_free;
    while (blk) {
        size_t bsz = BLK_SIZE(blk);
        if (bsz >= need) {
            size_t rem = bsz - need;
            if (rem >= MIN_BLOCK) {
                BLK_HDR(blk) = rem;
                BLK_FTR(blk) = rem;
                uint8_t *ab = blk + rem;
                BLK_HDR(ab) = need | ALLOC_BIT;
                BLK_FTR(ab) = need | ALLOC_BIT;
                return BLK_PAYLOAD(ab);
            }
            *prev = FREE_NEXT(blk);
            BLK_HDR(blk) = bsz | ALLOC_BIT;
            BLK_FTR(blk) = bsz | ALLOC_BIT;
            return BLK_PAYLOAD(blk);
        }
        prev = &FREE_NEXT(blk);
        blk = FREE_NEXT(blk);
    }
    return NULL;
}

static void bt_free_remove_from_list(uint8_t *target) {
    uint8_t **prev = &s_free;
    uint8_t *cur = s_free;
    while (cur) {
        if (cur == target) {
            *prev = FREE_NEXT(cur);
            return;
        }
        prev = &FREE_NEXT(cur);
        cur = FREE_NEXT(cur);
    }
}

static void bt_free_locked(void *ptr) {
    if (!ptr || !s_base) return;
    uint8_t *blk = PAYLOAD_BLK(ptr);
    if (blk < s_base || blk >= s_base + s_cap) return;
    if (!BLK_ALLOC(blk)) return;

    size_t bsz = BLK_SIZE(blk);
    uint8_t *end = s_base + s_cap;

    /* Coalesce with next block if free. */
    uint8_t *nxt = blk + bsz;
    if (nxt < end && !BLK_ALLOC(nxt)) {
        size_t nsz = BLK_SIZE(nxt);
        bt_free_remove_from_list(nxt);
        bsz += nsz;
    }

    /* Coalesce with previous block if free. */
    if (blk > s_base) {
        size_t pfh = *(size_t *)(blk - FTR);
        if (!(pfh & ALLOC_BIT) && pfh > 0 && pfh <= (size_t)(blk - s_base)) {
            uint8_t *prv = blk - pfh;
            if (!BLK_ALLOC(prv) && BLK_SIZE(prv) == pfh) {
                bt_free_remove_from_list(prv);
                blk = prv;
                bsz += pfh;
            }
        }
    }

    BLK_HDR(blk) = bsz;
    BLK_FTR(blk) = bsz;
    FREE_NEXT(blk) = s_free;
    s_free = blk;
}

void *llgo_bt_malloc(size_t size) {
    uint32_t s = espradio_c3_int_disable();
    void *p = bt_alloc_locked(size);
    espradio_c3_int_restore(s);
    if (!p) {
        extern int printf(const char *, ...);
        printf("[bt] ARENA OOM size=%u\n", (unsigned)size);
    }
    return p;
}

void *llgo_bt_calloc(size_t n, size_t size) {
    size_t total = n * size;
    void *p = llgo_bt_malloc(total);
    if (p) memset(p, 0, total);
    return p;
}

void llgo_bt_free(void *ptr) {
    uint32_t s = espradio_c3_int_disable();
    bt_free_locked(ptr);
    espradio_c3_int_restore(s);
}

void *llgo_bt_realloc(void *ptr, size_t new_size) {
    if (!ptr) return llgo_bt_malloc(new_size);
    if (new_size == 0) {
        llgo_bt_free(ptr);
        return NULL;
    }
    uint32_t s = espradio_c3_int_disable();
    bt_arena_ensure_init();
    uint8_t *blk = PAYLOAD_BLK(ptr);
    size_t old_payload = 0;
    if (blk >= s_base && blk < s_base + s_cap && BLK_ALLOC(blk)) {
        size_t bsz = BLK_SIZE(blk);
        if (bsz > OVERHEAD) old_payload = bsz - OVERHEAD;
    }
    void *np = bt_alloc_locked(new_size);
    if (np && old_payload > 0) {
        memcpy(np, ptr, old_payload < new_size ? old_payload : new_size);
        bt_free_locked(ptr);
    }
    espradio_c3_int_restore(s);
    return np;
}

void llgo_bt_arena_stats(uint32_t *used, uint32_t *cap) {
    uint32_t s = espradio_c3_int_disable();
    bt_arena_ensure_init();
    uint32_t u = 0;
    uint8_t *blk = s_base;
    uint8_t *end = s_base + s_cap;
    while (blk < end) {
        size_t bsz = BLK_SIZE(blk);
        if (bsz == 0 || bsz > (size_t)(end - blk)) break;
        if (BLK_ALLOC(blk)) u += (uint32_t)bsz;
        blk += bsz;
    }
    if (used) *used = u;
    if (cap) *cap = (uint32_t)s_cap;
    espradio_c3_int_restore(s);
}

__attribute__((weak)) uint32_t esp_get_free_heap_size(void) {
    uint32_t used = 0, cap = 0;
    llgo_bt_arena_stats(&used, &cap);
    return cap > used ? (cap - used) : 0u;
}

#endif /* __riscv */
