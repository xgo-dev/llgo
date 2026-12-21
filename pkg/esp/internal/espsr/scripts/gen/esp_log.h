/* Bare-metal log shim: the wake-word stack logs through the IDF log
 * machinery, which pulls the whole sdkconfig-configured logging stack.
 * Under llgo the OSAL console already routes printf to the host/UART, so
 * the macros collapse onto printf and the engine stays silent unless it
 * has something to say. */
#ifndef ESP_LOG_SHIM_H
#define ESP_LOG_SHIM_H
#include <stdio.h>
#define ESP_LOGE(tag, fmt, ...) printf("E %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_LOGW(tag, fmt, ...) printf("W %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_LOGI(tag, fmt, ...) printf("I %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_LOGD(tag, fmt, ...) printf("D %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_LOGV(tag, fmt, ...) printf("V %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_LOG_LEVEL(level, tag, fmt, ...) printf("%d %s: " fmt "\n", level, tag, ##__VA_ARGS__)
#define ESP_LOG_LEVEL_LOCAL(level, tag, fmt, ...) printf("%d %s: " fmt "\n", level, tag, ##__VA_ARGS__)
#define ESP_ERROR_CHECK(x) do { (x); } while (0)
#define LOG_LOCAL_LEVEL 3
#define CONFIG_LOG_MAXIMUM_LEVEL 3
#endif
