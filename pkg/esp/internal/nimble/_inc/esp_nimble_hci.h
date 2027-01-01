#ifndef _ESP_NIMBLE_HCI_H_
#define _ESP_NIMBLE_HCI_H_

#include <stdint.h>
#include "esp_err.h"
#include "os/os_mbuf.h"

#ifdef __cplusplus
extern "C" {
#endif

esp_err_t esp_nimble_hci_init(void);
esp_err_t esp_nimble_hci_deinit(void);
int ble_hci_trans_hs_cmd_tx(uint8_t *cmd);
int ble_hci_trans_hs_acl_tx(struct os_mbuf *om);

#ifdef __cplusplus
}
#endif

#endif
