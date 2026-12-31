/* Host coverage harness for wakenet/glue/wn_baremetal_glue.c. ESP-SR's
 * model loader and WakeNet iface are stubbed so the model selection, job
 * bodies and threshold plumbing can be driven directly. */
#include "../../../wakenet/glue/wn_baremetal_glue.c"
#include <stdio.h>

static srmodel_list_t *load_ret;
static int load_calls, host_deinit_calls;
static int exists_ret;
static char *filter_ret;
static const esp_wn_iface_t *iface_ret;

static model_iface_data_t *engine_handle;
static int create_calls, create_ret_null;
static char create_name[64];
static int create_mode;
static int detect_calls;
static wakenet_state_t detect_ret;
static int destroy_calls;
static int threshold_calls;
static float last_threshold;
static int last_word_index;
static int chunksize_ret, samp_rate_ret;
static int last_detect_engine_ok;

static model_iface_data_t *fake_create(const void *name, det_mode_t mode) {
    create_calls++;
    strncpy(create_name, (const char *)name, sizeof create_name - 1);
    create_mode = (int)mode;
    return create_ret_null ? NULL : (model_iface_data_t *)0x1;
}
static wakenet_state_t fake_detect(model_iface_data_t *m, int16_t *pcm) {
    (void)pcm;
    detect_calls++;
    last_detect_engine_ok = (m == (model_iface_data_t *)0x1);
    return detect_ret;
}
static void fake_destroy(model_iface_data_t *m) { (void)m; destroy_calls++; }
static int fake_set_threshold(model_iface_data_t *m, float t, int idx) {
    (void)m;
    threshold_calls++;
    last_threshold = t;
    last_word_index = idx;
    return 1;
}
static int fake_chunksize(model_iface_data_t *m) { (void)m; return chunksize_ret; }
static int fake_samp_rate(model_iface_data_t *m) { (void)m; return samp_rate_ret; }

static const esp_wn_iface_t fake_iface = {
    .create = fake_create,
    .detect = fake_detect,
    .destroy = fake_destroy,
    .set_det_threshold = fake_set_threshold,
    .get_samp_chunksize = fake_chunksize,
    .get_samp_rate = fake_samp_rate,
};

srmodel_list_t *srmodel_load(const void *root) { (void)root; load_calls++; return load_ret; }
void srmodel_host_deinit(srmodel_list_t *models) { (void)models; host_deinit_calls++; }
int esp_srmodel_exists(srmodel_list_t *models, char *model_name) {
    (void)models; (void)model_name;
    return exists_ret;
}
char *esp_srmodel_filter(srmodel_list_t *models, const char *k1, const char *k2) {
    (void)models; (void)k1; (void)k2;
    return filter_ret;
}
const esp_wn_iface_t *esp_wn_handle_from_name(const char *model_name) {
    (void)model_name;
    return iface_ret;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    char *names[2] = { "wn9_hi", "wn9_other" };
    srmodel_list_t list;
    memset(&list, 0, sizeof list);
    list.num = 2;
    list.model_name = names;

    /* ---- model_init failure paths ---- */
    load_ret = NULL;
    CHECK(llgo_wn_model_init(NULL, NULL, 0) == -6);
    list.num = 0;
    load_ret = &list;
    CHECK(llgo_wn_model_init(NULL, NULL, 0) == -6);
    list.num = 2;

    CHECK(llgo_wn_model_init(NULL, (const uint8_t *)"x", SRMODEL_STRING_LENGTH) == -7);

    exists_ret = -1;
    CHECK(llgo_wn_model_init(NULL, (const uint8_t *)"wn9_hi", 6) == -8);

    exists_ret = 0;
    iface_ret = NULL;
    CHECK(llgo_wn_model_init(NULL, (const uint8_t *)"wn9_hi", 6) == -9);
    CHECK(strcmp(s_model_name, "wn9_hi") == 0);

    iface_ret = &fake_iface;
    CHECK(llgo_wn_model_init(NULL, (const uint8_t *)"wn9_hi", 6) == 0);
    CHECK(s_iface == &fake_iface);

    /* empty name: filter picks the first model; NULL means no match. */
    filter_ret = NULL;
    CHECK(llgo_wn_model_init(NULL, NULL, 0) == -8);
    filter_ret = names[1];
    CHECK(llgo_wn_model_init(NULL, NULL, 0) == 0);
    CHECK(strcmp(s_model_name, "wn9_other") == 0);

    CHECK(llgo_wn_model_name_len() == (int32_t)strlen("wn9_other"));
    uint8_t out[SRMODEL_STRING_LENGTH + 1];
    CHECK(llgo_wn_model_name(out, 4) == -7);
    CHECK(llgo_wn_model_name(out, (int32_t)strlen("wn9_other") + 1) == 9);
    CHECK(strcmp((char *)out, "wn9_other") == 0);

    /* ---- job bodies ---- */
    create_ret_null = 1;
    llgo_wn_job_create();
    CHECK(create_calls == 1 && s_create_rc == -5 && s_engine == NULL);
    create_ret_null = 0;
    llgo_wn_job_create();
    CHECK(create_calls == 2 && s_create_rc == 0 && s_engine != NULL);
    CHECK(strcmp(create_name, "wn9_other") == 0 && create_mode == DET_MODE_90);

    int16_t pcm[8] = {0};
    llgo_wn_detect_pcm(pcm);
    CHECK(s_det_pcm == pcm);
    detect_ret = WAKENET_DETECTED;
    llgo_wn_job_detect();
    CHECK(detect_calls == 1 && last_detect_engine_ok && llgo_wn_detect_state() == WAKENET_DETECTED);
    detect_ret = WAKENET_NO_DETECT;
    llgo_wn_job_detect();
    CHECK(llgo_wn_detect_state() == WAKENET_NO_DETECT);

    /* ---- engine_open / accessors ---- */
    CHECK(llgo_wn_engine_open(0) == 0 && threshold_calls == 0);
    CHECK(llgo_wn_engine_open(700) == 0 && threshold_calls == 1);
    CHECK(last_threshold > 0.699f && last_threshold < 0.701f && last_word_index == 1);
    chunksize_ret = 512;
    samp_rate_ret = 16000;
    CHECK(llgo_wn_chunk_samples() == 512);
    CHECK(llgo_wn_sample_rate() == 16000);

    llgo_wn_job_destroy();
    CHECK(destroy_calls == 1 && s_engine == NULL);
    /* engine_open reports the last create result when no engine exists. */
    s_create_rc = -5;
    CHECK(llgo_wn_engine_open(0) == -5);

    /* ---- deinit ---- */
    llgo_wn_model_deinit();
    CHECK(host_deinit_calls == 1 && s_models == NULL && s_iface == NULL);
    llgo_wn_model_deinit();
    CHECK(host_deinit_calls == 1);

    printf("wn_baremetal_glue_test ok\n");
    return 0;
}
