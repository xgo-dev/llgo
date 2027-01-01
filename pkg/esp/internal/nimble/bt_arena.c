//go:build llgo && baremetal && (esp32c3flash || esp32s3)

#if defined(__riscv) || defined(__XTENSA__)
/* ESP32-C3 BLE heap: share the radio arena with WiFi.
 *
 * The C3 controller/NimBLE objects live in static/ROM tables the Go collector
 * cannot see, so they must come from the non-GC radio arena rather than the Go
 * heap.  Reusing the existing radio pool removes the separate 32 KiB BT arena
 * reservation when BLE is the only radio user; when WiFi is also enabled both
 * stacks share the same pool (radio's arena is locked against interrupts).
 */

#include <stdint.h>
#include <stddef.h>

extern void *espradio_arena_alloc(size_t size);
extern void *espradio_arena_calloc(size_t n, size_t size);
extern void *espradio_arena_realloc(void *ptr, size_t new_size);
extern void espradio_arena_free(void *ptr);
extern void espradio_arena_stats(uint32_t *used, uint32_t *capacity);

void *llgo_bt_malloc(size_t size) { return espradio_arena_alloc(size); }
void *llgo_bt_calloc(size_t n, size_t size) { return espradio_arena_calloc(n, size); }
void *llgo_bt_realloc(void *ptr, size_t new_size) { return espradio_arena_realloc(ptr, new_size); }
void llgo_bt_free(void *ptr) { espradio_arena_free(ptr); }

void llgo_bt_arena_stats(uint32_t *used, uint32_t *cap) {
    espradio_arena_stats(used, cap);
}

__attribute__((weak)) uint32_t esp_get_free_heap_size(void) {
    uint32_t used = 0, cap = 0;
    espradio_arena_stats(&used, &cap);
    return cap > used ? (cap - used) : 0u;
}
#endif
