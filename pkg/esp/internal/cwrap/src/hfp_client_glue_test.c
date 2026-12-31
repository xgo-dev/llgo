/* Host coverage harness for hfpclient/_wrap/hfp_client_glue.c. */
#define ESP_PLATFORM 1
#include "../../../bt/hfpclient/_wrap/hfp_client_glue.c"

#include <assert.h>
#include <stdio.h>
#include <string.h>

volatile int32_t s_ready = 1;
int32_t last_kind, last_status, last_aux;
uint32_t last_handle;
uint8_t last_addr[6];
int ctrl_calls;
void ctrl_push(int32_t kind, int32_t status, uint32_t handle, int32_t aux,
               const uint8_t *addr)
{
    last_kind = kind;
    last_status = status;
    last_handle = handle;
    last_aux = aux;
    if (addr != NULL) {
        memcpy(last_addr, addr, 6);
    }
    ctrl_calls++;
}

static int delay_calls;
static int clear_deinit_on_delay;
void vTaskDelay(uint32_t ms)
{
    (void)ms;
    delay_calls++;
    if (clear_deinit_on_delay) {
        s_hfp_deiniting = 0;
    }
}

static esp_err_t reg_rc, init_rc, deinit_rc;
static esp_err_t connect_rc, disconnect_rc, audio_connect_rc, audio_disconnect_rc;
static esp_err_t answer_rc, reject_rc, dial_rc, dial_memory_rc;
static esp_err_t chld_rc, btrh_rc, volume_rc, start_vr_rc, stop_vr_rc;
static esp_err_t query_rc, operator_rc, subscriber_rc, dtmf_rc, nrec_rc, tag_rc;
static esp_hf_client_cb_t cb;
static int reg_calls, init_calls, deinit_calls, connect_calls, disconnect_calls;
static int audio_connect_calls, audio_disconnect_calls;
static int answer_calls, reject_calls, dial_calls, dial_memory_calls;
static int chld_calls, btrh_calls, volume_calls, start_vr_calls, stop_vr_calls;
static int query_calls, operator_calls, subscriber_calls, dtmf_calls;
static int nrec_calls, tag_calls;
static char last_dial[64];
static int last_dial_memory, last_chld_cmd, last_chld_idx, last_btrh_cmd;
static int last_volume_target, last_volume;
static char last_dtmf;
static uint8_t last_connect_addr[6];
static esp_hf_client_incoming_data_cb_t data_in_cb;
static esp_hf_client_outgoing_data_cb_t data_out_cb;
static esp_err_t reg_data_rc;
static int reg_data_calls, ready_calls;

static void reset_fakes(void)
{
    reg_rc = init_rc = deinit_rc = ESP_OK;
    connect_rc = disconnect_rc = audio_connect_rc = audio_disconnect_rc = ESP_OK;
    answer_rc = reject_rc = dial_rc = dial_memory_rc = ESP_OK;
    chld_rc = btrh_rc = volume_rc = start_vr_rc = stop_vr_rc = ESP_OK;
    query_rc = operator_rc = subscriber_rc = dtmf_rc = nrec_rc = tag_rc = ESP_OK;
    cb = NULL;
    reg_calls = init_calls = deinit_calls = connect_calls = disconnect_calls = 0;
    audio_connect_calls = audio_disconnect_calls = 0;
    answer_calls = reject_calls = dial_calls = dial_memory_calls = 0;
    chld_calls = btrh_calls = volume_calls = start_vr_calls = stop_vr_calls = 0;
    query_calls = operator_calls = subscriber_calls = dtmf_calls = 0;
    nrec_calls = tag_calls = 0;
    last_kind = last_status = last_aux = 0;
    last_handle = 0;
    memset(last_addr, 0, sizeof last_addr);
    last_dial[0] = 0;
    last_dial_memory = last_chld_cmd = last_chld_idx = last_btrh_cmd = -1;
    last_volume_target = last_volume = -1;
    last_dtmf = 0;
    memset(last_connect_addr, 0, sizeof last_connect_addr);
    ctrl_calls = 0;
    delay_calls = 0;
    clear_deinit_on_delay = 0;
    data_in_cb = NULL;
    data_out_cb = NULL;
    reg_data_rc = ESP_OK;
    reg_data_calls = 0;
    ready_calls = 0;
    s_ready = 1;
    s_hfp_on = 0;
    s_hfp_pending = 0;
    s_hfp_deiniting = 0;
    s_slc_connected = 0;
    s_audio_on = 0;
    s_audio_connected = 0;
    s_audio_cb_registered = 0;
    s_audio_gen = 0;
    s_audio_active = 0;
    s_text[0] = 0;
    s_text_len = 0;
    s_text_seq = 0;
    hfp_audio_clear();
}

