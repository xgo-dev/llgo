/* Shared BTDM controller + Bluedroid Host lifecycle coordinator.
 *
 * Allows pkg/esp/bt (Classic BT) and pkg/esp/ble (-tags esp.bluedroid) to share
 * a single BTDM controller and single Bluedroid Host instance in any init/deinit
 * order without introducing NimBLE.
 */
#include <stdint.h>
#include <stddef.h>
#include <stdio.h>

#include "soc/soc_caps.h"
#include "sdkconfig.h"
#include "esp_err.h"
#include "esp_bt.h"
#include "esp_bt_main.h"
#include "private/esp_coexist_internal.h"

extern void llgo_bt_start_cpu1(void);
extern coex_adapter_funcs_t g_coex_adapter_funcs;
extern const uint32_t llgo_bluedroid_cfg_hash;

static int32_t s_bd_refcount;
static uint8_t s_cpu1_started;
static uint8_t s_coex_armed;

void llgo_bluedroid_idle(void) {
    __asm__ volatile("wfi");
}

esp_err_t llgo_bluedroid_acquire(void) {
    if (s_bd_refcount > 0) {
        s_bd_refcount++;
        return ESP_OK;
    }

    /* Reference llgo_bluedroid_cfg_hash so stale/missing libbluedroid_btdm.a
     * fails loudly at link time. */
    volatile uint32_t cfg_hash = llgo_bluedroid_cfg_hash;
    (void)cfg_hash;

    if (!s_cpu1_started) {
        llgo_bt_start_cpu1();
        s_cpu1_started = 1;
    }

    if (!s_coex_armed) {
        (void)esp_coex_adapter_register(&g_coex_adapter_funcs);
        (void)coex_pre_init();
        (void)coex_init();
        s_coex_armed = 1;
    }

    esp_err_t err;
    esp_bt_controller_config_t cfg = BT_CONTROLLER_INIT_CONFIG_DEFAULT();
    err = esp_bt_controller_init(&cfg);
    if (err != ESP_OK && err != ESP_ERR_INVALID_STATE) {
        printf("bluedroid: controller_init failed=%d\n", (int)err);
        return err;
    }

    err = esp_bt_controller_enable(ESP_BT_MODE_BTDM);
    if (err != ESP_OK && err != ESP_ERR_INVALID_STATE) {
        printf("bluedroid: controller_enable(BTDM) failed=%d\n", (int)err);
        esp_bt_controller_deinit();
        return err;
    }

    err = esp_bluedroid_init();
    if (err != ESP_OK && err != ESP_ERR_INVALID_STATE) {
        printf("bluedroid: esp_bluedroid_init failed=%d\n", (int)err);
        esp_bt_controller_disable();
        esp_bt_controller_deinit();
        return err;
    }

    err = esp_bluedroid_enable();
    if (err != ESP_OK && err != ESP_ERR_INVALID_STATE) {
        printf("bluedroid: esp_bluedroid_enable failed=%d\n", (int)err);
        esp_bluedroid_deinit();
        esp_bt_controller_disable();
        esp_bt_controller_deinit();
        return err;
    }

    s_bd_refcount = 1;
    return ESP_OK;
}

esp_err_t llgo_bluedroid_release(void) {
    if (s_bd_refcount <= 0) {
        return ESP_OK;
    }
    s_bd_refcount--;
    if (s_bd_refcount > 0) {
        return ESP_OK;
    }
    esp_err_t first = ESP_OK;
    esp_err_t e;
    if ((e = esp_bluedroid_disable()) != ESP_OK && first == ESP_OK) first = e;
    if ((e = esp_bluedroid_deinit()) != ESP_OK && first == ESP_OK) first = e;
    if ((e = esp_bt_controller_disable()) != ESP_OK && first == ESP_OK) first = e;
    if ((e = esp_bt_controller_deinit()) != ESP_OK && first == ESP_OK) first = e;
    return first;
}

int32_t llgo_bluedroid_refcount(void) {
    return s_bd_refcount;
}
