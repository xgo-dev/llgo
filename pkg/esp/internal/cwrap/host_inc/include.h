/* Host-build replacement for the blob include.h. The blob header defines a
 * bare struct timeval that clashes with the macOS SDK and pulls in the whole
 * WiFi header stack; host harnesses only need the types the glue uses. */
#pragma once
#include <stdbool.h>
#include <stdint.h>

typedef int32_t esp_err_t;
#ifndef ESP_OK
#define ESP_OK 0
#endif
#ifndef ESP_FAIL
#define ESP_FAIL -1
#endif

typedef enum {
    WIFI_IF_STA = 0,
    WIFI_IF_AP = 1,
} wifi_interface_t;

typedef enum {
    WIFI_SECOND_CHAN_NONE = 0,
} wifi_second_chan_t;

typedef struct wifi_pkt_rx_ctrl_t {
    signed rssi;
} wifi_pkt_rx_ctrl_t;

typedef struct wifi_tx_info_t {
    uint8_t *des_addr;
} wifi_tx_info_t;

esp_err_t esp_wifi_set_channel(uint8_t primary, wifi_second_chan_t second);
esp_err_t esp_wifi_get_mac(wifi_interface_t ifx, uint8_t mac[6]);