esp_err_t esp_hf_client_register_callback(esp_hf_client_cb_t callback)
{
    reg_calls++;
    cb = callback;
    return reg_rc;
}
esp_err_t esp_hf_client_init(void) { init_calls++; return init_rc; }
esp_err_t esp_hf_client_deinit(void) { deinit_calls++; return deinit_rc; }
static esp_err_t save_addr(const uint8_t *addr)
{
    if (addr != NULL) {
        memcpy(last_connect_addr, addr, 6);
    }
    return ESP_OK;
}
esp_err_t esp_hf_client_connect(esp_bd_addr_t remote_bda)
{
    connect_calls++;
    save_addr(remote_bda);
    return connect_rc;
}
esp_err_t esp_hf_client_disconnect(esp_bd_addr_t remote_bda)
{
    disconnect_calls++;
    save_addr(remote_bda);
    return disconnect_rc;
}
esp_err_t esp_hf_client_connect_audio(esp_bd_addr_t remote_bda)
{
    audio_connect_calls++;
    save_addr(remote_bda);
    return audio_connect_rc;
}
esp_err_t esp_hf_client_disconnect_audio(esp_bd_addr_t remote_bda)
{
    audio_disconnect_calls++;
    save_addr(remote_bda);
    return audio_disconnect_rc;
}
esp_err_t esp_hf_client_answer_call(void) { answer_calls++; return answer_rc; }
esp_err_t esp_hf_client_reject_call(void) { reject_calls++; return reject_rc; }
esp_err_t esp_hf_client_dial(const char *number)
{
    dial_calls++;
    strncpy(last_dial, number, sizeof last_dial - 1);
    return dial_rc;
}
esp_err_t esp_hf_client_dial_memory(int location)
{
    dial_memory_calls++;
    last_dial_memory = location;
    return dial_memory_rc;
}
esp_err_t esp_hf_client_send_chld_cmd(esp_hf_chld_type_t chld, int idx)
{
    chld_calls++;
    last_chld_cmd = chld;
    last_chld_idx = idx;
    return chld_rc;
}
esp_err_t esp_hf_client_send_btrh_cmd(esp_hf_btrh_cmd_t btrh)
{
    btrh_calls++;
    last_btrh_cmd = btrh;
    return btrh_rc;
}
esp_err_t esp_hf_client_volume_update(esp_hf_volume_control_target_t type,
                                      int volume)
{
    volume_calls++;
    last_volume_target = type;
    last_volume = volume;
    return volume_rc;
}
esp_err_t esp_hf_client_start_voice_recognition(void) { start_vr_calls++; return start_vr_rc; }
esp_err_t esp_hf_client_stop_voice_recognition(void) { stop_vr_calls++; return stop_vr_rc; }
esp_err_t esp_hf_client_query_current_calls(void) { query_calls++; return query_rc; }
esp_err_t esp_hf_client_query_current_operator_name(void) { operator_calls++; return operator_rc; }
esp_err_t esp_hf_client_retrieve_subscriber_info(void) { subscriber_calls++; return subscriber_rc; }
esp_err_t esp_hf_client_send_dtmf(char code) { dtmf_calls++; last_dtmf = code; return dtmf_rc; }
esp_err_t esp_hf_client_send_nrec(void) { nrec_calls++; return nrec_rc; }
esp_err_t esp_hf_client_request_last_voice_tag_number(void) { tag_calls++; return tag_rc; }

esp_err_t esp_hf_client_register_data_callback(esp_hf_client_incoming_data_cb_t recv,
                                               esp_hf_client_outgoing_data_cb_t send)
{
    reg_data_calls++;
    data_in_cb = recv;
    data_out_cb = send;
    return reg_data_rc;
}
void esp_hf_client_outgoing_data_ready(void) { ready_calls++; }

