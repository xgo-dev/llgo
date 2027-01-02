#ifndef _NIMBLE_PORT_FREERTOS_H_
#define _NIMBLE_PORT_FREERTOS_H_

#include "esp_err.h"

#ifdef __cplusplus
extern "C" {
#endif

typedef void (*nimble_host_task_fn_t)(void *param);

esp_err_t nimble_port_freertos_init(nimble_host_task_fn_t host_task_fn);
esp_err_t nimble_port_freertos_deinit(void);

#ifdef __cplusplus
}
#endif

#endif /* _NIMBLE_PORT_FREERTOS_H_ */
