//go:build llgo && baremetal && (esp32c3flash || esp32s3)

#if defined(__riscv) || defined(__XTENSA__)
/*
 * Licensed to the Apache Software Foundation (ASF) under one
 * or more contributor license agreements.  See the NOTICE file
 * distributed with this work for additional information
 * regarding copyright ownership.  The ASF licenses this file
 * to you under the Apache License, Version 2.0 (the
 * "License"); you may not use this file except in compliance
 * with the License.  You may obtain a copy of the License at
 *
 *  http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */
#include <stdint.h>
#include <stddef.h>
#include <string.h>
#include <errno.h>
#include <stdio.h>
#include "os/os.h"
#include "nimble/hci_common.h"
#include "host/ble_gap.h"
#include "ble_hs_priv.h"
#include "ble_hs_resolv_priv.h"
#include "esp_nimble_mem.h"
#include "host/ble_hs_log.h"
#if MYNEWT_VAL(BLE_ISO)
#include "host/ble_hs_iso.h"
#endif /* MYNEWT_VAL(BLE_ISO) */

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
struct ble_gap_reattempt_ctxt {
    ble_addr_t peer_addr;
    uint8_t count;
}reattempt_conn;
#endif

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
extern int ble_gap_master_connect_reattempt(uint16_t conn_handle);
#endif
#if MYNEWT_VAL(BLE_ROLE_PERIPHERAL)  || MYNEWT_VAL(BLE_ROLE_BROADCASTER)
extern int ble_gap_slave_adv_reattempt(void);
#endif
#if !MYNEWT_VAL(BT_NIMBLE_MEM_OPTIMIZATION)
extern int slave_conn[MYNEWT_VAL(BLE_MAX_CONNECTIONS) + 1];
#endif
#endif


#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)

#if (NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)) || \
    (NIMBLE_BLE_CONNECT &&  MYNEWT_VAL(BLE_EXT_ADV) && !MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)) || \
    (NIMBLE_BLE_CONNECT &&  MYNEWT_VAL(BLE_EXT_ADV)) || \
     MYNEWT_VAL(BLE_QUEUE_CONG_CHECK) || \
    (MYNEWT_VAL(BLE_EXT_ADV) && ((NIMBLE_BLE_CONNECT && (MYNEWT_VAL(BLE_ROLE_PERIPHERAL) || MYNEWT_VAL(BLE_ROLE_BROADCASTER))) || \
                                  (MYNEWT_VAL(BLE_ROLE_PERIPHERAL) || MYNEWT_VAL(BLE_ROLE_BROADCASTER))))

typedef struct {

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)
    struct ble_gap_reattempt_ctxt {
        ble_addr_t peer_addr;
        uint8_t count;
    } reattempt_ctx;
#endif

#if MYNEWT_VAL(BLE_QUEUE_CONG_CHECK)
    struct ble_npl_mutex list_lock;
    uint16_t adv_list_count;
#endif

#if ((NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_EXT_ADV)) || \
     (MYNEWT_VAL(BLE_EXT_ADV) && (MYNEWT_VAL(BLE_ROLE_PERIPHERAL) || MYNEWT_VAL(BLE_ROLE_BROADCASTER)) && \
      (NIMBLE_BLE_CONNECT || (MYNEWT_VAL(BLE_ROLE_PERIPHERAL) || MYNEWT_VAL(BLE_ROLE_BROADCASTER)))))
    struct ble_gap_conn_complete conn_complete;
    bool conn_complete_valid;
#endif
}ble_hci_ctx_t;

static ble_hci_ctx_t *ble_hci_ctx;

#define reattempt_conn      (ble_hci_ctx->reattempt_ctx)
#if MYNEWT_VAL(BLE_QUEUE_CONG_CHECK)
#define adv_list_lock       (ble_hci_ctx->list_lock)
#define ble_adv_list_count  (ble_hci_ctx->adv_list_count)
#endif

#if ((NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_EXT_ADV)) || \
     (MYNEWT_VAL(BLE_EXT_ADV) && (MYNEWT_VAL(BLE_ROLE_PERIPHERAL) || MYNEWT_VAL(BLE_ROLE_BROADCASTER)) && \
      (NIMBLE_BLE_CONNECT || (MYNEWT_VAL(BLE_ROLE_PERIPHERAL) || MYNEWT_VAL(BLE_ROLE_BROADCASTER)))))
#define pend_conn_complete  (ble_hci_ctx->conn_complete)
#define pend_conn_complete_valid (ble_hci_ctx->conn_complete_valid)
#endif

#endif
#else

#if MYNEWT_VAL(BLE_QUEUE_CONG_CHECK)
static struct ble_npl_mutex adv_list_lock;
static uint16_t ble_adv_list_count;
#endif
#endif


#if MYNEWT_VAL(BLE_QUEUE_CONG_CHECK)
#define  BLE_ADV_LIST_MAX_LENGTH    50
#define  BLE_ADV_LIST_MAX_COUNT     200
#endif

#if MYNEWT_VAL(BLE_CHANNEL_SOUNDING)
#include "ble_cs_priv.h"
#endif

_Static_assert(sizeof (struct hci_data_hdr) == BLE_HCI_DATA_HDR_SZ,
               "struct hci_data_hdr must be 4 bytes");

typedef int ble_hs_hci_evt_fn(uint8_t event_code, const void *data,
                              unsigned int len);
static ble_hs_hci_evt_fn ble_hs_hci_evt_hw_error;
static ble_hs_hci_evt_fn ble_hs_hci_evt_num_completed_pkts;
#if NIMBLE_BLE_CONNECT
static ble_hs_hci_evt_fn ble_hs_hci_evt_disconn_complete;
#if NIMBLE_BLE_SM
static ble_hs_hci_evt_fn ble_hs_hci_evt_encrypt_change;
static ble_hs_hci_evt_fn ble_hs_hci_evt_enc_key_refresh;
#endif
static ble_hs_hci_evt_fn ble_hs_hci_evt_rd_rem_ver_complete;
#endif
static ble_hs_hci_evt_fn ble_hs_hci_evt_le_meta;
#if MYNEWT_VAL(BLE_HCI_VS)
static ble_hs_hci_evt_fn ble_hs_hci_evt_vs;
#endif

#if MYNEWT_VAL(BLE_DTM_MODE_TEST)
static ble_hs_hci_evt_fn ble_hs_hci_evt_rx_test;
static ble_hs_hci_evt_fn ble_hs_hci_evt_tx_test;
static ble_hs_hci_evt_fn ble_hs_hci_evt_end_test;
#endif

typedef int ble_hs_hci_evt_le_fn(uint8_t subevent, const void *data,
                                 unsigned int len);

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_adv_rpt;
#endif

#if NIMBLE_BLE_CONNECT
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_conn_complete;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_conn_upd_complete;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_lt_key_req;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_conn_parm_req;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_data_len_change;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_phy_update_complete;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_enh_conn_complete;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_rd_rem_used_feat_complete;
#endif
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_dir_adv_rpt;
#endif
#if MYNEWT_VAL(BLE_EXT_ADV)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_ext_adv_rpt;
#endif
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_scan_timeout;
#endif
#if MYNEWT_VAL(BLE_ROLE_PERIPHERAL)  || MYNEWT_VAL(BLE_ROLE_BROADCASTER)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_adv_set_terminated;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_scan_req_rcvd;
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_periodic_adv_sync_estab;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_periodic_adv_rpt;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_periodic_adv_sync_lost;
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_periodic_adv_sync_transfer;
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV_SYNC_BIGINFO_REPORTS) && !MYNEWT_VAL(BLE_ISO)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_biginfo_adv_report;
#endif
#if MYNEWT_VAL(BLE_POWER_CONTROL)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_pathloss_threshold;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_transmit_power_report;
#endif
#if MYNEWT_VAL(BLE_CONN_SUBRATING)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_subrate_change;
#endif
#if MYNEWT_VAL(BLE_AOA_AOD)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_connless_iq_report;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_conn_iq_report;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_cte_req_failed;
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_periodic_adv_subev_data_req;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_periodic_adv_subev_resp_rep;
#endif

#if MYNEWT_VAL(BLE_ISO)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_cis_estab;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_cis_request;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_create_big_comp;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_term_big_comp;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_big_sync_estab;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_big_sync_lost;
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_biginfo_adv_rpt;
#if MYNEWT_VAL(BLE_ISO_CIS_ESTAB_V2)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_cis_estab_v2;
#endif /* MYNEWT_VAL(BLE_ISO_CIS_ESTAB_V2) */
#endif /* MYNEWT_VAL(BLE_ISO) */
#if NIMBLE_BLE_CONNECT
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_rd_all_rem_feat;
#endif
#if MYNEWT_VAL(BLE_FRAME_SPACE_UPDATE)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_frame_space_update;
#endif
#if MYNEWT_VAL(BLE_UTP_OTA)
static ble_hs_hci_evt_le_fn ble_hs_hci_evt_le_utp_receive;
#endif
#if MYNEWT_VAL(BLE_MONITOR_ADV)
static ble_hs_hci_evt_le_fn ble_hci_ev_le_subev_monitor_adv_report;
#endif

/* Statistics */
struct host_hci_stats {
    uint32_t events_rxd;
    uint32_t good_acks_rxd;
    uint32_t bad_acks_rxd;
    uint32_t unknown_events_rxd;
};

#define BLE_HS_HCI_EVT_TIMEOUT        50      /* Milliseconds. */

#if MYNEWT_VAL(BLE_EXT_ADV)
#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
#if NIMBLE_BLE_CONNECT || \
    (MYNEWT_VAL(BLE_ROLE_PERIPHERAL) || MYNEWT_VAL(BLE_ROLE_BROADCASTER))
static struct ble_gap_conn_complete pend_conn_complete;
static bool pend_conn_complete_valid;
#endif
#endif
#endif

/** Dispatch table for incoming HCI events.  Sorted by event code field. */
struct ble_hs_hci_evt_dispatch_entry {
    uint8_t event_code;
    ble_hs_hci_evt_fn *cb;
};

