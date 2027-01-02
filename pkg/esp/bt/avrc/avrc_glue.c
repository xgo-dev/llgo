//go:build llgo && baremetal && esp32s31

#if defined(LLGO_TARGET_ESP32S31)
/* AVRCP controller (CT) glue over the Bluedroid host stack.
 *
 * The controller callback runs on the BTC task and only publishes ctrl-ring
 * records; Go drives commands through the integer-only C ABI below.
 *
 * Event kinds (shared ctrl ring):
 *  21 volume            Aux = 0..127 (set-volume rsp or VOLUME_CHANGE)
 *  22 avrc connection   Aux = 1 connected / 0 down, Handle = A2DP conn_hdl,
 *                       Addr = peer
 *  23 prof state        Status = esp_avrc_init_state_t
 *  27 play status       Aux = playback state, Handle = song length ms,
 *                       Status = song position ms
 *  28 passthrough rsp   Status = response code, Handle = key code,
 *                       Aux = key state (0 pressed, 1 released)
 *  29 remote features   Handle = feat_mask, Status = tg_feat_flag, Addr = peer
 *                       (also used for other change notifications with
 *                       Status = event_id)
 */
#if defined(ESP_PLATFORM)

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "esp_avrc_api.h"

extern void vTaskDelay(uint32_t ms);

#if !CONFIG_BT_BLUEDROID_ENABLED || !CONFIG_BT_A2DP_ENABLE || !CONFIG_BT_AVRCP_ENABLED
#error "llgo avrc glue needs CONFIG_BT_A2DP_ENABLE and CONFIG_BT_AVRCP_ENABLED"
#endif

extern void ctrl_push(int32_t kind, int32_t status, uint32_t handle,
                      int32_t aux, const uint8_t *addr);
extern volatile int32_t s_ready;

#define AVRC_GLUE_ABI 1

static volatile int32_t s_avrc_on;
static volatile int32_t s_avrc_pending;
static volatile int32_t s_connected;
/* The BTC callback and the application task both allocate 4-bit
 * transaction labels; use a hardware atomic increment so concurrent
 * commands cannot reuse a label. */
static uint32_t s_tl;

static uint8_t next_tl(void)
{
    return (uint8_t)(__atomic_add_fetch(&s_tl, 1u, __ATOMIC_RELAXED) & 0x0fu);
}

static void avrc_ct_cb(esp_avrc_ct_cb_event_t event,
                       esp_avrc_ct_cb_param_t *param)
{
    /* The callback cannot be unregistered through the public IDF API (NULL
     * is rejected). Stay silent after a failed enable or disable so a
     * residual registration cannot leak stale events into the ctrl ring. */
    if (!s_avrc_on && !s_avrc_pending) {
        return;
    }
    switch (event) {
    case ESP_AVRC_CT_PROF_STATE_EVT:
        ctrl_push(23, (int32_t)param->avrc_ct_init_stat.state, 0, 0, NULL);
        break;
    case ESP_AVRC_CT_CONNECTION_STATE_EVT:
        if (param->conn_stat.connected) {
            s_connected = 1;
            ctrl_push(22, 0, (uint32_t)param->conn_stat.conn_hdl, 1,
                      param->conn_stat.remote_bda);
            /* One-shot notifications: register both on connect and again
             * after every change notification below. */
            esp_avrc_ct_send_register_notification_cmd(
                next_tl(), ESP_AVRC_RN_PLAY_STATUS_CHANGE, 0);
            esp_avrc_ct_send_register_notification_cmd(
                next_tl(), ESP_AVRC_RN_VOLUME_CHANGE, 0);
            esp_avrc_ct_send_get_play_status_cmd(next_tl());
        } else {
            s_connected = 0;
            ctrl_push(22, 0, (uint32_t)param->conn_stat.conn_hdl, 0,
                      param->conn_stat.remote_bda);
        }
        break;
    case ESP_AVRC_CT_SET_ABSOLUTE_VOLUME_RSP_EVT:
        ctrl_push(21, 0, (uint32_t)param->set_volume_rsp.conn_hdl,
                  (int32_t)param->set_volume_rsp.volume, NULL);
        break;
    case ESP_AVRC_CT_CHANGE_NOTIFY_EVT:
        if (param->change_ntf.event_id == ESP_AVRC_RN_VOLUME_CHANGE) {
            ctrl_push(21, 0, 0,
                      (int32_t)param->change_ntf.event_parameter.volume, NULL);
            esp_avrc_ct_send_register_notification_cmd(
                next_tl(), ESP_AVRC_RN_VOLUME_CHANGE, 0);
        } else if (param->change_ntf.event_id ==
                   ESP_AVRC_RN_PLAY_STATUS_CHANGE) {
            ctrl_push(27, 0, 0,
                      (int32_t)param->change_ntf.event_parameter.playback, NULL);
            esp_avrc_ct_send_register_notification_cmd(
                next_tl(), ESP_AVRC_RN_PLAY_STATUS_CHANGE, 0);
        } else {
            ctrl_push(29, (int32_t)param->change_ntf.event_id, 0, 0, NULL);
        }
        break;
    case ESP_AVRC_CT_PLAY_STATUS_RSP_EVT:
        ctrl_push(27, (int32_t)param->play_status_rsp.song_position,
                  (uint32_t)param->play_status_rsp.song_length,
                  (int32_t)param->play_status_rsp.play_status, NULL);
        break;
    case ESP_AVRC_CT_PASSTHROUGH_RSP_EVT:
        ctrl_push(28, (int32_t)param->psth_rsp.rsp_code,
                  (uint32_t)param->psth_rsp.key_code,
                  (int32_t)param->psth_rsp.key_state, NULL);
        break;
    case ESP_AVRC_CT_REMOTE_FEATURES_EVT:
        ctrl_push(29, (int32_t)param->rmt_feats.tg_feat_flag,
                  (uint32_t)param->rmt_feats.feat_mask, 0,
                  param->rmt_feats.remote_bda);
        break;
    default:
        break;
    }
}

