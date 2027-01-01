#ifndef _FREERTOS_H_
#define _FREERTOS_H_

#include <stdint.h>
#include <stddef.h>

typedef uint32_t TickType_t;
typedef int32_t  BaseType_t;
typedef uint32_t UBaseType_t;

#define pdTRUE  1
#define pdFALSE 0
#define pdPASS  1
#define pdFAIL  0
#define portMAX_DELAY 0xFFFFFFFFu
#define portTICK_PERIOD_MS 10u
#define configMAX_PRIORITIES 25
#define pdMS_TO_TICKS(ms) ((TickType_t)(((uint32_t)(ms) + portTICK_PERIOD_MS - 1u) / portTICK_PERIOD_MS))

typedef struct {
    uint32_t saved;
} portMUX_TYPE;

#define portMUX_INITIALIZER_UNLOCKED { 0u }

extern uint32_t espradio_c3_int_disable(void);
extern void espradio_c3_int_restore(uint32_t prev);

static inline void taskENTER_CRITICAL(portMUX_TYPE *mux) {
    uint32_t prev = espradio_c3_int_disable();
    if (mux) mux->saved = prev;
}

static inline void taskEXIT_CRITICAL(portMUX_TYPE *mux) {
    uint32_t prev = mux ? mux->saved : 1u;
    espradio_c3_int_restore(prev);
}

#endif
