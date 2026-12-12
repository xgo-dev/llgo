/* nvs_flash.h shim: no NVS partition in this build. bta_gattc_co.c (BLE
 * cache, config-dead) includes it; the init stub reports not-initialized so
 * any stray call path fails the way the NVS shim does. */
#ifndef NVS_FLASH_SHIM_H
#define NVS_FLASH_SHIM_H
#include "esp_err.h"
#define ESP_ERR_NVS_NOT_INITIALIZED 0x1101
int nvs_flash_init(void);
int nvs_flash_deinit(void);
#endif