static void cb_event(esp_hf_client_cb_event_t ev, esp_hf_client_cb_param_t *p)
{
    cb(ev, p);
}

static void enable_ok(void)
{
    reset_fakes();
    assert(llgo_hfpclient_enable() == ESP_OK);
    assert(cb != NULL && s_hfp_pending == 1 && s_hfp_on == 0);
    esp_hf_client_cb_param_t p;
    memset(&p, 0, sizeof p);
    p.prof_stat.state = ESP_HF_INIT_SUCCESS;
    cb_event(ESP_HF_CLIENT_PROF_STATE_EVT, &p);
    assert(s_hfp_on == 1 && s_hfp_pending == 0);
    assert(last_kind == 40 && last_status == 0);
}

static void test_callback_events(void)
{
    reset_fakes();
    /* A residual callback before enable is silent. */
    esp_hf_client_cb_param_t p;
    memset(&p, 0, sizeof p);
    p.prof_stat.state = ESP_HF_INIT_SUCCESS;
    llgo_hfpclient_enable();
    cb_event(ESP_HF_CLIENT_PROF_STATE_EVT, &p);
    /* callback existed after register; verify pending cleared by init event. */
    assert(s_hfp_on == 1);

    enable_ok();
    /* NULL param is ignored. */
    cb_event(ESP_HF_CLIENT_PROF_STATE_EVT, NULL);

    p.conn_stat.state = ESP_HF_CLIENT_CONNECTION_STATE_SLC_CONNECTED;
    p.conn_stat.peer_feat = 0x3ff;
    p.conn_stat.chld_feat = 0x1f;
    p.conn_stat.remote_bda[0] = 0xAA;
    cb_event(ESP_HF_CLIENT_CONNECTION_STATE_EVT, &p);
    assert(last_kind == 41 && last_status == 3 && last_aux == 0x3ff &&
           last_handle == 0x1f && last_addr[0] == 0xAA);
    assert(llgo_hfpclient_connected() == 1);
    p.conn_stat.state = ESP_HF_CLIENT_CONNECTION_STATE_DISCONNECTED;
    cb_event(ESP_HF_CLIENT_CONNECTION_STATE_EVT, &p);
    assert(llgo_hfpclient_connected() == 0);
    p.conn_stat.state = ESP_HF_CLIENT_CONNECTION_STATE_CONNECTING;
    cb_event(ESP_HF_CLIENT_CONNECTION_STATE_EVT, &p);

    p.audio_stat.state = ESP_HF_CLIENT_AUDIO_STATE_CONNECTED_MSBC;
    p.audio_stat.sync_conn_handle = 7;
    p.audio_stat.preferred_frame_size = 60;
    p.audio_stat.remote_bda[0] = 0xBB;
    cb_event(ESP_HF_CLIENT_AUDIO_STATE_EVT, &p);
    assert(last_kind == 42 && last_status == 3 && last_handle == 7 &&
           last_aux == 60 && last_addr[0] == 0xBB);

    p.bvra.value = ESP_HF_VR_STATE_ENABLED;
    cb_event(ESP_HF_CLIENT_BVRA_EVT, &p);
    assert(last_kind == 54 && last_status == 1);

    p.call.status = ESP_HF_CALL_STATUS_CALL_IN_PROGRESS;
    cb_event(ESP_HF_CLIENT_CIND_CALL_EVT, &p);
    assert(last_kind == 43 && last_status == 1);
    p.call_setup.status = ESP_HF_CALL_SETUP_STATUS_INCOMING;
    cb_event(ESP_HF_CLIENT_CIND_CALL_SETUP_EVT, &p);
    assert(last_kind == 44 && last_status == 1);
    p.call_held.status = ESP_HF_CALL_HELD_STATUS_HELD;
    cb_event(ESP_HF_CLIENT_CIND_CALL_HELD_EVT, &p);
    assert(last_kind == 45 && last_status == 2);
    p.service_availability.status = ESP_HF_NETWORK_STATE_AVAILABLE;
    cb_event(ESP_HF_CLIENT_CIND_SERVICE_AVAILABILITY_EVT, &p);
    assert(last_kind == 46 && last_status == 1);
    p.signal_strength.value = 4;
    cb_event(ESP_HF_CLIENT_CIND_SIGNAL_STRENGTH_EVT, &p);
    assert(last_kind == 47 && last_status == 4);
    p.roaming.status = ESP_HF_ROAMING_STATUS_ACTIVE;
    cb_event(ESP_HF_CLIENT_CIND_ROAMING_STATUS_EVT, &p);
    assert(last_kind == 48 && last_status == 1);
    p.battery_level.value = 3;
    cb_event(ESP_HF_CLIENT_CIND_BATTERY_LEVEL_EVT, &p);
    assert(last_kind == 49 && last_status == 3);

    p.volume_control.type = ESP_HF_VOLUME_CONTROL_TARGET_MIC;
    p.volume_control.volume = 9;
    cb_event(ESP_HF_CLIENT_VOLUME_CONTROL_EVT, &p);
    assert(last_kind == 50 && last_status == 1 && last_aux == 9);
    p.at_response.code = ESP_HF_AT_RESPONSE_CODE_CME;
    p.at_response.cme = ESP_HF_CME_OPERATION_NOT_ALLOWED;
    cb_event(ESP_HF_CLIENT_AT_RESPONSE_EVT, &p);
    assert(last_kind == 51 && last_status == 7 && last_aux == 3);
    p.btrh.status = ESP_HF_BTRH_STATUS_REJECTED;
    cb_event(ESP_HF_CLIENT_BTRH_EVT, &p);
    assert(last_kind == 52 && last_status == 2);
    cb_event(ESP_HF_CLIENT_RING_IND_EVT, &p);
    assert(last_kind == 53);
    p.bsir.state = ESP_HF_CLIENT_IN_BAND_RINGTONE_PROVIDED;
    cb_event(ESP_HF_CLIENT_BSIR_EVT, &p);
    assert(last_kind == 55 && last_status == 1);

    p.clip.number = "+15551234567";
    cb_event(ESP_HF_CLIENT_CLIP_EVT, &p);
    assert(last_kind == 56);
    unsigned char text[64];
    assert(llgo_hfpclient_last_text(text, (int32_t)sizeof text) == 12);
    assert(strcmp((char *)text, "+15551234567") == 0);
    p.ccwa.number = "222";
    cb_event(ESP_HF_CLIENT_CCWA_EVT, &p);
    llgo_hfpclient_last_text(text, (int32_t)sizeof text);
    assert(last_kind == 57 && strcmp((char *)text, "222") == 0);
    p.cnum.number = "333";
    p.cnum.type = ESP_HF_SUBSCRIBER_SERVICE_TYPE_VOICE;
    cb_event(ESP_HF_CLIENT_CNUM_EVT, &p);
    llgo_hfpclient_last_text(text, (int32_t)sizeof text);
    assert(last_kind == 58 && last_status == 4 && strcmp((char *)text, "333") == 0);
    p.cops.name = "TestNet";
    cb_event(ESP_HF_CLIENT_COPS_CURRENT_OPERATOR_EVT, &p);
    assert(last_kind == 59);
    p.binp.number = "444";
    cb_event(ESP_HF_CLIENT_BINP_EVT, &p);
    assert(last_kind == 60);
    p.clcc.idx = 1;
    p.clcc.dir = ESP_HF_CURRENT_CALL_DIRECTION_INCOMING;
    p.clcc.status = ESP_HF_CURRENT_CALL_STATUS_ACTIVE;
    p.clcc.mpty = ESP_HF_CURRENT_CALL_MPTY_TYPE_MULTI;
    p.clcc.number = "555";
    cb_event(ESP_HF_CLIENT_CLCC_EVT, &p);
    assert(last_kind == 61 && last_status == 1 && last_handle == (1u << 16) &&
           last_aux == 1);
    /* Text helper edge cases and snapshot consistency. */
    char big[80];
    memset(big, 'x', sizeof big - 1);
    big[sizeof big - 1] = 0;
    assert(llgo_hfpclient_last_text(text, (int32_t)sizeof text) == 3);
    assert(strcmp((char *)text, "555") == 0);
    p.clip.number = big;
    cb_event(ESP_HF_CLIENT_CLIP_EVT, &p);
    assert(llgo_hfpclient_last_text(text, 8) == 7 && text[7] == 0);
    assert(llgo_hfpclient_last_text(NULL, 8) == 0);
    assert(llgo_hfpclient_last_text(text, 0) == 0);
    s_text_seq = 1; /* force odd sequence retry path */
    assert(llgo_hfpclient_last_text(text, 8) == 0);
    s_text_seq = 0;

    cb_event((esp_hf_client_cb_event_t)99, &p);
    /* Split callback states: init already, init fail, deinit states. */
    p.prof_stat.state = ESP_HF_INIT_ALREADY;
    cb_event(ESP_HF_CLIENT_PROF_STATE_EVT, &p);
    assert(s_hfp_on == 1 && last_status == 1);
    p.prof_stat.state = ESP_HF_INIT_FAIL;
    cb_event(ESP_HF_CLIENT_PROF_STATE_EVT, &p);
    assert(s_hfp_on == 0 && s_hfp_pending == 0);
    enable_ok();
    s_hfp_on = 0;
    s_hfp_pending = 0;
    s_hfp_deiniting = 1;
    p.prof_stat.state = ESP_HF_DEINIT_FAIL;
    cb_event(ESP_HF_CLIENT_PROF_STATE_EVT, &p);
    assert(s_hfp_deiniting == 0 && s_hfp_on == 1 && s_hfp_pending == 0);
    assert(last_kind == 40 && last_status == ESP_HF_DEINIT_FAIL);

    enable_ok();
    assert(llgo_hfpclient_disable() == ESP_OK);
    assert(s_hfp_deiniting == 1 && s_hfp_on == 0);
    p.prof_stat.state = ESP_HF_DEINIT_SUCCESS;
    cb_event(ESP_HF_CLIENT_PROF_STATE_EVT, &p);
    assert(s_hfp_deiniting == 0 && s_hfp_on == 0);
    int calls = ctrl_calls;
    p.prof_stat.state = ESP_HF_INIT_SUCCESS;
    cb_event(ESP_HF_CLIENT_PROF_STATE_EVT, &p);
    assert(ctrl_calls == calls); /* residual callback silent */
    p.prof_stat.state = ESP_HF_DEINIT_ALREADY;
    enable_ok();
    s_hfp_deiniting = 1;
    cb_event(ESP_HF_CLIENT_PROF_STATE_EVT, &p);
    assert(s_hfp_deiniting == 0);
}