static const struct ble_hs_hci_evt_dispatch_entry ble_hs_hci_evt_dispatch[] = {
    { BLE_HCI_EVCODE_LE_META, ble_hs_hci_evt_le_meta },
    { BLE_HCI_EVCODE_NUM_COMP_PKTS, ble_hs_hci_evt_num_completed_pkts },
#if NIMBLE_BLE_CONNECT
    { BLE_HCI_EVCODE_RD_REM_VER_INFO_CMP, ble_hs_hci_evt_rd_rem_ver_complete },
    { BLE_HCI_EVCODE_DISCONN_CMP, ble_hs_hci_evt_disconn_complete },
#if NIMBLE_BLE_SM
    { BLE_HCI_EVCODE_ENCRYPT_CHG, ble_hs_hci_evt_encrypt_change },
    { BLE_HCI_EVCODE_ENC_KEY_REFRESH, ble_hs_hci_evt_enc_key_refresh },
#endif
#endif
    { BLE_HCI_EVCODE_HW_ERROR, ble_hs_hci_evt_hw_error },
#if MYNEWT_VAL(BLE_HCI_VS)
    { BLE_HCI_EVCODE_VS, ble_hs_hci_evt_vs },
#endif
#if MYNEWT_VAL(BLE_DTM_MODE_TEST)
    { BLE_HCI_OCF_LE_RX_TEST, ble_hs_hci_evt_rx_test },
    { BLE_HCI_OCF_LE_TX_TEST, ble_hs_hci_evt_tx_test },
    { BLE_HCI_OCF_LE_TEST_END, ble_hs_hci_evt_end_test },
    { BLE_HCI_OCF_LE_RX_TEST_V2, ble_hs_hci_evt_rx_test },
    { BLE_HCI_OCF_LE_TX_TEST_V2, ble_hs_hci_evt_tx_test },
#endif
};

#define BLE_HS_HCI_EVT_DISPATCH_SZ \
    (sizeof ble_hs_hci_evt_dispatch / sizeof ble_hs_hci_evt_dispatch[0])

static ble_hs_hci_evt_le_fn * const ble_hs_hci_evt_le_dispatch[] = {
#if NIMBLE_BLE_CONNECT
    [BLE_HCI_LE_SUBEV_CONN_COMPLETE] = ble_hs_hci_evt_le_conn_complete,
#endif
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
    [BLE_HCI_LE_SUBEV_ADV_RPT] = ble_hs_hci_evt_le_adv_rpt,
#endif
#if NIMBLE_BLE_CONNECT
    [BLE_HCI_LE_SUBEV_CONN_UPD_COMPLETE] = ble_hs_hci_evt_le_conn_upd_complete,
    [BLE_HCI_LE_SUBEV_LT_KEY_REQ] = ble_hs_hci_evt_le_lt_key_req,
    [BLE_HCI_LE_SUBEV_REM_CONN_PARM_REQ] = ble_hs_hci_evt_le_conn_parm_req,
    [BLE_HCI_LE_SUBEV_DATA_LEN_CHG] = ble_hs_hci_evt_le_data_len_change,
    [BLE_HCI_LE_SUBEV_ENH_CONN_COMPLETE] = ble_hs_hci_evt_le_enh_conn_complete,
#endif
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
    [BLE_HCI_LE_SUBEV_DIRECT_ADV_RPT] = ble_hs_hci_evt_le_dir_adv_rpt,
#endif
#if NIMBLE_BLE_CONNECT
    [BLE_HCI_LE_SUBEV_PHY_UPDATE_COMPLETE] = ble_hs_hci_evt_le_phy_update_complete,
#endif
#if MYNEWT_VAL(BLE_EXT_ADV)
    [BLE_HCI_LE_SUBEV_EXT_ADV_RPT] = ble_hs_hci_evt_le_ext_adv_rpt,
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV)
    [BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_ESTAB] = ble_hs_hci_evt_le_periodic_adv_sync_estab,
    [BLE_HCI_LE_SUBEV_PERIODIC_ADV_RPT] = ble_hs_hci_evt_le_periodic_adv_rpt,
    [BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_LOST] = ble_hs_hci_evt_le_periodic_adv_sync_lost,
#endif
#if NIMBLE_BLE_CONNECT
    [BLE_HCI_LE_SUBEV_RD_REM_USED_FEAT] = ble_hs_hci_evt_le_rd_rem_used_feat_complete,
#endif
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
    [BLE_HCI_LE_SUBEV_SCAN_TIMEOUT] = ble_hs_hci_evt_le_scan_timeout,
#endif
#if MYNEWT_VAL(BLE_ROLE_PERIPHERAL)  || MYNEWT_VAL(BLE_ROLE_BROADCASTER)
    [BLE_HCI_LE_SUBEV_ADV_SET_TERMINATED] = ble_hs_hci_evt_le_adv_set_terminated,
    [BLE_HCI_LE_SUBEV_SCAN_REQ_RCVD] = ble_hs_hci_evt_le_scan_req_rcvd,
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV)
    [BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_TRANSFER] = ble_hs_hci_evt_le_periodic_adv_sync_transfer,
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV_SYNC_BIGINFO_REPORTS) && !MYNEWT_VAL(BLE_ISO)
    [BLE_HCI_LE_SUBEV_BIGINFO_ADV_REPORT] = ble_hs_hci_evt_le_biginfo_adv_report,
#endif
#if MYNEWT_VAL(BLE_POWER_CONTROL)
    [BLE_HCI_LE_SUBEV_PATH_LOSS_THRESHOLD] = ble_hs_hci_evt_le_pathloss_threshold,
    [BLE_HCI_LE_SUBEV_TRANSMIT_POWER_REPORT] = ble_hs_hci_evt_le_transmit_power_report,
#endif
#if MYNEWT_VAL(BLE_CONN_SUBRATING)
    [BLE_HCI_LE_SUBEV_SUBRATE_CHANGE] = ble_hs_hci_evt_le_subrate_change,
#endif
#if MYNEWT_VAL(BLE_AOA_AOD)
    [BLE_HCI_LE_SUBEV_CONNLESS_IQ_RPT] = ble_hs_hci_evt_le_connless_iq_report,
    [BLE_HCI_LE_SUBEV_CONN_IQ_RPT] = ble_hs_hci_evt_le_conn_iq_report,
    [BLE_HCI_LE_SUBEV_CTE_REQ_FAILED] = ble_hs_hci_evt_le_cte_req_failed,
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    [BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_ESTAB_V2] = ble_hs_hci_evt_le_periodic_adv_sync_estab,
    [BLE_HCI_LE_SUBEV_PERIODIC_ADV_RPT_V2] = ble_hs_hci_evt_le_periodic_adv_rpt,
    [BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_TRANSFER_V2] = ble_hs_hci_evt_le_periodic_adv_sync_transfer,
    [BLE_HCI_LE_SUBEV_PERIODIC_ADV_SUBEV_DATA_REQ] = ble_hs_hci_evt_le_periodic_adv_subev_data_req,
    [BLE_HCI_LE_SUBEV_PERIODIC_ADV_RESP_REPORT] = ble_hs_hci_evt_le_periodic_adv_subev_resp_rep,
    [BLE_HCI_LE_SUBEV_ENH_CONN_COMPLETE_V2] = ble_hs_hci_evt_le_enh_conn_complete,
#endif
#if MYNEWT_VAL(BLE_ISO)
    [BLE_HCI_LE_SUBEV_CIS_ESTABLISHED] = ble_hs_hci_evt_le_cis_estab,
    [BLE_HCI_LE_SUBEV_CIS_REQUEST] = ble_hs_hci_evt_le_cis_request,
    [BLE_HCI_LE_SUBEV_CREATE_BIG_COMPLETE] = ble_hs_hci_evt_le_create_big_comp,
    [BLE_HCI_LE_SUBEV_TERMINATE_BIG_COMPLETE] = ble_hs_hci_evt_le_term_big_comp,
    [BLE_HCI_LE_SUBEV_BIG_SYNC_ESTABLISHED] = ble_hs_hci_evt_le_big_sync_estab,
    [BLE_HCI_LE_SUBEV_BIG_SYNC_LOST] = ble_hs_hci_evt_le_big_sync_lost,
    [BLE_HCI_LE_SUBEV_BIGINFO_ADV_REPORT] = ble_hs_hci_evt_le_biginfo_adv_rpt,
#if MYNEWT_VAL(BLE_ISO_CIS_ESTAB_V2)
    [BLE_HCI_LE_SUBEV_CIS_ESTABLISHED_V2] = ble_hs_hci_evt_le_cis_estab_v2,
#endif /* MYNEWT_VAL(BLE_ISO_CIS_ESTAB_V2) */
#endif /* MYNEWT_VAL(BLE_ISO) */
#if MYNEWT_VAL(BLE_CHANNEL_SOUNDING)
    [BLE_HCI_LE_SUBEV_CS_RD_REM_SUPP_CAP_COMPLETE] = ble_hs_hci_evt_le_cs_rd_rem_supp_cap_complete,
    [BLE_HCI_LE_SUBEV_CS_RD_REM_FAE_COMPLETE] = ble_hs_hci_evt_le_cs_rd_rem_fae_complete,
    [BLE_HCI_LE_SUBEV_CS_SEC_ENABLE_COMPLETE] = ble_hs_hci_evt_le_cs_sec_enable_complete,
    [BLE_HCI_LE_SUBEV_CS_CONFIG_COMPLETE] = ble_hs_hci_evt_le_cs_config_complete,
    [BLE_HCI_LE_SUBEV_CS_PROC_ENABLE_COMPLETE] = ble_hs_hci_evt_le_cs_proc_enable_complete,
    [BLE_HCI_LE_SUBEV_CS_SUBEVENT_RESULT] = ble_hs_hci_evt_le_cs_subevent_result,
    [BLE_HCI_LE_SUBEV_CS_SUBEVENT_RESULT_CONTINUE] = ble_hs_hci_evt_le_cs_subevent_result_continue,
    [BLE_HCI_LE_SUBEV_CS_TEST_END_COMPLETE] = ble_hs_hci_evt_le_cs_test_end_complete,
