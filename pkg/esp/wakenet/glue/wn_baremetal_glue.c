/* Bare-metal glue between llgo-compiled Go code and the ESP-SR WakeNet
 * engine (esp-sr 2.6.2, pure WakeNet path: no AFE, no MultiNet).
 *
 * The engine's compute path runs the S31's PIE coprocessor, which exists on
 * core 1 only. Core 1 itself is owned by pkg/esp/core1 (the single core-1
 * boot and work slot); this glue exposes the engine calls as three C job
 * bodies that the Go side hands to core1.Run on core 1.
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

/* ---- model list + engine ---- */

/* esp-sr's own interfaces (compiled into libespsr_cpp_llgo.a: model_path.c
 * + the prebuilt lib's esp_wn_models registration table). */
#include "esp_wn_iface.h"
#include "esp_wn_models.h"
#include "model_path.h"

srmodel_list_t *srmodel_load(const void *root);

static srmodel_list_t *s_models;
static const esp_wn_iface_t *s_iface;
static model_iface_data_t *s_engine;
static char s_model_name[SRMODEL_STRING_LENGTH + 1];

static int32_t s_create_rc;

/* On the esp32s31 the wakenet kernels are the PIE (AI-instruction) assembly
 * members of libdl_lib.a, and that extension stays off until the custom
 * state CSRs are enabled - the same helper esp-dl's AI targets call. The
 * esp32s3 has no PIE coprocessor: its kernels run directly. */
#if defined(__riscv)
void dl_esp32p4_sr_enable_ai_ins(void);
#define WN_ENABLE_AI() dl_esp32p4_sr_enable_ai_ins()
#else
#define WN_ENABLE_AI() ((void)0)
#endif

/* The three job bodies the engine runs: on the esp32s31 core1.Run executes
 * them on core 1 (the PIE coprocessor and the engine's AI state live on that
 * core only: CSR 0x7F2 reads back 0 and the kernels trap as illegal on core
 * 0); on the esp32s3 they run directly on core 0. */
void llgo_wn_job_create(void) {
    WN_ENABLE_AI();
    printf("wn: create begin model=%s\n", s_model_name);
    s_engine = s_iface->create(s_model_name, DET_MODE_90);
    printf("wn: create done engine=%p\n", s_engine);
    s_create_rc = (s_engine != NULL) ? 0 : -5;
}

static int16_t *s_det_pcm;
static wakenet_state_t s_det_state;

void llgo_wn_job_detect(void) {
    WN_ENABLE_AI();
    s_det_state = s_iface->detect(s_engine, s_det_pcm);
}

void llgo_wn_job_destroy(void) {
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

/* Post-create finish: runs on core 0 after the create job (llgo_wn_job_create
 * on core 1) returned. */
int32_t llgo_wn_engine_open(int32_t threshold_milli) {
    if (s_engine == NULL) {
        return s_create_rc;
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

/* One detect call: the chunk (typically 512 x int16 = 32 ms @ 16 kHz) is
 * published here, llgo_wn_job_detect runs it on core 1, and the Go side reads
 * the wake state back through llgo_wn_detect_state. */
void llgo_wn_detect_pcm(int16_t *pcm) {
    s_det_pcm = pcm;
}

int32_t llgo_wn_detect_state(void) {
    return (int32_t)s_det_state;
}

void llgo_wn_model_deinit(void) {
    if (s_models != NULL) {
        srmodel_host_deinit(s_models);
        s_models = NULL;
    }
    s_iface = NULL;
}
