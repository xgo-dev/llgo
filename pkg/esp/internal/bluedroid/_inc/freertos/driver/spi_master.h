/* driver/spi_master.h shim: types only (ble_log_spi_out.h names the SPI
 * host/device handles; the SPI-out log path is config-off in this build). */
#ifndef DRIVER_SPI_MASTER_SHIM_H
#define DRIVER_SPI_MASTER_SHIM_H
#include <stdint.h>
#include <stddef.h>
#include "esp_err.h"

typedef struct spi_host_t *spi_host_device_t;
typedef struct spi_device_t *spi_device_handle_t;
#define SPI_HOST 1
#define HSPI_HOST 2

#endif
