/* HFP Hands-Free client glue over the Bluedroid host stack.
 *
 * The profile callback runs on the BTC task and only publishes ctrl-ring
 * records; Go drives commands through the integer-only C ABI below.
 *
 * Event kinds (shared ctrl ring, HFP owns 40..61):
 *  40 prof state      Status = esp_hf_prof_state_t
 *  41 connection      Status = esp_hf_client_connection_state_t,
 *                     Aux = peer_feat, Handle = chld_feat, Addr = peer
 *  42 audio state     Status = esp_hf_client_audio_state_t,
 *                     Handle = sync_conn_handle, Aux = preferred_frame_size,
 *                     Addr = peer
 *  43 call indicator  Status = esp_hf_call_status_t
 *  44 call setup      Status = esp_hf_call_setup_status_t
 *  45 call held       Status = esp_hf_call_held_status_t
 *  46 service         Status = esp_hf_network_state_t
 *  47 signal          Status = signal strength 0..5
 *  48 roaming         Status = esp_hf_roaming_status_t
 *  49 battery         Status = battery level 0..5
 *  50 volume control  Status = target (0 speaker, 1 microphone), Aux = 0..15
 *  51 AT response     Status = esp_hf_at_response_code_t, Aux = cme
 *  52 BTRH            Status = esp_hf_btrh_status_t
 *  53 ring indication no payload
 *  54 voice recog     Status = esp_hf_vr_state_t
 *  55 in-band ring    Status = esp_hf_in_band_ring_state_t
 *  56 CLIP            last text = caller number
 *  57 CCWA            last text = waiting caller number
 *  58 CNUM            Status = subscriber service type, last text = number
 *  59 COPS            last text = operator name
 *  60 BINP            last text = voice tag number
 *  61 CLCC            Status = index, Handle = dir<<16 | status,
 *                     Aux = multi-party flag, last text = number
 *
 * Text fields (numbers/operator) are copied into a seqlock snapshot read by
 * llgo_hfpclient_last_text; the ctrl ring itself stays integer-only.
 */
#if defined(ESP_PLATFORM)

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "esp_hf_client_api.h"

extern void ctrl_push(int32_t kind, int32_t status, uint32_t handle,
                      int32_t aux, const uint8_t *addr);
extern volatile int32_t s_ready;
extern void vTaskDelay(uint32_t ms);

#if !CONFIG_BT_BLUEDROID_ENABLED || !CONFIG_BT_HFP_ENABLE || \
    !CONFIG_BT_HFP_CLIENT_ENABLE
#error "llgo hfpclient glue needs CONFIG_BT_HFP_ENABLE and CONFIG_BT_HFP_CLIENT_ENABLE"
#endif

#define HFP_GLUE_ABI 1
#define HFP_TEXT_CAP 64

static volatile int32_t s_hfp_on;
static volatile int32_t s_hfp_pending;
static volatile int32_t s_hfp_deiniting;
static volatile int32_t s_slc_connected;

/* Seqlock snapshot for the last call-control string the stack reported. */
static char s_text[HFP_TEXT_CAP];
static volatile uint32_t s_text_len;
static volatile uint32_t s_text_seq;

static void hfp_set_text(const char *s)
{
    if (s == NULL) {
        return;
    }
    size_t n = strlen(s);
    if (n >= HFP_TEXT_CAP) {
        n = HFP_TEXT_CAP - 1;
    }
    uint32_t seq = __atomic_load_n(&s_text_seq, __ATOMIC_RELAXED);
    __atomic_store_n(&s_text_seq, seq + 1u, __ATOMIC_RELEASE);
    memcpy(s_text, s, n);
    s_text[n] = 0;
    __atomic_store_n(&s_text_len, (uint32_t)n, __ATOMIC_RELAXED);
    __atomic_store_n(&s_text_seq, seq + 2u, __ATOMIC_RELEASE);
}

