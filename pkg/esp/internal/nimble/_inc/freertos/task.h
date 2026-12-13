#ifndef _FREERTOS_TASK_H_
#define _FREERTOS_TASK_H_

#include "freertos/FreeRTOS.h"

typedef void *TaskHandle_t;
extern void vTaskDelay(uint32_t ticks);

#endif