#endif
#if NIMBLE_BLE_CONNECT
    [BLE_HCI_LE_SUBEV_RD_ALL_REM_FEAT] = ble_hs_hci_evt_le_rd_all_rem_feat,
#endif
#if MYNEWT_VAL(BLE_MONITOR_ADV)
    [BLE_HCI_LE_SUBEV_MONITOR_ADV_REPORT] = ble_hci_ev_le_subev_monitor_adv_report,
#endif
#if MYNEWT_VAL(BLE_FRAME_SPACE_UPDATE)
    [BLE_HCI_LE_SUBEV_FRAME_SPACE_UPDATE_COMPLETE] = ble_hs_hci_evt_le_frame_space_update,
#endif
#if MYNEWT_VAL(BLE_UTP_OTA)
    [BLE_HCI_LE_SUBEV_UTP_RECEIVE] = ble_hs_hci_evt_le_utp_receive,
#endif
};


#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)

#if (NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)) || \
    (NIMBLE_BLE_CONNECT &&  MYNEWT_VAL(BLE_EXT_ADV) && !MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)) || \
    (NIMBLE_BLE_CONNECT &&  MYNEWT_VAL(BLE_EXT_ADV)) || \
     MYNEWT_VAL(BLE_QUEUE_CONG_CHECK) || \
    (MYNEWT_VAL(BLE_EXT_ADV) && (MYNEWT_VAL(BLE_ROLE_PERIPHERAL) || MYNEWT_VAL(BLE_ROLE_BROADCASTER)))
static int ble_hs_hci_ensure_ctx(void)
{
    if (ble_hci_ctx) {
        return 0;
    }

    ble_hci_ctx = nimble_platform_mem_calloc (1, sizeof(* ble_hci_ctx));

    if (!ble_hci_ctx) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
        return BLE_HS_ENOMEM;
    }

    return 0;
}

void ble_hs_hci_ctx_free(void)
{
    if (ble_hci_ctx) {
        nimble_platform_mem_free(ble_hci_ctx);
        ble_hci_ctx = NULL;
    }
}
#else
void ble_hs_hci_ctx_free(void)
{
    /* Empty function */
}
#endif
#endif

#define BLE_HS_HCI_EVT_LE_DISPATCH_SZ \
    (sizeof ble_hs_hci_evt_le_dispatch / sizeof ble_hs_hci_evt_le_dispatch[0])

static const struct ble_hs_hci_evt_dispatch_entry *
ble_hs_hci_evt_dispatch_find(uint8_t event_code)
{
    const struct ble_hs_hci_evt_dispatch_entry *entry;
    unsigned int i;

    for (i = 0; i < BLE_HS_HCI_EVT_DISPATCH_SZ; i++) {
        entry = ble_hs_hci_evt_dispatch + i;
        if (entry->event_code == event_code) {
            return entry;
        }
    }

    return NULL;
}

static const uint8_t ble_hs_conn_null_addr[6];

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY) && \
    MYNEWT_VAL(BLE_HOST_BASED_PRIVACY_RESOLVE_ON_SCAN)
static inline void
ble_hs_hci_evt_resolve_rpa(ble_addr_t *addr)
{
    struct ble_hs_resolv_entry *rl;

    ble_hs_lock();
    rl = ble_hs_resolv_rpa_addr(addr->val, addr->type);
    if (rl != NULL) {
        if (addr->type == BLE_ADDR_RANDOM) {
            rl->rl_isrpa = 1;
        }

        memcpy(addr->val, rl->rl_identity_addr, BLE_DEV_ADDR_LEN);
        addr->type = rl->rl_addr_type;
    }
    ble_hs_unlock();
}
#endif

static ble_hs_hci_evt_le_fn *
ble_hs_hci_evt_le_dispatch_find(uint8_t event_code)
{
    if (event_code >= BLE_HS_HCI_EVT_LE_DISPATCH_SZ) {
        return NULL;
    }
    return ble_hs_hci_evt_le_dispatch[event_code];
}

#if MYNEWT_VAL(BLE_ISO)
static int ble_hs_hci_evt_le_cis_disconn(const struct ble_hci_ev_disconn_cmp *ev);
#endif /* MYNEWT_VAL(BLE_ISO) */

#if NIMBLE_BLE_CONNECT
static int
ble_hs_hci_evt_disconn_complete(uint8_t event_code, const void *data,
                                unsigned int len)
{
    const struct ble_hci_ev_disconn_cmp *ev = data;
    const struct ble_hs_conn *conn;
#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)
    uint32_t conn_flags = 0;
    int conn_slave = 0;
    bool conn_found = false;
#endif

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && MYNEWT_VAL(BT_NIMBLE_MEM_OPTIMIZATION)
    bool should_reattempt = false;
#endif

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_hs_lock();
    conn = ble_hs_conn_find(le16toh(ev->conn_handle));
    if (conn != NULL) {
        ble_hs_hci_add_avail_pkts(conn->bhc_outstanding_pkts);
#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)
        conn_flags = conn->bhc_flags;
        conn_slave = conn->slave_conn;
        conn_found = true;
#endif
    }
    ble_hs_unlock();

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)
    if (conn_found) {
        uint16_t handle;
	int rc;

#if MYNEWT_VAL(BT_NIMBLE_MEM_OPTIMIZATION)
        should_reattempt = (!conn_slave && ev->reason == BLE_ERR_CONN_SPVN_TMO);
#endif
	/* For master role, check if failure reason is 0x3E, to restart connect attempt
	 * For slave role, check whether
	 *   a. Failure reason is 0x3E
	 *   b. Connect event was not posted and 0x8 was received
	 *  Restart advertising in above reasons for slave.
	 */
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
	if (ble_hs_hci_ensure_ctx()) {
	    BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
	    return BLE_HS_ENOMEM;
	}
#endif

        if ((conn_flags & BLE_HS_CONN_F_MASTER) && \
	    (ev->reason == BLE_ERR_CONN_ESTABLISHMENT)) {  // master
	    if (reattempt_conn.count < MAX_REATTEMPT_ALLOWED) {
                /* Go for connection */
                BLE_HS_LOG(INFO, "Reattempt connection; reason = 0x%x, status = %d,"
                                 "reattempt count = %d ", ev->reason, ev->status,
                                  reattempt_conn.count);
                reattempt_conn.count += 1;

		handle = le16toh(ev->conn_handle);
		/* Post event to interested application */
		ble_gap_reattempt_count(handle, reattempt_conn.count);
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
                rc = ble_gap_master_connect_reattempt(handle);
		if (rc != 0) {
		    BLE_HS_LOG(INFO, "Master reconnect attempt failed; rc = %d", rc);
		}
#endif
	    } else {
	        /* Exhausted attempts */
		memset(&reattempt_conn, 0x0, sizeof (struct ble_gap_reattempt_ctxt));
	    }
	}
#if MYNEWT_VAL(BT_NIMBLE_MEM_OPTIMIZATION)
	else if (!(conn_flags & BLE_HS_CONN_F_MASTER) && \
		((ev->reason == BLE_ERR_CONN_ESTABLISHMENT) || should_reattempt)) {
#else
	else if (!(conn_flags & BLE_HS_CONN_F_MASTER) && \
		((ev->reason == BLE_ERR_CONN_ESTABLISHMENT) || \
		(!conn_slave && ev->reason == BLE_ERR_CONN_SPVN_TMO))) { //slave
#endif
	    BLE_HS_LOG(INFO, "Reattempt advertising; reason: 0x%x, status = %x",
                             ev->reason, ev->status);
            ble_l2cap_sig_conn_broken(ev->conn_handle, BLE_ERR_CONN_ESTABLISHMENT);
            ble_sm_connection_broken(ev->conn_handle);
#if MYNEWT_VAL(BLE_GATTS)
	    ble_gatts_connection_broken(ev->conn_handle);
#endif
#if MYNEWT_VAL(BLE_GATTC)
	    ble_gattc_connection_broken(ev->conn_handle);
#endif
            ble_hs_flow_connection_broken(ev->conn_handle);;
#if MYNEWT_VAL(BLE_GATT_CACHING)
            ble_gattc_cache_conn_broken(ev->conn_handle);
#endif
            rc = ble_hs_atomic_conn_delete(ev->conn_handle);
            if (rc != 0) {
                return rc;
            }

#if MYNEWT_VAL(BLE_ROLE_PERIPHERAL)  || MYNEWT_VAL(BLE_ROLE_BROADCASTER)
            rc = ble_gap_slave_adv_reattempt();
            if (rc != 0) {
                BLE_HS_LOG(INFO, "Adv reattempt failed; rc= %d ", rc);
            }

            return 0;  // Restart advertising, so don't post disconnect event
#endif
	} else {
            /* Normal disconnect. Reset the structure */
            memset(&reattempt_conn, 0x0, sizeof (struct ble_gap_reattempt_ctxt));
	}
    }
#endif

#if MYNEWT_VAL(BLE_ISO)
    if (conn) {
        ble_gap_rx_disconn_complete(ev);
    } else {
        ble_hs_hci_evt_le_cis_disconn(ev);
    }
#else /* MYNEWT_VAL(BLE_ISO) */
    ble_gap_rx_disconn_complete(ev);
#endif /* MYNEWT_VAL(BLE_ISO) */

    /* The connection termination may have freed up some capacity in the
     * controller for additional ACL data packets.  Wake up any stalled
     * connections.
     */
#if NIMBLE_BLE_CONNECT
    ble_hs_wakeup_tx();
#endif

    return 0;
}

