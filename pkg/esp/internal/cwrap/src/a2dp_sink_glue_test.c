/* Host coverage harness for a2dpsink/_wrap/a2dp_sink_glue.c.
 *
 * Drives the decoded-PCM ring directly from the BTC-callback side and the
 * Go-side reader, including wrap/overflow, enable failure cleanup and the
 * disable-vs-callback quiesce path. */
#define ESP_PLATFORM 1
#include "../../../bt/a2dpsink/_wrap/a2dp_sink_glue.c"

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

static esp_err_t reg_rc, data_rc, init_rc, deinit_rc, connect_rc, disconnect_rc;
static esp_a2d_cb_t cb;
static esp_a2d_sink_data_cb_t data_cb;
static int reg_calls, data_reg_calls, init_calls, deinit_calls;
static int connect_calls, disconnect_calls;
static int delay_calls;
static void (*delay_hook)(void);
static uint8_t last_bda[6];

esp_err_t esp_a2d_register_callback(esp_a2d_cb_t callback)
{
    reg_calls++;
    cb = callback;
    return reg_rc;
}
esp_err_t esp_a2d_sink_register_data_callback(esp_a2d_sink_data_cb_t callback)
{
    data_reg_calls++;
    data_cb = callback;
    return data_rc;
}
esp_err_t esp_a2d_sink_init(void) { init_calls++; return init_rc; }
esp_err_t esp_a2d_sink_deinit(void) { deinit_calls++; return deinit_rc; }
esp_err_t esp_a2d_sink_connect(esp_bd_addr_t bda)
{
    connect_calls++;
    memcpy(last_bda, bda, 6);
    return connect_rc;
}
esp_err_t esp_a2d_sink_disconnect(esp_bd_addr_t bda)
{
    disconnect_calls++;
    memcpy(last_bda, bda, 6);
    return disconnect_rc;
}
void vTaskDelay(uint32_t ms)
{
    (void)ms;
    delay_calls++;
    if (delay_hook) {
        delay_hook();
    }
}

static void clear_active(void) { s_cb_active = 0; }

static void reset_fakes(void)
{
    reg_rc = data_rc = init_rc = deinit_rc = connect_rc = disconnect_rc = ESP_OK;
    cb = NULL;
    data_cb = NULL;
    reg_calls = data_reg_calls = init_calls = deinit_calls = 0;
    connect_calls = disconnect_calls = 0;
    delay_calls = 0;
    delay_hook = NULL;
    ctrl_calls = 0;
    s_ready = 1;
    s_sink_on = 0;
    s_data_cb_registered = 0;
    s_cb_active = 0;
    s_ring_gen = 0;
    s_pcm_head = s_pcm_tail = 0;
    s_received = s_delivered = s_dropped = 0;
    memset(s_peer_bda, 0, sizeof s_peer_bda);
}

static void make_event(esp_a2d_cb_event_t ev)
{
    esp_a2d_cb_param_t p;
    memset(&p, 0, sizeof p);
    if (ev == ESP_A2D_PROF_STATE_EVT) {
        p.a2d_prof_stat.init_state = 1;
    } else if (ev == ESP_A2D_CONNECTION_STATE_EVT) {
        p.conn_stat.state = ESP_A2D_CONNECTION_STATE_CONNECTED;
        p.conn_stat.conn_hdl = 7;
        p.conn_stat.remote_bda[0] = 0xAA;
    } else if (ev == ESP_A2D_AUDIO_CFG_EVT) {
        p.audio_cfg.mcc.type = ESP_A2D_MCT_SBC;
        p.audio_cfg.mcc.cie.sbc_info.samp_freq = ESP_A2D_SBC_CIE_SF_44K;
        p.audio_cfg.mcc.cie.sbc_info.ch_mode = ESP_A2D_SBC_CIE_CH_MODE_JOINT_STEREO;
        p.audio_cfg.conn_hdl = 7;
    } else if (ev == ESP_A2D_AUDIO_STATE_EVT) {
        p.audio_stat.state = 1;
        p.audio_stat.conn_hdl = 7;
    }
    cb(ev, &p);
}

