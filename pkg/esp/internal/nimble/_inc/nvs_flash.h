#ifndef _NVS_FLASH_H_
#define _NVS_FLASH_H_

#include "esp_err.h"

#define ESP_ERR_NVS_NO_FREE_PAGES     0x110D
#define ESP_ERR_NVS_NEW_VERSION_FOUND 0x1110

/* Implemented by pkg/esp/nvs on baremetal (//export nvs_flash_init). */
esp_err_t nvs_flash_init(void);
esp_err_t nvs_flash_erase(void);

#endif