static void test_lifecycle_and_commands(void)
{
    reset_fakes();
    assert(llgo_hfpclient_abi() == 1);
    s_ready = 0;
    assert(llgo_hfpclient_enable() == ESP_ERR_INVALID_STATE);
    s_ready = 1;
    enable_ok();
    s_ready = 0;
    assert(llgo_hfpclient_disable() == ESP_OK);
    s_hfp_deiniting = 0;
    s_ready = 1;
    reset_fakes();
    reg_rc = 0x104;
    assert(llgo_hfpclient_enable() == 0x104);
    assert(s_hfp_on == 0 && s_hfp_pending == 0);
    reset_fakes();
    init_rc = 0x105;
    assert(llgo_hfpclient_enable() == 0x105);
    assert(s_hfp_on == 0 && s_hfp_pending == 0);
    enable_ok();
    assert(llgo_hfpclient_enable() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_disable() == ESP_OK);
    assert(llgo_hfpclient_disable() == ESP_ERR_INVALID_STATE);
    enable_ok();
    deinit_rc = 0x106;
    assert(llgo_hfpclient_disable() == 0x106);
    assert(s_hfp_deiniting == 0 && s_hfp_on == 1);

    enable_ok();
    uint8_t addr[6] = {1, 2, 3, 4, 5, 6};
    assert(llgo_hfpclient_connect(NULL) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_connect(addr) == ESP_OK);
    assert(connect_calls == 1 && last_connect_addr[0] == 1);
    connect_rc = 0x107;
    assert(llgo_hfpclient_connect(addr) == 0x107);
    assert(llgo_hfpclient_disconnect(NULL) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_disconnect(addr) == ESP_OK && disconnect_calls == 1);
    assert(llgo_hfpclient_connect_audio(NULL) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_connect_audio(addr) == ESP_OK && audio_connect_calls == 1);
    audio_connect_rc = 0x108;
    assert(llgo_hfpclient_connect_audio(addr) == 0x108);
    assert(llgo_hfpclient_disconnect_audio(NULL) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_disconnect_audio(addr) == ESP_OK && audio_disconnect_calls == 1);

    assert(llgo_hfpclient_answer() == ESP_OK && answer_calls == 1);
    answer_rc = 0x109;
    assert(llgo_hfpclient_answer() == 0x109);
    assert(llgo_hfpclient_reject() == ESP_OK && reject_calls == 1);
    assert(llgo_hfpclient_dial(NULL) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_dial((const uint8_t *)"") == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_dial((const uint8_t *)"123") == ESP_OK);
    assert(dial_calls == 1 && strcmp(last_dial, "123") == 0);
    assert(llgo_hfpclient_dial_memory(-1) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_dial_memory(3) == ESP_OK && last_dial_memory == 3);
    assert(llgo_hfpclient_send_chld(-1, 0) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_send_chld(7, 0) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_send_chld(0, -1) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_send_chld(2, 4) == ESP_OK && last_chld_cmd == 2 && last_chld_idx == 4);
    assert(llgo_hfpclient_send_btrh(-1) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_send_btrh(3) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_send_btrh(1) == ESP_OK && last_btrh_cmd == 1);
    assert(llgo_hfpclient_set_volume(2, 0) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_set_volume(0, -1) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_set_volume(0, 16) == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_set_volume(1, 15) == ESP_OK &&
           last_volume_target == 1 && last_volume == 15);
    assert(llgo_hfpclient_start_vr() == ESP_OK && start_vr_calls == 1);
    assert(llgo_hfpclient_stop_vr() == ESP_OK && stop_vr_calls == 1);
    assert(llgo_hfpclient_query_calls() == ESP_OK && query_calls == 1);
    assert(llgo_hfpclient_query_operator() == ESP_OK && operator_calls == 1);
    assert(llgo_hfpclient_retrieve_subscriber() == ESP_OK && subscriber_calls == 1);
    assert(llgo_hfpclient_send_dtmf('x') == ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_send_dtmf('*') == ESP_OK && last_dtmf == '*');
    assert(llgo_hfpclient_send_nrec() == ESP_OK && nrec_calls == 1);
    assert(llgo_hfpclient_request_last_voice_tag() == ESP_OK && tag_calls == 1);

    /* Every command rejects when the profile is off or the stack is down. */
    disable_cmd_checks:
    assert(llgo_hfpclient_disable() == ESP_OK);
    s_hfp_deiniting = 0;
    uint8_t n[2] = {'1', 0};
    assert(llgo_hfpclient_connect(addr) == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_disconnect(addr) == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_connect_audio(addr) == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_disconnect_audio(addr) == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_answer() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_reject() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_dial(n) == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_dial_memory(1) == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_send_chld(0, 0) == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_send_btrh(0) == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_set_volume(0, 0) == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_start_vr() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_stop_vr() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_query_calls() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_query_operator() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_retrieve_subscriber() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_send_dtmf('1') == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_send_nrec() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_request_last_voice_tag() == ESP_ERR_INVALID_STATE);
    s_ready = 0;
    assert(llgo_hfpclient_connect(addr) == ESP_ERR_INVALID_STATE);

    /* teardown paths */
    reset_fakes();
    assert(bt_hfp_teardown() == ESP_OK);
    enable_ok();
    clear_deinit_on_delay = 1;
    assert(bt_hfp_teardown() == ESP_OK);
    assert(deinit_calls == 1 && delay_calls == 1 && s_hfp_deiniting == 0);
    reset_fakes();
    s_hfp_deiniting = 1;
    delay_calls = 0;
    assert(bt_hfp_teardown() == ESP_ERR_TIMEOUT);
    assert(delay_calls == 500);
    reset_fakes();
    enable_ok();
    s_hfp_deiniting = 0;
    deinit_rc = 0x105;
    assert(bt_hfp_teardown() == 0x105);
    reset_fakes();
    s_hfp_pending = 1;
    clear_deinit_on_delay = 1;
    assert(bt_hfp_teardown() == ESP_OK);
    assert(deinit_calls == 1);
}