static void test_helpers(void)
{
    assert(sbc_rate_from_cie(ESP_A2D_SBC_CIE_SF_16K) == 16000);
    assert(sbc_rate_from_cie(ESP_A2D_SBC_CIE_SF_32K) == 32000);
    assert(sbc_rate_from_cie(ESP_A2D_SBC_CIE_SF_44K) == 44100);
    assert(sbc_rate_from_cie(ESP_A2D_SBC_CIE_SF_48K) == 48000);
    assert(sbc_rate_from_cie(99) == 0);
    assert(sbc_channels_from_cie(ESP_A2D_SBC_CIE_CH_MODE_MONO) == 1);
    assert(sbc_channels_from_cie(ESP_A2D_SBC_CIE_CH_MODE_DUAL_CHANNEL) == 2);
    assert(sbc_channels_from_cie(ESP_A2D_SBC_CIE_CH_MODE_STEREO) == 2);
    assert(sbc_channels_from_cie(ESP_A2D_SBC_CIE_CH_MODE_JOINT_STEREO) == 2);
    assert(sbc_channels_from_cie(0xF0) == 0);
}

static void test_enable_failure_and_events(void)
{
    reset_fakes();
    s_ready = 0;
    assert(llgo_a2dpsink_enable() == ESP_ERR_INVALID_STATE);
    s_ready = 1;
    reg_rc = 0x103;
    assert(llgo_a2dpsink_enable() == 0x103);
    assert(data_reg_calls == 0);

    reset_fakes();
    data_rc = 0x102;
    assert(llgo_a2dpsink_enable() == 0x102);
    assert(reg_calls == 1 && data_reg_calls == 1 && init_calls == 0);
    assert(s_data_cb_registered == 0);

    reset_fakes();
    init_rc = 0x105;
    assert(llgo_a2dpsink_enable() == 0x105);
    assert(init_calls == 1 && data_reg_calls == 2);
    assert(data_cb == NULL);
    assert(s_data_cb_registered == 0);
    /* Residual profile callback from the failed enable is ignored. */
    make_event(ESP_A2D_PROF_STATE_EVT);
    assert(ctrl_calls == 0);

    reset_fakes();
    assert(llgo_a2dpsink_enable() == ESP_OK);
    assert(s_sink_on == 1 && cb != NULL && data_cb != NULL);
    assert(llgo_a2dpsink_enable() == ESP_ERR_INVALID_STATE);

    make_event(ESP_A2D_PROF_STATE_EVT);
    assert(last_kind == 30 && last_status == 1);
    make_event(ESP_A2D_CONNECTION_STATE_EVT);
    assert(last_kind == 9 && last_handle == 7 && s_peer_bda[0] == 0xAA);
    esp_a2d_cb_param_t p;
    memset(&p, 0, sizeof p);
    p.conn_stat.state = ESP_A2D_CONNECTION_STATE_DISCONNECTED;
    p.conn_stat.disc_rsn = 3;
    cb(ESP_A2D_CONNECTION_STATE_EVT, &p);
    assert(last_kind == 10 && last_status == 3);
    p.audio_cfg.mcc.type = ESP_A2D_MCT_SBC;
    p.audio_cfg.mcc.cie.sbc_info.samp_freq = ESP_A2D_SBC_CIE_SF_44K;
    p.audio_cfg.mcc.cie.sbc_info.ch_mode = ESP_A2D_SBC_CIE_CH_MODE_MONO;
    p.audio_cfg.conn_hdl = 9;
    cb(ESP_A2D_AUDIO_CFG_EVT, &p);
    assert(last_kind == 11 && last_aux == 44100 && last_status == 1 && last_handle == 9);
    p.audio_cfg.mcc.type = 99;
    cb(ESP_A2D_AUDIO_CFG_EVT, &p);
    assert(last_kind == 11 && last_aux == 0 && last_status == 0);
    p.audio_stat.state = 1;
    p.audio_stat.conn_hdl = 8;
    cb(ESP_A2D_AUDIO_STATE_EVT, &p);
    assert(last_kind == 31 && last_aux == 1 && last_handle == 8);
    cb(99, &p);
    assert(ctrl_calls == 6);
}

