/* Bare-metal glue between llgo-compiled Go code and the ESP-SR WakeNet
 * engine (esp-sr 2.6.2, pure WakeNet path: no AFE, no MultiNet).
 *
 * The engine's compute path runs the S31's PIE coprocessor, which exists on
 * core 1 only. The bare-metal runtime has no FreeRTOS task to pin, so this
 * glue brings core 1 up itself and exposes a work slot: the Go side posts a
 * job (create/detect/destroy) and spins until core 1 acknowledges. Engine
 * calls are milliseconds long and strictly serialized - one poster, one
 * runner - so a flag plus release/acquire ordering is the whole protocol.
 *
 * Model data: the caller reads srmodels.bin into a RAM buffer (the Go
 * side allocates it, so the container lives wherever the runtime puts
 * large blocks) and hands the pointer over; srmodel_load - esp-sr's own
 * container parser, compiled into pkg/esp/internal/espsr - walks it in
 * place. The prebuilt engine resolves model coefficients by name through
 * the static srmodel list that parser fills.
 *
 * Memory: the engine allocates through heap_caps_*; the espsr archive's
 * shim backs those tags with two static pools (internal SRAM + the linker
 * script's .psram_bss window). Nothing here touches the Go GC heap.
 *
 * The whole surface is integer-and-pointer; handles are opaque pointers,
 * states are the enum values of wakenet_state_t (NO_DETECT 0, DETECTED 1,
 * CHANNEL_VERIFIED -1).
 */

#include <stdint.h>
#include <stddef.h>
#include <stdio.h>
#include <string.h>

/* ---- core 1 bring-up (mirrors IDF start_other_core; see bluedroid
 * cpu1.c for the register map notes) ---- */

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

#define HP_SYS_CLKRST_HPCORE1_CTRL0   0x20587020u
#define HP_SYS_REG_CORE1_CLIC_CLK_EN  (1u << 0)
#define HP_SYS_REG_CORE1_CPU_CLK_EN   (1u << 1)
#define HP_SYS_REG_CORE1_GLOBAL_RST_EN (1u << 2)

#define PMU_CPU_STALL_SW              0x207041ECu
#define PMU_HPCORE1_SW_STALL_CODE_S   16
#define PMU_HPCORE1_SW_STALL_CODE_M   (0xFFu << PMU_HPCORE1_SW_STALL_CODE_S)

#define HP_SYS_CPU_CORESTALLED_ST     0x20586064u
#define HP_SYS_REG_CORE1_CORESTALLED_ST (1u << 1)

extern void ets_set_appcpu_boot_addr(uint32_t addr);

void wn_cpu1_entry(void);

uint32_t s_wn_cpu1_stack[4096] __attribute__((aligned(16), section(".data")));

/* The work slot. s_job_fn is written by core 0, read by core 1; the
 * sequence counters hand the baton (0 = idle). */
void (*s_job_fn)(void);
volatile uint32_t s_job_seq;   /* core 0 increments after posting */
volatile uint32_t s_job_done;  /* core 1 increments after running */
volatile uint32_t s_cpu1_up;

__asm__(
    ".section .data,\"aw\",@progbits\n"
    ".globl wn_cpu1_entry\n"
    ".type wn_cpu1_entry,@function\n"
    "wn_cpu1_entry:\n"
    "  la gp, __global_pointer$\n"
    /* Core 1 starts with a reset PMA table (the boot ROM only programs core
     * 0), so the PSRAM window must be opened here: entry 0 = NAPOT over
     * 0x50000000..0x54000000 (64 MiB), RWX, unlocked. */
    "  li t0, 0x147fffff\n"
    "  csrw 0xbd0, t0\n"
    "  li t0, 0xc000001d\n"
    "  csrw 0xbc0, t0\n"
    "  la sp, s_wn_cpu1_stack\n"
    "  li t0, 16384\n"
    "  add sp, sp, t0\n"
    "  csrsi mstatus, 8\n"
    "1:\n"
    "  la a4, s_job_seq\n"
    "  lw a4, 0(a4)\n"
    "  la a5, s_job_done\n"
    "  lw a5, 0(a5)\n"
    "  beq a4, a5, 1b\n"
    "  fence iorw, iorw\n"
    "  la a5, s_job_fn\n"
    "  lw a5, 0(a5)\n"
    "  jalr a5\n"
    "  fence iorw, iorw\n"
    "  la a6, s_job_done\n"
    "  lw a7, 0(a6)\n"
    "  addi a7, a7, 1\n"
    "  sw a7, 0(a6)\n"
    "  j 1b\n"
    ".size wn_cpu1_entry, . - wn_cpu1_entry\n"
    ".previous\n");

