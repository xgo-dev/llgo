//go:build llgo && baremetal && esp32s31

#if defined(__riscv) && defined(ESPRADIO_S31)
/* Small dev-bridge symbols needed by the shared radio Go layer and the
 * widened lwIP package. The verified S31 WiFi/OSAL glue supplies the real
 * implementations; these only adapt names/entry points. */
#include <stddef.h>
#include <stdint.h>

extern int32_t esp_wifi_connect_internal(void);
extern void *llgo_osal_arena_malloc_pub(size_t req);
extern void llgo_osal_arena_free_pub(void *ptr);

int32_t espradio_c3_wifi_connect_internal(void)
{
    return esp_wifi_connect_internal();
}

void *espradio_arena_alloc(size_t size)
{
    return llgo_osal_arena_malloc_pub(size);
}

void espradio_arena_free(void *ptr)
{
    llgo_osal_arena_free_pub(ptr);
}
#endif
