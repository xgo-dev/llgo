/* Host stub of the Bluedroid HFP client API subset used by hfpclient glue. */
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
#define CONFIG_BT_HFP_ENABLE 1
#define CONFIG_BT_HFP_CLIENT_ENABLE 1

typedef uint8_t esp_bd_addr_t[6];
typedef uint16_t esp_hf_sync_conn_hdl_t;

typedef enum {
    ESP_HF_CLIENT_CONNECTION_STATE_DISCONNECTED = 0,
    ESP_HF_CLIENT_CONNECTION_STATE_CONNECTING,
    ESP_HF_CLIENT_CONNECTION_STATE_CONNECTED,
    ESP_HF_CLIENT_CONNECTION_STATE_SLC_CONNECTED,
    ESP_HF_CLIENT_CONNECTION_STATE_DISCONNECTING,
} esp_hf_client_connection_state_t;

typedef enum {
    ESP_HF_CLIENT_AUDIO_STATE_DISCONNECTED = 0,
    ESP_HF_CLIENT_AUDIO_STATE_CONNECTING,
    ESP_HF_CLIENT_AUDIO_STATE_CONNECTED,
    ESP_HF_CLIENT_AUDIO_STATE_CONNECTED_MSBC,
} esp_hf_client_audio_state_t;

typedef enum {
    ESP_HF_INIT_SUCCESS = 0,
    ESP_HF_INIT_ALREADY,
    ESP_HF_INIT_FAIL,
    ESP_HF_DEINIT_SUCCESS,
    ESP_HF_DEINIT_ALREADY,
    ESP_HF_DEINIT_FAIL,
} esp_hf_prof_state_t;

typedef enum {
    ESP_HF_CLIENT_IN_BAND_RINGTONE_NOT_PROVIDED = 0,
    ESP_HF_CLIENT_IN_BAND_RINGTONE_PROVIDED,
} esp_hf_client_in_band_ring_state_t;

typedef enum {
    ESP_HF_VR_STATE_DISABLED = 0,
    ESP_HF_VR_STATE_ENABLED,
} esp_hf_vr_state_t;

typedef enum {
    ESP_HF_VOLUME_CONTROL_TARGET_SPK = 0,
    ESP_HF_VOLUME_CONTROL_TARGET_MIC,
} esp_hf_volume_control_target_t;

typedef enum {
    ESP_HF_CLIENT_PEER_FEAT_3WAY = 0x01,
} esp_hf_client_peer_feat_t;

typedef enum {
    ESP_HF_NETWORK_STATE_NOT_AVAILABLE = 0,
    ESP_HF_NETWORK_STATE_AVAILABLE,
} esp_hf_network_state_t;

typedef enum {
    ESP_HF_CALL_STATUS_NO_CALLS = 0,
    ESP_HF_CALL_STATUS_CALL_IN_PROGRESS,
} esp_hf_call_status_t;

typedef enum {
    ESP_HF_CALL_SETUP_STATUS_IDLE = 0,
    ESP_HF_CALL_SETUP_STATUS_INCOMING,
    ESP_HF_CALL_SETUP_STATUS_OUTGOING_DIALING,
    ESP_HF_CALL_SETUP_STATUS_OUTGOING_ALERTING,
} esp_hf_call_setup_status_t;

typedef enum {
    ESP_HF_ROAMING_STATUS_INACTIVE = 0,
    ESP_HF_ROAMING_STATUS_ACTIVE,
} esp_hf_roaming_status_t;

typedef enum {
    ESP_HF_CALL_HELD_STATUS_NONE = 0,
    ESP_HF_CALL_HELD_STATUS_HELD_AND_ACTIVE,
    ESP_HF_CALL_HELD_STATUS_HELD,
} esp_hf_call_held_status_t;

typedef enum {
    ESP_HF_CURRENT_CALL_STATUS_ACTIVE = 0,
    ESP_HF_CURRENT_CALL_STATUS_HELD,
    ESP_HF_CURRENT_CALL_STATUS_DIALING,
    ESP_HF_CURRENT_CALL_STATUS_ALERTING,
    ESP_HF_CURRENT_CALL_STATUS_INCOMING,
    ESP_HF_CURRENT_CALL_STATUS_WAITING,
    ESP_HF_CURRENT_CALL_STATUS_HELD_BY_RESP_HOLD,
} esp_hf_current_call_status_t;

typedef enum {
    ESP_HF_CURRENT_CALL_DIRECTION_OUTGOING = 0,
    ESP_HF_CURRENT_CALL_DIRECTION_INCOMING,
} esp_hf_current_call_direction_t;

typedef enum {
    ESP_HF_CURRENT_CALL_MPTY_TYPE_SINGLE = 0,
    ESP_HF_CURRENT_CALL_MPTY_TYPE_MULTI,
} esp_hf_current_call_mpty_type_t;

