#ifndef _ESP_HEAP_CAPS_H_
#define _ESP_HEAP_CAPS_H_

#include <stddef.h>
#include <stdint.h>

#define MALLOC_CAP_EXEC      (1u << 0)
#define MALLOC_CAP_32BIT     (1u << 1)
#define MALLOC_CAP_8BIT      (1u << 2)
#define MALLOC_CAP_DMA       (1u << 3)
#define MALLOC_CAP_SPIRAM    (1u << 10)
#define MALLOC_CAP_INTERNAL  (1u << 11)
#define MALLOC_CAP_DEFAULT   (1u << 12)

extern void *llgo_bt_malloc(size_t size);
extern void *llgo_bt_calloc(size_t n, size_t size);
extern void llgo_bt_free(void *ptr);

static inline void *heap_caps_malloc(size_t size, uint32_t caps) {
    (void)caps;
    return llgo_bt_malloc(size);
}
static inline void *heap_caps_calloc(size_t n, size_t size, uint32_t caps) {
    (void)caps;
    return llgo_bt_calloc(n, size);
}
static inline void heap_caps_free(void *ptr) {
    llgo_bt_free(ptr);
}

#endif
