/* driver/gpio.h shim: types only (ble_log_spi_out.h names GPIO numbers; the
 * SPI-out log path is config-off in this build). */
#ifndef DRIVER_GPIO_SHIM_H
#define DRIVER_GPIO_SHIM_H
#include "esp_err.h"
typedef int gpio_num_t;
#endif