static void test_ring_overflow_and_stats(void)
{
    reset_fakes();
    assert(llgo_a2dpsink_enable() == ESP_OK);
    uint8_t chunk[12000];
    for (int i = 0; i < (int)sizeof chunk; i++) {
        chunk[i] = (uint8_t)(i * 3 + 1);
    }
    /* Fill more than the 32767-byte usable ring; the excess must be dropped. */
    sink_data_cb(chunk, sizeof chunk);
    sink_data_cb(chunk, sizeof chunk);
    sink_data_cb(chunk, sizeof chunk);
    uint32_t received, delivered, dropped;
    assert(llgo_a2dpsink_stats(&received, &delivered, &dropped) == 0);
    assert(received == 3 * sizeof chunk);
    assert(dropped == 3 * sizeof chunk - (32767u));
    assert(llgo_a2dpsink_stats(NULL, NULL, NULL) == 0);

    uint8_t out[12000];
    int total = 0;
    for (;;) {
        int32_t n = llgo_a2dpsink_read(out, sizeof out);
        if (n <= 0) break;
        total += n;
    }
    assert(total == 32767);
    assert(llgo_a2dpsink_read(out, 0) == 0);
    assert(llgo_a2dpsink_read(NULL, 4) == 0);
    sink_data_cb(NULL, 4);
    sink_data_cb(out, 0);
    assert(llgo_a2dpsink_stats(&received, &delivered, &dropped) == 0);
    assert(delivered == 32767 && dropped == 3 * sizeof chunk - 32767u);
    /* Wrap the ring by producing after the head moved past the end. */
    uint8_t small[1000];
    memset(small, 0x5A, sizeof small);
    sink_data_cb(small, sizeof small);
    uint8_t got[1000];
    assert(llgo_a2dpsink_read(got, sizeof got) == 1000);
    assert(got[0] == 0x5A && got[999] == 0x5A);
}

static void test_connect_and_disable_quiesce(void)
{
    reset_fakes();
    assert(llgo_a2dpsink_enable() == ESP_OK);
    uint8_t bda[6] = {1, 2, 3, 4, 5, 6};
    assert(llgo_a2dpsink_connect(bda) == ESP_OK);
    assert(connect_calls == 1 && memcmp(last_bda, bda, 6) == 0);
    assert(llgo_a2dpsink_disconnect(NULL) == ESP_OK);
    assert(disconnect_calls == 1);
    assert(llgo_a2dpsink_disconnect(bda) == ESP_OK);
    s_ready = 0;
    assert(llgo_a2dpsink_connect(bda) == ESP_ERR_INVALID_STATE);
    assert(llgo_a2dpsink_disable() == ESP_OK);
    s_ready = 1;
    assert(bt_a2dp_sink_teardown() == ESP_OK);
    assert(llgo_a2dpsink_disable() == ESP_ERR_INVALID_STATE);

    /* Disable waits for an in-flight producer to leave before resetting. */
    reset_fakes();
    assert(llgo_a2dpsink_enable() == ESP_OK);
    s_cb_active = 1;
    delay_hook = clear_active;
    assert(llgo_a2dpsink_disable() == ESP_OK);
    assert(delay_calls == 1 && s_cb_active == 0 && s_pcm_head == 0 && s_pcm_tail == 0);
    assert(bt_a2dp_sink_teardown() == ESP_OK);
    /* Timeout path when a producer never leaves. */
    reset_fakes();
    assert(llgo_a2dpsink_enable() == ESP_OK);
    s_cb_active = 1;
    assert(llgo_a2dpsink_disable() == ESP_ERR_TIMEOUT);
    s_cb_active = 0;
    /* A stale callback after disable must not touch the ring. */
    reset_fakes();
    assert(llgo_a2dpsink_enable() == ESP_OK);
    s_cb_active = 1;
    delay_hook = clear_active;
    assert(llgo_a2dpsink_disable() == ESP_OK);
    uint32_t before = s_pcm_head;
    uint8_t data[4] = {1, 2, 3, 4};
    sink_data_cb(data, sizeof data);
    assert(s_pcm_head == before);
    int calls = ctrl_calls;
    make_event(ESP_A2D_PROF_STATE_EVT);
    assert(ctrl_calls == calls);
}

int main(void)
{
    test_helpers();
    test_enable_failure_and_events();
    test_ring_overflow_and_stats();
    test_connect_and_disable_quiesce();
    puts("a2dp_sink_glue_test: ok");
    return 0;
}