static void hfp_cb(esp_hf_client_cb_event_t event,
                   esp_hf_client_cb_param_t *param)
{
    /* The callback cannot be unregistered through the public IDF API. Stay
     * silent after a failed enable or disable so a residual registration
     * cannot leak stale events into the ctrl ring. */
    if (!s_hfp_on && !s_hfp_pending && !s_hfp_deiniting) {
        return;
    }
    if (param == NULL) {
        return;
    }
    switch (event) {
    case ESP_HF_CLIENT_PROF_STATE_EVT: {
        int32_t st = (int32_t)param->prof_stat.state;
        if (st == ESP_HF_INIT_SUCCESS || st == ESP_HF_INIT_ALREADY) {
            s_hfp_on = 1;
            s_hfp_pending = 0;
        } else if (st == ESP_HF_DEINIT_SUCCESS ||
                   st == ESP_HF_DEINIT_ALREADY) {
            s_hfp_on = 0;
            s_hfp_pending = 0;
            s_hfp_deiniting = 0;
            s_slc_connected = 0;
        } else if (st == ESP_HF_INIT_FAIL) {
            s_hfp_on = 0;
            s_hfp_pending = 0;
        } else {
            s_hfp_deiniting = 0;
        }
        ctrl_push(40, st, 0, 0, NULL);
        break;
    }
    case ESP_HF_CLIENT_CONNECTION_STATE_EVT:
        if (param->conn_stat.state ==
            ESP_HF_CLIENT_CONNECTION_STATE_SLC_CONNECTED) {
            s_slc_connected = 1;
        } else if (param->conn_stat.state ==
                   ESP_HF_CLIENT_CONNECTION_STATE_DISCONNECTED) {
            s_slc_connected = 0;
        }
        ctrl_push(41, (int32_t)param->conn_stat.state,
                  (uint32_t)param->conn_stat.chld_feat,
                  (int32_t)param->conn_stat.peer_feat,
                  param->conn_stat.remote_bda);
        break;
    case ESP_HF_CLIENT_AUDIO_STATE_EVT:
        ctrl_push(42, (int32_t)param->audio_stat.state,
                  (uint32_t)param->audio_stat.sync_conn_handle,
                  (int32_t)param->audio_stat.preferred_frame_size,
                  param->audio_stat.remote_bda);
        break;
    case ESP_HF_CLIENT_BVRA_EVT:
        ctrl_push(54, (int32_t)param->bvra.value, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CIND_CALL_EVT:
        ctrl_push(43, (int32_t)param->call.status, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CIND_CALL_SETUP_EVT:
        ctrl_push(44, (int32_t)param->call_setup.status, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CIND_CALL_HELD_EVT:
        ctrl_push(45, (int32_t)param->call_held.status, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CIND_SERVICE_AVAILABILITY_EVT:
        ctrl_push(46, (int32_t)param->service_availability.status, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CIND_SIGNAL_STRENGTH_EVT:
        ctrl_push(47, (int32_t)param->signal_strength.value, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CIND_ROAMING_STATUS_EVT:
        ctrl_push(48, (int32_t)param->roaming.status, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CIND_BATTERY_LEVEL_EVT:
        ctrl_push(49, (int32_t)param->battery_level.value, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_COPS_CURRENT_OPERATOR_EVT:
        hfp_set_text(param->cops.name);
        ctrl_push(59, 0, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_BTRH_EVT:
        ctrl_push(52, (int32_t)param->btrh.status, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CLIP_EVT:
        hfp_set_text(param->clip.number);
        ctrl_push(56, 0, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CCWA_EVT:
        hfp_set_text(param->ccwa.number);
        ctrl_push(57, 0, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_CLCC_EVT:
        hfp_set_text(param->clcc.number);
        ctrl_push(61, (int32_t)param->clcc.idx,
                  ((uint32_t)param->clcc.dir << 16) |
                      (uint32_t)param->clcc.status,
                  (int32_t)param->clcc.mpty, NULL);
        break;
    case ESP_HF_CLIENT_VOLUME_CONTROL_EVT:
        ctrl_push(50, (int32_t)param->volume_control.type, 0,
                  (int32_t)param->volume_control.volume, NULL);
        break;
    case ESP_HF_CLIENT_AT_RESPONSE_EVT:
        ctrl_push(51, (int32_t)param->at_response.code, 0,
                  (int32_t)param->at_response.cme, NULL);
        break;
    case ESP_HF_CLIENT_CNUM_EVT:
        hfp_set_text(param->cnum.number);
        ctrl_push(58, (int32_t)param->cnum.type, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_BSIR_EVT:
        ctrl_push(55, (int32_t)param->bsir.state, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_BINP_EVT:
        hfp_set_text(param->binp.number);
        ctrl_push(60, 0, 0, 0, NULL);
        break;
    case ESP_HF_CLIENT_RING_IND_EVT:
        ctrl_push(53, 0, 0, 0, NULL);
        break;
    default:
        break;
    }
}

int32_t llgo_hfpclient_abi(void)
{
    return HFP_GLUE_ABI;
}

int32_t llgo_hfpclient_enable(void)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    if (s_hfp_on || s_hfp_pending || s_hfp_deiniting) {
        return ESP_ERR_INVALID_STATE;
    }
    s_hfp_pending = 1;
    s_slc_connected = 0;
    esp_err_t err = esp_hf_client_register_callback(hfp_cb);
    if (err == ESP_OK) {
        err = esp_hf_client_init();
    }
    if (err != ESP_OK) {
        s_hfp_pending = 0;
        s_hfp_on = 0;
        return err;
    }
    return ESP_OK;
}

int32_t llgo_hfpclient_disable(void)
{
    /* Teardown runs after bt_teardown clears s_ready; deinit only needs the
     * profile state, not the shared ready flag (the host is still enabled
     * until llgo_bluedroid_release). */
    if (!s_hfp_on && !s_hfp_pending) {
        return ESP_ERR_INVALID_STATE;
    }
    s_hfp_on = 0;
    s_hfp_pending = 0;
    s_slc_connected = 0;
    s_hfp_deiniting = 1;
    esp_err_t err = esp_hf_client_deinit();
    if (err != ESP_OK) {
        s_hfp_deiniting = 0;
    }
    return err;
}

int32_t llgo_hfpclient_connected(void)
{
    return s_slc_connected;
}

int32_t llgo_hfpclient_connect(const uint8_t *addr)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (addr == NULL) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_connect((uint8_t *)addr);
}

int32_t llgo_hfpclient_disconnect(const uint8_t *addr)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (addr == NULL) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_disconnect((uint8_t *)addr);
}

int32_t llgo_hfpclient_connect_audio(const uint8_t *addr)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (addr == NULL) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_connect_audio((uint8_t *)addr);
}

int32_t llgo_hfpclient_disconnect_audio(const uint8_t *addr)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (addr == NULL) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_disconnect_audio((uint8_t *)addr);
}

int32_t llgo_hfpclient_answer(void)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_hf_client_answer_call();
}

int32_t llgo_hfpclient_reject(void)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_hf_client_reject_call();
}

int32_t llgo_hfpclient_dial(const uint8_t *number)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (number == NULL || number[0] == 0) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_dial((const char *)number);
}

int32_t llgo_hfpclient_dial_memory(int32_t location)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (location < 0) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_dial_memory((int)location);
}

int32_t llgo_hfpclient_send_chld(int32_t cmd, int32_t idx)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (cmd < 0 || cmd > 6 || idx < 0) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_send_chld_cmd((esp_hf_chld_type_t)cmd, (int)idx);
}

int32_t llgo_hfpclient_send_btrh(int32_t cmd)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (cmd < 0 || cmd > 2) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_send_btrh_cmd((esp_hf_btrh_cmd_t)cmd);
}

int32_t llgo_hfpclient_set_volume(int32_t target, int32_t volume)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if ((target != 0 && target != 1) || volume < 0 || volume > 15) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_volume_update(
        (esp_hf_volume_control_target_t)target, (int)volume);
}

int32_t llgo_hfpclient_start_vr(void)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_hf_client_start_voice_recognition();
}

int32_t llgo_hfpclient_stop_vr(void)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_hf_client_stop_voice_recognition();
}