#if NIMBLE_BLE_SM
static int
ble_hs_hci_evt_encrypt_change(uint8_t event_code, const void *data,
                              unsigned int len)
{
    const struct ble_hci_ev_enrypt_chg *ev = data;

    if (len != sizeof (*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_sm_enc_change_rx(ev);

    return 0;
}
#endif
#endif
static int
ble_hs_hci_evt_hw_error(uint8_t event_code, const void *data, unsigned int len)
{
    const struct ble_hci_ev_hw_error *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_hs_hw_error(ev->hw_code);

    return 0;
}

#if NIMBLE_BLE_CONNECT && NIMBLE_BLE_SM
static int
ble_hs_hci_evt_enc_key_refresh(uint8_t event_code, const void *data,
                               unsigned int len)
{
    const struct ble_hci_ev_enc_key_refresh *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_sm_enc_key_refresh_rx(ev);

    return 0;
}
#endif

static int
ble_hs_hci_evt_num_completed_pkts(uint8_t event_code, const void *data,
                                  unsigned int len)
{
    const struct ble_hci_ev_num_comp_pkts *ev = data;
    struct ble_hs_conn *conn;
    uint16_t num_pkts;
    int i;

    if (len < sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (len != sizeof(*ev) + (ev->count * sizeof(ev->completed[0]))) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    for (i = 0; i < ev->count; i++) {
        num_pkts = le16toh(ev->completed[i].packets);

        if (num_pkts > 0) {
            ble_hs_lock();
            conn = ble_hs_conn_find(le16toh(ev->completed[i].handle));
            if (conn != NULL) {
                if (conn->bhc_outstanding_pkts < num_pkts) {
                    ble_hs_sched_reset(BLE_HS_ECONTROLLER);
                } else {
                    conn->bhc_outstanding_pkts -= num_pkts;
                }

                ble_hs_hci_add_avail_pkts(num_pkts);
#if MYNEWT_VAL(BLE_ISO_STD_FLOW_CTRL)
            } else {
                ble_hs_hci_add_iso_avail_pkts(le16toh(ev->completed[i].handle), num_pkts);
#endif /* MYNEWT_VAL(BLE_ISO_STD_FLOW_CTRL) */
            }
            ble_hs_unlock();
        }
    }

#if NIMBLE_BLE_CONNECT
    /* If any transmissions have stalled, wake them up now. */
    ble_hs_wakeup_tx();
#endif

    return 0;
}

#if MYNEWT_VAL(BLE_HCI_VS)
static int
ble_hs_hci_evt_vs(uint8_t event_code, const void *data, unsigned int len)
{
    const struct ble_hci_ev_vs *ev = data;

    if (len < sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_vs_hci_event(data, len);

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_DTM_MODE_TEST)
static int
ble_hs_hci_evt_rx_test(uint8_t event_code, const void *data, unsigned int len)
{
    if (len < sizeof(struct ble_hci_ev_command_complete)) {
        return BLE_HS_ECONTROLLER;
    }
    ble_gap_rx_test_evt(data, len);

    return 0;
}

static int
ble_hs_hci_evt_tx_test(uint8_t event_code, const void *data, unsigned int len)
{
    ble_gap_tx_test_evt(data, len);

    return 0;
}

static int
ble_hs_hci_evt_end_test(uint8_t event_code, const void *data, unsigned int len)
{
    ble_gap_end_test_evt(data, len);

    return 0;
}
#endif

static int
ble_hs_hci_evt_le_meta(uint8_t event_code, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_meta *ev = data;
    ble_hs_hci_evt_le_fn *fn;

    if (len < sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    fn = ble_hs_hci_evt_le_dispatch_find(ev->subevent);
    if (fn) {
        return fn(ev->subevent, data, len);
    }

    return 0;
}


#if NIMBLE_BLE_CONNECT
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
static void
ble_hs_hci_evt_conn_norm_handles(struct ble_gap_conn_complete *evt)
{
    if (evt->status != BLE_ERR_SUCCESS) {
        evt->adv_handle = 0xff;
        evt->sync_handle = 0xffff;
        return;
    }

    switch (evt->role) {
    case BLE_HCI_LE_CONN_COMPLETE_ROLE_MASTER:
        evt->sync_handle = 0xffff;
        if (evt->adv_handle > 0xef) {
            evt->adv_handle = 0xff;
        }
        break;

    case BLE_HCI_LE_CONN_COMPLETE_ROLE_SLAVE:
        evt->adv_handle = 0xff;
        if (evt->sync_handle > 0x0eff) {
            evt->sync_handle = 0xffff;
        }
        break;

    default:
        evt->adv_handle = 0xff;
        evt->sync_handle = 0xffff;
        break;
    }
}

static bool
ble_hs_hci_evt_pawr_conn(struct ble_gap_conn_complete *evt,
                         bool handles_present)
{
    struct ble_hs_periodic_sync *psync;

    /* Only a peripheral is identified by the sync handle. */
    if (evt->status == BLE_ERR_SUCCESS &&
        evt->role != BLE_HCI_LE_CONN_COMPLETE_ROLE_SLAVE) {
        return false;
    }

    ble_hs_lock();
    /*
     * The sync handle is only meaningful on a successful V2 event; it has
     * already been dropped in all the circumstances where the spec requires the
     * host to ignore it.  Regular periodic syncs share the same list, so a sync
     * without subevents does not describe a PAwR train and must not
     * short-circuit the pending-connection / Advertising Set Terminated path.
     * That also rejects controllers reporting sync handle 0 for a connection
     * established from extended advertising.
     */
    psync = NULL;
    if (evt->status == BLE_ERR_SUCCESS && handles_present &&
        evt->sync_handle != 0xffff) {
        psync = ble_hs_periodic_sync_find_by_handle(evt->sync_handle);
        if (psync != NULL && psync->num_subevents == 0) {
            psync = NULL;
        }
    }

    if (psync == NULL &&
        (evt->status == BLE_ERR_CONN_ESTABLISHMENT ||
         (evt->status == BLE_ERR_SUCCESS && !handles_present))) {
        psync = ble_hs_periodic_sync_find_pawr_locked();
    }

    if (psync != NULL) {
        evt->sync_handle = psync->sync_handle;
    } else {
        evt->sync_handle = 0xffff;
    }
    ble_hs_unlock();

    return psync != NULL;
}
#endif

static int
ble_hs_hci_evt_le_enh_conn_complete(uint8_t subevent, const void *data,
                                    unsigned int len)
{
    const struct ble_hci_ev_le_subev_enh_conn_complete *ev = data;
    struct ble_gap_conn_complete evt;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    if (subevent == BLE_HCI_LE_SUBEV_ENH_CONN_COMPLETE) {
        if (len != sizeof(*ev) - 3) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
            return BLE_HS_ECONTROLLER;
        }
    } else {
        if (len != sizeof(*ev)) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
            return BLE_HS_ECONTROLLER;
        }
    }
#else
    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }
#endif

    memset(&evt, 0, sizeof(evt));

    evt.status = ev->status;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    if (subevent == BLE_HCI_LE_SUBEV_ENH_CONN_COMPLETE) {
        evt.adv_handle = 0xff;
        evt.sync_handle = 0xffff;
    } else {
        evt.adv_handle = ev->adv_handle;
        evt.sync_handle = le16toh(ev->sync_handle);
    }
#endif

    if (evt.status == BLE_ERR_SUCCESS) {
        evt.connection_handle = le16toh(ev->conn_handle);
        evt.role = ev->role;
        evt.peer_addr_type = ev->peer_addr_type;
        memcpy(evt.peer_addr, ev->peer_addr, BLE_DEV_ADDR_LEN);
        memcpy(evt.local_rpa, ev->local_rpa, BLE_DEV_ADDR_LEN);
        memcpy(evt.peer_rpa,ev->peer_rpa, BLE_DEV_ADDR_LEN);

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
        /* RPA needs to be resolved here, as controller is not aware of the
         * address is RPA in Host based RPA  */
        if (ble_host_rpa_enabled() && (memcmp(evt.local_rpa, ble_hs_conn_null_addr, 6) == 0)) {
            uint8_t *local_id_rpa = ble_hs_get_rpa_local();
            if (local_id_rpa) {
                memcpy(evt.local_rpa, local_id_rpa, BLE_DEV_ADDR_LEN);
            }
        }

        struct ble_hs_resolv_entry *rl = NULL;
        ble_hs_lock();
        ble_rpa_replace_peer_params_with_rl(evt.peer_addr,
                                            &evt.peer_addr_type, &rl);
        ble_hs_unlock();
#endif
        evt.conn_itvl = le16toh(ev->conn_itvl);
        evt.conn_latency = le16toh(ev->conn_latency);
        evt.supervision_timeout = le16toh(ev->supervision_timeout);
        evt.master_clk_acc = ev->mca;
    } else {
#if MYNEWT_VAL(BLE_HS_DEBUG)
        evt.connection_handle = BLE_HS_CONN_HANDLE_NONE;
#endif
    }
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    ble_hs_hci_evt_conn_norm_handles(&evt);

    /*
     * PAwR connection-complete failures contain only a valid status field,
     * so associate the event with the active PAwR sync before inspecting role.
     */
    if (subevent == BLE_HCI_LE_SUBEV_ENH_CONN_COMPLETE_V2 &&
        ble_hs_hci_evt_pawr_conn(&evt, true)) {
        return ble_gap_rx_conn_complete(&evt, 0);
    }
#endif
#if MYNEWT_VAL(BLE_EXT_ADV)
    if (evt.status == BLE_ERR_DIR_ADV_TMO ||
                            evt.role == BLE_HCI_LE_CONN_COMPLETE_ROLE_SLAVE) {

        /* PAwR slave connections are not followed by LE Advertising Set
         * Terminated, so they must not be stored as pending.
         */
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        if (evt.status == BLE_ERR_SUCCESS &&
            subevent == BLE_HCI_LE_SUBEV_ENH_CONN_COMPLETE &&
            ble_hs_hci_evt_pawr_conn(&evt, false)) {
            return ble_gap_rx_conn_complete(&evt, 0);
        }
#endif
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
        if (ble_hs_hci_ensure_ctx()) {
             BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
             return BLE_HS_ENOMEM;
        }
#endif

    /* store this until we get set terminated event with adv handle */
        memcpy(&pend_conn_complete, &evt, sizeof(evt));
        pend_conn_complete_valid = true;
        return 0;
    }
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    uint8_t instance = 0;

    if (evt.adv_handle < BLE_ADV_INSTANCES) {
        instance = evt.adv_handle;
    }
    return ble_gap_rx_conn_complete(&evt, instance);
#else
    return ble_gap_rx_conn_complete(&evt, 0);
#endif
}

static int
ble_hs_hci_evt_le_conn_complete(uint8_t subevent, const void *data,
                                unsigned int len)
{
    const struct ble_hci_ev_le_subev_conn_complete *ev = data;
    struct ble_gap_conn_complete evt;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    memset(&evt, 0, sizeof(evt));

    evt.status = ev->status;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    /* This event carries no PAwR handles. */
    evt.adv_handle = 0xff;
    evt.sync_handle = 0xffff;
#endif

    if (evt.status == BLE_ERR_SUCCESS) {
        evt.connection_handle = le16toh(ev->conn_handle);
        evt.role = ev->role;
        evt.peer_addr_type = ev->peer_addr_type;
        memcpy(evt.peer_addr, ev->peer_addr, BLE_DEV_ADDR_LEN);

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
        /* RPA needs to be resolved here, as controller is not aware of the
         * address is RPA in Host based RPA  */
        if (ble_host_rpa_enabled()) {
            uint8_t *local_id_rpa = ble_hs_get_rpa_local();
            if (local_id_rpa) {
                memcpy(evt.local_rpa, local_id_rpa, BLE_DEV_ADDR_LEN);
            }
        }

        struct ble_hs_resolv_entry *rl = NULL;
        ble_hs_lock();
        ble_rpa_replace_peer_params_with_rl(evt.peer_addr,
                                            &evt.peer_addr_type, &rl);
        ble_hs_unlock();
#endif
        evt.conn_itvl = le16toh(ev->conn_itvl);
        evt.conn_latency = le16toh(ev->conn_latency);
        evt.supervision_timeout = le16toh(ev->supervision_timeout);
        evt.master_clk_acc = ev->mca;
    } else {
#if MYNEWT_VAL(BLE_HS_DEBUG)
        evt.connection_handle = BLE_HS_CONN_HANDLE_NONE;
#endif
    }

#if MYNEWT_VAL(BLE_EXT_ADV)
    if (evt.status == BLE_ERR_DIR_ADV_TMO ||
                            evt.role == BLE_HCI_LE_CONN_COMPLETE_ROLE_SLAVE) {

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        if (evt.status == BLE_ERR_SUCCESS &&
            ble_hs_hci_evt_pawr_conn(&evt, false)) {
            return ble_gap_rx_conn_complete(&evt, 0);
        }
#endif
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
        if (ble_hs_hci_ensure_ctx()) {
             BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
             return BLE_HS_ENOMEM;
        }
#endif

	/* store this until we get set terminated event with adv handle */
        memcpy(&pend_conn_complete, &evt, sizeof(evt));
        pend_conn_complete_valid = true;
        return 0;
    }
#endif
    return ble_gap_rx_conn_complete(&evt, 0);
}
#endif

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
static int
ble_hs_hci_evt_le_adv_rpt_first_pass(const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_adv_rpt *ev = data;
    const struct adv_report *rpt;
    int i;

    if (len < sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    len -= sizeof(*ev);
    data += sizeof(*ev);

    if (ev->num_reports < BLE_HCI_LE_ADV_RPT_NUM_RPTS_MIN ||
        ev->num_reports > BLE_HCI_LE_ADV_RPT_NUM_RPTS_MAX) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
        return BLE_HS_EBADDATA;
    }

    for (i = 0; i < ev->num_reports; i++) {
        /* extra byte for RSSI after adv data */
        if (len < sizeof(*rpt) + 1) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
            return BLE_HS_ECONTROLLER;
        }

        rpt = data;

        if (sizeof(*rpt) + 1 + rpt->data_len > len) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
            return BLE_HS_ECONTROLLER;
        }

        /* extra byte for RSSI after adv data */
        len -= sizeof(*rpt) + 1 + rpt->data_len;
        data += sizeof(*rpt) + 1 + rpt->data_len;
    }

    /* Make sure length was correct */
    if (len) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    return 0;
}

