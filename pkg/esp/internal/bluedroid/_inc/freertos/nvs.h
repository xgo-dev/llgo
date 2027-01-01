/* nvs.h shim: names + handle type the compiled set references (btc_config
 * via common/osi/config.c); the functions live in bt_stack.c and report
 * not-initialized so the stack keeps an in-memory config. */
#ifndef NVS_SHIM_H
#define NVS_SHIM_H
#include <stddef.h>
#include <stdint.h>

#define NVS_NS_NAME_MAX_SIZE 16
#define NVS_KEY_NAME_MAX_SIZE 16
typedef uint32_t nvs_handle_t;
#define ESP_ERR_NVS_NOT_INITIALIZED 0x1101
#define ESP_ERR_NVS_NOT_FOUND 0x1102
#define ESP_ERR_NVS_INVALID_HANDLE 0x1103
#define ESP_ERR_NVS_NO_FREE_PAGES 0x110D
#define ESP_ERR_NVS_NEW_VERSION_FOUND 0x1110
#define NVS_READWRITE 1
#define NVS_READONLY 0

int nvs_open(const char *name, unsigned int open_mode, nvs_handle_t *out_handle);
void nvs_close(nvs_handle_t handle);
int nvs_commit(nvs_handle_t handle);
int nvs_get_blob(nvs_handle_t handle, const char *key, void *out_value, size_t *length);
int nvs_set_blob(nvs_handle_t handle, const char *key, const void *value, size_t length);
int nvs_erase_key(nvs_handle_t handle, const char *key);
int nvs_erase_all(nvs_handle_t handle);
#endif
