/* Host coverage harness for avrc/_wrap/avrc_glue.c. */
#define ESP_PLATFORM 1
#include "../../../bt/avrc/_wrap/avrc_glue.c"

#include <assert.h>
#include <stdio.h>
#include <string.h>

volatile int32_t s_ready = 1;
int32_t last_kind, last_status, last_aux;
uint32_t last_handle;
int ctrl_calls;
void ctrl_push(int32_t kind, int32_t status, uint32_t handle, int32_t aux,
               const uint8_t *addr)
{
    (void)addr;
    last_kind = kind;
    last_status = status;
    last_handle = handle;
    last_aux = aux;
    ctrl_calls++;
}

static esp_err_t reg_rc, init_rc, deinit_rc, notif_rc, play_rc, vol_rc, pt_rc;
static esp_avrc_ct_cb_t cb;
static int reg_calls, init_calls, deinit_calls, notif_calls, play_calls;
static int vol_calls, pt_calls, delay_calls;
static uint8_t last_tl, last_event, last_key, last_state, last_vol;
static esp_err_t pt_fail_at;
static int pt_seq;

esp_err_t esp_avrc_ct_register_callback(esp_avrc_ct_cb_t callback)
{
    reg_calls++;
    cb = callback;
    return reg_rc;
}
esp_err_t esp_avrc_ct_init(void) { init_calls++; return init_rc; }
esp_err_t esp_avrc_ct_deinit(void) { deinit_calls++; return deinit_rc; }
esp_err_t esp_avrc_ct_send_register_notification_cmd(uint8_t tl, uint8_t event_id,
                                                     uint32_t event_parameter)
{
    (void)event_parameter;
    notif_calls++;
    last_tl = tl;
    last_event = event_id;
    return notif_rc;
}
esp_err_t esp_avrc_ct_send_get_play_status_cmd(uint8_t tl)
{
    play_calls++;
    last_tl = tl;
    return play_rc;
}
esp_err_t esp_avrc_ct_send_set_absolute_volume_cmd(uint8_t tl, uint8_t volume)
{
    vol_calls++;
    last_tl = tl;
    last_vol = volume;
    return vol_rc;
}
esp_err_t esp_avrc_ct_send_passthrough_cmd(uint8_t tl, uint8_t key_code, uint8_t key_state)
{
    pt_calls++;
    last_tl = tl;
    last_key = key_code;
    last_state = key_state;
    pt_seq++;
    if (pt_fail_at && pt_seq == pt_fail_at) {
        return ESP_ERR_TIMEOUT;
    }
    return pt_rc;
}
void vTaskDelay(uint32_t ms) { (void)ms; delay_calls++; }

static void reset_fakes(void)
{
    reg_rc = init_rc = deinit_rc = notif_rc = play_rc = vol_rc = pt_rc = ESP_OK;
    cb = NULL;
    reg_calls = init_calls = deinit_calls = notif_calls = play_calls = 0;
    vol_calls = pt_calls = delay_calls = 0;
    pt_fail_at = 0;
    pt_seq = 0;
    ctrl_calls = 0;
    s_ready = 1;
    s_avrc_on = 0;
    s_avrc_pending = 0;
    s_connected = 0;
    s_tl = 0;
}

static void cb_event(esp_avrc_ct_cb_event_t ev, esp_avrc_ct_cb_param_t *p)
{
    cb(ev, p);
}