static int
ble_hs_hci_evt_le_adv_rpt(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_adv_rpt *ev = data;
    struct ble_gap_disc_desc desc = {0};
    const struct adv_report *rpt;
    int rc;
    int i;

    /* Validate the event is formatted correctly */
    rc = ble_hs_hci_evt_le_adv_rpt_first_pass(data, len);
    if (rc != 0) {
        return rc;
    }

    data += sizeof(*ev);

    desc.direct_addr = *BLE_ADDR_ANY;

    /* BLE Queue Congestion check*/
#if MYNEWT_VAL(BLE_QUEUE_CONG_CHECK)
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (ble_hci_ctx) {
#endif
    if (ble_get_adv_list_length() > BLE_ADV_LIST_MAX_LENGTH || ble_adv_list_count > BLE_ADV_LIST_MAX_COUNT) {
        ble_adv_list_refresh();
    }
    ble_npl_mutex_pend(&adv_list_lock, BLE_NPL_TIME_FOREVER);
    ble_adv_list_count++;
    ble_npl_mutex_release(&adv_list_lock);
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    }
#endif
#endif

    for (i = 0; i < ev->num_reports; i++) {
        rpt = data;

    /* Avoiding further processing, if the adv report is from the same device*/
#if MYNEWT_VAL(BLE_QUEUE_CONG_CHECK)
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (ble_hci_ctx &&
#else
    if (
#endif
        ble_check_adv_list(rpt->addr, rpt->addr_type) == true) {
        data += sizeof(*rpt) + rpt->data_len + 1;
        continue;
    }
#endif

        data += sizeof(*rpt) + rpt->data_len + 1;

        desc.event_type = rpt->type;
        desc.addr.type = rpt->addr_type;
        memcpy(desc.addr.val, rpt->addr, BLE_DEV_ADDR_LEN);

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)

    /* Preserve the on-air (OTA) address before any identity-address swap
     * below, so applications that need the actual advertised address (RPA
     * when the peer is using privacy) can access it via desc.ota_addr.
     */
    desc.ota_addr = desc.addr;

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY_RESOLVE_ON_SCAN)
    ble_hs_hci_evt_resolve_rpa(&desc.addr);
#endif
#endif

        desc.length_data = rpt->data_len;
        desc.data = rpt->data;
        desc.rssi = rpt->data[rpt->data_len];

        ble_gap_rx_adv_report(&desc);
    }

    return 0;
}

static int
ble_hs_hci_evt_le_dir_adv_rpt(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_direct_adv_rpt *ev = data;
    struct ble_gap_disc_desc desc = {0};
    int i;

    if (len < sizeof(*ev) || len != sizeof(*ev) + ev->num_reports * sizeof(ev->reports[0])) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    /* Data fields not present in a direct advertising report. */
    desc.data = NULL;
    desc.length_data = 0;

    for (i = 0; i < ev->num_reports; i++) {
        desc.event_type = ev->reports[i].type;
        desc.addr.type = ev->reports[i].addr_type;
        memcpy(desc.addr.val, ev->reports[i].addr, BLE_DEV_ADDR_LEN);
        desc.direct_addr.type = ev->reports[i].dir_addr_type;
        memcpy(desc.direct_addr.val, ev->reports[i].dir_addr, BLE_DEV_ADDR_LEN);
        desc.rssi = ev->reports[i].rssi;

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
        desc.ota_addr = desc.addr;
#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY_RESOLVE_ON_SCAN)
        ble_hs_hci_evt_resolve_rpa(&desc.addr);
#endif
#endif
        ble_gap_rx_adv_report(&desc);
    }

    return 0;
}
#endif

#if NIMBLE_BLE_CONNECT
static int
ble_hs_hci_evt_le_rd_rem_used_feat_complete(uint8_t subevent, const void *data,
                                            unsigned int len)
{
    const struct ble_hci_ev_le_subev_rd_rem_used_feat *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_rd_rem_sup_feat_complete(ev);

    return 0;
}

static int
ble_hs_hci_evt_rd_rem_ver_complete(uint8_t subevent, const void *data,
                                   unsigned int len)
{
    const struct ble_hci_ev_rd_rem_ver_info_cmp *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_rd_rem_ver_info_complete(ev);

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_EXT_ADV) && NIMBLE_BLE_SCAN
static int
ble_hs_hci_decode_legacy_type(uint16_t evt_type)
{
    switch (evt_type) {
    case BLE_HCI_LEGACY_ADV_EVTYPE_ADV_IND:
        return BLE_HCI_ADV_RPT_EVTYPE_ADV_IND;
    case BLE_HCI_LEGACY_ADV_EVTYPE_ADV_DIRECT_IND:
        return BLE_HCI_ADV_RPT_EVTYPE_DIR_IND;
    case BLE_HCI_LEGACY_ADV_EVTYPE_ADV_SCAN_IND:
        return BLE_HCI_ADV_RPT_EVTYPE_SCAN_IND;
    case BLE_HCI_LEGACY_ADV_EVTYPE_ADV_NONCON_IND:
        return BLE_HCI_ADV_RPT_EVTYPE_NONCONN_IND;
    case BLE_HCI_LEGACY_ADV_EVTYPE_SCAN_RSP_ADV_IND:
    case BLE_HCI_LEGACY_ADV_EVTYPE_SCAN_RSP_ADV_SCAN_IND:
        return BLE_HCI_ADV_RPT_EVTYPE_SCAN_RSP;
    default:
        return -1;
    }
}

#if MYNEWT_VAL(BLE_ISO)
typedef void (*ble_hs_hci_evt_iso_fn)(uint8_t event, const void *data,
                                      unsigned int len, bool le_meta);

static ble_hs_hci_evt_iso_fn iso_evt_cb;

int
ble_hs_iso_evt_rx_cb_set(void *cb)
{
    if (cb == NULL) {
        return BLE_HS_EINVAL;
    }

    if (iso_evt_cb) {
        return BLE_HS_EALREADY;
    }

    iso_evt_cb = cb;

    return 0;
}