int32_t llgo_hfpclient_query_calls(void)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_hf_client_query_current_calls();
}

int32_t llgo_hfpclient_query_operator(void)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_hf_client_query_current_operator_name();
}

int32_t llgo_hfpclient_retrieve_subscriber(void)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_hf_client_retrieve_subscriber_info();
}

int32_t llgo_hfpclient_send_dtmf(int32_t code)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (!((code >= '0' && code <= '9') || code == '*' || code == '#')) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_hf_client_send_dtmf((char)code);
}

int32_t llgo_hfpclient_send_nrec(void)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_hf_client_send_nrec();
}

int32_t llgo_hfpclient_request_last_voice_tag(void)
{
    if (!s_ready || !s_hfp_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_hf_client_request_last_voice_tag_number();
}

int32_t llgo_hfpclient_last_text(uint8_t *buf, int32_t cap)
{
    if (buf == NULL || cap <= 0) {
        return 0;
    }
    for (int i = 0; i < 4; i++) {
        uint32_t s1 = __atomic_load_n(&s_text_seq, __ATOMIC_ACQUIRE);
        if (s1 & 1u) {
            continue;
        }
        uint32_t n = __atomic_load_n(&s_text_len, __ATOMIC_RELAXED);
        if (n >= (uint32_t)cap) {
            n = (uint32_t)cap - 1;
        }
        memcpy(buf, s_text, n);
        buf[n] = 0;
        __atomic_thread_fence(__ATOMIC_ACQUIRE);
        if (__atomic_load_n(&s_text_seq, __ATOMIC_ACQUIRE) == s1) {
            return (int32_t)n;
        }
    }
    buf[0] = 0;
    return 0;
}

int32_t bt_hfp_teardown(void)
{
    if (!s_hfp_on && !s_hfp_pending && !s_hfp_deiniting) {
        return ESP_OK;
    }
    if (s_hfp_on || s_hfp_pending) {
        esp_err_t err = llgo_hfpclient_disable();
        if (err != ESP_OK) {
            return err;
        }
    }
    for (int i = 0; i < 500 && s_hfp_deiniting; i++) {
        vTaskDelay(1);
    }
    if (s_hfp_deiniting) {
        return ESP_ERR_TIMEOUT;
    }
    return ESP_OK;
}

#else /* !ESP_PLATFORM */

#include <stdint.h>

#define HFP_UNSUPPORTED 0x7F00

int32_t llgo_hfpclient_abi(void) { return 0; }
int32_t llgo_hfpclient_enable(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_disable(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_connected(void) { return 0; }
int32_t llgo_hfpclient_connect(const uint8_t *addr) { (void)addr; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_disconnect(const uint8_t *addr) { (void)addr; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_connect_audio(const uint8_t *addr) { (void)addr; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_disconnect_audio(const uint8_t *addr) { (void)addr; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_answer(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_reject(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_dial(const uint8_t *number) { (void)number; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_dial_memory(int32_t location) { (void)location; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_send_chld(int32_t cmd, int32_t idx) { (void)cmd; (void)idx; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_send_btrh(int32_t cmd) { (void)cmd; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_set_volume(int32_t target, int32_t volume) { (void)target; (void)volume; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_start_vr(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_stop_vr(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_query_calls(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_query_operator(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_retrieve_subscriber(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_send_dtmf(int32_t code) { (void)code; return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_send_nrec(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_request_last_voice_tag(void) { return HFP_UNSUPPORTED; }
int32_t llgo_hfpclient_last_text(uint8_t *buf, int32_t cap) { (void)buf; (void)cap; return 0; }
int32_t bt_hfp_teardown(void) { return 0; }

#endif