static void test_callback_events(void)
{
    reset_fakes();
    /* Before enable, a residual callback must stay silent. */
    reg_rc = 0x103;
    assert(llgo_avrc_enable() == 0x103);
    assert(llgo_avrc_enable() == 0x103);
    reset_fakes();
    assert(llgo_avrc_enable() == ESP_OK);
    assert(s_avrc_on == 1 && cb != NULL);
    assert(llgo_avrc_enable() == ESP_ERR_INVALID_STATE);

    esp_avrc_ct_cb_param_t p;
    memset(&p, 0, sizeof p);
    p.avrc_ct_init_stat.state = 0;
    cb_event(ESP_AVRC_CT_PROF_STATE_EVT, &p);
    assert(last_kind == 23 && last_status == 0);

    p.conn_stat.connected = 1;
    p.conn_stat.conn_hdl = 5;
    p.conn_stat.remote_bda[0] = 0xBB;
    cb_event(ESP_AVRC_CT_CONNECTION_STATE_EVT, &p);
    assert(last_kind == 22 && last_aux == 1 && s_connected == 1);
    assert(notif_calls == 2 && play_calls == 1);

    p.conn_stat.connected = 0;
    cb_event(ESP_AVRC_CT_CONNECTION_STATE_EVT, &p);
    assert(last_kind == 22 && last_aux == 0 && s_connected == 0);

    p.set_volume_rsp.conn_hdl = 5;
    p.set_volume_rsp.volume = 77;
    cb_event(ESP_AVRC_CT_SET_ABSOLUTE_VOLUME_RSP_EVT, &p);
    assert(last_kind == 21 && last_aux == 77);

    p.change_ntf.event_id = ESP_AVRC_RN_VOLUME_CHANGE;
    p.change_ntf.event_parameter.volume = 42;
    cb_event(ESP_AVRC_CT_CHANGE_NOTIFY_EVT, &p);
    assert(last_kind == 21 && last_aux == 42 && notif_calls == 3);
    p.change_ntf.event_id = ESP_AVRC_RN_PLAY_STATUS_CHANGE;
    p.change_ntf.event_parameter.playback = 3;
    cb_event(ESP_AVRC_CT_CHANGE_NOTIFY_EVT, &p);
    assert(last_kind == 27 && last_aux == 3 && notif_calls == 4);
    p.change_ntf.event_id = 99;
    cb_event(ESP_AVRC_CT_CHANGE_NOTIFY_EVT, &p);
    assert(last_kind == 29 && last_status == 99);

    p.play_status_rsp.song_position = 1234;
    p.play_status_rsp.song_length = 9999;
    p.play_status_rsp.play_status = 2;
    cb_event(ESP_AVRC_CT_PLAY_STATUS_RSP_EVT, &p);
    assert(last_kind == 27 && last_status == 1234 && last_handle == 9999 && last_aux == 2);

    p.psth_rsp.rsp_code = 0x10;
    p.psth_rsp.key_code = 0x44;
    p.psth_rsp.key_state = 1;
    cb_event(ESP_AVRC_CT_PASSTHROUGH_RSP_EVT, &p);
    assert(last_kind == 28 && last_status == 0x10 && last_handle == 0x44 && last_aux == 1);

    p.rmt_feats.tg_feat_flag = 1;
    p.rmt_feats.feat_mask = 0x3FF;
    p.rmt_feats.remote_bda[0] = 0xCC;
    cb_event(ESP_AVRC_CT_REMOTE_FEATURES_EVT, &p);
    assert(last_kind == 29 && last_status == 1 && last_handle == 0x3FF);

    cb_event((esp_avrc_ct_cb_event_t)99, &p);
    int calls = ctrl_calls;
    p.avrc_ct_init_stat.state = 1;
    cb_event(ESP_AVRC_CT_PROF_STATE_EVT, &p);
    assert(ctrl_calls == calls + 1);
    assert(llgo_avrc_disable() == ESP_OK);
    assert(s_avrc_on == 0);
    /* Residual callback is silent after disable. */
    calls = ctrl_calls;
    cb_event(ESP_AVRC_CT_PROF_STATE_EVT, &p);
    assert(ctrl_calls == calls);
}

static void test_commands_and_errors(void)
{
    reset_fakes();
    assert(llgo_avrc_abi() == 1);
    s_ready = 0;
    assert(llgo_avrc_enable() == ESP_ERR_INVALID_STATE);
    s_ready = 1;
    reset_fakes();
    init_rc = 0x104;
    assert(llgo_avrc_enable() == 0x104);
    assert(s_avrc_on == 0 && s_avrc_pending == 0);
    reset_fakes();
    assert(llgo_avrc_enable() == ESP_OK);
    assert(llgo_avrc_connected() == 0);
    assert(llgo_avrc_set_volume(128) == ESP_ERR_INVALID_ARG);
    assert(llgo_avrc_set_volume(63) == ESP_OK && vol_calls == 1 && last_vol == 63);
    vol_rc = 0x103;
    assert(llgo_avrc_set_volume(1) == 0x103);
    assert(llgo_avrc_passthrough(0x80) == ESP_ERR_INVALID_ARG);
    reset_fakes();
    assert(llgo_avrc_enable() == ESP_OK);
    assert(llgo_avrc_passthrough(0x44) == ESP_OK);
    assert(pt_calls == 2 && last_key == 0x44 && last_state == 1 && delay_calls == 0);
    /* Release failure is retried. */
    pt_seq = 0;
    pt_fail_at = 2;
    assert(llgo_avrc_passthrough(0x44) == ESP_OK);
    assert(pt_calls == 5 && delay_calls == 1);
    pt_seq = 0;
    pt_fail_at = 1;
    assert(llgo_avrc_passthrough(0x44) == ESP_ERR_TIMEOUT);
    reset_fakes();
    assert(llgo_avrc_enable() == ESP_OK);
    assert(llgo_avrc_get_play_status() == ESP_OK && play_calls == 1);
    reset_fakes();
    assert(llgo_avrc_enable() == ESP_OK);
    s_ready = 0;
    assert(llgo_avrc_set_volume(1) == ESP_ERR_INVALID_STATE);
    assert(llgo_avrc_passthrough(0x44) == ESP_ERR_INVALID_STATE);
    assert(llgo_avrc_get_play_status() == ESP_ERR_INVALID_STATE);
    s_ready = 1;
    assert(bt_avrc_teardown() == ESP_OK);
    assert(bt_avrc_teardown() == ESP_OK);
    assert(llgo_avrc_disable() == ESP_ERR_INVALID_STATE);
}

int main(void)
{
    test_callback_events();
    test_commands_and_errors();
    puts("avrc_glue_test: ok");
    return 0;
}
