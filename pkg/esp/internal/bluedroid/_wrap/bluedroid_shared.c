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
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"

extern void llgo_osal_intr_init(void);
extern void llgo_bt_start_cpu1(void);
extern void llgo_bt_stage_probe(int stage); /* BT bring-up PSRAM probe hook */
extern coex_adapter_funcs_t g_coex_adapter_funcs;
extern const uint32_t llgo_bluedroid_cfg_hash;

static int32_t s_bd_refcount;
static uint8_t s_intr_inited;
static uint8_t s_cpu1_started;
static uint8_t s_coex_armed;
static SemaphoreHandle_t s_bd_mu;

static void bd_lock(void) {
    if (s_bd_mu == NULL) {
        s_bd_mu = xSemaphoreCreateMutex();
    }
    if (s_bd_mu != NULL) {
        xSemaphoreTake(s_bd_mu, portMAX_DELAY);
    }
}

static void bd_unlock(void) {
    if (s_bd_mu != NULL) {
        xSemaphoreGive(s_bd_mu);
    }
}

void llgo_bluedroid_idle(void) {
    /* On esp-emu (eFuse MAC words == 0 or emulator test prefix 24:0a:c4:00:00:xx),
     * wfi yields to the emulator's virtual HCI controller. On real silicon without
     * a periodic timer IRQ, wfi would stall the cooperative Go scheduler forever. */
    uint32_t mac0 = *(volatile uint32_t *)0x20715050u;
    uint32_t mac1 = *(volatile uint32_t *)0x20715054u;
    if ((mac0 | (mac1 & 0xFFFFu)) == 0 ||
        ((mac1 & 0xFFFFu) == 0x240au && (mac0 >> 8) == 0xc40000u)) {
        __asm__ volatile("wfi");
    }
}

esp_err_t llgo_bluedroid_acquire(void) {
    bd_lock();
    if (s_bd_refcount > 0) {
        s_bd_refcount++;
        bd_unlock();
        return ESP_OK;
    }

    /* Reference llgo_bluedroid_cfg_hash so stale/missing libbluedroid_btdm.a
     * fails loudly at link time. */
    volatile uint32_t cfg_hash = llgo_bluedroid_cfg_hash;
    (void)cfg_hash;

    llgo_bt_stage_probe(0); /* acquire entry */
    if (!s_cpu1_started) {
        llgo_bt_start_cpu1();
        s_cpu1_started = 1;
    }
    llgo_bt_stage_probe(1); /* cpu1 released */

    if (!s_coex_armed) {
        (void)esp_coex_adapter_register(&g_coex_adapter_funcs);
        (void)coex_pre_init();
        (void)coex_init();
        /* Publish the PTI table pointer the ROM slot holds. The BB's power/
         * time-grant loop reads coex_pti_tab_ptr through this fixed slot; a
         * null/stale value leaves the baseband waiting for a grant - the
         * radio scheduler never starts (esp-radio's btdm2 sets this same
         * pointer explicitly for the S31). */
        {
            extern uint8_t coex_pti_tab[];
            extern uint32_t coex_pti_tab_ptr;
            coex_pti_tab_ptr = (uint32_t)(uintptr_t)coex_pti_tab;
        }
        s_coex_armed = 1;
    }
    llgo_bt_stage_probe(2); /* coex armed */

    esp_err_t err;
    esp_bt_controller_config_t cfg = BT_CONTROLLER_INIT_CONFIG_DEFAULT();
    /* The orca EMS/tlsf pool is sized 1024*(max_acl_conn+2) = 4 KB with the
     * two-connection default; BTDM (BLE+BREDR) brings both stacks up from
     * that same pool and exhausts it before the first over-the-air
     * procedure, killing the radio scheduler (orca EMS calloc assert,
     * co_sys.c:711). Eight connections give the pool 10 KB. */
    cfg.bredr.max_acl_conn = 8;
    /* Controller sleep is off: the first modem-sleep entry (~55 s into a
       scan window) kills both the BT radio and the USB-Serial-JTAG PHY in
       the same power-domain transition - the console goes silent and the
       peer loses the device while the Go scheduler keeps spinning. */
    cfg.btdm.sleep_en = 0;
    err = esp_bt_controller_init(&cfg);
    if (err != ESP_OK && err != ESP_ERR_INVALID_STATE) {
        printf("bluedroid: controller_init failed=%d\n", (int)err);
        bd_unlock();
        return err;
    }

    llgo_bt_stage_probe(3); /* controller_init done */
    if (!s_intr_inited) {
        llgo_osal_intr_init();
        s_intr_inited = 1;
    }
    llgo_bt_stage_probe(4); /* intr matrix wired */

    /* ESP_BT_MODE_BTDM: the S31 Bluedroid stack is dual-mode (Classic SPP +
 * BLE share one BTDM controller). Enabling CLASSIC_BT only leaves the BLE
 * host commanding a controller that never schedules LE - adv start acks
 * never come back. The blob's BTDM_CONTROLLER_MODE_EFF is BTDM. */
    err = esp_bt_controller_enable(ESP_BT_MODE_BTDM);
    if (err != ESP_OK && err != ESP_ERR_INVALID_STATE) {
        printf("bluedroid: controller_enable(BTDM) failed=%d\n", (int)err);
        esp_bt_controller_deinit();
        bd_unlock();
        return err;
    }
    llgo_bt_stage_probe(5); /* controller_enable(BTDM) done */
    err = esp_bluedroid_init();
    if (err != ESP_OK && err != ESP_ERR_INVALID_STATE) {
        printf("bluedroid: esp_bluedroid_init failed=%d\n", (int)err);
        esp_bt_controller_disable();
        esp_bt_controller_deinit();
        bd_unlock();
        return err;
    }

    llgo_bt_stage_probe(6); /* bluedroid_init done */
    err = esp_bluedroid_enable();
    if (err != ESP_OK && err != ESP_ERR_INVALID_STATE) {
        printf("bluedroid: esp_bluedroid_enable failed=%d\n", (int)err);
        esp_bluedroid_deinit();
        esp_bt_controller_disable();
        esp_bt_controller_deinit();
        bd_unlock();
        return err;
    }

    llgo_bt_stage_probe(7); /* bluedroid_enable done */
    s_bd_refcount = 1;
    bd_unlock();
    return ESP_OK;
}

esp_err_t llgo_bluedroid_release(void) {
    bd_lock();
    if (s_bd_refcount <= 0) {
        bd_unlock();
        return ESP_OK;
    }
    if (s_bd_refcount > 1) {
        s_bd_refcount--;
        bd_unlock();
        return ESP_OK;
    }
    esp_err_t first = ESP_OK;
    esp_err_t e;
    if ((e = esp_bluedroid_disable()) != ESP_OK && first == ESP_OK) first = e;
    if ((e = esp_bluedroid_deinit()) != ESP_OK && first == ESP_OK) first = e;
    if ((e = esp_bt_controller_disable()) != ESP_OK && first == ESP_OK) first = e;
    if ((e = esp_bt_controller_deinit()) != ESP_OK && first == ESP_OK) first = e;
    s_bd_refcount = 0;
    bd_unlock();
    return first;
}

int32_t llgo_bluedroid_refcount(void) {
    return s_bd_refcount;
}