typedef enum {
    ESP_HF_SUBSCRIBER_SERVICE_TYPE_UNKNOWN = 0,
    ESP_HF_SUBSCRIBER_SERVICE_TYPE_VOICE = 4,
    ESP_HF_SUBSCRIBER_SERVICE_TYPE_FAX,
} esp_hf_subscriber_service_type_t;

typedef enum {
    ESP_HF_BTRH_STATUS_HELD = 0,
    ESP_HF_BTRH_STATUS_ACCEPTED,
    ESP_HF_BTRH_STATUS_REJECTED,
} esp_hf_btrh_status_t;

typedef enum {
    ESP_HF_BTRH_CMD_HOLD = 0,
    ESP_HF_BTRH_CMD_ACCEPT,
    ESP_HF_BTRH_CMD_REJECT,
} esp_hf_btrh_cmd_t;

typedef enum {
    ESP_HF_AT_RESPONSE_CODE_OK = 0,
    ESP_HF_AT_RESPONSE_CODE_ERR,
    ESP_HF_AT_RESPONSE_CODE_NO_CARRIER,
    ESP_HF_AT_RESPONSE_CODE_BUSY,
    ESP_HF_AT_RESPONSE_CODE_NO_ANSWER,
    ESP_HF_AT_RESPONSE_CODE_DELAYED,
    ESP_HF_AT_RESPONSE_CODE_BLACKLISTED,
    ESP_HF_AT_RESPONSE_CODE_CME,
} esp_hf_at_response_code_t;

typedef enum {
    ESP_HF_CME_AG_FAILURE = 0,
    ESP_HF_CME_OPERATION_NOT_ALLOWED = 3,
} esp_hf_cme_err_t;

typedef enum {
    ESP_HF_CHLD_TYPE_REL = 0,
    ESP_HF_CHLD_TYPE_REL_ACC,
    ESP_HF_CHLD_TYPE_HOLD_ACC,
    ESP_HF_CHLD_TYPE_MERGE,
    ESP_HF_CHLD_TYPE_MERGE_DETACH,
    ESP_HF_CHLD_TYPE_REL_X,
    ESP_HF_CHLD_TYPE_PRIV_X,
} esp_hf_chld_type_t;

typedef enum {
    ESP_HF_CLIENT_CONNECTION_STATE_EVT = 0,
    ESP_HF_CLIENT_AUDIO_STATE_EVT,
    ESP_HF_CLIENT_BVRA_EVT,
    ESP_HF_CLIENT_CIND_CALL_EVT,
    ESP_HF_CLIENT_CIND_CALL_SETUP_EVT,
    ESP_HF_CLIENT_CIND_CALL_HELD_EVT,
    ESP_HF_CLIENT_CIND_SERVICE_AVAILABILITY_EVT,
    ESP_HF_CLIENT_CIND_SIGNAL_STRENGTH_EVT,
    ESP_HF_CLIENT_CIND_ROAMING_STATUS_EVT,
    ESP_HF_CLIENT_CIND_BATTERY_LEVEL_EVT,
    ESP_HF_CLIENT_COPS_CURRENT_OPERATOR_EVT,
    ESP_HF_CLIENT_BTRH_EVT,
    ESP_HF_CLIENT_CLIP_EVT,
    ESP_HF_CLIENT_CCWA_EVT,
    ESP_HF_CLIENT_CLCC_EVT,
    ESP_HF_CLIENT_VOLUME_CONTROL_EVT,
    ESP_HF_CLIENT_AT_RESPONSE_EVT,
    ESP_HF_CLIENT_CNUM_EVT,
    ESP_HF_CLIENT_BSIR_EVT,
    ESP_HF_CLIENT_BINP_EVT,
    ESP_HF_CLIENT_RING_IND_EVT,
    ESP_HF_CLIENT_PKT_STAT_NUMS_GET_EVT,
    ESP_HF_CLIENT_PROF_STATE_EVT,
} esp_hf_client_cb_event_t;

typedef struct {
    esp_hf_client_connection_state_t state;
    uint32_t peer_feat;
    uint32_t chld_feat;
    esp_bd_addr_t remote_bda;
} hf_client_conn_stat_param;

typedef struct {
    esp_hf_client_audio_state_t state;
    esp_bd_addr_t remote_bda;
    esp_hf_sync_conn_hdl_t sync_conn_handle;
    uint16_t preferred_frame_size;
} hf_client_audio_stat_param;

