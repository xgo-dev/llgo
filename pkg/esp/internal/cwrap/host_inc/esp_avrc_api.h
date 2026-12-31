/* Host stub of the Bluedroid AVRCP controller API subset used by avrc glue. */
#pragma once
#include <stdint.h>

typedef int32_t esp_err_t;
#ifndef ESP_OK
#define ESP_OK 0
#endif
#ifndef ESP_ERR_INVALID_STATE
#define ESP_ERR_INVALID_STATE 0x103
#endif
#ifndef ESP_ERR_INVALID_ARG
#define ESP_ERR_INVALID_ARG 0x102
#endif
#ifndef ESP_ERR_TIMEOUT
#define ESP_ERR_TIMEOUT 0x107
#endif
#define CONFIG_BT_BLUEDROID_ENABLED 1
#define CONFIG_BT_A2DP_ENABLE 1
#define CONFIG_BT_AVRCP_ENABLED 1

typedef uint8_t esp_bd_addr_t[6];

typedef enum {
    ESP_AVRC_CT_PROF_STATE_EVT = 0,
    ESP_AVRC_CT_CONNECTION_STATE_EVT,
    ESP_AVRC_CT_SET_ABSOLUTE_VOLUME_RSP_EVT,
    ESP_AVRC_CT_CHANGE_NOTIFY_EVT,
    ESP_AVRC_CT_PLAY_STATUS_RSP_EVT,
    ESP_AVRC_CT_PASSTHROUGH_RSP_EVT,
    ESP_AVRC_CT_REMOTE_FEATURES_EVT,
} esp_avrc_ct_cb_event_t;

#define ESP_AVRC_RN_VOLUME_CHANGE 1
#define ESP_AVRC_RN_PLAY_STATUS_CHANGE 2

#define ESP_AVRC_PT_CMD_STATE_PRESSED 0
#define ESP_AVRC_PT_CMD_STATE_RELEASED 1

typedef struct {
    uint8_t state;
} esp_avrc_ct_init_stat_t;

typedef struct {
    uint8_t connected;
    uint16_t conn_hdl;
    uint8_t remote_bda[6];
} esp_avrc_ct_conn_stat_t;

typedef struct {
    uint16_t conn_hdl;
    uint8_t volume;
} esp_avrc_ct_set_volume_rsp_t;

typedef struct {
    uint8_t volume;
    uint8_t playback;
} esp_avrc_ct_event_parameter_t;

typedef struct {
    uint8_t event_id;
    esp_avrc_ct_event_parameter_t event_parameter;
} esp_avrc_ct_change_ntf_t;

typedef struct {
    uint32_t song_position;
    uint32_t song_length;
    uint8_t play_status;
} esp_avrc_ct_play_status_rsp_t;

typedef struct {
    uint8_t rsp_code;
    uint8_t key_code;
    uint8_t key_state;
} esp_avrc_ct_psth_rsp_t;

typedef struct {
    uint8_t tg_feat_flag;
    uint32_t feat_mask;
    uint8_t remote_bda[6];
} esp_avrc_ct_rmt_feats_t;

typedef struct {
    esp_avrc_ct_init_stat_t avrc_ct_init_stat;
    esp_avrc_ct_conn_stat_t conn_stat;
    esp_avrc_ct_set_volume_rsp_t set_volume_rsp;
    esp_avrc_ct_change_ntf_t change_ntf;
    esp_avrc_ct_play_status_rsp_t play_status_rsp;
    esp_avrc_ct_psth_rsp_t psth_rsp;
    esp_avrc_ct_rmt_feats_t rmt_feats;
} esp_avrc_ct_cb_param_t;

typedef void (*esp_avrc_ct_cb_t)(esp_avrc_ct_cb_event_t event,
                                 esp_avrc_ct_cb_param_t *param);

esp_err_t esp_avrc_ct_register_callback(esp_avrc_ct_cb_t callback);
esp_err_t esp_avrc_ct_init(void);
esp_err_t esp_avrc_ct_deinit(void);
esp_err_t esp_avrc_ct_send_register_notification_cmd(uint8_t tl, uint8_t event_id, uint32_t event_parameter);
esp_err_t esp_avrc_ct_send_get_play_status_cmd(uint8_t tl);
esp_err_t esp_avrc_ct_send_set_absolute_volume_cmd(uint8_t tl, uint8_t volume);
esp_err_t esp_avrc_ct_send_passthrough_cmd(uint8_t tl, uint8_t key_code, uint8_t key_state);
