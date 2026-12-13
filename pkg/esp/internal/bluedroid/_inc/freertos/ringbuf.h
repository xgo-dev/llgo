/* freertos/ringbuf.h shim: types only - the byte-ring implementation lives
 * in freertos_shim.c (btc_spp.c's TX path is the only classic user). */
#ifndef FREERTOS_RINGBUF_SHIM_H
#define FREERTOS_RINGBUF_SHIM_H
#include "FreeRTOS.h"

typedef struct ringbuf_def_t *RingbufHandle_t;
#define RINGBUF_TYPE_BYTEBUF 1

RingbufHandle_t xRingbufferCreate(size_t size, int type);
void vRingbufferDelete(RingbufHandle_t rb);
BaseType_t xRingbufferSend(RingbufHandle_t rb, const void *data, size_t len, TickType_t ticks);
void *xRingbufferReceiveUpTo(RingbufHandle_t rb, size_t *item_size, TickType_t ticks, size_t up_to);
void vRingbufferReturnItem(RingbufHandle_t rb, void *item);
void vRingbufferGetInfo(RingbufHandle_t rb, UBaseType_t *free_size, UBaseType_t *read_size,
                        UBaseType_t *write_size, UBaseType_t *acquire_size, UBaseType_t *waiting_size);

#endif