int32_t llgo_wn_boot_cpu1(void) {
    if (s_cpu1_up) {
        return 0;
    }
    uint32_t v = REG32(PMU_CPU_STALL_SW);
    v = (v & ~PMU_HPCORE1_SW_STALL_CODE_M) | (0xFFu << PMU_HPCORE1_SW_STALL_CODE_S);
    REG32(PMU_CPU_STALL_SW) = v;
    while (REG32(HP_SYS_CPU_CORESTALLED_ST) & HP_SYS_REG_CORE1_CORESTALLED_ST) {
    }
    v = REG32(HP_SYS_CLKRST_HPCORE1_CTRL0);
    v |= HP_SYS_REG_CORE1_CPU_CLK_EN | HP_SYS_REG_CORE1_CLIC_CLK_EN;
    v &= ~HP_SYS_REG_CORE1_GLOBAL_RST_EN;
    REG32(HP_SYS_CLKRST_HPCORE1_CTRL0) = v;
    ets_set_appcpu_boot_addr((uint32_t)wn_cpu1_entry);
    s_cpu1_up = 1;
    return 0;
}

/* Run fn through the core-1 work slot. The PIE coprocessor (the wakenet
 * kernels' AI instructions) exists on core 1 only - CSR 0x7F2 reads back
 * 0 and the instructions trap as illegal on core 0 - so every engine
 * call is posted to core 1. */
static int32_t wn_run_on_core1_slot(void (*fn)(void)) {
    if (!s_cpu1_up) {
        return -1;
    }
    s_job_fn = fn;
    __asm__ volatile ("fence iorw, iorw" ::: "memory");
    uint32_t seq = s_job_seq + 1;
    s_job_seq = seq;
    uint32_t spins = 0;
    while ((volatile uint32_t)s_job_done != seq) {
        spins++;
        if (spins > 800000000u) { /* ~10 s at 400 MHz: engine wedged */
            return -2;
        }
    }
    return 0;
}

static int32_t wn_run_on_core1(void (*fn)(void)) {
    return wn_run_on_core1_slot(fn);
}

/* ---- model list + engine ---- */

/* esp-sr's own interfaces (compiled into libespsr_cpp_llgo.a: model_path.c
 * + the prebuilt lib's esp_wn_models registration table). */
#include "esp_wn_iface.h"
#include "esp_wn_models.h"
#include "model_path.h"

srmodel_list_t *srmodel_load(const void *root);
void srmodel_mmap_deinit(srmodel_list_t *models);

static srmodel_list_t *s_models;
static const esp_wn_iface_t *s_iface;
static model_iface_data_t *s_engine;
static char s_model_name[SRMODEL_STRING_LENGTH + 1];

static int32_t s_create_rc;

/* The wakenet kernels are the PIE (AI-instruction) assembly members of
 * libdl_lib.a, and on this core that extension stays off until the custom
 * state CSRs are enabled - the same helper esp-dl's AI targets call. */
void dl_esp32p4_sr_enable_ai_ins(void);

static void wn_job_create(void) {
    dl_esp32p4_sr_enable_ai_ins();
    printf("wn: create begin model=%s\n", s_model_name);
    s_engine = s_iface->create(s_model_name, DET_MODE_90);
    printf("wn: create done engine=%p\n", s_engine);
    s_create_rc = (s_engine != NULL) ? 0 : -5;
}

