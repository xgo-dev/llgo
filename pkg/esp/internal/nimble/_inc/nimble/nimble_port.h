#ifndef _NIMBLE_PORT_H_
#define _NIMBLE_PORT_H_

#include "esp_err.h"
#include "nimble/nimble_npl.h"

#ifdef __cplusplus
extern "C" {
#endif

esp_err_t nimble_port_init(void);
esp_err_t nimble_port_deinit(void);
void nimble_port_run(void);
int nimble_port_stop(void);
struct ble_npl_eventq *nimble_port_get_dflt_eventq(void);

#ifdef __cplusplus
}
#endif

#endif /* _NIMBLE_PORT_H_ */
