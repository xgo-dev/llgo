/* ROM cache-op semantics lab for the S31 DCACHE over PSRAM: which
 * suspend/invalidate/writeback sequence preserves dirty PSRAM data.
 * Each case writes a fresh pattern into a heap block, runs ONE cache
 * operation sequence, then scans for the first lost word. */
#include <stdint.h>
#include <stddef.h>

#define ROM_CACHE_INV_ALL        ((int (*)(uint32_t))0x2f8005f8u)
#define ROM_CACHE_WRITEBACK_ALL  ((int (*)(uint32_t))0x2f800600u)
#define ROM_CACHE_WB_INV_ALL     ((int (*)(uint32_t))0x2f800604u)
#define ROM_CACHE_SUSPEND_DC     ((uint32_t (*)(void))0x2f8006b4u)
#define ROM_CACHE_RESUME_DC      ((void (*)(uint32_t))0x2f8006b8u)
#define MAP_DC  (1u << 4)
#define MAP_ALL ((1u << 0) | (1u << 4))

static uint32_t *s_buf;
static uint32_t s_words;

void llgo_cache_lab_set(uintptr_t buf, uint32_t words) {
    s_buf = (uint32_t *)buf;
    s_words = words;
}

static uint32_t pattern(uint32_t i, uint32_t salt) {
    return (i * 0x9E3779B1u) ^ (salt * 0x85EBCA6Bu) ^ 0xC0FFEE00u;
}

/* Writes the pattern (dirty lines exist), then runs the case's sequence. */
int32_t llgo_cache_lab_case(int32_t c, uint32_t salt) {
    for (uint32_t i = 0; i < s_words; i++) {
        s_buf[i] = pattern(i, salt);
    }
    int wb;
    switch (c) {
    case 0: /* control: no cache op */
        break;
    case 1: /* writeback DC-only then suspend/resume */
        wb = ROM_CACHE_WRITEBACK_ALL(MAP_DC);
        { uint32_t a = ROM_CACHE_SUSPEND_DC(); ROM_CACHE_RESUME_DC(a); }
        if (wb != 0) return 0x10000 + (uint32_t)wb;
        break;
    case 2: /* writeback DC+IC0 (the map the driver passed) then suspend/resume */
        wb = ROM_CACHE_WRITEBACK_ALL(MAP_ALL);
        { uint32_t a = ROM_CACHE_SUSPEND_DC(); ROM_CACHE_RESUME_DC(a); }
        if (wb != 0) return 0x20000 + (uint32_t)wb;
        break;
    case 3: /* suspend/resume only */
        { uint32_t a = ROM_CACHE_SUSPEND_DC(); ROM_CACHE_RESUME_DC(a); }
        break;
    case 4: /* invalidate all (the driver's post-write step) */
        ROM_CACHE_INV_ALL(MAP_ALL);
        break;
    case 5: /* writeback DC-only then invalidate all */
        wb = ROM_CACHE_WRITEBACK_ALL(MAP_DC);
        if (wb != 0) return 0x50000 + (uint32_t)wb;
        ROM_CACHE_INV_ALL(MAP_ALL);
        break;
    case 6: /* writeback+invalidate all (single ROM op) */
        wb = ROM_CACHE_WB_INV_ALL(MAP_DC);
        if (wb != 0) return 0x60000 + (uint32_t)wb;
        break;
    default:
        return 0x70000;
    }
    for (uint32_t i = 0; i < s_words; i++) {
        if (s_buf[i] != pattern(i, salt)) {
            return (int32_t)(i + 1); /* 1-based lost-word index */
        }
    }
    return -1; /* fully preserved */
}

uintptr_t llgo_osal_isr_nest_get(void) {
    return 0;
}
