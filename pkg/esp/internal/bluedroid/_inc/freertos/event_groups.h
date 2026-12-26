/* FreeRTOS event_groups.h shim - prototypes for the freertos_shim.c
 * implementations (btc_spp.c's TX slot bitmap is the classic user). */
#ifndef FREERTOS_EVENT_GROUPS_SHIM_H
#define FREERTOS_EVENT_GROUPS_SHIM_H
#include "FreeRTOS.h"

EventGroupHandle_t xEventGroupCreate(void);
void vEventGroupDelete(EventGroupHandle_t g);
EventBits_t xEventGroupSetBits(EventGroupHandle_t g, EventBits_t bits);
EventBits_t xEventGroupClearBits(EventGroupHandle_t g, EventBits_t bits);
EventBits_t xEventGroupWaitBits(EventGroupHandle_t g, EventBits_t bits, BaseType_t clearOnExit,
                                BaseType_t waitForAllBits, TickType_t ticks);

#endif