static int
ble_hs_hci_evt_le_cis_disconn(const struct ble_hci_ev_disconn_cmp *ev)
{
    if (iso_evt_cb) {
        iso_evt_cb(BLE_HCI_EVCODE_DISCONN_CMP, (const void *)ev, sizeof(*ev), false);
    } else {
        ble_gap_rx_cis_disconn(ev);
    }

    return 0;
}

static int
ble_hs_hci_evt_le_cis_estab(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_cis_established *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (iso_evt_cb) {
        iso_evt_cb(BLE_HCI_LE_SUBEV_CIS_ESTABLISHED, data, len, true);
    } else {
        ble_gap_rx_cis_estab(ev);
    }

    return 0;
}

static int
ble_hs_hci_evt_le_cis_request(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_cis_request *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (iso_evt_cb) {
        iso_evt_cb(BLE_HCI_LE_SUBEV_CIS_REQUEST, data, len, true);
    } else {
        ble_gap_rx_cis_request(ev);
    }

    return 0;
}

static int
ble_hs_hci_evt_le_create_big_comp(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_create_big_complete *ev = data;

    if (len < sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if ((len != sizeof(*ev) + ev->num_bis * 2) ||
        (ev->num_bis > MYNEWT_VAL(BLE_ISO_BIS_PER_BIG))) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (iso_evt_cb) {
        iso_evt_cb(BLE_HCI_LE_SUBEV_CREATE_BIG_COMPLETE, data, len, true);
    } else {
        ble_gap_rx_create_big_comp(ev);
    }

    return 0;
}

static int
ble_hs_hci_evt_le_term_big_comp(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_terminate_big_complete *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (iso_evt_cb) {
        iso_evt_cb(BLE_HCI_LE_SUBEV_TERMINATE_BIG_COMPLETE, data, len, true);
    } else {
        ble_gap_rx_term_big_comp(ev);
    }

    return 0;
}

static int
ble_hs_hci_evt_le_big_sync_estab(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_big_sync_established *ev = data;

    if (len < sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if ((len != sizeof(*ev) + ev->num_bis * 2) ||
        (ev->num_bis > MYNEWT_VAL(BLE_ISO_BIS_PER_BIG))) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (iso_evt_cb) {
        iso_evt_cb(BLE_HCI_LE_SUBEV_BIG_SYNC_ESTABLISHED, data, len, true);
    } else {
        ble_gap_rx_big_sync_estab(ev);
    }

    return 0;
}

static int
ble_hs_hci_evt_le_big_sync_lost(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_big_sync_lost *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (iso_evt_cb) {
        iso_evt_cb(BLE_HCI_LE_SUBEV_BIG_SYNC_LOST, data, len, true);
    } else {
        ble_gap_rx_big_sync_lost(ev);
    }

    return 0;
}

static int
ble_hs_hci_evt_le_biginfo_adv_rpt(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_biginfo_adv_report *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (iso_evt_cb) {
        iso_evt_cb(BLE_HCI_LE_SUBEV_BIGINFO_ADV_REPORT, data, len, true);
    } else {
        ble_gap_rx_biginfo_adv_rpt(ev);
    }

    return 0;
}

#if MYNEWT_VAL(BLE_ISO_CIS_ESTAB_V2)
static int
ble_hs_hci_evt_le_cis_estab_v2(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_cis_established_v2 *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (iso_evt_cb) {
        iso_evt_cb(BLE_HCI_LE_SUBEV_CIS_ESTABLISHED_V2, data, len, true);
    } else {
        ble_gap_rx_cis_estab_v2(ev);
    }

    return 0;
}
#endif /* MYNEWT_VAL(BLE_ISO_CIS_ESTAB_V2) */
#endif /* MYNEWT_VAL(BLE_ISO) */

static int
ble_hs_hci_evt_le_ext_adv_rpt_first_pass(const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_ext_adv_rpt *ev = data;
    const struct ext_adv_report *report;
    int i;

    if (len < sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    len -= sizeof(*ev);
    data += sizeof(*ev);

    if (ev->num_reports < BLE_HCI_LE_ADV_RPT_NUM_RPTS_MIN ||
        ev->num_reports > BLE_HCI_LE_ADV_RPT_NUM_RPTS_MAX) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
        return BLE_HS_EBADDATA;
    }

    for (i = 0; i < ev->num_reports; i++) {
        if (len < sizeof(*report)) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
            return BLE_HS_ECONTROLLER;
        }

        report = data;

        if (sizeof(*report) + report->data_len > len) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
            return BLE_HS_ECONTROLLER;
        }

        len -= sizeof(*report) + report->data_len;
        data += sizeof(*report) + report->data_len;
    }

    /* Make sure length was correct */
    if (len) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_EXT_ADV)
