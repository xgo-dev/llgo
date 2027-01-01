//go:build llgo && baremetal && esp32s31

#if defined(LLGO_TARGET_ESP32S31)

#include <stddef.h>
#include <stdint.h>

/* Bluedroid classic profiles also allocate through plain newlib malloc in the
 * closed archives. Route those calls to the shared OSAL allocator (PSRAM-first
 * general arena) instead of the 4 KiB _sbrk guard. Weak so pkg/esp/ble can
 * provide the same fallback when both stacks are linked. */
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