static void audio_state_event(esp_hf_client_audio_state_t st,
                              uint16_t hdl)
{
    esp_hf_client_cb_param_t p;
    memset(&p, 0, sizeof p);
    p.audio_stat.state = st;
    p.audio_stat.sync_conn_handle = hdl;
    p.audio_stat.preferred_frame_size = 60;
    cb_event(ESP_HF_CLIENT_AUDIO_STATE_EVT, &p);
}

static void test_audio_path(void)
{
    reset_fakes();
    enable_ok();
    s_audio_active = 0;

    /* Start/stop preconditions and registration failure. */
    s_ready = 0;
    assert(llgo_hfpclient_audio_start() == ESP_ERR_INVALID_STATE);
    s_ready = 1;
    s_hfp_on = 0;
    assert(llgo_hfpclient_audio_start() == ESP_ERR_INVALID_STATE);
    s_hfp_on = 1;
    reg_data_rc = 0x104;
    assert(llgo_hfpclient_audio_start() == 0x104);
    assert(s_audio_on == 0 && reg_data_calls == 1);
    reg_data_rc = ESP_OK;
    assert(llgo_hfpclient_audio_start() == ESP_OK);
    assert(s_audio_on == 1 && data_in_cb != NULL && data_out_cb != NULL);
    assert(llgo_hfpclient_audio_start() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_audio_connected() == 0);
    assert(llgo_hfpclient_audio_read(NULL, 1) == 0);
    assert(llgo_hfpclient_audio_read((uint8_t *)"x", 0) == 0);
    assert(llgo_hfpclient_audio_read((uint8_t *)"x", -1) == 0);
    assert(llgo_hfpclient_audio_write(NULL, 1) == -ESP_ERR_INVALID_ARG);
    assert(llgo_hfpclient_audio_write((const uint8_t *)"a", 0) == 0);
    assert(llgo_hfpclient_audio_write((const uint8_t *)"a", 1) ==
           -ESP_ERR_INVALID_STATE);

    /* Audio state tracks the link and gates TX. */
    audio_state_event(ESP_HF_CLIENT_AUDIO_STATE_CONNECTING, 5);
    assert(llgo_hfpclient_audio_connected() == 0);
    audio_state_event(ESP_HF_CLIENT_AUDIO_STATE_CONNECTED, 5);
    assert(llgo_hfpclient_audio_connected() == 1);

    /* Incoming PCM: copy, deliver, wrap, overflow. */
    data_in_cb(NULL, 0);
    const uint8_t in[4] = {1, 2, 3, 4};
    data_in_cb(in, 4);
    uint8_t buf[2048];
    assert(llgo_hfpclient_audio_read(buf, 2) == 2 && buf[0] == 1 && buf[1] == 2);
    assert(llgo_hfpclient_audio_read(buf, sizeof buf) == 2 &&
           buf[0] == 3 && buf[1] == 4);
    assert(llgo_hfpclient_audio_read(buf, sizeof buf) == 0);
    uint32_t rrx, rdel, rdrop, tqueued, tsent;
    llgo_hfpclient_audio_stats(&rrx, &rdel, &rdrop, &tqueued, &tsent);
    assert(rrx == 4 && rdel == 4 && rdrop == 0 && tqueued == 0 && tsent == 0);

    /* Fill past ring capacity (1023 usable) to exercise drop and wrap. */
    uint8_t big[HFP_AUDIO_RING_SIZE + 10];
    for (int i = 0; i < (int)sizeof big; i++) {
        big[i] = (uint8_t)i;
    }
    data_in_cb(big, (uint32_t)sizeof big);
    assert(llgo_hfpclient_audio_read(buf, 1000) == 1000);
    /* Now ring head is near 1024; push across the wrap boundary. */
    data_in_cb(big, 60);
    assert(llgo_hfpclient_audio_read(buf, 60) == 60);
    llgo_hfpclient_audio_stats(&rrx, &rdel, &rdrop, &tqueued, &tsent);
    assert(rdrop > 0 && rdel == 1064);

    /* Outgoing PCM: exact-size pull, partial pull, ring wrap, underflow. */
    uint8_t out[1024];
    assert(data_out_cb(NULL, 1) == 0);
    assert(data_out_cb(out, 0) == 0);
    assert(data_out_cb(out, 10) == 0);
    uint8_t tx[20];
    for (int i = 0; i < 20; i++) {
        tx[i] = (uint8_t)(0x80 + i);
    }
    assert(llgo_hfpclient_audio_write(tx, 10) == 10 && ready_calls == 1);
    assert(data_out_cb(out, 5) == 5 && out[0] == 0x80 && out[4] == 0x84);
    assert(data_out_cb(out, 10) == 0);
    assert(data_out_cb(out, 5) == 5 && out[0] == 0x85);
    /* Queue past capacity to get a partial write, then drain across wrap. */
    uint8_t fill[HFP_AUDIO_RING_SIZE + 32];
    memset(fill, 0xA5, sizeof fill);
    assert(llgo_hfpclient_audio_write(tx, 10) == 10);
    int accepted = llgo_hfpclient_audio_write(fill, (int32_t)sizeof fill);
    assert(accepted > 0 && accepted < (int)sizeof fill);
    uint32_t done = 0;
    /* Drain all bytes: 60/10-byte packet pulls, then 1-byte for the tail. */
    for (;;) {
        uint32_t n = data_out_cb(out, 60);
        if (n == 0) {
            n = data_out_cb(out, 10);
        }
        if (n == 0) {
            n = data_out_cb(out, 1);
        }
        if (n == 0) {
            break;
        }
        done += n;
    }
    llgo_hfpclient_audio_stats(&rrx, &rdel, &rdrop, &tqueued, &tsent);
    assert(tqueued == tsent && tqueued > 0);
    /* Stats accepts NULL pointers. */
    assert(llgo_hfpclient_audio_stats(NULL, NULL, NULL, NULL, NULL) == 0);

    /* Stop preserves the audio link flag, clears buffers and gates access. */
    assert(llgo_hfpclient_audio_stop() == ESP_OK);
    assert(s_audio_on == 0 && llgo_hfpclient_audio_connected() == 1);
    assert(llgo_hfpclient_audio_stop() == ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_audio_read(buf, 4) == -ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_audio_write(tx, 4) == -ESP_ERR_INVALID_STATE);
    assert(llgo_hfpclient_audio_start() == ESP_OK && reg_data_calls == 2);
    audio_state_event(ESP_HF_CLIENT_AUDIO_STATE_DISCONNECTED, 5);
    assert(llgo_hfpclient_audio_connected() == 0);

    /* Active-callback wait paths (start timeout, stop wait). */
    llgo_hfpclient_audio_stop();
    s_audio_on = 0;
    s_audio_cb_registered = 1;
    s_audio_active = 1;
    delay_calls = 0;
    assert(llgo_hfpclient_audio_start() == ESP_ERR_TIMEOUT);
    assert(delay_calls == 100 && s_audio_on == 0);
    s_audio_active = 0;
    s_audio_on = 1;
    s_audio_active = 1;
    delay_calls = 0;
    s_rx_head = 5;
    s_rx_tail = 0;
    llgo_hfpclient_audio_stop();
    assert(delay_calls == 100 && s_audio_on == 0 && s_audio_active == 1);
    /* The wait timed out: the rings must be left untouched. */
    assert(s_rx_head == 5 && s_rx_tail == 0);
    s_audio_active = 0;

    /* Disable tears down the audio path as well. */
    enable_ok();
    assert(llgo_hfpclient_audio_start() == ESP_OK);
    audio_state_event(ESP_HF_CLIENT_AUDIO_STATE_CONNECTED_MSBC, 6);
    assert(llgo_hfpclient_disable() == ESP_OK);
    assert(s_audio_on == 0 && s_audio_connected == 0);
    s_hfp_deiniting = 0;
}

int main(void)
{
    test_callback_events();
    test_lifecycle_and_commands();
    test_audio_path();
    puts("hfp_client_glue_test: ok");
    return 0;
}
