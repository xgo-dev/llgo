/*
 * SPDX-FileCopyrightText: 2024 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */
#include <assert.h>
#include <string.h>
#include <errno.h>
#include <stdint.h>
#include <sysinit/sysinit.h>
#include <syscfg/syscfg.h>
#include "os/os_mbuf.h"
#include "nimble/transport.h"
#include "esp_hci_transport.h"
#include "esp_hci_driver.h"
#include "esp_hci_internal.h"

static int
ble_transport_dummy_host_recv_cb(hci_driver_data_type_t type, uint8_t *data, uint16_t len)
{
    if (type == HCI_DRIVER_TYPE_ACL) {
        os_mbuf_free_chain((struct os_mbuf *)data);
    } else if (type == HCI_DRIVER_TYPE_ISO) {
        free(data);
    } else {
#if MYNEWT_VAL(MP_RUNTIME_ALLOC)
        ble_transport_free(BLE_HCI_EVT, data);
#else
        ble_transport_free(data);
#endif
    }
    return 0;
}

static int
ble_transport_host_recv_cb(hci_driver_data_type_t type, uint8_t *data, uint16_t len)
{
    extern int printf(const char *, ...);
    printf("hci: host_recv type=%d len=%u\n", (int)type, (unsigned)len);
    int rc = 0;
    if (type == HCI_DRIVER_TYPE_ACL) {
        { struct os_mbuf *om = (struct os_mbuf *)data;
          extern int printf(const char *, ...);
          printf("hci: acl rx om=%p dlen=%u pb=0x%02x first=%02x:%02x:%02x:%02x\n",
                 (void *)om, (unsigned)(om ? om->om_len : 0),
                 (unsigned)(om ? (om->om_data[-1] & 0x30) : 0),
                 om && om->om_len > 0 ? om->om_data[0] : 0,
                 om && om->om_len > 1 ? om->om_data[1] : 0,
                 om && om->om_len > 2 ? om->om_data[2] : 0,
                 om && om->om_len > 3 ? om->om_data[3] : 0); }
#if CONFIG_BT_NIMBLE_ROLE_CENTRAL || CONFIG_BT_NIMBLE_ROLE_PERIPHERAL
        rc = ble_transport_to_hs_acl((struct os_mbuf *)data);
        { extern int printf(const char *, ...);
          printf("hci: acl dispatch rc=%d\n", rc); }
#else
        os_mbuf_free_chain((struct os_mbuf *)data);
#endif
    }
#if MYNEWT_VAL(BLE_ISO)
    else if (type == HCI_DRIVER_TYPE_ISO) {
        rc = ble_transport_to_hs_iso_v2(data, len);
    }
#else
    else if (type == HCI_DRIVER_TYPE_ISO) {
        free(data);
    }
#endif /* MYNEWT_VAL(BLE_ISO) */
    else if (type == HCI_DRIVER_TYPE_EVT) {
        rc = ble_transport_to_hs_evt(data);
    } else {
#if MYNEWT_VAL(MP_RUNTIME_ALLOC)
        ble_transport_free(BLE_HCI_EVT, data);
#else
        ble_transport_free(data);
#endif
    }
    return rc;
}

int
ble_transport_to_ll_cmd_impl(void *buf)
{
    hci_driver_packet_t *pkt;
    uint16_t len;

    extern int printf(const char *, ...);
    printf("hci: to_ll_cmd impl buf=%p\n", buf);
    pkt = HCI_DRIVER_D2P(buf);
    /* buf layout is [Opcode L][Opcode H][Len][Params] (no type prefix);
     * buf+2 IS the parameter length byte and len+3 correctly covers opcode(2)+len(1)+params. */
    len = *(uint8_t *)(buf + 2);
    pkt->length = len + 3;
    { unsigned c; __asm__ volatile("rdcycle %0" : "=r"(c));
      printf("hci: cyc=%u\n", (unsigned)(c / 1000u)); }
    printf("hci: pkt=%p type=%d len=%u dptr=%p d0=%02x %02x %02x\n", (void*)pkt,
           (int)pkt->type, (unsigned)pkt->length, (void*)pkt->data,
           pkt->data ? pkt->data[0] : 0, pkt->data ? pkt->data[1] : 0,
           pkt->data ? pkt->data[2] : 0);
    printf("hci: raw %02x %02x %02x %02x %02x %02x %02x %02x\n",
           pkt->data ? pkt->data[0] : 0, pkt->data ? pkt->data[1] : 0,
           pkt->data ? pkt->data[2] : 0, pkt->data ? pkt->data[3] : 0,
           pkt->data ? pkt->data[4] : 0, pkt->data ? pkt->data[5] : 0,
           pkt->data ? pkt->data[6] : 0, pkt->data ? pkt->data[7] : 0);
    int _rc = hci_driver_host_cmd_tx((uint8_t *)pkt);
    printf("hci: cmd_tx rc=%d\n", _rc);
    return _rc;
}

int
ble_transport_to_ll_acl_impl(struct os_mbuf *om)
{
    int rc = hci_driver_host_acl_tx((uint8_t *)om, 0);
    if (rc != 0) {
        os_mbuf_free_chain(om);
    }
    return rc;
}

void
ble_transport_ll_init(void)
{
    extern int printf(const char *, ...);
    printf("hci: ll_init cb=%p\n", (void *)ble_transport_host_recv_cb);
    hci_driver_host_callback_register(ble_transport_host_recv_cb);
}

void
ble_transport_ll_deinit(void)
{
    hci_driver_host_callback_register(ble_transport_dummy_host_recv_cb);
}

void *
ble_transport_alloc_cmd(void)
{
    hci_driver_packet_t *pkt = NULL;
    
    pkt = btdm_hci_trans_buf_alloc(HCI_DRIVER_TYPE_CMD, 0);
    assert(pkt);
    pkt->type = HCI_DRIVER_TYPE_CMD;

    return pkt->data;   
}

#if MYNEWT_VAL(MP_RUNTIME_ALLOC)
void
ble_transport_free(uint8_t type, void *buf)
{
    r_ble_hci_trans_buf_free(buf);
}
#else
void
ble_transport_free(void *buf)
{
    r_ble_hci_trans_buf_free(buf);
}
#endif
