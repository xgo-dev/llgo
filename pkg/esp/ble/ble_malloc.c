//go:build llgo && baremetal && esp32s31

#if defined(LLGO_TARGET_ESP32S31)

#include <stddef.h>
#include <stdint.h>

/* Bluedroid's classic/BLE host calls plain malloc/calloc/realloc/free from
 * the closed archives. The dev bare-metal runtime has no GC-heap malloc
 * wrappers, so newlib would send those requests through the 4 KiB _sbrk
 * guard and fail during BREDR init. Route them through the shared OSAL
 * allocator instead (its general arena prefers PSRAM); the wrapper is weak
 * so pkg/esp/bt can provide the same fallback when both stacks are linked. */
extern void *llgo_osal_blob_malloc(size_t size);
extern void *llgo_osal_blob_calloc(size_t n, size_t size);
extern void *llgo_osal_blob_realloc(void *ptr, size_t size);
extern void llgo_osal_blob_free(void *ptr);

__attribute__((weak)) void *__wrap_malloc(size_t size) {
    return llgo_osal_blob_malloc(size);
}

__attribute__((weak)) void *__wrap_calloc(size_t n, size_t size) {
    return llgo_osal_blob_calloc(n, size);
}

__attribute__((weak)) void *__wrap_realloc(void *ptr, size_t size) {
    return llgo_osal_blob_realloc(ptr, size);
}

__attribute__((weak)) void __wrap_free(void *ptr) {
    llgo_osal_blob_free(ptr);
}

#endif /* LLGO_TARGET_ESP32S31 */
