/* FreeRTOSConfig.h shim - the config constants the shimmed types reference.
 * Everything real routes through the OSAL exports; only the numbers the
 * vendored headers compute priorities from exist here. */
#ifndef FREERTOS_CONFIG_SHIM_H
#define FREERTOS_CONFIG_SHIM_H
#define configMAX_PRIORITIES 25
#define configTICK_RATE_HZ   1000
#endif
