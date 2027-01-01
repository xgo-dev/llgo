//go:build llgo && baremetal && esp32s31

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

/* SRAM-profile fallbacks. llgo_psram_heap_start and llgo_bt_stage_probe are
 * defined strong in targets/device/esp/esp32s31-psram.c, an extra-file only
 * the flash/PSRAM targets carry; the SRAM profiles (esp32s31-f-basic, the
 * BT emulator profile) link the BT packages without that file. The weak
 * definitions keep those links whole: the PSRAM heap start reads 0 (no
 * PSRAM heap exists on an SRAM profile), and the stage probe idles - the
 * same shape as its strong definition whenever no probe buffer is armed. */
__attribute__((weak)) uintptr_t llgo_psram_heap_start(void) {
    return 0;
}

__attribute__((weak)) void llgo_bt_stage_probe(int stage) {
    (void)stage;
}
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

/* Scheduler run-queue lock: the blob's host-side tasks run on the second
 * hart and ready parked fibers through osal sem/mutex/queue primitives
 * (the crash dumps show llgo_osal_semphr_give executing there), which
 * pushes to the fiber run queue concurrently with CPU0's scheduler. The
 * intrusive FIFO has no synchronization of its own, so every push/pop
 * takes this hardware spinlock. Masking the local interrupt keeps a
 * same-hart ISR from spinning against the interrupted holder; the aq/rl
 * bits order the two harts. */
static volatile uint32_t s_fiber_runq_lock;
static inline uint32_t fiber_runq_hart(void)
{
    uintptr_t m;
    __asm__ volatile("csrr %0, mhartid" : "=r"(m) :: "memory");
    return (uint32_t)m;
}

void llgo_fiber_runq_lock(void)
{
    uint32_t hart = fiber_runq_hart();
    uint32_t old;
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(old) :: "memory");
    for (;;) {
        uint32_t got;
        __asm__ volatile("amoswap.w.aq %0, %1, (%2)"
                         : "=r"(got)
                         : "r"(hart), "r"(&s_fiber_runq_lock)
                         : "memory");
        if (got == 0) {
            return;
        }
    }
}

void llgo_fiber_runq_unlock(void)
{
    __asm__ volatile("amoswap.w.rl zero, zero, (%0)"
                     :: "r"(&s_fiber_runq_lock)
                     : "memory");
    __asm__ volatile("csrsi mstatus, 8" ::: "memory");
}

uint32_t llgo_osal_current_hart(void)
{
    return fiber_runq_hart();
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
    /* REGULATOR0 raw writes are a proven wedge in BOTH positions tried
     * (mid-radio t37/t38, pre-phy t45): the dig_dbias_init pulse needs
     * the full pmu_init context (bias/icg/sleep sequence) around it. The
     * regulator port must go through a complete pmu_init port. */
    if (!s_cpu1_started) {
        llgo_bt_start_cpu1();
        s_cpu1_started = 1;
    }
    llgo_bt_stage_probe(1); /* cpu1 released */

    /* Shared radio bring-up order: the modem clock step runs first, before
     * coex and the controller init (same position as espradio_s31_wifi_init
     * takes; a BT-only build has no WiFi blob to do it). The CLIC table
     * install stays after esp_bt_controller_init - its ROM helper re-points
     * mtvec, so an earlier table would be discarded. */
    {
        extern void llgo_osal_radio_clock_preinit(void);
        llgo_osal_radio_clock_preinit();
    }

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
    /* v6.1.1 closed-controller config: the exact BT_CONTROLLER_INIT_CONFIG_DEFAULT()
     * bytes the IDF SPP reference build runs with (BTDM + BLE + 8 ACL conn),
     * resolved with the reference sdkconfig. The v6.1.1 controller validates
     * magic words and reads mempool sizes from this structure, so the
     * master-tree esp_bt.h shape cannot be used to build it here. */
    /* NOT const: the controller treats the config as read-write (it patches
 * fields during init); const would place it in the flash-mapped rodata
 * and fault on the first store. */
static unsigned char llgo_v611_ctrl_cfg[192] = {
        0x29, 0x10, 0x24, 0x20, 0x04, 0x00, 0x1e, 0x00, 0x08, 0x00, 0x05, 0x01,
        0x14, 0x00, 0x14, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
        0x00, 0x7d, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x3c, 0x00, 0x02, 0x00,
        0xb8, 0x0b, 0x10, 0x00, 0x78, 0x01, 0xf6, 0x01, 0x54, 0x03, 0x72, 0x06,
        0x01, 0x00, 0x00, 0x00, 0x40, 0x9c, 0x00, 0x00, 0x03, 0x00, 0x0c, 0x00,
        0x05, 0x02, 0x0a, 0x00, 0x01, 0x01, 0x01, 0x00, 0x72, 0x06, 0x00, 0x10,
        0x17, 0x00, 0x00, 0x00, 0x00, 0xce, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00,
        0x28, 0x00, 0x00, 0x01, 0x00, 0x9c, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
        0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
        0xa5, 0xa5, 0x5a, 0x5a, 0x27, 0x03, 0x25, 0x20, 0x00, 0x00, 0x00, 0xce,
        0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
        0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xf3, 0x04, 0x00, 0x04,
        0x04, 0x04, 0x00, 0x00, 0x00, 0x04, 0x00, 0x06, 0x00, 0x00, 0x20, 0x00,
        0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xa5, 0xa5, 0x5a, 0x5a,
        0x27, 0x01, 0x26, 0x20, 0x00, 0x10, 0x17, 0x00,
        /* btdm.hci_cmd_num raised 5 -> 40: the reference sdkconfig sizes
         * the controller's HCI command buffers for the IDF task cadence,
         * and five buffers cannot cover a baremetal bring-up that issues
         * name + scan enable + SPP profile registration while earlier
         * commands are still pending - the transport command pool ran
         * empty and the first allocate-on-empty assert killed the boot. */
        0x28, 0x05, 0x00, 0x00,
        0x03, 0x00, 0x00, 0x00, 0xa5, 0xa5, 0x5a, 0x5a, 0x00, 0x00, 0x00, 0x00,
    };
    err = esp_bt_controller_init((esp_bt_controller_config_t *)llgo_v611_ctrl_cfg);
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
    /* NOTE: rewiring the runtime gate handover (force_on=0 + POWER_ST/
     * CONF1 to the reference values) here regresses the enable path - with
     * it wired the esp_bluedroid_enable future never completes; the
     * bring-up gate superset stays and the full chain runs through adv
     * rc=0. */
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

    /* esp_bluedroid_enable is queued to the BTC task and returns before
     * the host stacks finish enabling; a profile init racing that window
     * sends its first HCI command into a transport whose buffer pools do
     * not exist yet (btdm_hci_trans_buf_alloc NULL, command dropped) and
     * SPP bring-up dies on hci_driver_vhci_host_tx's assert. Wait for the
     * host status to settle on BLUEDROID_ENABLED before declaring the
     * stack acquired (5 s bound; the enable itself has completed its own
     * error paths above). */
    extern void ets_delay_us(unsigned);
    for (int i = 0; i < 500; i++) {
        if (esp_bluedroid_get_status() == ESP_BLUEDROID_STATUS_ENABLED) {
            break;
        }
        ets_delay_us(10000);
    }
    /* The status flips one BTC-task beat before the HCI transport buffer
     * pools settle (observed: a profile init issued immediately after the
     * flip still hit btdm_hci_trans_buf_alloc NULL); give the pools a
     * bounded settle window. */
    ets_delay_us(2000000);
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
