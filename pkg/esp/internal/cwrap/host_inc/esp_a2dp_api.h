/* Host stub of the Bluedroid A2DP API subset used by the llgo A2DP sink glue. */
#pragma once
#include <stdint.h>

typedef int32_t esp_err_t;
#ifndef ESP_OK
#define ESP_OK 0
#endif
#ifndef ESP_ERR_INVALID_STATE
#define ESP_ERR_INVALID_STATE 0x103
#endif
#ifndef ESP_ERR_TIMEOUT
#define ESP_ERR_TIMEOUT 0x107
#endif
#define CONFIG_BT_BLUEDROID_ENABLED 1
#define CONFIG_BT_A2DP_ENABLE 1

typedef uint8_t esp_bd_addr_t[6];

typedef enum {
    ESP_A2D_PROF_STATE_EVT = 0,
    ESP_A2D_CONNECTION_STATE_EVT,
    ESP_A2D_AUDIO_CFG_EVT,
    ESP_A2D_AUDIO_STATE_EVT,
} esp_a2d_cb_event_t;

typedef enum {
    ESP_A2D_CONNECTION_STATE_DISCONNECTED = 0,
    ESP_A2D_CONNECTION_STATE_CONNECTING,
    ESP_A2D_CONNECTION_STATE_CONNECTED,
    ESP_A2D_CONNECTION_STATE_DISCONNECTING,
} esp_a2d_connection_state_t;

typedef enum {
    ESP_A2D_MCT_SBC = 0,
} esp_a2d_mct_t;

typedef enum {
    ESP_A2D_SBC_CIE_SF_16K = 0,
    ESP_A2D_SBC_CIE_SF_32K,
    ESP_A2D_SBC_CIE_SF_44K,
    ESP_A2D_SBC_CIE_SF_48K,
} esp_a2d_sbc_cie_sf_t;

#define ESP_A2D_SBC_CIE_CH_MODE_MONO 0
#define ESP_A2D_SBC_CIE_CH_MODE_DUAL_CHANNEL 1
#define ESP_A2D_SBC_CIE_CH_MODE_STEREO 2
#define ESP_A2D_SBC_CIE_CH_MODE_JOINT_STEREO 3

typedef struct {
    uint8_t samp_freq;
    uint8_t ch_mode;
} esp_a2d_cie_sbc_t;

typedef struct {
    esp_a2d_cie_sbc_t sbc_info;
} esp_a2d_cie_t;

typedef struct {
    esp_a2d_mct_t type;
    esp_a2d_cie_t cie;
} esp_a2d_mcc_t;

typedef struct {
    uint8_t init_state;
} esp_a2d_prof_stat_t;

typedef struct {
    uint8_t state;
    uint8_t disc_rsn;
    uint16_t conn_hdl;
    uint8_t remote_bda[6];
} esp_a2d_conn_stat_t;

typedef struct {
    esp_a2d_mcc_t mcc;
    uint16_t conn_hdl;
    uint8_t remote_bda[6];
} esp_a2d_audio_cfg_t;

typedef struct {
    int32_t state;
    uint16_t conn_hdl;
    uint8_t remote_bda[6];
} esp_a2d_audio_stat_t;

typedef struct {
    esp_a2d_prof_stat_t a2d_prof_stat;
    esp_a2d_conn_stat_t conn_stat;
    esp_a2d_audio_cfg_t audio_cfg;
    esp_a2d_audio_stat_t audio_stat;
} esp_a2d_cb_param_t;

typedef void (*esp_a2d_cb_t)(esp_a2d_cb_event_t event, esp_a2d_cb_param_t *param);
typedef void (*esp_a2d_sink_data_cb_t)(const uint8_t *buf, uint32_t len);

esp_err_t esp_a2d_register_callback(esp_a2d_cb_t callback);
esp_err_t esp_a2d_sink_register_data_callback(esp_a2d_sink_data_cb_t callback);
esp_err_t esp_a2d_sink_init(void);
esp_err_t esp_a2d_sink_deinit(void);
esp_err_t esp_a2d_sink_connect(esp_bd_addr_t remote_bda);
esp_err_t esp_a2d_sink_disconnect(esp_bd_addr_t remote_bda);
