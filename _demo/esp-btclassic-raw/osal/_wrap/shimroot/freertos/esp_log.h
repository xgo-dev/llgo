/* esp_log shim: bare-metal console output. Every BT log line goes to
 * ets_printf-style stdout; ESP_LOG_ERROR/WARN/INFO are the levels the
 * classic sdkconfig bakes on (CONFIG_BT_LOG_*_TRACE_LEVEL_WARNING), debug
 * and verbose compile out like IDF's default build. */
#ifndef ESP_LOG_SHIM_H
#define ESP_LOG_SHIM_H
#include <stdint.h>
#define ESP_LOG_NONE 0
#define ESP_LOG_ERROR 1
#define ESP_LOG_WARN 2
#define ESP_LOG_INFO 3
#define ESP_LOG_DEBUG 4
#define ESP_LOG_VERBOSE 5
typedef int esp_log_level_t;
void llgo_bt_ets_printf(const char *fmt, ...) __attribute__((format(printf, 1, 2)));
#define ESP_LOGE(tag, fmt, ...) llgo_bt_ets_printf("E %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_LOGW(tag, fmt, ...) llgo_bt_ets_printf("W %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_LOGI(tag, fmt, ...) llgo_bt_ets_printf("I %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_LOGD(tag, fmt, ...) ((void)sizeof(tag))
#define ESP_LOGV(tag, fmt, ...) ((void)sizeof(tag))
#define ESP_EARLY_LOGE(tag, fmt, ...) llgo_bt_ets_printf("E %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_EARLY_LOGW(tag, fmt, ...) llgo_bt_ets_printf("W %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_EARLY_LOGI(tag, fmt, ...) llgo_bt_ets_printf("I %s: " fmt "\n", tag, ##__VA_ARGS__)
#define ESP_LOG_LEVEL(level, tag, fmt, ...) ((void)(level))
/* the BT stack's routed log entry (BT_PRINT_x): the format string already
 * carries IDF's level/color prefix, so print it verbatim - bring-up needs
 * the BTC/RFCOMM traces (credits, data cb) the level macros gate on. */
void llgo_bt_esp_log_write(unsigned int level, const char *tag, const char *fmt, ...)
    __attribute__((format(printf, 3, 4)));
#define esp_log_write(l, tag, fmt, ...) llgo_bt_esp_log_write(l, tag, fmt, ##__VA_ARGS__)
#define esp_log_timestamp() ((uint32_t)0)
#define esp_log_early_timestamp() ((uint32_t)0)
#define LOG_LOCAL_LEVEL ESP_LOG_INFO
#define ESP_LOG_LEVEL_LOCAL(level, tag, fmt, ...) \
    llgo_bt_ets_printf("%s: " fmt "\n", tag, ##__VA_ARGS__)

/* IDF's routed-log format prefix (bt_common.h's BT_PRINTx pass it as the
 * format argument): level letter + timestamp + tag + the caller's format. */
#include <inttypes.h>
#define LOG_RESET_COLOR
#define LOG_COLOR_E
#define LOG_COLOR_W
#define LOG_COLOR_I
#define LOG_COLOR_D
#define LOG_COLOR_V
#define LOG_FORMAT(letter, format)  #letter " (%" PRIu32 ") %s: " format "\n"
#endif