int32_t llgo_avrc_abi(void)
{
    return AVRC_GLUE_ABI;
}

int32_t llgo_avrc_enable(void)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    if (s_avrc_on || s_avrc_pending) {
        return ESP_ERR_INVALID_STATE;
    }
    s_avrc_pending = 1;
    esp_err_t err = esp_avrc_ct_register_callback(avrc_ct_cb);
    if (err == ESP_OK) {
        err = esp_avrc_ct_init();
    }
    if (err != ESP_OK) {
        s_avrc_pending = 0;
        s_avrc_on = 0;
        s_connected = 0;
        return err;
    }
    s_connected = 0;
    __atomic_store_n(&s_tl, 0u, __ATOMIC_RELAXED);
    s_avrc_on = 1;
    s_avrc_pending = 0;
    return ESP_OK;
}

int32_t llgo_avrc_disable(void)
{
    if (!s_avrc_on) {
        return ESP_ERR_INVALID_STATE;
    }
    s_avrc_on = 0;
    s_avrc_pending = 0;
    s_connected = 0;
    return esp_avrc_ct_deinit();
}

int32_t llgo_avrc_connected(void)
{
    return s_connected;
}

int32_t llgo_avrc_set_volume(int32_t volume)
{
    if (!s_ready || !s_avrc_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (volume < 0 || volume > 127) {
        return ESP_ERR_INVALID_ARG;
    }
    return esp_avrc_ct_send_set_absolute_volume_cmd(next_tl(),
                                                    (uint8_t)volume);
}

int32_t llgo_avrc_passthrough(int32_t key)
{
    if (!s_ready || !s_avrc_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (key < 0 || key > 0x7f) {
        return ESP_ERR_INVALID_ARG;
    }
    esp_err_t err = esp_avrc_ct_send_passthrough_cmd(
        next_tl(), (uint8_t)key, ESP_AVRC_PT_CMD_STATE_PRESSED);
    if (err != ESP_OK) {
        return err;
    }
    err = esp_avrc_ct_send_passthrough_cmd(
        next_tl(), (uint8_t)key, ESP_AVRC_PT_CMD_STATE_RELEASED);
    if (err != ESP_OK) {
        /* Best-effort release retry so a failed RELEASE does not leave the
         * remote transport stuck in the pressed state. */
        vTaskDelay(1);
        err = esp_avrc_ct_send_passthrough_cmd(
            next_tl(), (uint8_t)key, ESP_AVRC_PT_CMD_STATE_RELEASED);
    }
    return err;
}

int32_t llgo_avrc_get_play_status(void)
{
    if (!s_ready || !s_avrc_on) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_avrc_ct_send_get_play_status_cmd(next_tl());
}

int32_t bt_avrc_teardown(void)
{
    if (s_avrc_on) {
        return llgo_avrc_disable();
    }
    return ESP_OK;
}

#else /* !ESP_PLATFORM */

#include <stdint.h>

#define AVRC_UNSUPPORTED 0x7F00

int32_t llgo_avrc_abi(void) { return 0; }
int32_t llgo_avrc_enable(void) { return AVRC_UNSUPPORTED; }
int32_t llgo_avrc_disable(void) { return AVRC_UNSUPPORTED; }
int32_t llgo_avrc_connected(void) { return 0; }
int32_t llgo_avrc_set_volume(int32_t volume) { (void)volume; return AVRC_UNSUPPORTED; }
int32_t llgo_avrc_passthrough(int32_t key) { (void)key; return AVRC_UNSUPPORTED; }
int32_t llgo_avrc_get_play_status(void) { return AVRC_UNSUPPORTED; }
int32_t bt_avrc_teardown(void) { return 0; }

#endif

#endif /* LLGO_TARGET_ESP32S31 */