static int16_t *s_det_pcm;
static wakenet_state_t s_det_state;

static void wn_job_detect(void) {
    dl_esp32p4_sr_enable_ai_ins();
    s_det_state = s_iface->detect(s_engine, s_det_pcm);
}

static void wn_job_destroy(void) {
    s_iface->destroy(s_engine);
    s_engine = NULL;
}

/* Load the srmodels.bin container at root (RAM), resolve the
 * named wake-word model (or the first wn* model when name is empty). */
int32_t llgo_wn_model_init(const void *root, const uint8_t *name, int32_t name_len) {
    printf("wn: srmodel_load root=%p\n", root);
    s_models = srmodel_load(root);
    printf("wn: load done num=%d\n", s_models ? (int)s_models->num : -1);
    if (s_models == NULL || s_models->num == 0) {
        return -6;
    }
    for (int i = 0; i < s_models->num; i++) {
        printf("wn: model[%d]=%s\n", i, s_models->model_name[i]);
    }
    if (name_len > 0) {
        if (name_len >= SRMODEL_STRING_LENGTH) {
            return -7;
        }
        memcpy(s_model_name, name, (size_t)name_len);
        s_model_name[name_len] = '\0';
        if (esp_srmodel_exists(s_models, s_model_name) < 0) {
            return -8;
        }
    } else {
        char *first = esp_srmodel_filter(s_models, ESP_WN_PREFIX, NULL);
        if (first == NULL) {
            return -8;
        }
        strncpy(s_model_name, first, SRMODEL_STRING_LENGTH);
        s_model_name[SRMODEL_STRING_LENGTH] = '\0';
    }
    printf("wn: handle lookup\n");
    s_iface = esp_wn_handle_from_name(s_model_name);
    if (s_iface == NULL) {
        return -9;
    }
    printf("wn: handle ok\n");
    return 0;
}

int32_t llgo_wn_model_name_len(void) {
    return (int32_t)strlen(s_model_name);
}

/* Copy the resolved model name out (NUL-padded, caller-supplied buffer). */
int32_t llgo_wn_model_name(uint8_t *out, int32_t cap) {
    int32_t n = (int32_t)strlen(s_model_name);
    if (cap < n + 1) {
        return -7;
    }
    memcpy(out, s_model_name, (size_t)n + 1);
    return n;
}

/* Create the engine on core 1 (PIE context). */
int32_t llgo_wn_engine_open(int32_t threshold_milli) {
    int32_t rc = wn_run_on_core1(wn_job_create);
    if (rc != 0 || s_engine == NULL) {
        return (rc != 0) ? rc : s_create_rc;
    }
    /* optional manual threshold: wn9 ships 0.5/0.7 per mode; a milli-unit
     * override keeps tuning out of the C surface */
    if (threshold_milli > 0) {
        s_iface->set_det_threshold(s_engine, threshold_milli / 1000.0f, 1);
    }
    return 0;
}

int32_t llgo_wn_chunk_samples(void) {
    return s_iface->get_samp_chunksize(s_engine);
}

int32_t llgo_wn_sample_rate(void) {
    return s_iface->get_samp_rate(s_engine);
}

/* One detect call: chunk (typically 512 x int16 = 32 ms @ 16 kHz) in, wake
 * state out. Runs on core 1; the caller spins the usual slot wait. */
int32_t llgo_wn_detect(int16_t *pcm) {
    s_det_pcm = pcm;
    int32_t rc = wn_run_on_core1(wn_job_detect);
    if (rc != 0) {
        return rc;
    }
    return (int32_t)s_det_state;
}

int32_t llgo_wn_engine_close(void) {
    if (s_engine == NULL) {
        return 0;
    }
    return wn_run_on_core1(wn_job_destroy);
}

void llgo_wn_model_deinit(void) {
    if (s_models != NULL) {
        srmodel_mmap_deinit(s_models);
        s_models = NULL;
    }
    s_iface = NULL;
}