typedef struct { esp_hf_vr_state_t value; } hf_client_bvra_param;
typedef struct { esp_hf_call_status_t status; } hf_client_call_ind_param;
typedef struct { esp_hf_call_setup_status_t status; } hf_client_call_setup_ind_param;
typedef struct { esp_hf_call_held_status_t status; } hf_client_call_held_ind_param;
typedef struct { esp_hf_network_state_t status; } hf_client_service_availability_param;
typedef struct { int value; } hf_client_signal_strength_ind_param;
typedef struct { esp_hf_roaming_status_t status; } hf_client_network_roaming_param;
typedef struct { int value; } hf_client_battery_level_ind_param;
typedef struct { const char *name; } hf_client_current_operator_param;
typedef struct { esp_hf_btrh_status_t status; } hf_client_btrh_param;
typedef struct { const char *number; } hf_client_clip_param;
typedef struct { const char *number; } hf_client_ccwa_param;
typedef struct {
    int idx;
    esp_hf_current_call_direction_t dir;
    esp_hf_current_call_status_t status;
    esp_hf_current_call_mpty_type_t mpty;
    char *number;
} hf_client_clcc_param;
typedef struct {
    esp_hf_volume_control_target_t type;
    int volume;
} hf_client_volume_control_param;
typedef struct {
    esp_hf_at_response_code_t code;
    esp_hf_cme_err_t cme;
} hf_client_at_response_param;
typedef struct {
    const char *number;
    esp_hf_subscriber_service_type_t type;
} hf_client_cnum_param;
typedef struct { esp_hf_client_in_band_ring_state_t state; } hf_client_bsirparam;
typedef struct { const char *number; } hf_client_binp_param;
typedef struct { esp_hf_prof_state_t state; } hf_client_prof_stat_param;

typedef union {
    hf_client_conn_stat_param conn_stat;
    hf_client_audio_stat_param audio_stat;
    hf_client_bvra_param bvra;
    hf_client_call_ind_param call;
    hf_client_call_setup_ind_param call_setup;
    hf_client_call_held_ind_param call_held;
    hf_client_service_availability_param service_availability;
    hf_client_signal_strength_ind_param signal_strength;
    hf_client_network_roaming_param roaming;
    hf_client_battery_level_ind_param battery_level;
    hf_client_current_operator_param cops;
    hf_client_btrh_param btrh;
    hf_client_clip_param clip;
    hf_client_ccwa_param ccwa;
    hf_client_clcc_param clcc;
    hf_client_volume_control_param volume_control;
    hf_client_at_response_param at_response;
    hf_client_cnum_param cnum;
    hf_client_bsirparam bsir;
    hf_client_binp_param binp;
    hf_client_prof_stat_param prof_stat;
} esp_hf_client_cb_param_t;

typedef void (*esp_hf_client_cb_t)(esp_hf_client_cb_event_t event,
                                   esp_hf_client_cb_param_t *param);

typedef void (*esp_hf_client_incoming_data_cb_t)(const uint8_t *buf,
                                                 uint32_t len);
typedef uint32_t (*esp_hf_client_outgoing_data_cb_t)(uint8_t *buf,
                                                     uint32_t len);

esp_err_t esp_hf_client_register_callback(esp_hf_client_cb_t callback);
esp_err_t esp_hf_client_init(void);
esp_err_t esp_hf_client_deinit(void);
esp_err_t esp_hf_client_connect(esp_bd_addr_t remote_bda);
esp_err_t esp_hf_client_disconnect(esp_bd_addr_t remote_bda);
esp_err_t esp_hf_client_connect_audio(esp_bd_addr_t remote_bda);
esp_err_t esp_hf_client_disconnect_audio(esp_bd_addr_t remote_bda);
esp_err_t esp_hf_client_answer_call(void);
esp_err_t esp_hf_client_reject_call(void);
esp_err_t esp_hf_client_dial(const char *number);
esp_err_t esp_hf_client_dial_memory(int location);
esp_err_t esp_hf_client_send_chld_cmd(esp_hf_chld_type_t chld, int idx);
esp_err_t esp_hf_client_send_btrh_cmd(esp_hf_btrh_cmd_t btrh);
esp_err_t esp_hf_client_volume_update(esp_hf_volume_control_target_t type, int volume);
esp_err_t esp_hf_client_start_voice_recognition(void);
esp_err_t esp_hf_client_stop_voice_recognition(void);
esp_err_t esp_hf_client_query_current_calls(void);
esp_err_t esp_hf_client_query_current_operator_name(void);
esp_err_t esp_hf_client_retrieve_subscriber_info(void);
esp_err_t esp_hf_client_send_dtmf(char code);
esp_err_t esp_hf_client_send_nrec(void);
esp_err_t esp_hf_client_request_last_voice_tag_number(void);
esp_err_t esp_hf_client_register_data_callback(esp_hf_client_incoming_data_cb_t recv,
                                               esp_hf_client_outgoing_data_cb_t send);
void esp_hf_client_outgoing_data_ready(void);
