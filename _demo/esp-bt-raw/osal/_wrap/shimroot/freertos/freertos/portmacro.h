/* freertos/portmacro.h shim: the port-level types (high-water-mark
 * bookkeeping only in the classic set - bt_hci_log_insights.c reads
 * uxTaskGetStackHighWaterMark). Single-hart, identity via the OSAL. */
#ifndef FREERTOS_PORTMACRO_SHIM_H
#define FREERTOS_PORTMACRO_SHIM_H
#include "../FreeRTOS.h"

UBaseType_t uxTaskGetStackHighWaterMark(TaskHandle_t h);

#endif