static int
ble_hs_hci_evt_le_ext_adv_rpt(uint8_t subevent, const void *data,
                              unsigned int len)
{
#if NIMBLE_BLE_SCAN
    const struct ble_hci_ev_le_subev_ext_adv_rpt *ev = data;
    const struct ext_adv_report *report;
    struct ble_gap_ext_disc_desc desc;
    int legacy_event_type;
    int rc;
    int i;

    rc = ble_hs_hci_evt_le_ext_adv_rpt_first_pass(data, len);
    if (rc != 0) {
        return rc;
    }

    report = &ev->reports[0];
    for (i = 0; i < ev->num_reports; i++) {
        memset(&desc, 0, sizeof(desc));

        desc.props = (report->evt_type) & 0x1F;
        if (desc.props & BLE_HCI_ADV_LEGACY_MASK) {
            legacy_event_type = ble_hs_hci_decode_legacy_type(desc.props);
            if (legacy_event_type < 0) {
                report = (const void *) &report->data[report->data_len];
                continue;
            }
            desc.legacy_event_type = legacy_event_type;
            desc.data_status = BLE_GAP_EXT_ADV_DATA_STATUS_COMPLETE;
        } else {
            switch(report->evt_type & BLE_HCI_ADV_DATA_STATUS_MASK) {
            case BLE_HCI_ADV_DATA_STATUS_COMPLETE:
                desc.data_status = BLE_GAP_EXT_ADV_DATA_STATUS_COMPLETE;
                break;
            case BLE_HCI_ADV_DATA_STATUS_INCOMPLETE:
                desc.data_status = BLE_GAP_EXT_ADV_DATA_STATUS_INCOMPLETE;
                break;
            case BLE_HCI_ADV_DATA_STATUS_TRUNCATED:
                desc.data_status = BLE_GAP_EXT_ADV_DATA_STATUS_TRUNCATED;
                break;
            default:
                assert(false);
            }
        }
        desc.addr.type = report->addr_type;
        memcpy(desc.addr.val, report->addr, 6);
        desc.length_data = report->data_len;
        desc.data = report->data;
        desc.rssi = report->rssi;
        desc.tx_power = report->tx_power;
        memcpy(desc.direct_addr.val, report->dir_addr, 6);
        desc.direct_addr.type = report->dir_addr_type;
        desc.sid = report->sid;
        desc.prim_phy = report->pri_phy;
        desc.sec_phy = report->sec_phy;
        desc.periodic_adv_itvl = report->periodic_itvl;

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
        desc.ota_addr = desc.addr;
#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY_RESOLVE_ON_SCAN)
        ble_hs_hci_evt_resolve_rpa(&desc.addr);
#endif
#endif
        ble_gap_rx_ext_adv_report(&desc);

        report = (const void *) &report->data[report->data_len];
    }
#endif
    return 0;
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
static int
ble_hs_hci_evt_le_periodic_adv_sync_estab(uint8_t subevent, const void *data,
                                          unsigned int len)
{
    const struct ble_hci_ev_le_subev_periodic_adv_sync_estab *ev = data;
    unsigned int min_len;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    if (subevent == BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_ESTAB) {
        min_len = offsetof(struct ble_hci_ev_le_subev_periodic_adv_sync_estab,
                           num_subevents);
    } else {
        min_len = sizeof(*ev);
    }
#else
    min_len = sizeof(*ev);
#endif

    if (len < min_len) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_peroidic_adv_sync_estab(ev, subevent);

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
static int
ble_hs_hci_evt_le_periodic_adv_rpt(uint8_t subevent, const void *data,
                                   unsigned int len)
{
    const struct ble_hci_ev_le_subev_periodic_adv_rpt *ev = data;

    if (len < sizeof(*ev) || len != (sizeof(*ev) + ev->data_len)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
        return BLE_HS_EBADDATA;
    }

    ble_gap_rx_periodic_adv_rpt(ev);

return 0;
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
static int
ble_hs_hci_evt_le_periodic_adv_sync_lost(uint8_t subevent, const void *data,
                                         unsigned int len)
{
    const struct ble_hci_ev_le_subev_periodic_adv_sync_lost *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
        return BLE_HS_EBADDATA;
    }

    ble_gap_rx_periodic_adv_sync_lost(ev);

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_POWER_CONTROL)
static int
ble_hs_hci_evt_le_pathloss_threshold(uint8_t subevent, const void *data,
					     unsigned int len)
{
    const struct ble_hci_ev_le_subev_path_loss_threshold *ev = data;

    if (len != sizeof(*ev)) {
	BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
	return BLE_HS_EBADDATA;
    }

    ble_gap_rx_le_pathloss_threshold(ev);
    return 0;
}

static int
ble_hs_hci_evt_le_transmit_power_report(uint8_t subevent, const void *data,
					     unsigned int len)
{
    const struct ble_hci_ev_le_subev_transmit_power_report *ev = data;

    if (len != sizeof(*ev)) {
	BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
	return BLE_HS_EBADDATA;
    }

    ble_gap_rx_transmit_power_report(ev);
    return 0;
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
static int
ble_hs_hci_evt_le_periodic_adv_sync_transfer(uint8_t subevent, const void *data,
                                             unsigned int len)
{
#if MYNEWT_VAL(BLE_PERIODIC_ADV_SYNC_TRANSFER)
    const struct ble_hci_ev_le_subev_periodic_adv_sync_transfer *ev = data;
    unsigned int min_len;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    if (subevent == BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_TRANSFER) {
        min_len = offsetof(struct ble_hci_ev_le_subev_periodic_adv_sync_transfer,
                           num_subevents);
    } else {
        min_len = sizeof(*ev);
    }
#else
    min_len = sizeof(*ev);
#endif

    if (len < min_len) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
        return BLE_HS_EBADDATA;
    }

    ble_gap_rx_periodic_adv_sync_transfer(ev, subevent);

#endif
    return 0;
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_SYNC_BIGINFO_REPORTS) && !MYNEWT_VAL(BLE_ISO)
static int
ble_hs_hci_evt_le_biginfo_adv_report(uint8_t subevent, const void *data,
                                     unsigned int len)
{
    const struct ble_hci_ev_le_subev_biginfo_adv_report *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
        return BLE_HS_EBADDATA;
    }

    ble_gap_rx_biginfo_adv_rpt(ev);

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
static int
ble_hs_hci_evt_le_scan_timeout(uint8_t subevent, const void *data,
                               unsigned int len)
{
#if MYNEWT_VAL(BLE_EXT_ADV) && NIMBLE_BLE_SCAN
    const struct ble_hci_ev_le_subev_scan_timeout *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
        return BLE_HS_EBADDATA;
    }

    ble_gap_rx_le_scan_timeout();
#endif
    return 0;
}
#endif

#if MYNEWT_VAL(BLE_ROLE_PERIPHERAL)  || MYNEWT_VAL(BLE_ROLE_BROADCASTER)
static int
ble_hs_hci_evt_le_adv_set_terminated(uint8_t subevent, const void *data,
                                     unsigned int len)
{
#if MYNEWT_VAL(BLE_EXT_ADV)
    const struct ble_hci_ev_le_subev_adv_set_terminated *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    /* this indicates bug in controller as host uses instances from
     * 0-BLE_ADV_INSTANCES range only
     */
    if (ev->adv_handle >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (ev->status == 0) {

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
        if (ble_hs_hci_ensure_ctx()) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
            return BLE_HS_ENOMEM;
        }
#endif
	/* ignore return code as we need to terminate advertising set anyway */
        if (pend_conn_complete_valid) {
            ble_gap_rx_conn_complete(&pend_conn_complete, ev->adv_handle);
            pend_conn_complete_valid = false;
        }
    } else {
        /* Advertising set terminated with error. Clear a stale pending
         * connection-complete only if it is itself an error (e.g. directed
         * advertising timeout, status != 0). A real connection (status == 0)
         * may belong to a *different* advertising set whose Advertising Set
         * Terminated (success) event has not arrived yet; clearing it here
         * would silently drop that connection at the host level. */
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
        if (ble_hci_ctx) {
#endif
            if (!pend_conn_complete_valid || pend_conn_complete.status != 0) {
                pend_conn_complete_valid = false;
            }
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
        }
#endif
    }
    ble_gap_rx_adv_set_terminated(ev);
#endif

    return 0;
}

static int
ble_hs_hci_evt_le_scan_req_rcvd(uint8_t subevent, const void *data,
                                unsigned int len)
{
#if MYNEWT_VAL(BLE_EXT_ADV)
    const struct ble_hci_ev_le_subev_scan_req_rcvd *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    /* this indicates bug in controller as host uses instances from
     * 0-BLE_ADV_INSTANCES range only
     */
    if (ev->adv_handle >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_scan_req_rcvd(ev);
#endif

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_CONN_SUBRATING)
static int
ble_hs_hci_evt_le_subrate_change(uint8_t subevent, const void *data,
                                 unsigned int len)
{
    const struct ble_hci_ev_le_subev_subrate_change *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_subrate_change(ev);

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_AOA_AOD)
static int
ble_hs_hci_evt_le_connless_iq_report(uint8_t subevent, const void *data,
                                 unsigned int len)
{
    const struct ble_hci_ev_le_subev_connless_iq_rpt *ev = data;

    if (len < sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (len < sizeof(*ev) + (unsigned int)ev->sample_count * 2) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }
    ble_gap_rx_connless_iq_report(ev);

    return 0;
}

static int
ble_hs_hci_evt_le_conn_iq_report(uint8_t subevent, const void *data,
                                 unsigned int len)
{
    const struct ble_hci_ev_le_subev_conn_iq_rpt *ev = data;
    if (len < sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (len < sizeof(*ev) + ev->sample_count * 2) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_conn_iq_report(ev);

    return 0;
}

static int
ble_hs_hci_evt_le_cte_req_failed(uint8_t subevent, const void *data,
                                 unsigned int len)
{
    const struct ble_hci_ev_le_subev_cte_req_failed *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_cte_req_failed(ev);

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
static int
ble_hs_hci_evt_le_periodic_adv_subev_data_req(uint8_t subevent, const void *data,
                                 unsigned int len)
{
    const struct ble_hci_ev_le_subev_periodic_adv_subev_data_req *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_periodic_adv_subev_data_req(ev);

    return 0;
}

static int
ble_hs_hci_evt_le_periodic_adv_subev_resp_rep(uint8_t subevent, const void *data, unsigned int len)
{
    //Check properly
    const uint8_t *ev_data = data;
    uint8_t num_responses;
    uint32_t offset;

    const struct ble_hci_ev_le_subev_periodic_adv_resp_rep *ev = data;
    const struct periodic_adv_response *response;
    struct ble_gap_periodic_adv_response resp;

    if (len < 5) {  // minimum size for fixed fields
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }
    num_responses = ev_data[4];  // ev->num_responses
    offset = 5;
    for (uint8_t i = 0; i < num_responses; i++) {
        if (offset + 6 > len) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
            return BLE_HS_ECONTROLLER;
        }
        uint8_t data_length = ev_data[offset + 5];  // data_length field position
        if (offset + 6 + data_length > len) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
            return BLE_HS_ECONTROLLER;
        }
        offset += 6 + data_length;
    }
    if (offset != len) {  // exact match
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    len -= sizeof(*ev);
    data += sizeof(*ev);

    resp.adv_handle = ev->adv_handle;
    resp.subevent = ev->subevent;
    resp.tx_status = ev->tx_status;

    for (uint8_t i = 0; i < ev->num_responses; i++) {
        response = data;
        if (len < sizeof(*response) + response->data_length) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
            return BLE_HS_ECONTROLLER;
        }

        len -= sizeof(*response) + response->data_length;
        data += sizeof(*response) + response->data_length;

        resp.tx_power = response->tx_power;
        resp.rssi = response->rssi;
        resp.cte_type = response->cte_type;
        resp.response_slot = response->response_slot;
        resp.data_length = response->data_length;
        resp.data = response->data;
        resp.data_status = response->data_status;

        ble_gap_rx_periodic_adv_response(resp);
    }

    return 0;
}
#endif

#if NIMBLE_BLE_CONNECT
static int
ble_hs_hci_evt_le_conn_upd_complete(uint8_t subevent, const void *data,
                                    unsigned int len)
{
    const struct ble_hci_ev_le_subev_conn_upd_complete *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (ev->status == 0) {
        BLE_HS_DBG_ASSERT(le16toh(ev->conn_itvl) >= BLE_HOST_CONN_PARAM_ITVL_MIN);
        BLE_HS_DBG_ASSERT(le16toh(ev->conn_itvl) <= BLE_HCI_CONN_ITVL_MAX);

        BLE_HS_DBG_ASSERT(le16toh(ev->conn_latency) >= BLE_HCI_CONN_LATENCY_MIN);
        BLE_HS_DBG_ASSERT(le16toh(ev->conn_latency) <= BLE_HCI_CONN_LATENCY_MAX);

        BLE_HS_DBG_ASSERT(le16toh(ev->supervision_timeout) >= BLE_HCI_CONN_SPVN_TIMEOUT_MIN);
        BLE_HS_DBG_ASSERT(le16toh(ev->supervision_timeout) <= BLE_HCI_CONN_SPVN_TIMEOUT_MAX);
    }

    ble_gap_rx_update_complete(ev);

    return 0;
}

static int
ble_hs_hci_evt_le_lt_key_req(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_lt_key_req *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_sm_ltk_req_rx(ev);

    return 0;
}

static int
ble_hs_hci_evt_le_conn_parm_req(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_rem_conn_param_req *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    BLE_HS_DBG_ASSERT(le16toh(ev->min_interval) >= BLE_HOST_CONN_PARAM_ITVL_MIN);
    BLE_HS_DBG_ASSERT(le16toh(ev->max_interval) <= BLE_HCI_CONN_ITVL_MAX);
    BLE_HS_DBG_ASSERT(le16toh(ev->max_interval) >= le16toh(ev->min_interval));

    BLE_HS_DBG_ASSERT(le16toh(ev->latency) >= BLE_HCI_CONN_LATENCY_MIN);
    BLE_HS_DBG_ASSERT(le16toh(ev->latency) <= BLE_HCI_CONN_LATENCY_MAX);

    BLE_HS_DBG_ASSERT(le16toh(ev->timeout) >= BLE_HCI_CONN_SPVN_TIMEOUT_MIN);
    BLE_HS_DBG_ASSERT(le16toh(ev->timeout) <= BLE_HCI_CONN_SPVN_TIMEOUT_MAX);

    ble_gap_rx_param_req(ev);

    return 0;
}

static int
ble_hs_hci_evt_le_phy_update_complete(uint8_t subevent, const void *data,
                                      unsigned int len)
{
    const struct ble_hci_ev_le_subev_phy_update_complete *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_phy_update_complete(ev);

    return 0;
}

static int
ble_hs_hci_evt_le_data_len_change(uint8_t subevent, const void *data,
				  unsigned int len)
{
    const struct ble_hci_ev_le_subev_data_len_chg *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_data_len_change(ev);

    return 0;

}

static int
ble_hs_hci_evt_le_rd_all_rem_feat(uint8_t subevent, const void *data,
				  unsigned int len)
{
    const struct  ble_hci_ev_le_subev_rd_all_rem_feat *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_rd_all_remote_feat(ev);

    return 0;
}

#endif

#if MYNEWT_VAL(BLE_FRAME_SPACE_UPDATE)
static int
ble_hs_hci_evt_le_frame_space_update(uint8_t subevent, const void *data, unsigned int len)
{
    /* FSU is strictly a connection-oriented feature.
     * If connections are disabled, ignore the event or return error.
     */
#if NIMBLE_BLE_CONNECT
    if (len != sizeof(struct ble_hci_ev_le_subev_frame_space_update_complete)) {
        return BLE_HS_EBADDATA;
    }
    ble_gap_rx_frame_space_update_complete(data);
    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}
#endif

#if MYNEWT_VAL(BLE_UTP_OTA)
static int
ble_hs_hci_evt_le_utp_receive(uint8_t subevent, const void *data, unsigned int len)
{
    const struct ble_hci_ev_le_subev_utp_receive *ev = data;

    if (len < sizeof(*ev) || len != (sizeof(*ev) + ev->len)) {
        return BLE_HS_EBADDATA;
    }
    ble_gap_rx_utp_receive(data, (uint8_t)len);
    return 0;
}
#endif

#if MYNEWT_VAL(BLE_MONITOR_ADV)
static int
ble_hci_ev_le_subev_monitor_adv_report(uint8_t subevent, const void *data,
				       unsigned int len)
{
    const struct  ble_hci_ev_le_subev_monitor_adv_report *ev = data;

    if (len != sizeof(*ev)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    ble_gap_rx_rd_monitor_adv_report(ev);

    return 0;
}
#endif

int
ble_hs_hci_evt_process(struct ble_hci_ev *ev)
{
    const struct ble_hs_hci_evt_dispatch_entry *entry;
    int rc;

    /* Count events received */
    STATS_INC(ble_hs_stats, hci_event);

    if(ev->opcode == BLE_HCI_EVCODE_COMMAND_COMPLETE) {
        if (ev->length < sizeof(struct ble_hci_ev_command_complete_nop)) {
             STATS_INC(ble_hs_stats, hci_unknown_event);
             rc = BLE_HS_ECONTROLLER;
             goto done;
        }
        /* Check if this Command complete has a parsable opcode */
        struct ble_hci_ev_command_complete *cmd_complete = (void *) ev->data;
        /* NOP command complete has no status byte; skip dispatch for it */
        if (le16toh(cmd_complete->opcode) == BLE_HCI_OPCODE_NOP) {
             rc = 0;
             goto done;
        }
        if (ev->length < sizeof(struct ble_hci_ev_command_complete)) {
             STATS_INC(ble_hs_stats, hci_unknown_event);
             rc = BLE_HS_ECONTROLLER;
             goto done;
        }
        entry = ble_hs_hci_evt_dispatch_find(cmd_complete->opcode);
    }
    else {
         entry = ble_hs_hci_evt_dispatch_find(ev->opcode);
    }

    if (entry == NULL) {
        STATS_INC(ble_hs_stats, hci_unknown_event);
        rc = BLE_HS_ENOTSUP;
    } else {
#if !BLE_MONITOR
	/* Ignore NOCP for debug */
       if(ev->opcode != 0x13) {
           BLE_HS_LOG(DEBUG, "ble_hs_event_rx_hci_ev; opcode=0x%x ", ev->opcode);

	   /* For LE Meta, print subevent code */
           if(ev->opcode == 0x3e && ev->length >= 1) {
              BLE_HS_LOG(DEBUG, "subevent: 0x%x", ev->data[0]);
           }

           BLE_HS_LOG(DEBUG, "\n");
        }
#endif
        rc = entry->cb(ev->opcode, ev->data, ev->length);
    }

done:
#if MYNEWT_VAL(MP_RUNTIME_ALLOC)
    ble_transport_free(BLE_HCI_EVT, (uint8_t *)ev);
#else
    ble_transport_free((uint8_t *)ev);
#endif
// #endif // CONFIG_SOC_ESP_NIMBLE_CONTROLLER

    return rc;
}

#if NIMBLE_BLE_CONNECT
/**
 * Called when a data packet is received from the controller.  This function
 * consumes the supplied mbuf, regardless of the outcome.
 *
 * @param om                    The incoming data packet, beginning with the
 *                                  HCI ACL data header.
 *
 * @return                      0 on success; nonzero on failure.
 */
int
ble_hs_hci_evt_acl_process(struct os_mbuf *om)
{
    struct hci_data_hdr hci_hdr;
    uint16_t conn_handle;
    uint8_t pb;
    int rc;

    rc = ble_hs_hci_util_data_hdr_strip(om, &hci_hdr);
    if (rc != 0) {
        os_mbuf_free_chain(om);
        return rc;
    }

#if (BLETEST_THROUGHPUT_TEST == 0)
#if !BLE_MONITOR && (MYNEWT_VAL(BLE_HS_LOG_LVL) == LOG_LEVEL_DEBUG)
    BLE_HS_LOG(DEBUG, "ble_hs_hci_evt_acl_process(): conn_handle=%u pb=%x "
                      "len=%u data=",
               BLE_HCI_DATA_HANDLE(hci_hdr.hdh_handle_pb_bc),
               BLE_HCI_DATA_PB(hci_hdr.hdh_handle_pb_bc),
               hci_hdr.hdh_len);
    ble_hs_log_mbuf(om);
    BLE_HS_LOG(DEBUG, "\n");
#endif
#endif

    if (hci_hdr.hdh_len != OS_MBUF_PKTHDR(om)->omp_len) {
        os_mbuf_free_chain(om);
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBADDATA);
        return BLE_HS_EBADDATA;
    }

    conn_handle = BLE_HCI_DATA_HANDLE(hci_hdr.hdh_handle_pb_bc);
    pb = BLE_HCI_DATA_PB(hci_hdr.hdh_handle_pb_bc);
    rc = ble_l2cap_rx(conn_handle, pb, om);

    return rc;
}
#endif

#if MYNEWT_VAL(BLE_QUEUE_CONG_CHECK)
struct ble_addr_list_entry
{
    ble_addr_t addr;
    SLIST_ENTRY(ble_addr_list_entry) next;
};

SLIST_HEAD(ble_device_list, ble_addr_list_entry) ble_adv_list;

void ble_adv_list_init(void)
{
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (ble_hs_hci_ensure_ctx()) {
        return;
    }
#endif

    ble_npl_mutex_init(&adv_list_lock);

    SLIST_INIT(&ble_adv_list);
    ble_adv_list_count = 0;
}

void ble_adv_list_deinit(void)
{
    struct ble_addr_list_entry *device;

    ble_npl_mutex_pend(&adv_list_lock, BLE_NPL_TIME_FOREVER);

    while ((device = SLIST_FIRST(&ble_adv_list)) != NULL) {
        SLIST_REMOVE_HEAD(&ble_adv_list, next);
        nimble_platform_mem_free(device);
    }

    ble_npl_mutex_release(&adv_list_lock);

    ble_npl_mutex_deinit(&adv_list_lock);
}

void ble_adv_list_add_packet(void *data)
{
    struct ble_addr_list_entry *device;

    if (!data) {
        BLE_HS_LOG(ERROR, "%s data is NULL", __func__);
        return;
    }

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (!ble_hci_ctx) {
        /* List takes ownership of data; free here to avoid leak when ctx absent. */
        nimble_platform_mem_free(data);
        return;
    }
#endif
    ble_npl_mutex_pend(&adv_list_lock, BLE_NPL_TIME_FOREVER);

    device = (struct ble_addr_list_entry *)data;
    SLIST_INSERT_HEAD(&ble_adv_list, device, next);

    ble_npl_mutex_release(&adv_list_lock);
}

uint32_t ble_get_adv_list_length(void)
{
    uint32_t length = 0;
    struct ble_addr_list_entry *device;

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (!ble_hci_ctx) {
        return 0;
    }
#endif
    ble_npl_mutex_pend(&adv_list_lock, BLE_NPL_TIME_FOREVER);
    SLIST_FOREACH(device, &ble_adv_list, next) {
        length++;
    }
    ble_npl_mutex_release(&adv_list_lock);

    return length;
}

void ble_adv_list_refresh(void)
{
    struct ble_addr_list_entry *device;

    ble_npl_mutex_pend(&adv_list_lock, BLE_NPL_TIME_FOREVER);

    if (SLIST_EMPTY(&ble_adv_list)) {
        BLE_HS_LOG(DEBUG, "%s: ble_adv_list empty — reinitializing", __func__);
        SLIST_INIT(&ble_adv_list);
    } else {
        while ((device = SLIST_FIRST(&ble_adv_list)) != NULL) {
            SLIST_REMOVE_HEAD(&ble_adv_list, next);
            nimble_platform_mem_free(device);
        }
    }
    ble_adv_list_count = 0;

    ble_npl_mutex_release(&adv_list_lock);
}

bool ble_check_adv_list(const uint8_t *addr, uint8_t addr_type)
{
    struct ble_addr_list_entry *device;
    struct ble_addr_list_entry *adv_packet;
    bool found = false;

    if (!addr) {
        BLE_HS_LOG(ERROR, "%s addr is NULL", __func__);
        return found;
    }

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (!ble_hci_ctx) {
        return false;
    }
#endif

    ble_npl_mutex_pend(&adv_list_lock, BLE_NPL_TIME_FOREVER);

    SLIST_FOREACH(device, &ble_adv_list, next) {
        if (!memcmp(addr, device->addr.val, BLE_DEV_ADDR_LEN) && device->addr.type == addr_type) {
            found = true;
            break;
        }
    }

    ble_npl_mutex_release(&adv_list_lock);

    if (!found) {
        adv_packet = nimble_platform_mem_calloc(1,sizeof(struct ble_addr_list_entry));
        if (adv_packet) {
            adv_packet->addr.type = addr_type;
            memcpy(adv_packet->addr.val, addr, BLE_DEV_ADDR_LEN);
            ble_adv_list_add_packet(adv_packet);
        } else {
            BLE_HS_LOG(ERROR, "%s adv_packet malloc failed", __func__);
        }
    }

    return found;
}
#endif

#endif /* __riscv */
