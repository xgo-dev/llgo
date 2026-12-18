/* heap_caps shim: the bare-metal build has one internal SRAM heap (the
 * newlib allocator the OSAL shares with the blobs), so every capability
 * variant maps onto plain malloc family calls. */
#ifndef HEAP_CAPS_SHIM_H
#define HEAP_CAPS_SHIM_H
#include <stddef.h>
#include <stdlib.h>
#define MALLOC_CAP_8BIT        (1 << 0)
#define MALLOC_CAP_16BIT       (1 << 1)
#define MALLOC_CAP_32BIT       (1 << 2)
#define MALLOC_CAP_EXEC        (1 << 3)
#define MALLOC_CAP_32BIT_EXEC  MALLOC_CAP_EXEC
#define MALLOC_CAP_INTERNAL    (1 << 7)
#define MALLOC_CAP_DMA         (1 << 8)
#define MALLOC_CAP_SPIRAM      (1 << 9)
#define MALLOC_CAP_IRAM_8BIT   (1 << 11)
#define MALLOC_CAP_DEFAULT     (1 << 12)
static inline void *heap_caps_malloc(size_t size, int caps) { (void)caps; return malloc(size); }
static inline void *heap_caps_calloc(size_t n, size_t size, int caps) { (void)caps; return calloc(n, size); }
static inline void *heap_caps_realloc(void *p, size_t size, int caps) { (void)caps; return realloc(p, size); }
static inline void heap_caps_free(void *p) { free(p); }
static inline size_t heap_caps_get_allocated_size(void *p) { (void)p; return 0; }
/* trace-only queries (btc/osi allocator debug paths) */
static inline size_t heap_caps_get_free_size(int caps) { (void)caps; return 128 * 1024; }
static inline size_t heap_caps_get_largest_free_block(int caps) { (void)caps; return 64 * 1024; }
#define heap_caps_malloc_prefer(size, ...) heap_caps_malloc((size), __VA_ARGS__)
#define heap_caps_calloc_prefer(n, size, ...) heap_caps_calloc((n), (size), __VA_ARGS__)
#define heap_caps_realloc_prefer(p, size, ...) heap_caps_realloc((p), (size), __VA_ARGS__)
#endif
