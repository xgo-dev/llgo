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

#include <assert.h>
#include <string.h>
#include <errno.h>
#include "nimble/nimble_opt.h"
#include "host/ble_gap.h"
#include "host/ble_hs_adv.h"
#include "host/ble_hs_hci.h"
#include "ble_hs_priv.h"
#include "ble_gap_priv.h"
#include "ble_hs_resolv_priv.h"
#include "ble_sm_priv.h"
#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
#include "ble_hs_pvcy_priv.h"
#include "ble_att_priv.h"
#endif
#include "host/ble_hs_log.h"
#if MYNEWT_VAL(BLE_GATT_CACHING)
#include "ble_gattc_cache_priv.h"
#endif

#include "host/ble_hs_pvcy.h"
#include "host/util/util.h"

#if MYNEWT_VAL(BLE_ISO)
#include "host/ble_hs_iso_hci.h"
#endif /* MYNEWT_VAL(BLE_ISO) */

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC) || MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
#include "esp_nimble_mem.h"
#endif

#ifndef min
#define min(a, b) ((a) < (b) ? (a) : (b))
#endif

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
static ble_addr_t ble_gap_deferred_pvcy_addr;
static uint8_t ble_gap_deferred_pvcy_irk[16];
static bool ble_gap_deferred_pvcy_add;
static bool ble_gap_deferred_pvcy_replace;
#endif

#ifndef max
#define max(a, b) ((a) > (b) ? (a) : (b))
#endif

#ifdef MYNEWT
#include "bsp/bsp.h"
#else
#define bssnz_t
#endif

#define SET_BIT(t, n)  (t |= 1UL << (n))

/**
 * GAP - Generic Access Profile.
 *
 * Design overview:
 *
 * GAP procedures are initiated by the application via function calls.  Such
 * functions return when either of the following happens:
 *
 * (1) The procedure completes (success or failure).
 * (2) The procedure cannot proceed until a BLE peer responds.
 *
 * For (1), the result of the procedure if fully indicated by the function
 * return code.
 * For (2), the procedure result is indicated by an application-configured
 * callback.  The callback is executed when the procedure completes.
 *
 * The GAP is always in one of two states:
 * 1. Free
 * 2. Preempted
 *
 * While GAP is in the free state, new procedures can be started at will.
 * While GAP is in the preempted state, no new procedures are allowed.  The
 * host sets GAP to the preempted state when it needs to ensure no ongoing
 * procedures, a condition required for some HCI commands to succeed.  The host
 * must take care to take GAP out of the preempted state as soon as possible.
 *
 * Notes on thread-safety:
 * 1. The ble_hs mutex must always be unlocked when an application callback is
 *    executed.  The purpose of this requirement is to allow callbacks to
 *    initiate additional host procedures, which may require locking of the
 *    mutex.
 * 2. Functions called directly by the application never call callbacks.
 *    Generally, these functions lock the ble_hs mutex at the start, and only
 *    unlock it at return.
 * 3. Functions which do call callbacks (receive handlers and timer
 *    expirations) generally only lock the mutex long enough to modify
 *    affected state and make copies of data needed for the callback.  A copy
 *    of various pieces of data is called a "snapshot" (struct
 *    ble_gap_snapshot).  The sole purpose of snapshots is to allow callbacks
 *    to be executed after unlocking the mutex.
 */

/** GAP procedure op codes. */
#define BLE_GAP_OP_NULL             0
#define BLE_GAP_OP_M_DISC           1
#define BLE_GAP_OP_M_CONN           2
#define BLE_GAP_OP_S_ADV            1
#define BLE_GAP_OP_S_PERIODIC_ADV   2
#define BLE_GAP_OP_SYNC             1

/**
 * If an attempt to cancel an active procedure fails, the attempt is retried
 * at this rate (ms).
 */
#define BLE_GAP_CANCEL_RETRY_TIMEOUT_MS         100 /* ms */

#define BLE_GAP_UPDATE_TIMEOUT_MS               40000 /* ms */

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
static const struct ble_gap_conn_params ble_gap_conn_params_dflt = {
    .scan_itvl = 0x0010,
    .scan_window = 0x0010,
    .itvl_min = BLE_GAP_INITIAL_CONN_ITVL_MIN,
    .itvl_max = BLE_GAP_INITIAL_CONN_ITVL_MAX,
    .latency = BLE_GAP_INITIAL_CONN_LATENCY,
    .supervision_timeout = BLE_GAP_INITIAL_SUPERVISION_TIMEOUT,
    .min_ce_len = BLE_GAP_INITIAL_CONN_MIN_CE_LEN,
    .max_ce_len = BLE_GAP_INITIAL_CONN_MAX_CE_LEN,
};
#endif

#if NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)
struct ble_gap_connect_reattempt_ctxt {
    uint8_t own_addr_type;
    ble_addr_t peer_addr;
    uint8_t peer_addr_present:1;
    int32_t duration_ms;
    struct ble_gap_conn_params conn_params_1m;
    ble_gap_event_fn *cb;
    void *cb_arg;
#if MYNEWT_VAL(BLE_EXT_ADV)
    uint8_t phy_mask;
    struct ble_gap_conn_params conn_params_2m;
    struct ble_gap_conn_params conn_params_coded;
#endif // MYNEWT_VAL(BLE_EXT_ADV)
#if MYNEWT_VAL(BLE_PERIODIC_ADV)
     ble_addr_t periodic_addr;
     uint8_t adv_sid;
     int sync_reattempt;
     int count;
     struct ble_gap_periodic_sync_params periodic_params;
#endif // MYNEWT_VAL(BLE_PERIODIC_ADV)
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
struct ble_gap_connect_reattempt_ctxt ble_conn_reattempt;
#endif

struct ble_gap_adv_reattempt_ctxt {
     uint8_t type;

     struct ble_hs_adv_fields fields;
     uint8_t own_addr_type;
     ble_addr_t direct_addr;
     uint8_t direct_addr_present:1 ;
     int32_t duration_ms;
     struct ble_gap_adv_params adv_params;

#if MYNEWT_VAL(BLE_EXT_ADV)
     uint8_t instance;
     int8_t selected_tx_power;
     uint8_t selected_tx_power_present:1;
     int duration;
     int max_events;
#endif

     bool retry;
     ble_gap_event_fn *cb;
     void *cb_arg;
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
struct ble_gap_adv_reattempt_ctxt ble_adv_reattempt;
#endif

#endif

/**
 * The state of the in-progress master connection.  If no master connection is
 * currently in progress, then the op field is set to BLE_GAP_OP_NULL.
 */
struct ble_gap_master_state {
    uint8_t op;

    uint8_t exp_set:1;
    ble_npl_time_t exp_os_ticks;

    ble_gap_event_fn *cb;
    void *cb_arg;

    /**
     * Indicates the type of master procedure that was preempted, or
     * BLE_GAP_OP_NULL if no procedure was preempted.
     */
    uint8_t preempted_op;

    union {
        struct {
            uint8_t using_wl:1;
            uint8_t our_addr_type:2;
            uint8_t cancel:1;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
            uint8_t synchronized:1;
            uint8_t timeout_cancel_pending:1;
#endif
            ble_addr_t peer_addr;
        } conn;

        struct {
            uint8_t limited:1;
            uint8_t observer:1;
        } disc;
    };
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static bssnz_t struct ble_gap_master_state ble_gap_master;
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
/**
 * The state of the in-progress sync creation. If no sync creation connection is
 * currently in progress, then the op field is set to BLE_GAP_OP_NULL.
 */
struct ble_gap_sync_state {
    uint8_t op;
    struct ble_hs_periodic_sync *psync;

    ble_gap_event_fn *cb;
    void *cb_arg;
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static bssnz_t struct ble_gap_sync_state ble_gap_sync;
#endif
#endif

/**
 * The state of the in-progress slave connection.  If no slave connection is
 * currently in progress, then the op field is set to BLE_GAP_OP_NULL.
 */
struct ble_gap_slave_state {
    uint8_t op;

    unsigned int our_addr_type:2;
    unsigned int preempted:1;  /** Set to 1 if advertising was preempted. */
    unsigned int connectable:1;

#if MYNEWT_VAL(BLE_EXT_ADV)
    unsigned int configured:1; /** If instance is configured */
    unsigned int scannable:1;
    unsigned int directed:1;
    unsigned int high_duty_directed:1;
    unsigned int legacy_pdu:1;
    unsigned int rnd_addr_set:1;
#if MYNEWT_VAL(BLE_PERIODIC_ADV)
    unsigned int periodic_configured:1;
    uint8_t      periodic_op;
#endif
    uint8_t rnd_addr[6];
#else
/* timer is used only with legacy advertising */
    unsigned int exp_set:1;
    ble_npl_time_t exp_os_ticks;
#endif

    ble_gap_event_fn *cb;
    void *cb_arg;
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static bssnz_t struct ble_gap_slave_state ble_gap_slave[BLE_ADV_INSTANCES];
#endif

#if MYNEWT_VAL(BLE_ISO)

struct ble_gap_cis_state {
    ble_gap_event_fn *cb;
    void *cb_arg;
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static bssnz_t struct ble_gap_cis_state ble_gap_cis;
#endif

struct ble_gap_big_brd_state {
    ble_gap_event_fn *cb;
    void *cb_arg;
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static bssnz_t struct ble_gap_big_brd_state ble_gap_big_brd;
#endif

struct ble_gap_big_snc_state {
    ble_gap_event_fn *cb;
    void *cb_arg;
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static bssnz_t struct ble_gap_big_snc_state ble_gap_big_snc;
#endif
#endif /* MYNEWT_VAL(BLE_ISO) */

struct ble_gap_update_entry {
    SLIST_ENTRY(ble_gap_update_entry) next;
    struct ble_gap_upd_params params;
    ble_npl_time_t exp_os_ticks;
    uint16_t conn_handle;
};
SLIST_HEAD(ble_gap_update_entry_list, ble_gap_update_entry);

struct ble_gap_snapshot {
    struct ble_gap_conn_desc *desc;
    ble_gap_event_fn *cb;
    void *cb_arg;
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static struct ble_gap_hook_list ble_gap_event_listener_list;
static SLIST_HEAD(ble_gap_hook_list, ble_gap_event_listener) ble_gap_event_listener_list;
#if MYNEWT_VAL(MP_RUNTIME_ALLOC)
static os_membuf_t *ble_gap_update_entry_mem = NULL;
#else
static os_membuf_t ble_gap_update_entry_mem[
                        OS_MEMPOOL_SIZE(MYNEWT_VAL(BLE_GAP_MAX_PENDING_CONN_PARAM_UPDATE),
                                        sizeof (struct ble_gap_update_entry))];
#endif
static struct os_mempool ble_gap_update_entry_pool;

static struct ble_gap_update_entry_list ble_gap_update_entries;
#else
SLIST_HEAD(ble_gap_hook_list, ble_gap_event_listener);
#endif

#if MYNEWT_VAL(OPTIMIZE_MULTI_CONN)
struct ble_gap_multi_conn_state
{
    bool enabled;
    bool scheduling_len_set;
    uint32_t common_factor;
};

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static struct ble_gap_multi_conn_state ble_gap_multi_conn;
#endif
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static uint8_t pawr_adv_handle;
static uint16_t pawr_sync_handle;
#endif
#endif

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
struct ble_gap_adv_slave {
    ble_gap_event_fn *cb;
    void *arg;
};

typedef struct {
#if NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)
    struct ble_gap_connect_reattempt_ctxt _ble_conn_reattempt;
    struct ble_gap_adv_reattempt_ctxt _ble_adv_reattempt;
#endif
    bssnz_t struct ble_gap_master_state _ble_gap_master;

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
    bssnz_t struct ble_gap_sync_state _ble_gap_sync;
#endif

    bssnz_t struct ble_gap_slave_state _ble_gap_slave[BLE_ADV_INSTANCES];

#if MYNEWT_VAL(BLE_ISO)
    bssnz_t struct ble_gap_cis_state _ble_gap_cis;
    bssnz_t struct ble_gap_big_brd_state _ble_gap_big_brd;
    bssnz_t struct ble_gap_big_snc_state _ble_gap_big_snc;
#endif /* MYNEWT_VAL(BLE_ISO) */

    struct ble_gap_hook_list _ble_gap_event_listener_list;
    os_membuf_t *_ble_gap_update_entry_mem;
    struct os_mempool _ble_gap_update_entry_pool;

    struct ble_gap_update_entry_list _ble_gap_update_entries;

#if MYNEWT_VAL(OPTIMIZE_MULTI_CONN)
    struct ble_gap_multi_conn_state _ble_gap_multi_conn;
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    uint8_t _pawr_adv_handle;
    uint16_t _pawr_sync_handle;
#endif
    struct ble_npl_mutex _preempt_done_mutex;

#if MYNEWT_VAL(BLE_EXT_ADV)
#if MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE) <= BLE_HCI_MAX_EXT_ADV_DATA_LEN
    uint8_t _ext_buf[sizeof(struct ble_hci_le_set_ext_adv_data_cp) + \
            MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE)];
#else
    uint8_t _ext_buf[sizeof(struct ble_hci_le_set_ext_adv_data_cp) + \
            BLE_HCI_MAX_EXT_ADV_DATA_LEN];
#endif
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
#if MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE) <= BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN
    uint8_t _per_buf[sizeof(struct ble_hci_le_set_periodic_adv_data_cp) +
            MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE)];
#else
    uint8_t _per_buf[sizeof(struct ble_hci_le_set_periodic_adv_data_cp) +
            BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN];
#endif
#endif
    struct ble_gap_adv_slave slaves[BLE_ADV_INSTANCES];
} ble_gap_vars_t;

static ble_gap_vars_t * ble_gap_vars;

#if NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)
#define ble_conn_reattempt          (ble_gap_vars->_ble_conn_reattempt)
#define ble_adv_reattempt           (ble_gap_vars->_ble_adv_reattempt)
#endif

#define ble_gap_master              (ble_gap_vars->_ble_gap_master)

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
#define ble_gap_sync                (ble_gap_vars->_ble_gap_sync)
#endif // BLE_PERIODIC_ADV

#define ble_gap_slave               (ble_gap_vars->_ble_gap_slave)

#if MYNEWT_VAL(BLE_ISO)
#define ble_gap_cis                 (ble_gap_vars->_ble_gap_cis)
#define ble_gap_big_brd             (ble_gap_vars->_ble_gap_big_brd)
#define ble_gap_big_snc             (ble_gap_vars->_ble_gap_big_snc)
#endif // BLE_ISO

#define ble_gap_event_listener_list (ble_gap_vars->_ble_gap_event_listener_list)
#define ble_gap_update_entry_mem    (ble_gap_vars->_ble_gap_update_entry_mem)
#define ble_gap_update_entry_pool   (ble_gap_vars->_ble_gap_update_entry_pool)
#define ble_gap_update_entries      (ble_gap_vars->_ble_gap_update_entries)

#if MYNEWT_VAL(OPTIMIZE_MULTI_CONN)
#define ble_gap_multi_conn          (ble_gap_vars->_ble_gap_multi_conn)
#endif // OPTIMIZE_MULTI_CONN

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
#define pawr_adv_handle             (ble_gap_vars->_pawr_adv_handle)
#define pawr_sync_handle            (ble_gap_vars->_pawr_sync_handle)
#endif // BLE_PERIODIC_ADV_WITH_RESPONSES

#define preempt_done_mutex          (ble_gap_vars->_preempt_done_mutex)

#if MYNEWT_VAL(BLE_EXT_ADV)
#define ext_buf                     (ble_gap_vars->_ext_buf)
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
#define per_buf                     (ble_gap_vars->_per_buf)
#endif

#define slaves                      (ble_gap_vars->slaves)
#endif /* MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC) */

static void ble_gap_update_entry_free(struct ble_gap_update_entry *entry);

#if NIMBLE_BLE_CONNECT || MYNEWT_VAL(BLE_HS_DEBUG)
static struct ble_gap_update_entry *
ble_gap_update_entry_find(uint16_t conn_handle,
                          struct ble_gap_update_entry **out_prev);
#endif

#if NIMBLE_BLE_CONNECT
static void
ble_gap_update_l2cap_cb(uint16_t conn_handle, int status, void *arg);
#endif

static struct ble_gap_update_entry *
ble_gap_update_entry_remove(uint16_t conn_handle);

#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
static int ble_gap_adv_enable_tx(int enable);
#endif

#if NIMBLE_BLE_CONNECT
static int ble_gap_conn_cancel_tx(void);
#endif

#if NIMBLE_BLE_SCAN && !MYNEWT_VAL(BLE_EXT_ADV)
static int ble_gap_disc_enable_tx(int enable, int filter_duplicates);
#endif

STATS_SECT_DECL(ble_gap_stats) ble_gap_stats;
STATS_NAME_START(ble_gap_stats)
    STATS_NAME(ble_gap_stats, wl_set)
    STATS_NAME(ble_gap_stats, wl_set_fail)
    STATS_NAME(ble_gap_stats, adv_stop)
    STATS_NAME(ble_gap_stats, adv_stop_fail)
    STATS_NAME(ble_gap_stats, adv_start)
    STATS_NAME(ble_gap_stats, adv_start_fail)
    STATS_NAME(ble_gap_stats, adv_set_data)
    STATS_NAME(ble_gap_stats, adv_set_data_fail)
    STATS_NAME(ble_gap_stats, adv_rsp_set_data)
    STATS_NAME(ble_gap_stats, adv_rsp_set_data_fail)
    STATS_NAME(ble_gap_stats, discover)
    STATS_NAME(ble_gap_stats, discover_fail)
    STATS_NAME(ble_gap_stats, initiate)
    STATS_NAME(ble_gap_stats, initiate_fail)
    STATS_NAME(ble_gap_stats, terminate)
    STATS_NAME(ble_gap_stats, terminate_fail)
    STATS_NAME(ble_gap_stats, cancel)
    STATS_NAME(ble_gap_stats, cancel_fail)
    STATS_NAME(ble_gap_stats, update)
    STATS_NAME(ble_gap_stats, update_fail)
    STATS_NAME(ble_gap_stats, connect_mst)
    STATS_NAME(ble_gap_stats, connect_slv)
    STATS_NAME(ble_gap_stats, disconnect)
    STATS_NAME(ble_gap_stats, rx_disconnect)
    STATS_NAME(ble_gap_stats, rx_update_complete)
    STATS_NAME(ble_gap_stats, rx_adv_report)
    STATS_NAME(ble_gap_stats, rx_conn_complete)
    STATS_NAME(ble_gap_stats, discover_cancel)
    STATS_NAME(ble_gap_stats, discover_cancel_fail)
    STATS_NAME(ble_gap_stats, security_initiate)
    STATS_NAME(ble_gap_stats, security_initiate_fail)
STATS_NAME_END(ble_gap_stats)

/*****************************************************************************
 * $debug                                                                    *
 *****************************************************************************/

#if MYNEWT_VAL(BLE_HS_DEBUG)
int
ble_gap_dbg_update_active(uint16_t conn_handle)
{
    const struct ble_gap_update_entry *entry;

    ble_hs_lock();
    entry = ble_gap_update_entry_find(conn_handle, NULL);
    ble_hs_unlock();

    return entry != NULL;
}
#endif

/*****************************************************************************
 * $log                                                                      *
 *****************************************************************************/

#if NIMBLE_BLE_SCAN && !MYNEWT_VAL(BLE_EXT_ADV)
static void
ble_gap_log_duration(int32_t duration_ms)
{
    if (duration_ms == BLE_HS_FOREVER) {
        BLE_HS_LOG(INFO, "duration=forever");
    } else {
        BLE_HS_LOG(INFO, "duration=%dms", duration_ms);
    }
}
#endif

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) && !MYNEWT_VAL(BLE_EXT_ADV)
static void
ble_gap_log_conn(uint8_t own_addr_type, const ble_addr_t *peer_addr,
                 const struct ble_gap_conn_params *params)
{
    if (peer_addr != NULL) {
        BLE_HS_LOG(INFO, "peer_addr_type=%d peer_addr=", peer_addr->type);
        BLE_HS_LOG_ADDR(INFO, peer_addr->val);
    }

    BLE_HS_LOG(INFO, " scan_itvl=%d scan_window=%d itvl_min=%d itvl_max=%d "
                     "latency=%d supervision_timeout=%d min_ce_len=%d "
                     "max_ce_len=%d own_addr_type=%d",
               params->scan_itvl, params->scan_window, params->itvl_min,
               params->itvl_max, params->latency, params->supervision_timeout,
               params->min_ce_len, params->max_ce_len, own_addr_type);
}
#endif

#if NIMBLE_BLE_SCAN && !MYNEWT_VAL(BLE_EXT_ADV)
static void
ble_gap_log_disc(uint8_t own_addr_type, int32_t duration_ms,
                 const struct ble_gap_disc_params *disc_params)
{
    BLE_HS_LOG(INFO, "own_addr_type=%d filter_policy=%d passive=%d limited=%d "
                     "filter_duplicates=%d ",
               own_addr_type, disc_params->filter_policy, disc_params->passive,
               disc_params->limited, disc_params->filter_duplicates);
    ble_gap_log_duration(duration_ms);
}
#endif

#if NIMBLE_BLE_CONNECT
static void
ble_gap_log_update(uint16_t conn_handle,
                   const struct ble_gap_upd_params *params)
{
    BLE_HS_LOG(INFO, "connection parameter update; "
                     "conn_handle=%d itvl_min=%d itvl_max=%d latency=%d "
                     "supervision_timeout=%d min_ce_len=%d max_ce_len=%d",
               conn_handle, params->itvl_min, params->itvl_max,
               params->latency, params->supervision_timeout,
               params->min_ce_len, params->max_ce_len);
}
#endif

#if MYNEWT_VAL(BLE_WHITELIST)
static void
ble_gap_log_wl(const ble_addr_t *addr, uint8_t white_list_count)
{
    int i;

    BLE_HS_LOG(INFO, "count=%d ", white_list_count);

    for (i = 0; i < white_list_count; i++, addr++) {
        BLE_HS_LOG(INFO, "entry-%d={addr_type=%d addr=", i, addr->type);
        BLE_HS_LOG_ADDR(INFO, addr->val);
        BLE_HS_LOG(INFO, "} ");
    }
}
#endif

#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
static void
ble_gap_log_adv(uint8_t own_addr_type, const ble_addr_t *direct_addr,
                const struct ble_gap_adv_params *adv_params)
{
    BLE_HS_LOG(INFO, "disc_mode=%d", adv_params->disc_mode);
    if (direct_addr) {
        BLE_HS_LOG(INFO, " direct_addr_type=%d direct_addr=",
                   direct_addr->type);
        BLE_HS_LOG_ADDR(INFO, direct_addr->val);
    }
    BLE_HS_LOG(INFO, " adv_channel_map=%d own_addr_type=%d "
                     "adv_filter_policy=%d adv_itvl_min=%d adv_itvl_max=%d",
               adv_params->channel_map,
               own_addr_type,
               adv_params->filter_policy,
               adv_params->itvl_min,
               adv_params->itvl_max);
}
#endif

/*****************************************************************************
 * $snapshot                                                                 *
 *****************************************************************************/

#if NIMBLE_BLE_CONNECT
static void
ble_gap_fill_conn_desc(struct ble_hs_conn *conn,
                       struct ble_gap_conn_desc *desc)
{
    struct ble_hs_conn_addrs addrs;

    memset(&addrs, 0, sizeof(addrs));
    ble_hs_conn_addrs(conn, &addrs);

    desc->our_id_addr = addrs.our_id_addr;
    desc->peer_id_addr = addrs.peer_id_addr;
    desc->our_ota_addr = addrs.our_ota_addr;
    desc->peer_ota_addr = addrs.peer_ota_addr;

    desc->conn_handle = conn->bhc_handle;
    desc->conn_itvl = conn->bhc_itvl;
    desc->conn_latency = conn->bhc_latency;
    desc->supervision_timeout = conn->bhc_supervision_timeout;
    desc->master_clock_accuracy = conn->bhc_master_clock_accuracy;
    desc->sec_state = conn->bhc_sec_state;

    if (conn->bhc_flags & BLE_HS_CONN_F_MASTER) {
        desc->role = BLE_GAP_ROLE_MASTER;
    } else {
        desc->role = BLE_GAP_ROLE_SLAVE;
    }
}

static void
ble_gap_conn_to_snapshot(struct ble_hs_conn *conn,
                         struct ble_gap_snapshot *snap)
{
    ble_gap_fill_conn_desc(conn, snap->desc);
    snap->cb = conn->bhc_cb;
    snap->cb_arg = conn->bhc_cb_arg;
}

static int
ble_gap_find_snapshot(uint16_t handle, struct ble_gap_snapshot *snap)
{
    struct ble_hs_conn *conn;

    ble_hs_lock();

    conn = ble_hs_conn_find(handle);
    if (conn != NULL) {
        ble_gap_conn_to_snapshot(conn, snap);
    }

    ble_hs_unlock();

    if (conn == NULL) {
        return BLE_HS_ENOTCONN;
    } else {
        return 0;
    }
}
#endif

int
ble_gap_conn_find(uint16_t handle, struct ble_gap_conn_desc *out_desc)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hs_conn *conn;

    ble_hs_lock();

    conn = ble_hs_conn_find(handle);
    if (conn != NULL && out_desc != NULL) {
        ble_gap_fill_conn_desc(conn, out_desc);
    }

    ble_hs_unlock();

    if (conn == NULL) {
        BLE_HS_LOG(INFO, "GAP conn_find: connection not found; "
                   "conn_handle=0x%04x\n", handle);
        return BLE_HS_ENOTCONN;
    } else {
        return 0;
    }
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_read_rem_ver_info(uint16_t conn_handle, uint8_t *version, uint16_t *manufacturer, uint16_t *subversion)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hs_conn *conn;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    conn = ble_hs_conn_find(conn_handle);

    if (conn == NULL ) {
        ble_hs_unlock();
        return BLE_HS_ENOTCONN;
    }

    struct ble_gap_read_rem_ver_params params = conn->bhc_rd_rem_ver_params;
    ble_hs_unlock();

    if (version != NULL) {
        *version = params.version;
    }
    if (manufacturer != NULL) {
        *manufacturer = params.manufacturer;
    }
    if (subversion != NULL) {
        *subversion = params.subversion;
    }
    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_conn_find_by_addr(const ble_addr_t *addr,
                          struct ble_gap_conn_desc *out_desc)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hs_conn *conn;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    conn = ble_hs_conn_find_by_addr(addr);
    if (conn != NULL && out_desc != NULL) {
        ble_gap_fill_conn_desc(conn, out_desc);
    }

    ble_hs_unlock();

    if (conn == NULL) {
        return BLE_HS_ENOTCONN;
    }

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_conn_find_handle_by_addr(const ble_addr_t *addr, uint16_t *out_conn_handle)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hs_conn *conn;

    ble_hs_lock();

    conn = ble_hs_conn_find_by_addr(addr);
    if (out_conn_handle != NULL) {
        if (conn != NULL) {
            *out_conn_handle = conn->bhc_handle;
        } else {
            *out_conn_handle = BLE_HS_CONN_HANDLE_NONE;
        }
    }

    ble_hs_unlock();

    if (conn == NULL) {
        return BLE_HS_ENOTCONN;
    }

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

struct foreach_handle_cb_arg {
    ble_gap_conn_foreach_handle_fn *cb;
    void *arg;
};

static int
ble_gap_conn_foreach_handle_callback(struct ble_hs_conn *conn, void *arg)
{
    struct foreach_handle_cb_arg *cb_arg = (struct foreach_handle_cb_arg *)arg;

    return cb_arg->cb(conn->bhc_handle, cb_arg->arg);
}

void
ble_gap_conn_foreach_handle(ble_gap_conn_foreach_handle_fn *cb, void *arg)
{
    struct foreach_handle_cb_arg cb_arg = {
        .cb = cb,
        .arg = arg,
    };

    ble_hs_lock();
    ble_hs_conn_foreach(ble_gap_conn_foreach_handle_callback, &cb_arg);
    ble_hs_unlock();
}

#if NIMBLE_BLE_CONNECT
static int
ble_gap_extract_conn_cb(uint16_t conn_handle,
                        ble_gap_event_fn **out_cb, void **out_cb_arg)
{
    const struct ble_hs_conn *conn;

    *out_cb = NULL;
    *out_cb_arg = NULL;

    if (conn_handle > BLE_HCI_LE_CONN_HANDLE_MAX) {
        return BLE_HS_EINVAL;
    }

    ble_hs_lock();

    conn = ble_hs_conn_find(conn_handle);
    if (conn != NULL) {
        *out_cb = conn->bhc_cb;
        *out_cb_arg = conn->bhc_cb_arg;
    } else {
        *out_cb = NULL;
        *out_cb_arg = NULL;
    }

    ble_hs_unlock();

    if (conn == NULL) {
        return BLE_HS_ENOTCONN;
    } else {
        return 0;
    }
}
#endif

#if NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
static void ble_gap_ensure_peer_rl_entry(const ble_addr_t *peer_addr);
#endif

int
ble_gap_set_priv_mode(const ble_addr_t *peer_addr, uint8_t priv_mode)
{
#if NIMBLE_BLE_CONNECT
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (peer_addr == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (priv_mode != BLE_GAP_PRIVATE_MODE_NETWORK &&
        priv_mode != BLE_GAP_PRIVATE_MODE_DEVICE) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

#if MYNEWT_VAL(BLE_HS_PVCY)
#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_ensure_peer_rl_entry(peer_addr);
#endif
    return ble_hs_pvcy_set_mode(peer_addr, priv_mode);
#else
    return BLE_HS_ENOTSUP;
#endif

#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_read_le_phy(uint16_t conn_handle, uint8_t *tx_phy, uint8_t *rx_phy)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hci_le_rd_phy_cp cmd;
    struct ble_hci_le_rd_phy_rp rsp;
    struct ble_hs_conn *conn;
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    ble_hs_unlock();

    if (conn == NULL) {
        return BLE_HS_ENOTCONN;
    }

    cmd.conn_handle = htole16(conn_handle);

    rc = ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_RD_PHY),
                           &cmd, sizeof(cmd), &rsp, sizeof(rsp));
    if (rc != 0) {
        return rc;
    }

    /* sanity check for response */
    if (le16toh(rsp.conn_handle) != conn_handle) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ECONTROLLER);
        return BLE_HS_ECONTROLLER;
    }

    if (tx_phy != NULL) {
        *tx_phy = rsp.tx_phy;
    }
    if (rx_phy != NULL) {
        *rx_phy = rsp.rx_phy;
    }

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_set_prefered_default_le_phy(uint8_t tx_phys_mask, uint8_t rx_phys_mask)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hci_le_set_default_phy_cp cmd;

    /* BLE_GAP_LE_PHY_ANY_MASK (0x0F) means no preference; map to 0 so the
     * no-preference HCI path is taken below. Strip other unknown bits. */
    if (tx_phys_mask == BLE_GAP_LE_PHY_ANY_MASK) {
        tx_phys_mask = 0;
    } else {
        tx_phys_mask &= (BLE_HCI_LE_PHY_1M_PREF_MASK |
                         BLE_HCI_LE_PHY_2M_PREF_MASK |
                         BLE_HCI_LE_PHY_CODED_PREF_MASK);
    }
    if (rx_phys_mask == BLE_GAP_LE_PHY_ANY_MASK) {
        rx_phys_mask = 0;
    } else {
        rx_phys_mask &= (BLE_HCI_LE_PHY_1M_PREF_MASK |
                         BLE_HCI_LE_PHY_2M_PREF_MASK |
                         BLE_HCI_LE_PHY_CODED_PREF_MASK);
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    memset(&cmd, 0, sizeof(cmd));

    if (tx_phys_mask == 0) {
        cmd.all_phys |= BLE_HCI_LE_PHY_NO_TX_PREF_MASK;
    } else {
        cmd.tx_phys = tx_phys_mask;
    }

    if (rx_phys_mask == 0) {
        cmd.all_phys |= BLE_HCI_LE_PHY_NO_RX_PREF_MASK;
    } else {
        cmd.rx_phys = rx_phys_mask;
    }

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_SET_DEFAULT_PHY),
                            &cmd, sizeof(cmd), NULL, 0);
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_set_prefered_le_phy(uint16_t conn_handle, uint8_t tx_phys_mask,
                   uint8_t rx_phys_mask, uint16_t phy_opts)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hci_le_set_phy_cp cmd;
    struct ble_hs_conn *conn;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    ble_hs_unlock();

    if (conn == NULL) {
        return BLE_HS_ENOTCONN;
    }

    /* BLE_GAP_LE_PHY_ANY_MASK (0x0F) means no preference; map to 0 so the
     * no-preference HCI path is taken below. Strip other unknown bits. */
    if (tx_phys_mask == BLE_GAP_LE_PHY_ANY_MASK) {
        tx_phys_mask = 0;
    } else {
        tx_phys_mask &= (BLE_HCI_LE_PHY_1M_PREF_MASK |
                         BLE_HCI_LE_PHY_2M_PREF_MASK |
                         BLE_HCI_LE_PHY_CODED_PREF_MASK);
    }
    if (rx_phys_mask == BLE_GAP_LE_PHY_ANY_MASK) {
        rx_phys_mask = 0;
    } else {
        rx_phys_mask &= (BLE_HCI_LE_PHY_1M_PREF_MASK |
                         BLE_HCI_LE_PHY_2M_PREF_MASK |
                         BLE_HCI_LE_PHY_CODED_PREF_MASK);
    }

    if (phy_opts > BLE_HCI_LE_PHY_CODED_S8_PREF) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    memset(&cmd, 0, sizeof(cmd));
    cmd.conn_handle = htole16(conn_handle);

    if (tx_phys_mask == 0) {
        cmd.all_phys |= BLE_HCI_LE_PHY_NO_TX_PREF_MASK;
    } else {
        cmd.tx_phys = tx_phys_mask;
    }

    if (rx_phys_mask == 0) {
        cmd.all_phys |= BLE_HCI_LE_PHY_NO_RX_PREF_MASK;
    } else {
        cmd.rx_phys = rx_phys_mask;
    }

    cmd.phy_options = htole16(phy_opts);

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PHY),
                             &cmd, sizeof(cmd), NULL, 0);
#else
    return BLE_HS_ENOTSUP;
#endif
}

int ble_gap_get_local_used_addr(ble_addr_t *addr)
{
    uint8_t own_addr_type = 0;
    uint8_t out_id_addr[BLE_DEV_ADDR_LEN];
    int rc;

    if (addr == NULL) {
        return ESP_FAIL;
    }

    own_addr_type = ble_gap_slave[0].our_addr_type;

    rc = ble_hs_id_copy_addr(own_addr_type, out_id_addr, NULL);

    if (rc == 0) {
        addr->type = own_addr_type;
        memcpy(addr->val, out_id_addr, BLE_DEV_ADDR_LEN);
    }

    return rc;
}

uint8_t* ble_resolve_adv_data(const uint8_t *adv_data, uint8_t adv_type, uint8_t adv_data_len , uint8_t * length)
{
    int rc = 0;
    const struct ble_hs_adv_field *fields;
    const uint8_t *data;

    if (length == NULL) {
        return NULL;
    }

    rc = ble_hs_adv_find_field(adv_type, adv_data, adv_data_len, &fields); /*Fill adv field*/

    if (rc == 0) {
        if (fields->length > 0) {
            *length = fields->length - 1; /* minus length of type*/
            data = fields->value;  /* Type specific adv data*/
            return (uint8_t*)data;
        } else {
            *length = 0;
            return NULL;
        }
    }

    *length = 0;
    return NULL;
}
/*****************************************************************************
 * $misc                                                                     *
 *****************************************************************************/

static int
ble_gap_event_listener_call(struct ble_gap_event *event);

static int
ble_gap_call_event_cb(struct ble_gap_event *event,
                      ble_gap_event_fn *cb, void *cb_arg)
{
    int rc;

    BLE_HS_DBG_ASSERT(!ble_hs_locked_by_cur_task());

    if (cb != NULL) {
        rc = cb(event, cb_arg);
    } else {
        if (event->type == BLE_GAP_EVENT_CONN_UPDATE_REQ) {
            /* Just copy peer parameters back into the reply. */
            *event->conn_update_req.self_params =
                *event->conn_update_req.peer_params;
        }
        rc = 0;
    }

    return rc;
}

#if NIMBLE_BLE_CONNECT
static void ble_gap_update_failed(uint16_t conn_handle, int status);

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
static void
ble_gap_enc_side_effects(uint16_t conn_handle, int status,
                         int security_restored, int bonded)
{
#if NIMBLE_BLE_SM
#if MYNEWT_VAL(BLE_GATTC) && MYNEWT_VAL(BLE_GATTC_AUTO_PAIR)
    ble_gattc_recover_gatt_proc(conn_handle, status);
#endif

    if (status == 0) {
#if MYNEWT_VAL(BLE_GATTS)
        if (security_restored) {
            ble_gatts_bonding_restored(conn_handle);
#if MYNEWT_VAL(BLE_GATT_CACHING)
            ble_gattc_cache_conn_bonding_restored(conn_handle);
#endif
        } else if (bonded) {
            ble_gatts_bonding_established(conn_handle);
#if MYNEWT_VAL(BLE_GATT_CACHING)
            ble_gattc_cache_conn_bonding_established(conn_handle);
#endif
        }
#endif
    }
#endif
}
#endif /* MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) */

static int
ble_gap_call_conn_event_cb(struct ble_gap_event *event, uint16_t conn_handle)
{
    ble_gap_event_fn *cb;
    void *cb_arg;
    int rc;

    rc = ble_gap_extract_conn_cb(conn_handle, &cb, &cb_arg);
    if (rc != 0) {
        return rc;
    }

    rc = ble_gap_call_event_cb(event, cb, cb_arg);
    if (rc != 0) {
        return rc;
    }

    return 0;
}

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
enum ble_gap_defer_result {
    BLE_GAP_DEFER_NOT_NEEDED = 0,
    BLE_GAP_DEFER_QUEUED,
    BLE_GAP_DEFER_FAILED,
};

struct ble_gap_defer_meta {
    uint8_t enc_security_restored;
    uint8_t enc_bonded;
    const struct ble_gap_upd_params *upd_peer;
    const struct ble_gap_upd_params *upd_self;
};

static void ble_gap_deferred_drain_ev(struct ble_npl_event *ev);
static void ble_gap_deferred_drain_step(uint16_t conn_handle);
static void ble_gap_deferred_drain_start(uint16_t conn_handle);
static void ble_gap_conn_deferred_discard(struct ble_hs_conn *conn);
static void ble_gap_deliver_deferred_gap(struct ble_gap_deferred_event *dev,
                                         uint16_t conn_handle);
static void ble_gap_notify_conn_event(uint16_t conn_handle,
                                      struct ble_gap_event *event);
static enum ble_gap_defer_result
ble_gap_defer_event(uint16_t conn_handle, const struct ble_gap_event *event,
                    const struct ble_gap_defer_meta *meta);
static bool ble_gap_connect_delivered(uint16_t conn_handle);
static void ble_gap_mark_connect_delivered(uint16_t conn_handle);

static bool
ble_gap_deferred_conn_cb_only(uint8_t type)
{
    switch (type) {
    case BLE_GAP_EVENT_PASSKEY_ACTION:
    case BLE_GAP_EVENT_PARING_COMPLETE:
    case BLE_GAP_EVENT_CONN_UPDATE_REQ:
    case BLE_GAP_EVENT_REPEAT_PAIRING:
    case BLE_GAP_EVENT_CACHE_ASSOC:
        return true;
    default:
        return false;
    }
}

/**
 * Attempt to defer a GAP event until BLE_GAP_EVENT_CONNECT has been delivered.
 *
 * Must be called with the ble_hs lock NOT held.  Event ownership, including
 * notify_rx.om for BLE_GAP_EVENT_NOTIFY_RX, is transferred only when this
 * returns BLE_GAP_DEFER_QUEUED.  Otherwise the caller retains ownership.
 *
 * Memory for the queue node is allocated before acquiring the ble_hs lock so
 * the critical section stays short and allocation-failure handling stays out
 * of the hot path.
 *
 * @param conn_handle  Connection handle.
 * @param event        Fully populated GAP event to defer.
 */
static enum ble_gap_defer_result
ble_gap_defer_event(uint16_t conn_handle,
                    const struct ble_gap_event *event,
                    const struct ble_gap_defer_meta *meta)
{
    struct ble_hs_conn *conn;
    struct ble_gap_deferred_event *dev;

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    if (conn == NULL || conn->bhc_connect_delivered) {
        ble_hs_unlock();
        return BLE_GAP_DEFER_NOT_NEEDED;
    }

    if ((conn->bhc_deferred_event_cnt + conn->bhc_deferred_att_cnt) >=
        BLE_HS_CONN_DEFERRED_EVENT_MAX) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR,
                   "ble_gap_defer_event: queue full; type=%d conn=%u\n",
                   event->type, conn_handle);
        return BLE_GAP_DEFER_FAILED;
    }

    ble_hs_unlock();

    dev = nimble_platform_mem_calloc(1, sizeof(*dev));
    if (dev == NULL) {
        BLE_HS_LOG(ERROR,
                   "ble_gap_defer_event: alloc failed; type=%d conn=%u\n",
                   event->type, conn_handle);
        return BLE_GAP_DEFER_FAILED;
    }

    dev->event = *event;
    if (meta != NULL) {
        dev->enc_security_restored = meta->enc_security_restored;
        dev->enc_bonded = meta->enc_bonded;
        if (meta->upd_peer != NULL) {
            dev->upd_peer = *meta->upd_peer;
            dev->event.conn_update_req.peer_params = &dev->upd_peer;
        }
        if (meta->upd_self != NULL) {
            dev->upd_self = *meta->upd_self;
            dev->event.conn_update_req.self_params = &dev->upd_self;
        }
    }

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);

    if (conn == NULL || conn->bhc_connect_delivered) {
        ble_hs_unlock();
        nimble_platform_mem_free(dev);
        return BLE_GAP_DEFER_NOT_NEEDED;
    }

    if ((conn->bhc_deferred_event_cnt + conn->bhc_deferred_att_cnt) >=
        BLE_HS_CONN_DEFERRED_EVENT_MAX) {
        ble_hs_unlock();
        nimble_platform_mem_free(dev);
        BLE_HS_LOG(ERROR,
                   "ble_gap_defer_event: queue full post-alloc; type=%d conn=%u\n",
                   event->type, conn_handle);
        return BLE_GAP_DEFER_FAILED;
    }

    dev->seq = conn->bhc_deferred_seq++;
    STAILQ_INSERT_TAIL(&conn->bhc_deferred_events, dev, next);
    conn->bhc_deferred_event_cnt++;
    ble_hs_unlock();
    return BLE_GAP_DEFER_QUEUED;
}

static void
ble_gap_notify_conn_event(uint16_t conn_handle, struct ble_gap_event *event)
{
    switch (ble_gap_defer_event(conn_handle, event, NULL)) {
    case BLE_GAP_DEFER_QUEUED:
        return;
    case BLE_GAP_DEFER_NOT_NEEDED:
        ble_gap_event_listener_call(event);
        ble_gap_call_conn_event_cb(event, conn_handle);
        break;
    case BLE_GAP_DEFER_FAILED:
        BLE_HS_LOG(ERROR,
                   "ble_gap_notify_conn_event: defer failed; type=%d conn=%u\n",
                   event->type, conn_handle);
        if (!ble_gap_connect_delivered(conn_handle)) {
            return;
        }
        ble_gap_event_listener_call(event);
        ble_gap_call_conn_event_cb(event, conn_handle);
        break;
    }
}

static void
ble_gap_deliver_deferred_gap(struct ble_gap_deferred_event *dev,
                             uint16_t conn_handle)
{
    struct ble_gap_event *event;

    event = &dev->event;

    if (event->type == BLE_GAP_EVENT_CONN_UPDATE_REQ) {
        /*
         * HCI Reply/NRR was already sent in ble_gap_rx_param_req(); only
         * deliver the deferred application notification here.
         */
        event->conn_update_req.self_params = &dev->upd_self;
        event->conn_update_req.peer_params = &dev->upd_peer;
        ble_gap_call_conn_event_cb(event, conn_handle);
        return;
    }

    if (!ble_gap_deferred_conn_cb_only(event->type)) {
        ble_gap_event_listener_call(event);
    }
    ble_gap_call_conn_event_cb(event, conn_handle);

    if (event->type == BLE_GAP_EVENT_ENC_CHANGE) {
        ble_gap_enc_side_effects(conn_handle, event->enc_change.status,
                                 dev->enc_security_restored, dev->enc_bonded);
    }

    if (event->type == BLE_GAP_EVENT_NOTIFY_RX) {
        os_mbuf_free_chain(event->notify_rx.om);
    }
}

static void
ble_gap_deferred_drain_step(uint16_t conn_handle)
{
    struct ble_hs_conn *conn;
    struct ble_gap_deferred_event *dev;
    struct ble_att_deferred_req *req;
    bool more;

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    if (conn == NULL) {
        ble_hs_unlock();
        return;
    }

    if (!conn->bhc_deferred_draining) {
        ble_hs_unlock();
        return;
    }

    dev = STAILQ_FIRST(&conn->bhc_deferred_events);
    req = STAILQ_FIRST(&conn->bhc_deferred_att_reqs);

    if (req == NULL || (dev != NULL && dev->seq <= req->seq)) {
        if (dev != NULL) {
            STAILQ_REMOVE_HEAD(&conn->bhc_deferred_events, next);
            conn->bhc_deferred_event_cnt--;
        }
    } else {
        dev = NULL;
        STAILQ_REMOVE_HEAD(&conn->bhc_deferred_att_reqs, next);
        conn->bhc_deferred_att_cnt--;
    }

    more = !STAILQ_EMPTY(&conn->bhc_deferred_events) ||
           !STAILQ_EMPTY(&conn->bhc_deferred_att_reqs);

    if (!more) {
        conn->bhc_deferred_draining = 0;
    }

    ble_hs_unlock();

    if (!more) {
        ble_npl_eventq_remove(ble_hs_evq_get(), &conn->bhc_deferred_drain_ev);
    }

    if (dev != NULL) {
        ble_gap_deliver_deferred_gap(dev, conn_handle);
        nimble_platform_mem_free(dev);
    } else if (req != NULL) {
        ble_hs_lock();
        conn = ble_hs_conn_find(conn_handle);
        if (conn != NULL) {
            /*
             * Temporarily clear the draining flag so ble_att_rx_extended
             * processes the replayed request normally instead of
             * re-deferring it back onto the queue (which would livelock).
             * The flag is restored under lock in the if (more) block below.
             */
            conn->bhc_deferred_draining = 0;
        }
        ble_hs_unlock();

        if (conn == NULL) {
            os_mbuf_free_chain(req->om);
            nimble_platform_mem_free(req);
            return;
        }

        struct os_mbuf *om = req->om;
        ble_att_rx_extended(conn_handle, req->cid, &om);
        if (om != NULL) {
            os_mbuf_free_chain(om);
        }
        nimble_platform_mem_free(req);
    }

    if (more) {
        ble_hs_lock();
        conn = ble_hs_conn_find(conn_handle);
        if (conn != NULL) {
            conn->bhc_deferred_draining = 1;
            ble_npl_eventq_put(ble_hs_evq_get(), &conn->bhc_deferred_drain_ev);
        }
        ble_hs_unlock();
    }
}

static void
ble_gap_deferred_drain_ev(struct ble_npl_event *ev)
{
    uint16_t conn_handle;

    conn_handle = (uint16_t)(uintptr_t)ble_npl_event_get_arg(ev);
    ble_gap_deferred_drain_step(conn_handle);
}

static void
ble_gap_deferred_drain_start(uint16_t conn_handle)
{
    struct ble_hs_conn *conn;
    bool schedule;

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    if (conn == NULL) {
        ble_hs_unlock();
        return;
    }

    if (conn->bhc_deferred_draining) {
        ble_hs_unlock();
        return;
    }

    schedule = !STAILQ_EMPTY(&conn->bhc_deferred_events) ||
                 !STAILQ_EMPTY(&conn->bhc_deferred_att_reqs);

    if (schedule) {
        conn->bhc_deferred_draining = 1;
        ble_npl_eventq_put(ble_hs_evq_get(), &conn->bhc_deferred_drain_ev);
    }

    ble_hs_unlock();
}

static void
ble_gap_mark_connect_delivered(uint16_t conn_handle)
{
    struct ble_hs_conn *conn;

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    if (conn != NULL) {
        conn->bhc_connect_delivered = 1;
    }
    ble_hs_unlock();
}

static bool
ble_gap_connect_delivered(uint16_t conn_handle)
{
    struct ble_hs_conn *conn;
    bool delivered;

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    delivered = conn != NULL && conn->bhc_connect_delivered;
    ble_hs_unlock();

    return delivered;
}

void
ble_gap_conn_deferred_init(struct ble_hs_conn *conn)
{
    BLE_HS_DBG_ASSERT(!conn->bhc_deferred_inited);

    ble_npl_event_init(&conn->bhc_deferred_drain_ev, ble_gap_deferred_drain_ev,
                       (void *)(uintptr_t)conn->bhc_handle);
    conn->bhc_deferred_inited = 1;
}

static void
ble_gap_conn_deferred_discard(struct ble_hs_conn *conn)
{
    struct ble_gap_deferred_event *dev;
    struct ble_att_deferred_req *req;

    if (conn == NULL || !conn->bhc_deferred_inited) {
        return;
    }

    ble_npl_eventq_remove(ble_hs_evq_get(), &conn->bhc_deferred_drain_ev);
    conn->bhc_deferred_draining = 0;

    while ((dev = STAILQ_FIRST(&conn->bhc_deferred_events)) != NULL) {
        STAILQ_REMOVE_HEAD(&conn->bhc_deferred_events, next);
        if (dev->event.type == BLE_GAP_EVENT_NOTIFY_RX) {
            os_mbuf_free_chain(dev->event.notify_rx.om);
        }
        nimble_platform_mem_free(dev);
    }
    conn->bhc_deferred_event_cnt = 0;

    while ((req = STAILQ_FIRST(&conn->bhc_deferred_att_reqs)) != NULL) {
        STAILQ_REMOVE_HEAD(&conn->bhc_deferred_att_reqs, next);
        os_mbuf_free_chain(req->om);
        nimble_platform_mem_free(req);
    }
    conn->bhc_deferred_att_cnt = 0;
}

void
ble_gap_conn_deferred_cleanup(struct ble_hs_conn *conn)
{
    if (conn == NULL || !conn->bhc_deferred_inited) {
        return;
    }

    ble_gap_conn_deferred_discard(conn);
    ble_npl_event_deinit(&conn->bhc_deferred_drain_ev);
    conn->bhc_deferred_inited = 0;
}

#endif /* MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) */
#endif /* NIMBLE_BLE_CONNECT */

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
static void ble_gap_apply_deferred_pvcy_add(void);
#endif

static bool
ble_gap_is_preempted(void)
{
#if NIMBLE_BLE_ADVERTISE
    int i;
#endif
    BLE_HS_DBG_ASSERT(ble_hs_locked_by_cur_task());

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
    if (ble_gap_master.preempted_op != BLE_GAP_OP_NULL) {
        return true;
    }
#endif
#if NIMBLE_BLE_ADVERTISE
    for (i = 0; i < BLE_ADV_INSTANCES; i++) {
        if (ble_gap_slave[i].preempted) {
            return true;
        }
    }
#endif
    return false;
}

#if MYNEWT_VAL(BLE_ROLE_OBSERVER) || NIMBLE_BLE_CONNECT
static void
ble_gap_master_reset_state(void)
{
    ble_gap_master.op = BLE_GAP_OP_NULL;
    ble_gap_master.exp_set = 0;
    ble_gap_master.conn.cancel = 0;
    ble_gap_master.cb = NULL;
    ble_gap_master.cb_arg = NULL;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    ble_gap_master.conn.synchronized = 0;
    ble_gap_master.conn.timeout_cancel_pending = 0;
#endif
    memset(&ble_gap_master.conn.peer_addr, 0,
           sizeof(ble_gap_master.conn.peer_addr));

    ble_hs_timer_resched();
}
#endif

#if NIMBLE_BLE_CONNECT
static int ble_gap_conn_cancel_no_lock(void);

static bool
ble_gap_addr_type_equivalent(uint8_t a, uint8_t b)
{
    if (a == b) {
        return true;
    }

    if ((a == BLE_ADDR_PUBLIC && b == BLE_ADDR_PUBLIC_ID) ||
        (a == BLE_ADDR_PUBLIC_ID && b == BLE_ADDR_PUBLIC)) {
        return true;
    }

    if ((a == BLE_ADDR_RANDOM && b == BLE_ADDR_RANDOM_ID) ||
        (a == BLE_ADDR_RANDOM_ID && b == BLE_ADDR_RANDOM)) {
        return true;
    }

    return false;
}

static bool
ble_gap_master_cancel_pending_conn(void)
{
    int rc;

    if (ble_gap_master.op != BLE_GAP_OP_M_CONN) {
        return false;
    }

    if (ble_gap_master.conn.cancel) {
        return true;
    }

    rc = ble_gap_conn_cancel_no_lock();
    if (rc == 0 || rc == BLE_HS_EALREADY) {
        return true;
    }

    BLE_HS_LOG(INFO, "simul-conn: connect cancel failed; rc=%d\n", rc);
    return false;
}

static bool
ble_gap_master_conn_matches_slave_complete(const struct ble_gap_conn_complete *evt)
{
    ble_addr_t evt_addr;

    if (ble_gap_master.op != BLE_GAP_OP_M_CONN || ble_gap_master.conn.using_wl) {
        return false;
    }

    evt_addr.type = evt->peer_addr_type;
    memcpy(evt_addr.val, evt->peer_addr, BLE_DEV_ADDR_LEN);

    if (ble_gap_addr_type_equivalent(ble_gap_master.conn.peer_addr.type,
                                     evt_addr.type) &&
        memcmp(ble_gap_master.conn.peer_addr.val, evt_addr.val,
               BLE_DEV_ADDR_LEN) == 0) {
        return ble_gap_master_cancel_pending_conn();
    }

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    if (ble_host_rpa_enabled()) {
        ble_addr_t master_addr = ble_gap_master.conn.peer_addr;

        ble_hs_lock();
        ble_rpa_replace_peer_params_with_rl(master_addr.val,
                                            &master_addr.type, NULL);
        ble_hs_unlock();
        if (ble_gap_addr_type_equivalent(master_addr.type, evt_addr.type) &&
            memcmp(master_addr.val, evt_addr.val, BLE_DEV_ADDR_LEN) == 0) {
            return ble_gap_master_cancel_pending_conn();
        }
    }
#endif

    return false;
}
#endif

#if NIMBLE_BLE_ADVERTISE || NIMBLE_BLE_CONNECT
static void
ble_gap_slave_reset_state(uint8_t instance)
{
    ble_gap_slave[instance].op = BLE_GAP_OP_NULL;

#if !MYNEWT_VAL(BLE_EXT_ADV)
    ble_gap_slave[instance].exp_set = 0;
    ble_hs_timer_resched();
#endif
}
#endif

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER) || NIMBLE_BLE_SCAN || MYNEWT_VAL(BLE_ISO)
static bool
ble_gap_has_client(struct ble_gap_master_state *out_state)
{
    if (!out_state) {
        return 0;
    }

    return out_state->cb != NULL;
}

static void
ble_gap_master_extract_state(struct ble_gap_master_state *out_state,
                             int reset_state)
{
    ble_hs_lock();

    *out_state = ble_gap_master;

    if (reset_state) {
        ble_gap_master_reset_state();
        ble_gap_master.preempted_op = BLE_GAP_OP_NULL;
    }

    ble_hs_unlock();
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES) || NIMBLE_BLE_ADVERTISE
static void
ble_gap_slave_extract_cb(uint8_t instance,
                         ble_gap_event_fn **out_cb, void **out_cb_arg)
{
    ble_hs_lock();

    if (instance >= BLE_ADV_INSTANCES) {
        *out_cb = NULL;
        *out_cb_arg = NULL;
        ble_hs_unlock();
        return;
    }

    *out_cb = ble_gap_slave[instance].cb;
    *out_cb_arg = ble_gap_slave[instance].cb_arg;
    ble_gap_slave_reset_state(instance);

    ble_hs_unlock();
}
#endif

#if NIMBLE_BLE_ADVERTISE
static void
ble_gap_adv_finished(uint8_t instance, int reason, uint16_t conn_handle,
                     uint8_t num_events)
{
    struct ble_gap_event event;
    ble_gap_event_fn *cb;
    void *cb_arg;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_ADV_COMPLETE;
    event.adv_complete.reason = reason;
#if MYNEWT_VAL(BLE_EXT_ADV)
    event.adv_complete.instance = instance;
    event.adv_complete.conn_handle = conn_handle;
    event.adv_complete.num_ext_adv_events = num_events;
#endif

    ble_gap_slave_extract_cb(instance, &cb, &cb_arg);

    ble_gap_event_listener_call(&event);

    if (cb != NULL) {
        cb(&event, cb_arg);
    }
}
#endif

#if NIMBLE_BLE_CONNECT
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
static int
ble_gap_master_connect_failure(int status)
{
    struct ble_gap_master_state state;
    struct ble_gap_event event;
    int rc;

    ble_gap_master_extract_state(&state, 1);
    if (ble_gap_has_client(&state)) {
        memset(&event, 0, sizeof event);
        event.type = BLE_GAP_EVENT_CONNECT;
        event.connect.status = status;
        event.connect.conn_handle = BLE_HS_CONN_HANDLE_NONE;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        event.connect.sync_handle = pawr_sync_handle;
        event.connect.adv_handle  = pawr_adv_handle;
#endif
        rc = state.cb(&event, state.cb_arg);

//TODO  Remove duplication of event fields
        event.type = BLE_GAP_EVENT_LINK_ESTAB;
        event.link_estab.status = status;
        event.link_estab.conn_handle = BLE_HS_CONN_HANDLE_NONE;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        event.link_estab.sync_handle = pawr_sync_handle;
        event.link_estab.adv_handle  = pawr_adv_handle;
#endif
        rc = state.cb(&event, state.cb_arg);

    } else {
        rc = 0;
    }

    return rc;
}
#endif

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
static void
ble_gap_master_connect_cancelled(void)
{
    struct ble_gap_master_state state;
    struct ble_gap_event event;

    ble_gap_master_extract_state(&state, 1);
    if (state.cb != NULL) {
        memset(&event, 0, sizeof event);
        event.type = BLE_GAP_EVENT_CONNECT;
        event.connect.conn_handle = BLE_HS_CONN_HANDLE_NONE;
        if (state.conn.cancel) {
            /* Connect procedure successfully cancelled. */
            event.connect.status = BLE_HS_EAPP;
        } else {
            /* Connect procedure timed out. */
            event.connect.status = BLE_HS_ETIMEOUT;
        }

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        event.connect.sync_handle = pawr_sync_handle;
        event.connect.adv_handle  = pawr_adv_handle;
#endif
        state.cb(&event, state.cb_arg);

//TODO Remove duplication of event fields
        event.type = BLE_GAP_EVENT_LINK_ESTAB;
        event.link_estab.conn_handle = BLE_HS_CONN_HANDLE_NONE;
        if (state.conn.cancel) {
            /* Connect procedure successfully cancelled. */
            event.link_estab.status = BLE_HS_EAPP;
        } else {
            /* Connect procedure timed out. */
            event.link_estab.status = BLE_HS_ETIMEOUT;
        }

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        event.link_estab.sync_handle = pawr_sync_handle;
        event.link_estab.adv_handle  = pawr_adv_handle;
#endif
        state.cb(&event, state.cb_arg);
    }
}
#endif

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
static void
ble_gap_update_notify(uint16_t conn_handle, int status);

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
int
ble_gap_master_connect_reattempt(uint16_t conn_handle)
{
    struct ble_gap_snapshot snap;
    struct ble_gap_conn_desc conn;
    struct ble_gap_update_entry *entry;
    int rc = BLE_HS_EUNKNOWN;

    snap.desc = &conn;
    rc = ble_gap_find_snapshot(conn_handle, &snap);
    if (rc != 0) {
        return rc;
    }

    if (conn.role == BLE_GAP_ROLE_MASTER) {
        /* If there was a connection update in progress, indicate to the
         * application that it did not complete.
         */
        ble_hs_lock();
        entry = ble_gap_update_entry_remove(conn_handle);
        ble_hs_unlock();

        if (entry != NULL) {
            ble_gap_update_notify(conn_handle, BLE_ERR_CONN_ESTABLISHMENT);
            ble_gap_update_entry_free(entry);
        }

        ble_l2cap_sig_conn_broken(conn_handle, BLE_ERR_CONN_ESTABLISHMENT);
        ble_sm_connection_broken(conn_handle);
#if MYNEWT_VAL(BLE_GATTS)
	ble_gatts_connection_broken(conn_handle);
#endif
#if MYNEWT_VAL(BLE_GATTC)
	ble_gattc_connection_broken(conn_handle);
#endif
        ble_hs_flow_connection_broken(conn_handle);;

        rc = ble_hs_atomic_conn_delete(conn_handle);
        if (rc != 0) {
            return rc;
        }

#if MYNEWT_VAL(OPTIMIZE_MULTI_CONN)
        /* This reattempt will be done automatically. The `scheduling_len` maybe set in the ble_gap_multi_connect(). */
        ble_gap_multi_conn.scheduling_len_set = true;
#endif // MYNEWT_VAL(OPTIMIZE_MULTI_CONN)

#if MYNEWT_VAL(BLE_EXT_ADV)
        rc = ble_gap_ext_connect(ble_conn_reattempt.own_addr_type,
                                (ble_conn_reattempt.peer_addr_present == 1 ? &ble_conn_reattempt.peer_addr : NULL),
                                ble_conn_reattempt.duration_ms, ble_conn_reattempt.phy_mask,
                                ble_conn_reattempt.phy_mask & BLE_GAP_LE_PHY_1M_MASK ? &ble_conn_reattempt.conn_params_1m : NULL,
                                ble_conn_reattempt.phy_mask & BLE_GAP_LE_PHY_2M_MASK ? &ble_conn_reattempt.conn_params_2m : NULL,
                                ble_conn_reattempt.phy_mask & BLE_GAP_LE_PHY_CODED_MASK ? &ble_conn_reattempt.conn_params_coded : NULL,
                                ble_conn_reattempt.cb,
                                ble_conn_reattempt.cb_arg);
#else
        rc = ble_gap_connect(ble_conn_reattempt.own_addr_type,
                             (ble_conn_reattempt.peer_addr_present == 1 ? &ble_conn_reattempt.peer_addr : NULL),
                             ble_conn_reattempt.duration_ms,
                             &ble_conn_reattempt.conn_params_1m,
                             ble_conn_reattempt.cb,
                             ble_conn_reattempt.cb_arg);
#endif // #if MYNEWT_VAL(BLE_EXT_ADV)

#if MYNEWT_VAL(OPTIMIZE_MULTI_CONN)
        ble_gap_multi_conn.scheduling_len_set = false;
#endif // MYNEWT_VAL(OPTIMIZE_MULTI_CONN)

        if (rc != 0) {
            return rc;
        }
    } else {
        rc = BLE_HS_EUNKNOWN;
    }

    return rc;
}
#endif
void ble_gap_reattempt_count(uint16_t conn_handle, uint8_t count)
{
    struct ble_gap_event event;
    uint16_t handle = conn_handle;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_REATTEMPT_COUNT;
    event.reattempt_cnt.count = count;
    event.reattempt_cnt.conn_handle = le16toh(conn_handle);

    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, handle);
}

#if MYNEWT_VAL(BLE_ROLE_PERIPHERAL)  || MYNEWT_VAL(BLE_ROLE_BROADCASTER)
int ble_gap_slave_adv_reattempt(void)
{
    int rc = 0;

    switch (ble_adv_reattempt.type) {
	case 0:
	    ble_gap_adv_stop();

	    rc = ble_gap_adv_set_fields(&ble_adv_reattempt.fields);
	    if (rc != 0) {
		return rc;
	    }

	    /* Mark retry context before invoking start; cleared in ble_gap_adv_start(). */
	    ble_adv_reattempt.retry = 1;

	    rc = ble_gap_adv_start(ble_adv_reattempt.own_addr_type,
		    (ble_adv_reattempt.direct_addr_present == 1 ? &ble_adv_reattempt.direct_addr: NULL),
		    ble_adv_reattempt.duration_ms, &ble_adv_reattempt.adv_params,
		    ble_adv_reattempt.cb, ble_adv_reattempt.cb_arg);
	    if (rc != 0) {
		return rc;
	    }
	    break;

	case 1:
#if MYNEWT_VAL(BLE_EXT_ADV)
	    ble_gap_ext_adv_stop(ble_adv_reattempt.instance);

	    ble_adv_reattempt.retry = 1;

	    rc = ble_gap_ext_adv_start(ble_adv_reattempt.instance, ble_adv_reattempt.duration,
		    ble_adv_reattempt.max_events);

	    ble_adv_reattempt.retry = 0;

	    if (rc != 0) {
		return rc;
	    }
#endif
	    break;

	default:
	    break;
    }

    return rc;

}
#endif
#endif

#endif

#if NIMBLE_BLE_SCAN
static void
ble_gap_disc_report(void *desc)
{
    struct ble_gap_master_state state;
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
#if MYNEWT_VAL(BLE_EXT_ADV)
    event.type = BLE_GAP_EVENT_EXT_DISC;
    event.ext_disc = *((struct ble_gap_ext_disc_desc *)desc);
#else
    event.type = BLE_GAP_EVENT_DISC;
    event.disc = *((struct ble_gap_disc_desc *)desc);
#endif

    ble_gap_master_extract_state(&state, 0);
    if (ble_gap_has_client(&state)) {
        state.cb(&event, state.cb_arg);
    }

    ble_gap_event_listener_call(&event);
}

static void
ble_gap_disc_complete(void)
{
    struct ble_gap_master_state state;
    struct ble_gap_event event;

    /* Hold the lock from the guard check through the state copy-and-reset to
     * close the TOCTOU window between checking op and extracting state. */
    ble_hs_lock();
    if (ble_gap_master.op != BLE_GAP_OP_M_DISC) {
        ble_hs_unlock();
        return;
    }
    state = ble_gap_master;
    ble_gap_master_reset_state();
    ble_gap_master.preempted_op = BLE_GAP_OP_NULL;
    ble_hs_unlock();

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_DISC_COMPLETE;
    event.disc_complete.reason = 0;
    if (ble_gap_has_client(&state)) {
        ble_gap_call_event_cb(&event, state.cb, state.cb_arg);
    }

    ble_gap_event_listener_call(&event);
}
#endif

#if NIMBLE_BLE_CONNECT
static void
ble_gap_update_notify(uint16_t conn_handle, int status)
{
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_CONN_UPDATE;
    event.conn_update.conn_handle = conn_handle;
    event.conn_update.status = status;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    ble_gap_notify_conn_event(conn_handle, &event);
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif

    /* Terminate the connection on procedure timeout. */
    if (status == BLE_HS_ETIMEOUT) {
        ble_gap_terminate(conn_handle, BLE_ERR_REM_USER_CONN_TERM);
    }
}
#endif

static uint32_t
ble_gap_master_ticks_until_exp(void)
{
    ble_npl_stime_t ticks;

    if (ble_gap_master.op == BLE_GAP_OP_NULL || !ble_gap_master.exp_set) {
        /* Timer not set; infinity ticks until next event. */
        return BLE_HS_FOREVER;
    }

    ticks = ble_gap_master.exp_os_ticks - ble_npl_time_get();
    if (ticks > 0) {
        /* Timer not expired yet. */
        return ticks;
    }

    /* Timer just expired. */
    return 0;
}

#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
static uint32_t
ble_gap_slave_ticks_until_exp(void)
{
    if (ble_gap_slave[0].op == BLE_GAP_OP_NULL || !ble_gap_slave[0].exp_set) {
        /* Timer not set; infinity ticks until next event. */
        return BLE_HS_FOREVER;
    }

    ble_npl_stime_t ticks = (ble_npl_stime_t)(ble_gap_slave[0].exp_os_ticks - ble_npl_time_get());

    return (ticks > 0) ? (uint32_t)ticks : 0;
}
#endif

/**
 * Finds the update procedure that expires soonest.
 *
 * @param out_ticks_from_now    On success, the ticks until the update
 *                                  procedure's expiry time gets written here.
 *
 * @return                      The connection handle of the update procedure
 *                                  that expires soonest, or
 *                                  BLE_HS_CONN_HANDLE_NONE if there are no
 *                                  active update procedures.
 */
static uint16_t
ble_gap_update_next_exp(int32_t *out_ticks_from_now)
{
    struct ble_gap_update_entry *entry;
    ble_npl_time_t now;
    uint16_t conn_handle;
    int32_t best_ticks;
    int32_t ticks;

    BLE_HS_DBG_ASSERT(ble_hs_locked_by_cur_task());

    conn_handle = BLE_HS_CONN_HANDLE_NONE;
    best_ticks = BLE_HS_FOREVER;
    now = ble_npl_time_get();

    SLIST_FOREACH(entry, &ble_gap_update_entries, next) {
        ticks = entry->exp_os_ticks - now;
        if (ticks <= 0) {
            ticks = 0;
        }

        if (ticks < best_ticks) {
            conn_handle = entry->conn_handle;
            best_ticks = ticks;
        }
    }

    if (out_ticks_from_now != NULL) {
        *out_ticks_from_now = best_ticks;
    }

    return conn_handle;

}


#if (MYNEWT_VAL(BLE_ROLE_CENTRAL) || \
    (MYNEWT_VAL(BLE_ROLE_CENTRAL) && !MYNEWT_VAL(BLE_EXT_ADV)) ||  \
    (NIMBLE_BLE_SCAN && !MYNEWT_VAL(BLE_EXT_ADV)))
static void
ble_gap_master_set_timer(uint32_t ticks_from_now)
{
    ble_gap_master.exp_os_ticks = ble_npl_time_get() + ticks_from_now;
    ble_gap_master.exp_set = 1;

    ble_hs_timer_resched();
}
#endif

#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
static void
ble_gap_slave_set_timer(uint32_t ticks_from_now)
{
    ble_gap_slave[0].exp_os_ticks = ble_npl_time_get() + ticks_from_now;
    ble_gap_slave[0].exp_set = 1;

    ble_hs_timer_resched();
}
#endif

#if (NIMBLE_BLE_CONNECT || NIMBLE_BLE_SCAN)
/**
 * Called when an error is encountered while the master-connection-fsm is
 * active.
 */
static void
ble_gap_master_failed(int status)
{
    switch (ble_gap_master.op) {
#if NIMBLE_BLE_CONNECT
    case BLE_GAP_OP_M_CONN:
        STATS_INC(ble_gap_stats, initiate_fail);
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
        ble_gap_master_connect_failure(status);
#endif
        break;
#endif

#if NIMBLE_BLE_SCAN
    case BLE_GAP_OP_M_DISC:
        STATS_INC(ble_gap_stats, initiate_fail);
        /* ble_gap_disc_complete() resets state atomically under lock;
         * do not call ble_gap_master_reset_state() again here — it would
         * run without the lock and clobber any new operation started
         * between disc_complete's unlock and this point. */
        ble_gap_disc_complete();
        break;
#endif

    default:
        BLE_HS_DBG_ASSERT(0);
        break;
    }
}
#endif

#if NIMBLE_BLE_CONNECT
static void
ble_gap_update_failed(uint16_t conn_handle, int status)
{
    struct ble_gap_update_entry *entry;

    STATS_INC(ble_gap_stats, update_fail);

    ble_hs_lock();
    entry = ble_gap_update_entry_remove(conn_handle);
    ble_hs_unlock();

    ble_gap_update_entry_free(entry);

    ble_gap_update_notify(conn_handle, status);
}
#endif

void
ble_gap_conn_broken(uint16_t conn_handle, int reason)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_update_entry *entry;
    struct ble_gap_snapshot snap;
    struct ble_gap_event event;
    struct ble_hs_conn *conn;
    bool post_connect_fail;
    bool send = 1;
    int rc;
#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_addr_t deferred_pvcy_addr;
    uint8_t deferred_pvcy_irk[16];
    bool deferred_pvcy_add = false;
    bool deferred_pvcy_replace = false;
#endif

    memset(&event, 0, sizeof event);
    snap.desc = &event.disconnect.conn;

    rc = ble_gap_find_snapshot(conn_handle, &snap);
    if (rc != 0) {
        /* No longer connected. */
        return;
    }

    /* If there was a connection update in progress, indicate to the
     * application that it did not complete.
     */
    ble_hs_lock();
    entry = ble_gap_update_entry_remove(conn_handle);
    ble_hs_unlock();

    if (entry != NULL) {
        ble_gap_update_notify(conn_handle, reason);
        ble_gap_update_entry_free(entry);
    }

    /* Indicate the connection termination to each module.  The order matters
     * here: gatts must come before gattc to ensure the application does not
     * get informed of spurious notify-tx events.
     */
    ble_l2cap_sig_conn_broken(conn_handle, reason);
    ble_sm_connection_broken(conn_handle);
#if MYNEWT_VAL(BLE_GATTS)
    ble_gatts_connection_broken(conn_handle);
#endif

#if MYNEWT_VAL(BLE_GATTC)
    ble_gattc_connection_broken(conn_handle);
#endif

#if MYNEWT_VAL(BLE_GATT_CACHING)
    ble_gattc_cache_conn_broken(conn_handle);
#endif
    ble_hs_flow_connection_broken(conn_handle);;

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);

    // Suppress disconnect event in slave role if connect was sent
    if ((conn != NULL) && !(conn->bhc_flags & BLE_HS_CONN_F_MASTER)) {
        if (conn->slave_conn) {
            conn->slave_conn = 0;
        } else {
            send = 0;
        }
    }

    ble_hs_unlock();

    post_connect_fail = conn != NULL && !send &&
                        !(conn->bhc_flags & BLE_HS_CONN_F_MASTER);

    /* If we never posted a connect event for a slave (send == 0), treat this as
     * a connection failure and post a connect-failed event instead of a
     * disconnect. This allows applications to restart advertising.
     */
    if (post_connect_fail) {
        ble_gap_event_connect_call(htole16(conn_handle), BLE_HS_EAGAIN);
    }

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    if (conn != NULL) {
        conn->bhc_max_tx_time = 0;
        conn->bhc_max_rx_time = 0;
        conn->bhc_max_tx_octets = 0;
        conn->bhc_max_rx_octets = 0;
#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
        if (conn->bhc_deferred_pvcy_add) {
            deferred_pvcy_addr = conn->bhc_deferred_pvcy_addr;
            memcpy(deferred_pvcy_irk, conn->bhc_deferred_pvcy_irk,
                   sizeof deferred_pvcy_irk);
            deferred_pvcy_replace = conn->bhc_deferred_pvcy_replace;
            conn->bhc_deferred_pvcy_add = 0;
            conn->bhc_deferred_pvcy_replace = 0;
            deferred_pvcy_add = true;
        }
#endif
    }
    ble_hs_unlock();

    ble_hs_atomic_conn_delete(conn_handle);

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    if (deferred_pvcy_add) {
        ble_gap_deferred_pvcy_addr = deferred_pvcy_addr;
        memcpy(ble_gap_deferred_pvcy_irk, deferred_pvcy_irk,
               sizeof ble_gap_deferred_pvcy_irk);
        ble_gap_deferred_pvcy_replace = deferred_pvcy_replace;
        ble_gap_deferred_pvcy_add = true;
        /*
         * Peer IRK was held while connected; push it to the controller
         * resolving list now so scan/connect work without starting adv.
         */
        ble_gap_apply_deferred_pvcy_add();
    }
#endif

    event.type = BLE_GAP_EVENT_DISCONNECT;
    event.disconnect.reason = reason;

    if (send) {
        ble_gap_event_listener_call(&event);
        ble_gap_call_event_cb(&event, snap.cb, snap.cb_arg);
    }

    STATS_INC(ble_gap_stats, disconnect);
#endif
}

#if NIMBLE_BLE_CONNECT
static void
ble_gap_update_to_l2cap(const struct ble_gap_upd_params *params,
                        struct ble_l2cap_sig_update_params *l2cap_params)
{
    l2cap_params->itvl_min = params->itvl_min;
    l2cap_params->itvl_max = params->itvl_max;
    l2cap_params->slave_latency = params->latency;
    l2cap_params->timeout_multiplier = params->supervision_timeout;
}
#endif

void
ble_gap_rx_disconn_complete(const struct ble_hci_ev_disconn_cmp *ev)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_event event;
    uint16_t handle = le16toh(ev->conn_handle);

    STATS_INC(ble_gap_stats, rx_disconnect);

    if (ev->status == 0) {
        ble_gap_conn_broken(handle, BLE_HS_HCI_ERR(ev->reason));
    } else {
        memset(&event, 0, sizeof event);
        event.type = BLE_GAP_EVENT_TERM_FAILURE;
        event.term_failure.conn_handle = handle;
        event.term_failure.status = BLE_HS_HCI_ERR(ev->status);

        ble_gap_event_listener_call(&event);
        ble_gap_call_conn_event_cb(&event, handle);
    }
#endif
}

void
ble_gap_rx_update_complete(const struct ble_hci_ev_le_subev_conn_upd_complete *ev)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_update_entry *entry;
    struct ble_l2cap_sig_update_params l2cap_params;
    struct ble_gap_event event;
    struct ble_hs_conn *conn;
    uint16_t conn_handle;
    int cb_status;
    int call_cb;
    int rc;

    STATS_INC(ble_gap_stats, rx_update_complete);

    memset(&event, 0, sizeof event);
    memset(&l2cap_params, 0, sizeof l2cap_params);

    ble_hs_lock();

    conn_handle = le16toh(ev->conn_handle);

    conn = ble_hs_conn_find(conn_handle);
    if (conn != NULL) {
        switch (ev->status) {
        case 0:
            /* Connection successfully updated. */
            conn->bhc_itvl = le16toh(ev->conn_itvl);
            conn->bhc_latency = le16toh(ev->conn_latency);
            conn->bhc_supervision_timeout = le16toh(ev->supervision_timeout);
            break;

        case BLE_ERR_UNSUPP_REM_FEATURE:
            /* Peer reports that it doesn't support the procedure.  This should
             * only happen if our controller sent the 4.1 Connection Parameters
             * Request Procedure.  If we are the slave, fail over to the L2CAP
             * update procedure.
             */
            entry = ble_gap_update_entry_find(conn_handle, NULL);
            if (entry != NULL && !(conn->bhc_flags & BLE_HS_CONN_F_MASTER)) {
                ble_gap_update_to_l2cap(&entry->params, &l2cap_params);
                entry->exp_os_ticks = ble_npl_time_get() +
                                      ble_npl_time_ms_to_ticks32(BLE_GAP_UPDATE_TIMEOUT_MS);
            }
            break;

        default:
            break;
        }
    }

    /* We aren't failing over to L2CAP, the update procedure is complete. */
    if (l2cap_params.itvl_min == 0) {
        entry = ble_gap_update_entry_remove(conn_handle);
        ble_gap_update_entry_free(entry);
    }

    ble_hs_unlock();

    if (l2cap_params.itvl_min != 0) {
        rc = ble_l2cap_sig_update(conn_handle, &l2cap_params,
                                  ble_gap_update_l2cap_cb, NULL);
        if (rc == 0) {
            call_cb = 0;
        } else {
            call_cb = 1;
            cb_status = rc;
        }
    } else {
        call_cb = 1;
        cb_status = BLE_HS_HCI_ERR(ev->status);
    }

    if (call_cb) {
        ble_gap_update_notify(conn_handle, cb_status);
    }
#endif
}

/**
 * Tells you if there is an active central GAP procedure (connect or discover).
 */
int
ble_gap_master_in_progress(void)
{
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
    return ble_gap_master.op != BLE_GAP_OP_NULL;
#else
    return false;
#endif
}

#if NIMBLE_BLE_ADVERTISE || NIMBLE_BLE_CONNECT
static int
ble_gap_adv_active_instance(uint8_t instance)
{
    /* Assume read is atomic; mutex not necessary. */
    return ble_gap_slave[instance].op == BLE_GAP_OP_S_ADV;
}
#endif

#if MYNEWT_VAL(BLE_EXT_ADV)
int ble_gap_ext_adv_active(uint8_t instance)
{
    if (instance >= BLE_ADV_INSTANCES) {
        return 0;
    }
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (!ble_gap_vars) {
        return 0;
    }
#endif
#if NIMBLE_BLE_ADVERTISE || NIMBLE_BLE_CONNECT
    return ble_gap_adv_active_instance(instance);
#else
    return 0;
#endif
}
#endif

/**
 * Clears advertisement and discovery state.  This function is necessary
 * when the controller loses its active state (e.g. on stack reset).
 */
void
ble_gap_reset_state(int reason)
{
#if NIMBLE_BLE_CONNECT
    uint16_t conn_handle;

    while (1) {
        conn_handle = ble_hs_atomic_first_conn_handle();
        if (conn_handle == BLE_HS_CONN_HANDLE_NONE) {
            break;
        }

        ble_gap_conn_broken(conn_handle, reason);
    }
#endif

#if NIMBLE_BLE_ADVERTISE
#if MYNEWT_VAL(BLE_EXT_ADV)
    uint8_t i;
    for (i = 0; i < BLE_ADV_INSTANCES; i++) {
        if (ble_gap_adv_active_instance(i)) {
            /* Indicate to application that advertising has stopped. */
            ble_gap_adv_finished(i, reason, 0, 0);
        }
    }
#else
    if (ble_gap_adv_active_instance(0)) {
        /* Indicate to application that advertising has stopped. */
        ble_gap_adv_finished(0, reason, 0, 0);
    }
#endif
#endif

#if (NIMBLE_BLE_SCAN || NIMBLE_BLE_CONNECT)
    if (ble_gap_master.op != BLE_GAP_OP_NULL) {
        ble_gap_master_failed(reason);
    }
#endif
}

#if NIMBLE_BLE_CONNECT
static int
ble_gap_accept_master_conn(void)
{
    int rc;

    switch (ble_gap_master.op) {
    case BLE_GAP_OP_NULL:
    case BLE_GAP_OP_M_DISC:
        rc = BLE_HS_ENOENT;
        break;

    case BLE_GAP_OP_M_CONN:
        rc = 0;
        break;

    default:
        BLE_HS_DBG_ASSERT(0);
        rc = BLE_HS_ENOENT;
        break;
    }

    if (rc == 0) {
        STATS_INC(ble_gap_stats, connect_mst);
    }

    return rc;
}

static int
ble_gap_accept_slave_conn(uint8_t instance)
{
    int rc = 0;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    if (instance >= BLE_ADV_INSTANCES) {
        rc = BLE_HS_ENOENT;
}
#else
    if (instance >= BLE_ADV_INSTANCES) {
        rc = BLE_HS_ENOENT;
    } else if (!ble_gap_adv_active_instance(instance)) {

        rc = BLE_HS_ENOENT;
    } else {
        if (ble_gap_slave[instance].connectable) {
            rc = 0;
        } else {
            rc = BLE_HS_ENOENT;
        }
    }

    if (rc == 0) {
        STATS_INC(ble_gap_stats, connect_slv);
    }

#endif
    return rc;
}
#endif

#if NIMBLE_BLE_SCAN
static int
ble_gap_rx_adv_report_sanity_check(const uint8_t *adv_data, uint8_t adv_data_len,
                                   int is_scan_rsp, int skip_flags_check)
{
    const struct ble_hs_adv_field *flags;
    int rc;

    STATS_INC(ble_gap_stats, rx_adv_report);

#if MYNEWT_VAL(BLE_HOST_ALLOW_CONNECT_WITH_SCAN)
    /* In case to allow scan with connect, return directly */
    return 0;
#endif

    if (ble_gap_master.op != BLE_GAP_OP_M_DISC) {
        return -1;
    }

    if ((ble_gap_master.disc.observer && !ble_gap_master.disc.limited) ||
         is_scan_rsp || skip_flags_check) {
        /* Observation procedure accepts all adv reports regardless of
         * Flags AD Type. Limited discovery is stricter and must still
         * enforce BLE_HS_ADV_F_DISC_LTD.
         */
        return 0;
    }

    rc = ble_hs_adv_find_field(BLE_HS_ADV_TYPE_FLAGS, adv_data, adv_data_len, &flags);

    /* If a limited discovery procedure is active, discard non-limited
     * advertisements.
     */
    if (ble_gap_master.disc.limited) {
        if (rc != 0) {
            /* The advertisement does not have Flags AD Type. Rejected */
            return -1;
        } else if (flags->length < 2 || !(flags->value[0] & BLE_HS_ADV_F_DISC_LTD)) {
            /* Malformed flags or limited flag not set. Rejected */
            return -1;
        }
    } else {
        if (rc != 0) {
            /* The advertisement does not have Flags AD Type. Rejected */
            return -1;
        } else if (flags->length < 2 || !(flags->value[0] & (BLE_HS_ADV_F_DISC_LTD | BLE_HS_ADV_F_DISC_GEN))) {
            /* Malformed flags or general/limited flag not set. Rejected */
            return -1;
        }
    }
    return 0;
}
#endif

#if MYNEWT_VAL(BLE_ISO)
void
ble_gap_rx_cis_disconn(const struct ble_hci_ev_disconn_cmp *ev)
{
    struct ble_gap_event event;

    memset(&event, 0, sizeof(event));

    event.type = BLE_GAP_EVENT_DISCONNECT;
    event.disconnect.reason = BLE_HS_HCI_ERR(ev->reason);
    event.disconnect.conn.conn_handle = le16toh(ev->conn_handle);

    ble_gap_event_listener_call(&event);
    if (ble_gap_cis.cb) {
        ble_gap_cis.cb(&event, ble_gap_cis.cb_arg);
    }
}

void
ble_gap_rx_cis_estab(const struct ble_hci_ev_le_subev_cis_established *ev)
{
    struct ble_gap_event event;

    memset(&event, 0, sizeof(event));

    event.type = BLE_GAP_EVENT_CIS_ESTAB;

    event.cis_estab.status = ev->status;
    event.cis_estab.cis_handle = le16toh(ev->conn_handle);
    event.cis_estab.cig_sync_delay = get_le24(ev->cig_sync_delay);
    event.cis_estab.cis_sync_delay = get_le24(ev->cis_sync_delay);
    event.cis_estab.transport_latency_c_to_p = get_le24(ev->transport_latency_c_to_p);
    event.cis_estab.transport_latency_p_to_c = get_le24(ev->transport_latency_p_to_c);
    event.cis_estab.phy_c_to_p = ev->phy_c_to_p;
    event.cis_estab.phy_p_to_c = ev->phy_p_to_c;
    event.cis_estab.nse = ev->nse;
    event.cis_estab.bn_c_to_p = ev->bn_c_to_p;
    event.cis_estab.bn_p_to_c = ev->bn_p_to_c;
    event.cis_estab.ft_c_to_p = ev->ft_c_to_p;
    event.cis_estab.ft_p_to_c = ev->ft_p_to_c;
    event.cis_estab.max_pdu_c_to_p = le16toh(ev->max_pdu_c_to_p);
    event.cis_estab.max_pdu_p_to_c = le16toh(ev->max_pdu_p_to_c);
    event.cis_estab.iso_interval = le16toh(ev->iso_interval);

    ble_gap_event_listener_call(&event);
    if (ble_gap_cis.cb) {
        ble_gap_cis.cb(&event, ble_gap_cis.cb_arg);
    }
}

void
ble_gap_rx_cis_request(const struct ble_hci_ev_le_subev_cis_request *ev)
{
    struct ble_gap_event event;
    ble_gap_event_fn *cb;
    void *cb_arg;

    memset(&event, 0, sizeof(event));

    event.type = BLE_GAP_EVENT_CIS_REQUEST;

    event.cis_request.conn_handle = le16toh(ev->acl_conn_handle);
    event.cis_request.cis_handle = le16toh(ev->cis_conn_handle);
    event.cis_request.cig_id = ev->cig_id;
    event.cis_request.cis_id = ev->cis_id;

    ble_gap_event_listener_call(&event);

    ble_gap_extract_conn_cb(le16toh(ev->acl_conn_handle), &cb, &cb_arg);
    if (cb) {
        cb(&event, cb_arg);
    }
}

void
ble_gap_rx_create_big_comp(const struct ble_hci_ev_le_subev_create_big_complete *ev)
{
    struct ble_gap_event event;

    memset(&event, 0, sizeof(event));

    event.type = BLE_GAP_EVENT_CREATE_BIG_COMP;

    event.create_big_comp.status = ev->status;
    event.create_big_comp.big_handle = ev->big_handle;
    event.create_big_comp.big_sync_delay = get_le24(ev->big_sync_delay);
    event.create_big_comp.transport_latency = get_le24(ev->transport_latency_big);
    event.create_big_comp.phy = ev->phy;
    event.create_big_comp.nse = ev->nse;
    event.create_big_comp.bn = ev->bn;
    event.create_big_comp.pto = ev->pto;
    event.create_big_comp.irc = ev->irc;
    event.create_big_comp.max_pdu = le16toh(ev->max_pdu);
    event.create_big_comp.iso_interval = le16toh(ev->iso_interval);
    event.create_big_comp.bis_cnt = ev->num_bis;

    if (ev->num_bis > MYNEWT_VAL(BLE_ISO_BIS_PER_BIG)) {
        BLE_HS_LOG(ERROR, "num_bis (%d) exceeds BLE_ISO_BIS_PER_BIG limit\n", ev->num_bis);
        return;
    }
    for (int i = 0; i < ev->num_bis; i++) {
        event.create_big_comp.bis_handle[i] = le16toh(ev->conn_handle[i]);
    }

    ble_gap_event_listener_call(&event);
    if (ble_gap_big_brd.cb) {
        ble_gap_big_brd.cb(&event, ble_gap_big_brd.cb_arg);
    }
}

void
ble_gap_rx_term_big_comp(const struct ble_hci_ev_le_subev_terminate_big_complete *ev)
{
    struct ble_gap_event event;

    memset(&event, 0, sizeof(event));

    event.type = BLE_GAP_EVENT_TERM_BIG_COMP;

    event.term_big_comp.big_handle = ev->big_handle;
    event.term_big_comp.reason = ev->reason;

    ble_gap_event_listener_call(&event);
    if (ble_gap_big_brd.cb) {
        ble_gap_big_brd.cb(&event, ble_gap_big_brd.cb_arg);
    }
}

void
ble_gap_rx_big_sync_estab(const struct ble_hci_ev_le_subev_big_sync_established *ev)
{
    struct ble_gap_event event;
    bool invalid_bis;

    memset(&event, 0, sizeof(event));

    event.type = BLE_GAP_EVENT_BIG_SYNC_ESTAB;

    event.big_sync_estab.status = ev->status;
    event.big_sync_estab.big_handle = ev->big_handle;
    event.big_sync_estab.transport_latency = get_le24(ev->transport_latency_big);
    event.big_sync_estab.nse = ev->nse;
    event.big_sync_estab.bn = ev->bn;
    event.big_sync_estab.pto = ev->pto;
    event.big_sync_estab.irc = ev->irc;
    event.big_sync_estab.max_pdu = le16toh(ev->max_pdu);
    event.big_sync_estab.iso_interval = le16toh(ev->iso_interval);
    event.big_sync_estab.bis_cnt = ev->num_bis;

    invalid_bis = ev->num_bis > MYNEWT_VAL(BLE_ISO_BIS_PER_BIG);
    if (invalid_bis) {
        BLE_HS_LOG(ERROR, "num_bis (%d) exceeds BLE_ISO_BIS_PER_BIG limit\n", ev->num_bis);
        event.big_sync_estab.bis_cnt = 0;
        if (ev->status == BLE_ERR_SUCCESS) {
            event.big_sync_estab.status = BLE_ERR_UNSPECIFIED;
        }
    } else {
        for (size_t i = 0; i < ev->num_bis; i++) {
            event.big_sync_estab.bis_handle[i] = le16toh(ev->conn_handle[i]);
        }
    }

    ble_gap_event_listener_call(&event);
    if (ble_gap_big_snc.cb) {
        ble_gap_big_snc.cb(&event, ble_gap_big_snc.cb_arg);
    }
}

void
ble_gap_rx_big_sync_lost(const struct ble_hci_ev_le_subev_big_sync_lost *ev)
{
    struct ble_gap_event event;

    memset(&event, 0, sizeof(event));

    event.type = BLE_GAP_EVENT_BIG_SYNC_LOST;

    event.big_sync_lost.big_handle = ev->big_handle;
    event.big_sync_lost.reason = ev->reason;

    ble_gap_event_listener_call(&event);
    if (ble_gap_big_snc.cb) {
        ble_gap_big_snc.cb(&event, ble_gap_big_snc.cb_arg);
    }
}

void
ble_gap_rx_biginfo_adv_rpt(const struct ble_hci_ev_le_subev_biginfo_adv_report *ev)
{
    struct ble_gap_master_state state;
    struct ble_gap_event event;

    memset(&event, 0, sizeof(event));

    event.type = BLE_GAP_EVENT_BIGINFO_ADV_RPT;

    event.biginfo_report.sync_handle = le16toh(ev->sync_handle);
    event.biginfo_report.bis_cnt = ev->bis_cnt;
    event.biginfo_report.nse = ev->nse;
    event.biginfo_report.iso_interval = le16toh(ev->iso_interval);
    event.biginfo_report.bn = ev->bn;
    event.biginfo_report.pto = ev->pto;
    event.biginfo_report.irc = ev->irc;
    event.biginfo_report.max_pdu = le16toh(ev->max_pdu);
    event.biginfo_report.sdu_interval = get_le24(ev->sdu_interval);
    event.biginfo_report.max_sdu = le16toh(ev->max_sdu);
    event.biginfo_report.phy = ev->phy;
    event.biginfo_report.framing = ev->framing;
    event.biginfo_report.encryption = ev->encryption;

    ble_gap_master_extract_state(&state, 0);

    if (ble_gap_has_client(&state)) {
        state.cb(&event, state.cb_arg);
    }

    ble_gap_event_listener_call(&event);
}

#if MYNEWT_VAL(BLE_ISO_CIS_ESTAB_V2)
void
ble_gap_rx_cis_estab_v2(const struct ble_hci_ev_le_subev_cis_established_v2 *ev)
{
    struct ble_gap_event event;

    memset(&event, 0, sizeof(event));

    event.type = BLE_GAP_EVENT_CIS_ESTAB_V2;

    event.cis_estab_v2.status = ev->status;
    event.cis_estab_v2.cis_handle = le16toh(ev->conn_handle);
    event.cis_estab_v2.cig_sync_delay = get_le24(ev->cig_sync_delay);
    event.cis_estab_v2.cis_sync_delay = get_le24(ev->cis_sync_delay);
    event.cis_estab_v2.transport_latency_c_to_p = get_le24(ev->transport_latency_c_to_p);
    event.cis_estab_v2.transport_latency_p_to_c = get_le24(ev->transport_latency_p_to_c);
    event.cis_estab_v2.phy_c_to_p = ev->phy_c_to_p;
    event.cis_estab_v2.phy_p_to_c = ev->phy_p_to_c;
    event.cis_estab_v2.nse = ev->nse;
    event.cis_estab_v2.bn_c_to_p = ev->bn_c_to_p;
    event.cis_estab_v2.bn_p_to_c = ev->bn_p_to_c;
    event.cis_estab_v2.ft_c_to_p = ev->ft_c_to_p;
    event.cis_estab_v2.ft_p_to_c = ev->ft_p_to_c;
    event.cis_estab_v2.max_pdu_c_to_p = le16toh(ev->max_pdu_c_to_p);
    event.cis_estab_v2.max_pdu_p_to_c = le16toh(ev->max_pdu_p_to_c);
    event.cis_estab_v2.iso_interval = le16toh(ev->iso_interval);
    event.cis_estab_v2.sub_interval = get_le24(ev->sub_interval);
    event.cis_estab_v2.max_sdu_c_to_p = le16toh(ev->max_sdu_c_to_p);
    event.cis_estab_v2.max_sdu_p_to_c = le16toh(ev->max_sdu_p_to_c);
    event.cis_estab_v2.sdu_interval_c_to_p = get_le24(ev->sdu_interval_c_to_p);
    event.cis_estab_v2.sdu_interval_p_to_c = get_le24(ev->sdu_interval_p_to_c);
    event.cis_estab_v2.framing = ev->framing;

    ble_gap_event_listener_call(&event);
    if (ble_gap_cis.cb) {
        ble_gap_cis.cb(&event, ble_gap_cis.cb_arg);
    }
}
#endif /* MYNEWT_VAL(BLE_ISO_CIS_ESTAB_V2) */
#endif /* MYNEWT_VAL(BLE_ISO) */

void
ble_gap_rx_rd_all_remote_feat(const struct ble_hci_ev_le_subev_rd_all_rem_feat *ev)
{
     struct ble_gap_event event;

     memset(&event, 0, sizeof(event));

     event.type = BLE_GAP_EVENT_RD_ALL_REM_FEAT;

     event.rd_all_rem_feat.status = ev->status;
     event.rd_all_rem_feat.conn_handle = le16toh(ev->conn_handle);
     event.rd_all_rem_feat.max_remote_page = ev->max_remote_page;
     event.rd_all_rem_feat.max_valid_page = ev->max_valid_page;
     memcpy(event.rd_all_rem_feat.le_features, ev->le_features, 248);

     ble_gap_event_listener_call(&event);
#if NIMBLE_BLE_CONNECT
     ble_gap_call_conn_event_cb(&event, ev->conn_handle);
#endif
}

#if MYNEWT_VAL(BLE_MONITOR_ADV)
void
ble_gap_rx_rd_monitor_adv_report(const struct ble_hci_ev_le_subev_monitor_adv_report *ev)
{
     struct ble_gap_event event;

     memset(&event, 0, sizeof(event));

     event.type = BLE_GAP_EVENT_MONITOR_ADV_REPORT;

     event.monitor_adv_report.addr_type = ev->addr_type;
     event.monitor_adv_report.condition = ev->condition;
     memcpy(event.monitor_adv_report.address, ev->address, 6);

     ble_gap_event_listener_call(&event);
}
#endif

#if MYNEWT_VAL(BLE_FRAME_SPACE_UPDATE)
void
ble_gap_rx_frame_space_update_complete(const struct ble_hci_ev_le_subev_frame_space_update_complete *ev)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_event event;
    uint16_t conn_handle;

    conn_handle = le16toh(ev->conn_handle);

    memset(&event, 0, sizeof(event));
    event.type = BLE_GAP_EVENT_FRAME_SPACE_UPDATE;

    event.frame_space_update.status = ev->status;
    event.frame_space_update.conn_handle = conn_handle;
    event.frame_space_update.initiator = ev->initiator;
    event.frame_space_update.frame_space = le16toh(ev->frame_space);
    event.frame_space_update.phys = ev->phys;
    event.frame_space_update.spacing_types = le16toh(ev->spacing_types);

    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
}
#endif

#if MYNEWT_VAL(BLE_UTP_OTA)
void
ble_gap_rx_utp_receive(const struct ble_hci_ev_le_subev_utp_receive *ev, uint8_t len)
{
    struct ble_gap_event event;
    const uint8_t *data_ptr;

    if (len < sizeof(*ev)) {
        return;
    }

    if (len < (sizeof(*ev) + ev->len)) {
        return;
    }

    data_ptr = (const uint8_t *)ev + sizeof(*ev);

    memset(&event, 0, sizeof(event));
    event.type = BLE_GAP_EVENT_UTP_RECEIVE;
    event.utp_receive.conn_handle = BLE_HS_CONN_HANDLE_NONE;
    event.utp_receive.len = ev->len;
    event.utp_receive.data = data_ptr;

    ble_gap_event_listener_call(&event);
}
#endif

void
ble_gap_rx_adv_report(struct ble_gap_disc_desc *desc)
{
#if NIMBLE_BLE_SCAN
    if (ble_gap_rx_adv_report_sanity_check(desc->data, desc->length_data,
                                           desc->event_type == BLE_HCI_ADV_RPT_EVTYPE_SCAN_RSP,
                                           0)) {
        return;
    }

    ble_gap_disc_report(desc);
#endif
}

#if MYNEWT_VAL(BLE_EXT_ADV)
#if NIMBLE_BLE_SCAN
void
ble_gap_rx_le_scan_timeout(void)
{
    if (ble_gap_disc_active()) {
        ble_gap_disc_complete();
    }
}

void
ble_gap_rx_ext_adv_report(struct ble_gap_ext_disc_desc *desc)
{
    int skip_flags;

    skip_flags = desc->data_status != BLE_GAP_EXT_ADV_DATA_STATUS_COMPLETE;
    if (ble_gap_rx_adv_report_sanity_check(desc->data, desc->length_data,
                                           desc->props & BLE_HCI_ADV_SCAN_RSP_MASK,
                                           skip_flags)) {
        return;
    }

    ble_gap_disc_report(desc);
}
#endif

void
ble_gap_rx_adv_set_terminated(const struct ble_hci_ev_le_subev_adv_set_terminated *ev)
{
#if NIMBLE_BLE_ADVERTISE
    uint16_t conn_handle;
    int reason;

    /* Currently spec allows only 0x3c and 0x43 when advertising was stopped
     * due to timeout or events limit, mp this for timeout error for now */
    if (ev->status) {
        reason = BLE_HS_ETIMEOUT;
        conn_handle = 0;
    } else {
        reason = 0;
        conn_handle = le16toh(ev->conn_handle);
    }

    ble_gap_adv_finished(ev->adv_handle, reason, conn_handle, ev->num_events);
#endif
}

static void
ble_gap_slave_get_cb(uint8_t instance,
                     ble_gap_event_fn **out_cb, void **out_cb_arg)
{
    ble_hs_lock();

    *out_cb = ble_gap_slave[instance].cb;
    *out_cb_arg = ble_gap_slave[instance].cb_arg;

    ble_hs_unlock();
}

void
ble_gap_rx_scan_req_rcvd(const struct ble_hci_ev_le_subev_scan_req_rcvd *ev)
{
    struct ble_gap_event event;
    ble_gap_event_fn *cb;
    void *cb_arg;

    ble_gap_slave_get_cb(ev->adv_handle, &cb, &cb_arg);
    if (cb != NULL) {
        memset(&event, 0, sizeof event);
        event.type = BLE_GAP_EVENT_SCAN_REQ_RCVD;
        event.scan_req_rcvd.instance = ev->adv_handle;
        event.scan_req_rcvd.scan_addr.type = ev->peer_addr_type;
        memcpy(event.scan_req_rcvd.scan_addr.val, ev->peer_addr, BLE_DEV_ADDR_LEN);
        cb(&event, cb_arg);
    }
}
#endif

/* Periodic adv events */
#if MYNEWT_VAL(BLE_PERIODIC_ADV)

#if NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT)
static void
ble_gap_periodic_sync_reattempt_clear(bool clear_sync_reattempt)
{
    memset(&ble_conn_reattempt.periodic_addr, 0, sizeof(ble_addr_t));
    ble_conn_reattempt.adv_sid = 0;
    ble_conn_reattempt.count = 0;
    if (clear_sync_reattempt) {
        ble_conn_reattempt.sync_reattempt = 0;
    }
    memset(&ble_conn_reattempt.periodic_params, 0,
           sizeof(struct ble_gap_periodic_sync_params));
}
#endif

void
ble_gap_rx_peroidic_adv_sync_estab(const struct ble_hci_ev_le_subev_periodic_adv_sync_estab *ev,
                                   uint8_t subevent)
{
    uint16_t sync_handle;
    struct ble_gap_event event;
    ble_gap_event_fn *cb;
    void *cb_arg;
#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    int rc;
    bool reattempt_triggered = false;
#endif
#if !MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    (void)subevent;
#endif
    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_PERIODIC_SYNC;
    event.periodic_sync.status = ev->status;

    ble_hs_lock();

    BLE_HS_DBG_ASSERT(ble_gap_sync.psync);

    if (!ble_gap_sync.psync) {
        ble_hs_unlock();
        return;
    }

    if (!ev->status) {
        sync_handle = le16toh(ev->sync_handle);

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
        ble_conn_reattempt.sync_reattempt = 0;
#endif
        ble_gap_sync.psync->sync_handle = sync_handle;
        ble_gap_sync.psync->adv_sid = ev->sid;
        memcpy(ble_gap_sync.psync->advertiser_addr.val, ev->peer_addr, 6);
        ble_gap_sync.psync->advertiser_addr.type = ev->peer_addr_type;

        ble_gap_sync.psync->cb = ble_gap_sync.cb;
        ble_gap_sync.psync->cb_arg = ble_gap_sync.cb_arg;

        event.periodic_sync.sync_handle = sync_handle;
        event.periodic_sync.sid = ev->sid;
        event.periodic_sync.adv_addr = ble_gap_sync.psync->advertiser_addr;
        event.periodic_sync.adv_phy = ev->phy;
        event.periodic_sync.per_adv_ival = ev->interval;
        event.periodic_sync.adv_clk_accuracy = ev->aca;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        if (subevent == BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_ESTAB_V2) {
            ble_gap_sync.psync->num_subevents = ev->num_subevents;
            event.periodic_sync.num_subevents = ev->num_subevents;
            event.periodic_sync.subevent_interval = ev->subevent_interval;
            event.periodic_sync.response_slot_delay = ev->response_slot_delay;
            event.periodic_sync.response_slot_spacing = ev->response_slot_spacing;
        }
#endif

        ble_hs_periodic_sync_insert(ble_gap_sync.psync);
    } else {
        ble_hs_periodic_sync_free(ble_gap_sync.psync);
        /* Set psync to NULL immediately after free to avoid dangling pointer */
        ble_gap_sync.psync = NULL;
#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
        if (ev->status == BLE_ERR_CONN_ESTABLISHMENT) {
            if (ble_conn_reattempt.count < MAX_REATTEMPT_ALLOWED) {
                ble_conn_reattempt.count += 1;
                ble_conn_reattempt.sync_reattempt = 1;
                reattempt_triggered = true;

                ble_gap_sync.op = BLE_GAP_OP_NULL;

                ble_hs_unlock();

                /* Make application aware of the reattempt */
                ble_gap_reattempt_count(ev->sync_handle, ble_conn_reattempt.count);

		rc = ble_gap_periodic_adv_sync_create(&ble_conn_reattempt.periodic_addr,
                                              ble_conn_reattempt.adv_sid,
                                              &ble_conn_reattempt.periodic_params,
                                              ble_conn_reattempt.cb, ble_conn_reattempt.cb_arg);

                if (rc != 0) {
                    /* Create sync failed - must clean up reattempt state and notify app */
                    ble_hs_lock();
                    ble_gap_periodic_sync_reattempt_clear(true);

                    cb = ble_gap_sync.cb;
                    cb_arg = ble_gap_sync.cb_arg;
                    ble_gap_sync.cb = NULL;
                    ble_gap_sync.cb_arg = NULL;
                    ble_hs_unlock();

                    /* Notify application of final failure */
                    ble_gap_event_listener_call(&event);
                    if (cb) {
                        cb(&event, cb_arg);
                    }
                    return;
                }

                ble_hs_lock();
            }
       }
#endif
    }

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
     /*
     * Invoke the sync callback only when either:
     * 1) Periodic sync is successfully established (ev->status == 0), or
     * 2) The first sync attempt fails with a non-retryable error, or
     * 3) All periodic sync reattempts have been exhausted, or
     * 4) A reattempt fails with a non-retryable error (ev->status != BLE_ERR_CONN_ESTABLISHMENT).
     *
     * This suppresses intermediate sync callbacks during retry attempts.
     */
    if (!reattempt_triggered &&
       (ble_conn_reattempt.count >= MAX_REATTEMPT_ALLOWED || !ev->status ||
        ev->status != BLE_ERR_CONN_ESTABLISHMENT)) {

        ble_gap_periodic_sync_reattempt_clear(false);
#endif
        cb = ble_gap_sync.cb;
        cb_arg = ble_gap_sync.cb_arg;

        ble_gap_sync.op = BLE_GAP_OP_NULL;
        ble_gap_sync.psync = NULL;

        ble_gap_event_listener_call(&event);
        if (cb) {
            cb(&event, cb_arg);
        }

        ble_gap_sync.cb = NULL;
        ble_gap_sync.cb_arg = NULL;

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    }
#endif

    ble_hs_unlock();
}

void
ble_gap_rx_periodic_adv_rpt(const struct ble_hci_ev_le_subev_periodic_adv_rpt *ev)
{
    struct ble_hs_periodic_sync *psync;
    struct ble_gap_event event;
    ble_gap_event_fn *cb = NULL;
    void *cb_arg = NULL;

    ble_hs_lock();
    psync = ble_hs_periodic_sync_find_by_handle(le16toh(ev->sync_handle));
    if (psync) {
        cb = psync->cb;
        cb_arg = psync->cb_arg;
    }
    ble_hs_unlock();

    if (!psync || !cb) {
        return;
    }

    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_PERIODIC_REPORT;
    event.periodic_report.sync_handle = psync->sync_handle;
    event.periodic_report.tx_power = ev->tx_power;
    event.periodic_report.rssi = ev->rssi;
    event.periodic_report.data_status = ev->data_status;
    event.periodic_report.data_length = ev->data_len;
    event.periodic_report.data = ev->data;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    event.periodic_report.event_counter = le16toh(ev->event_counter);
    event.periodic_report.subevent = ev->subevent;
#endif

    /* TODO should we allow for listener too? this can be spammy and is more
     * like ACL data, not general event
     */
     cb(&event, cb_arg);
}

void
ble_gap_rx_periodic_adv_sync_lost(const struct ble_hci_ev_le_subev_periodic_adv_sync_lost *ev)
{
    struct ble_hs_periodic_sync *psync;
    struct ble_gap_event event;
    ble_gap_event_fn *cb;
    void *cb_arg;

    ble_hs_lock();
    /* The handle must be in the list */
    psync = ble_hs_periodic_sync_find_by_handle(le16toh(ev->sync_handle));

    if (!psync) {
        /* No handle found */
        ble_hs_unlock();
        return;
    }
    cb = psync->cb;
    cb_arg = psync->cb_arg;

    /* Remove the handle from the list */
    ble_hs_periodic_sync_remove(psync);
    ble_hs_unlock();

    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_PERIODIC_SYNC_LOST;
    event.periodic_sync_lost.sync_handle = psync->sync_handle;
    event.periodic_sync_lost.reason = BLE_HS_ETIMEOUT;

    /* remove any sync_lost event from queue */
    ble_npl_eventq_remove(ble_hs_evq_get(), &psync->lost_ev);

    /* ble_hs_periodic_sync_free() requires host lock. */
    ble_hs_lock();
    ble_hs_periodic_sync_free(psync);
    ble_hs_unlock();

    ble_gap_event_listener_call(&event);
    if (cb) {
        cb(&event, cb_arg);
    }
}
#endif

#if MYNEWT_VAL(BLE_POWER_CONTROL)
void
ble_gap_rx_le_pathloss_threshold(const struct ble_hci_ev_le_subev_path_loss_threshold *ev)
{
    struct ble_gap_event event;
    uint16_t conn_handle = le16toh(ev->conn_handle);

    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_PATHLOSS_THRESHOLD;
    event.pathloss_threshold.conn_handle = conn_handle;
    event.pathloss_threshold.current_path_loss = ev->current_path_loss;
    event.pathloss_threshold.zone_entered = ev->zone_entered;

    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
}

void
ble_gap_rx_transmit_power_report(const struct ble_hci_ev_le_subev_transmit_power_report *ev)
{
    struct ble_gap_event event;
    uint16_t conn_handle = le16toh(ev->conn_handle);

    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_TRANSMIT_POWER;
    event.transmit_power.status = ev->status;
    event.transmit_power.conn_handle = conn_handle;
    event.transmit_power.reason = ev->reason;
    event.transmit_power.phy = ev->phy;
    event.transmit_power.transmit_power_level = ev->transmit_power_level;
    event.transmit_power.transmit_power_level_flag = ev->transmit_power_level_flag;
    event.transmit_power.delta = ev->delta;

    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
}
#endif


#if MYNEWT_VAL(BLE_AOA_AOD)

void
ble_gap_rx_connless_iq_report(const struct ble_hci_ev_le_subev_connless_iq_rpt *ev)
{
    struct ble_hs_periodic_sync *psync;
    struct ble_gap_event event;
    ble_gap_event_fn *cb = NULL;
    void *cb_arg = NULL;
    uint16_t sync_handle = le16toh(ev->sync_handle);

    /* The handle must be in the list */
    ble_hs_lock();
    psync = ble_hs_periodic_sync_find_by_handle(sync_handle);
    if (psync == NULL) {
        ble_hs_unlock();
        return;
    }
    cb = psync->cb;
    cb_arg = psync->cb_arg;
    ble_hs_unlock();

    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_CONNLESS_IQ_REPORT;
    event.connless_iq_report.sync_handle = sync_handle;
    event.connless_iq_report.channel_index = ev->channel_index;
    event.connless_iq_report.rssi = le16toh(ev->rssi);
    event.connless_iq_report.rssi_antenna_id = ev->rssi_antenna_id;
    event.connless_iq_report.cte_type = ev->cte_type;
    event.connless_iq_report.slot_durations = ev->slot_durations;
    event.connless_iq_report.packet_status = ev->packet_status;
    event.connless_iq_report.periodic_event_counter = le16toh(ev->periodic_event_counter);
    event.connless_iq_report.sample_count = ev->sample_count;
    event.connless_iq_report.i_samples = (int8_t *)(ev->iq_samples);
    event.connless_iq_report.q_samples = (int8_t *)(ev->iq_samples + ev->sample_count);

    ble_gap_event_listener_call(&event);

    if (cb) {
        cb(&event, cb_arg);
    }
}


void
ble_gap_rx_conn_iq_report(const struct ble_hci_ev_le_subev_conn_iq_rpt *ev)
{
    struct ble_gap_event event;
    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_CONN_IQ_REPORT;
    event.conn_iq_report.conn_handle = le16toh(ev->conn_handle);
    event.conn_iq_report.data_channel_index = ev->data_channel_index;
    event.conn_iq_report.rx_phy = ev->rx_phy;
    event.conn_iq_report.rssi = le16toh(ev->rssi);
    event.conn_iq_report.rssi_antenna_id = ev->rssi_antenna_id;
    event.conn_iq_report.cte_type = ev->cte_type;
    event.conn_iq_report.slot_durations = ev->slot_durations;
    event.conn_iq_report.packet_status = ev->packet_status;
    event.conn_iq_report.conn_event_counter = le16toh(ev->conn_event_counter);
    event.conn_iq_report.sample_count = ev->sample_count;
    event.conn_iq_report.i_samples = (int8_t *)(ev->iq_samples);
    event.conn_iq_report.q_samples = (int8_t *)(ev->iq_samples + ev->sample_count);

    ble_gap_event_listener_call(&event);
#if NIMBLE_BLE_CONNECT
    ble_gap_call_conn_event_cb(&event, event.conn_iq_report.conn_handle);
#endif

}

void
ble_gap_rx_cte_req_failed(const struct ble_hci_ev_le_subev_cte_req_failed *ev)
{
    struct ble_gap_event event;
    uint16_t conn_handle;
    conn_handle = le16toh(ev->conn_handle);

    memset(&event, 0x0, sizeof event);

    event.type = BLE_GAP_EVENT_CTE_REQ_FAILED;
    event.cte_req_fail.status = ev->status;
    event.cte_req_fail.conn_handle = conn_handle;

    ble_gap_event_listener_call(&event);
#if NIMBLE_BLE_CONNECT
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
}

#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_SYNC_TRANSFER)
static int
periodic_adv_transfer_disable(uint16_t conn_handle)
{
    struct ble_hci_le_periodic_adv_sync_transfer_params_cp cmd;
    struct ble_hci_le_periodic_adv_sync_transfer_params_rp rsp;
    uint16_t opcode;
    int rc;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_PERIODIC_ADV_SYNC_TRANSFER_PARAMS);

    cmd.conn_handle = htole16(conn_handle);
    cmd.sync_cte_type = 0x00;
    cmd.mode = 0x00;
    cmd.skip = htole16(0x0000);
    cmd.sync_timeout = htole16(0x000a);

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), &rsp, sizeof(rsp));
    if (!rc) {
        BLE_HS_DBG_ASSERT(le16toh(rsp.conn_handle) == conn_handle);
    }

    return rc;
}

void
ble_gap_rx_periodic_adv_sync_transfer(const struct ble_hci_ev_le_subev_periodic_adv_sync_transfer *ev,
                                      uint8_t subevent)
{
    struct ble_hci_le_periodic_adv_term_sync_cp cmd_term;
    struct ble_gap_event event;
    struct ble_hs_conn *conn;
    ble_gap_event_fn *cb;
    uint16_t sync_handle;
    uint16_t conn_handle;
    uint16_t opcode;
    void *cb_arg;
#if !MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    (void)subevent;
#endif

    conn_handle = le16toh(ev->conn_handle);

    ble_hs_lock();

    /* Unfortunately spec sucks here as it doesn't explicitly stop
     * transfer reception on first transfer... for now just disable it on
     * every transfer event we get.
     */
    periodic_adv_transfer_disable(conn_handle);

    conn = ble_hs_conn_find(le16toh(ev->conn_handle));
    if (!conn || !conn->psync) {
        /* terminate sync if we didn't expect it */
        if (!ev->status) {
            opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_PERIODIC_ADV_TERM_SYNC);
            cmd_term.sync_handle = ev->sync_handle;
            ble_hs_hci_cmd_tx(opcode, &cmd_term, sizeof(cmd_term), NULL, 0);
        }

        ble_hs_unlock();
        return;
    }

    cb = conn->psync->cb;
    cb_arg = conn->psync->cb_arg;

    memset(&event, 0, sizeof event);

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    if (subevent == BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_TRANSFER_V2) {
        event.type = BLE_GAP_EVENT_PERIODIC_TRANSFER_V2;
    } else {
        event.type = BLE_GAP_EVENT_PERIODIC_TRANSFER;
    }
#else
    event.type = BLE_GAP_EVENT_PERIODIC_TRANSFER;
#endif // MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    event.periodic_transfer.status = ev->status;

    /* only sync handle is not valid on error */
    if (ev->status) {
        sync_handle = 0;
        ble_hs_periodic_sync_free(conn->psync);
    } else {
        sync_handle = le16toh(ev->sync_handle);

        conn->psync->sync_handle = sync_handle;
        conn->psync->adv_sid = ev->sid;
        memcpy(conn->psync->advertiser_addr.val, ev->peer_addr, 6);
        conn->psync->advertiser_addr.type = ev->peer_addr_type;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        if (subevent == BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_TRANSFER_V2) {
            conn->psync->num_subevents = ev->num_subevents;
        }
#endif
        ble_hs_periodic_sync_insert(conn->psync);
    }

    conn->psync = NULL;

    event.periodic_transfer.sync_handle = sync_handle;
    event.periodic_transfer.conn_handle = conn_handle;
    event.periodic_transfer.service_data = le16toh(ev->service_data);
    event.periodic_transfer.sid = ev->sid;
    memcpy(event.periodic_transfer.adv_addr.val, ev->peer_addr, 6);
    event.periodic_transfer.adv_addr.type = ev->peer_addr_type;

    event.periodic_transfer.adv_phy = ev->phy;
    event.periodic_transfer.per_adv_itvl = le16toh(ev->interval);
    event.periodic_transfer.adv_clk_accuracy = ev->aca;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    if (subevent == BLE_HCI_LE_SUBEV_PERIODIC_ADV_SYNC_TRANSFER_V2) {
        event.periodic_transfer.num_subevents = ev->num_subevents;
        event.periodic_transfer.subevent_interval = ev->subevent_interval;
        event.periodic_transfer.response_slot_delay = ev->response_slot_delay;
        event.periodic_transfer.response_slot_spacing = ev->response_slot_spacing;
    }
#endif
    ble_hs_unlock();

    if (cb) {
        cb(&event, cb_arg);
    }
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_SYNC_BIGINFO_REPORTS) && !MYNEWT_VAL(BLE_ISO)
void
ble_gap_rx_biginfo_adv_rpt(const struct ble_hci_ev_le_subev_biginfo_adv_report *ev)
{
    struct ble_hs_periodic_sync *psync;
    struct ble_gap_event event;
    ble_gap_event_fn *cb;
    void *cb_arg;

    cb = NULL;
    cb_arg = NULL;

    ble_hs_lock();
    psync = ble_hs_periodic_sync_find_by_handle(le16toh(ev->sync_handle));
    if (psync) {
        cb = psync->cb;
        cb_arg = psync->cb_arg;
    }
    ble_hs_unlock();

    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_BIGINFO_REPORT;
    event.biginfo_report.sync_handle = le16toh(ev->sync_handle);
    event.biginfo_report.bis_cnt = ev->bis_cnt;
    event.biginfo_report.nse = ev->nse;
    event.biginfo_report.iso_interval = le16toh(ev->iso_interval);
    event.biginfo_report.bn = ev->bn;
    event.biginfo_report.pto = ev->pto;
    event.biginfo_report.irc = ev->irc;
    event.biginfo_report.max_pdu = le16toh(ev->max_pdu);
    event.biginfo_report.sdu_interval = get_le24(&ev->sdu_interval[0]);
    event.biginfo_report.max_sdu = le16toh(ev->max_sdu);
    event.biginfo_report.phy = ev->phy;
    event.biginfo_report.framing = ev->framing;
    event.biginfo_report.encryption = ev->encryption;

    ble_gap_event_listener_call(&event);
    if (cb) {
        cb(&event, cb_arg);
    }
}
#endif

#if MYNEWT_VAL(BLE_CONN_SUBRATING)
void
ble_gap_rx_subrate_change(const struct ble_hci_ev_le_subev_subrate_change *ev)
{
    struct ble_gap_event event;
    struct ble_hs_conn *conn;
    uint16_t conn_handle;

    conn_handle = le16toh(ev->conn_handle);

    if (ev->status == 0) {
        ble_hs_lock();
        conn = ble_hs_conn_find(conn_handle);
        if (conn != NULL) {
            conn->bhc_latency = le16toh(ev->periph_latency);
            conn->bhc_supervision_timeout = le16toh(ev->supervision_tmo);
        }
        ble_hs_unlock();
    }

    memset(&event, 0x0, sizeof event);

    event.type = BLE_GAP_EVENT_SUBRATE_CHANGE;
    event.subrate_change.status = ev->status;
    event.subrate_change.conn_handle = le16toh(ev->conn_handle);
    event.subrate_change.subrate_factor = le16toh(ev->subrate_factor);
    event.subrate_change.periph_latency = le16toh(ev->periph_latency);
    event.subrate_change.cont_num = le16toh(ev->cont_num);
    event.subrate_change.supervision_tmo = le16toh(ev->supervision_tmo);

    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
void
ble_gap_rx_periodic_adv_subev_data_req(const struct ble_hci_ev_le_subev_periodic_adv_subev_data_req *ev)
{
    struct ble_gap_event event;
    ble_gap_event_fn *cb;
    void *cb_arg;

    memset(&event, 0x0, sizeof event);

    event.type = BLE_GAP_EVENT_PER_SUBEV_DATA_REQ;
    event.periodic_adv_subev_data_req.adv_handle = ev->adv_handle;
    event.periodic_adv_subev_data_req.subevent_start = ev->subevent_start;
    event.periodic_adv_subev_data_req.subevent_data_count = ev->subevent_data_count;

    if (ev->adv_handle >= BLE_ADV_INSTANCES) {
        return;
    }

    ble_gap_slave_get_cb(ev->adv_handle, &cb, &cb_arg);
    if (cb != NULL) {
        cb(&event, cb_arg);
    }

    ble_gap_event_listener_call(&event);
}

void
ble_gap_rx_periodic_adv_response(const struct ble_gap_periodic_adv_response resp)
{
    struct ble_gap_event event;
    ble_gap_event_fn *cb;
    void *cb_arg;

    if (resp.adv_handle >= BLE_ADV_INSTANCES) {
        return;
    }

    memset(&event, 0x0, sizeof event);

    event.type = BLE_GAP_EVENT_PER_SUBEV_RESP;
    memcpy(&event.periodic_adv_response, &resp,
           sizeof(struct ble_gap_periodic_adv_response));

    ble_gap_slave_get_cb(resp.adv_handle, &cb, &cb_arg);
    if (cb != NULL) {
        cb(&event, cb_arg);
    }

    ble_gap_event_listener_call(&event);
}

void
ble_gap_rx_conn_comp_failed(const struct ble_gap_conn_complete *evt)
{
    struct ble_gap_event event, event_link_estab;
    ble_gap_event_fn *cb;
    void *cb_arg;

    memset(&event, 0x0, sizeof event);
    memset(&event_link_estab, 0x0, sizeof event);

    event.type = BLE_GAP_EVENT_CONNECT;
    event.connect.conn_handle = evt->connection_handle;
    event.connect.status = BLE_ERR_CONN_ESTABLISHMENT;

    event.connect.sync_handle = evt->sync_handle;
    event.connect.adv_handle = evt->adv_handle;

//TODO Remove duplication of event fields
    event_link_estab.type = BLE_GAP_EVENT_LINK_ESTAB;
    event_link_estab.link_estab.conn_handle = evt->connection_handle;
    event_link_estab.link_estab.status = BLE_ERR_CONN_ESTABLISHMENT;

    event_link_estab.link_estab.sync_handle = evt->sync_handle;
    event_link_estab.link_estab.adv_handle = evt->adv_handle;

    ble_gap_master_reset_state();

    cb = NULL;
    cb_arg = NULL;
    if (evt->sync_handle != 0xFFFF) {
        struct ble_hs_periodic_sync *psync;

        ble_hs_lock();
        psync = ble_hs_periodic_sync_find_by_handle(evt->sync_handle);
        if (psync != NULL) {
            cb = psync->cb;
            cb_arg = psync->cb_arg;
        }
        ble_hs_unlock();
    } else {
        ble_gap_slave_extract_cb(evt->adv_handle, &cb, &cb_arg);
    }

    if (cb != NULL) {
        cb(&event, cb_arg);
        cb(&event_link_estab, cb_arg);
    }

    ble_gap_event_listener_call(&event);
    ble_gap_event_listener_call(&event_link_estab);
}
#endif

#if NIMBLE_BLE_CONNECT
static int
ble_gap_rd_rem_sup_feat_tx(uint16_t handle)
{
    struct ble_hci_le_rd_rem_feat_cp cmd;

    cmd.conn_handle = htole16(handle);

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_RD_REM_FEAT),
                             &cmd, sizeof(cmd), NULL, 0);
}

static int
ble_gap_rd_rem_ver_tx(uint16_t handle)
{
    struct ble_hci_rd_rem_ver_info_cp cmd;

    cmd.conn_handle = htole16(handle);

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LINK_CTRL,
                                        BLE_HCI_OCF_RD_REM_VER_INFO),
                             &cmd, sizeof(cmd), NULL, 0);
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES) && NIMBLE_BLE_CONNECT
/**
 * Determines the local address type used for a PAwR peripheral connection.
 *
 * Such a link is established by the controller through the periodic sync, so
 * no advertising instance describes it; the controller uses our identity
 * address, or an RPA generated from it.
 */
static int
ble_gap_pawr_conn_our_addr(const struct ble_gap_conn_complete *evt,
                           uint8_t *out_own_addr_type,
                           uint8_t *out_random_addr)
{
    uint8_t own_addr_type;
    int privacy;
    int rc;

    privacy = memcmp(evt->local_rpa, BLE_ADDR_ANY->val, 6) != 0;

    rc = ble_hs_id_infer_auto(privacy, &own_addr_type);
    if (rc != 0) {
        return rc;
    }

#if MYNEWT_VAL(BLE_EXT_ADV)
    if (ble_hs_misc_own_addr_type_to_id(own_addr_type) == BLE_ADDR_RANDOM) {
        rc = ble_hs_id_copy_addr(BLE_ADDR_RANDOM, out_random_addr, NULL);
        if (rc != 0) {
            return rc;
        }
    }
#else
    (void)out_random_addr;
#endif

    *out_own_addr_type = own_addr_type;
    return 0;
}
#endif

#if NIMBLE_BLE_CONNECT
/**
 * Drops a link the host has no state for.  Such a connection can never be used
 * or terminated by the application, so leaving it up would strand it until the
 * supervision timeout expires.
 */
static void
ble_gap_disconnect_unclaimed_conn(uint16_t conn_handle)
{
    struct ble_hci_lc_disconnect_cp cmd;
    int rc;

    cmd.conn_handle = htole16(conn_handle);
    cmd.reason = BLE_ERR_REM_USER_CONN_TERM;

    rc = ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LINK_CTRL,
                                      BLE_HCI_OCF_DISCONNECT_CMD),
                           &cmd, sizeof(cmd), NULL, 0);
    BLE_HS_LOG(WARN, "GAP: no procedure owns conn_handle=%d; disconnecting; "
                     "rc=%d\n", conn_handle, rc);
}
#endif

/**
 * Processes an incoming connection-complete HCI event.
 * instance parameter is valid only for slave connection.
 */
int
ble_gap_rx_conn_complete(struct ble_gap_conn_complete *evt, uint8_t instance)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hs_conn *conn;
    int rc;
    bool master_match = false;
#if MYNEWT_VAL(BLE_GATT_CACHING)
    struct ble_hs_conn_addrs addrs;
#endif
    if(evt == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }
    STATS_INC(ble_gap_stats, rx_conn_complete);
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    uint8_t v1_evt = 0;
    if (evt->adv_handle == 0xFF && evt->sync_handle == 0xFFFF) {
        v1_evt = 1;
    }
#endif // MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)

    /* in that case *only* status field is valid so we determine role
     * based on error code
     */
    if (evt->status != BLE_ERR_SUCCESS) {
        switch (evt->status) {
        case BLE_ERR_DIR_ADV_TMO:
            /* slave role (HD directed advertising)
             *
             * with ext advertising this is send from set terminated event
             */
#if !MYNEWT_VAL(BLE_EXT_ADV)
#if NIMBLE_BLE_ADVERTISE
            if (ble_gap_adv_active()) {
                ble_gap_adv_finished(0, 0, 0, 0);
            }
#endif
#endif
            break;
        case BLE_ERR_UNK_CONN_ID:
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
            /* master role */
            if (ble_gap_master_in_progress()) {
                /* Connect procedure successfully cancelled. */
                if (ble_gap_master.preempted_op == BLE_GAP_OP_M_CONN) {
                    ble_gap_master_failed(BLE_HS_EPREEMPTED);
                } else {
                    ble_gap_master_connect_cancelled();
                }
            }
#endif
            break;
        case BLE_ERR_CONN_ESTABLISHMENT:
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
            /*
             * Failed enhanced connection-complete events do not contain
             * valid role or PAwR handle fields.  Use host state to route
             * failures before inspecting those fields.
             */
            if (ble_gap_conn_active()) {
                ble_gap_master_connect_failure(
                    BLE_HS_HCI_ERR(evt->status));
                break;
            }
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
            if (!v1_evt) {
                ble_gap_rx_conn_comp_failed(evt);
                break;
            }
#endif
            break;
        default:
            /* this should never happen, unless controller is broken */
            BLE_HS_LOG(INFO, "controller reported invalid error code in conn"
                             "complete event: %u", evt->status);
            assert(0);
            break;
        }
        return 0;
    }

    /* Simultaneous connect: accept matching slave connection as master success. */
    if (evt->role == BLE_HCI_LE_CONN_COMPLETE_ROLE_SLAVE) {
        master_match = ble_gap_master_conn_matches_slave_complete(evt);
    }

    /* Apply the event to the existing connection if it exists. */
    if (ble_hs_atomic_conn_flags(evt->connection_handle, NULL) == 0) {
        /* XXX: Does this ever happen? */
        return 0;
    }

    /* This event refers to a new connection. */

    switch (evt->role) {
    case BLE_HCI_LE_CONN_COMPLETE_ROLE_MASTER:
        rc = ble_gap_accept_master_conn();
        if (rc != 0) {
            ble_gap_disconnect_unclaimed_conn(evt->connection_handle);
            return rc;
        }
        break;

    case BLE_HCI_LE_CONN_COMPLETE_ROLE_SLAVE:
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        if (evt->sync_handle != 0xFFFF) {
            /* PAwR peripheral links are accepted by the controller through
             * the synchronized connection procedure, not local advertising. */
            rc = 0;
        } else
#endif
        rc = ble_gap_accept_slave_conn(instance);
        if (rc != 0) {
            ble_gap_disconnect_unclaimed_conn(evt->connection_handle);
            return rc;
        }
        break;

    default:
        BLE_HS_DBG_ASSERT(0);
        break;
    }

    /* We verified that there is a free connection when the procedure began. */
    conn = ble_hs_conn_alloc(evt->connection_handle);
    BLE_HS_DBG_ASSERT(conn != NULL);
    if (conn == NULL) {
        return BLE_HS_ENOMEM;
    }

    conn->bhc_itvl = evt->conn_itvl;
    conn->bhc_latency = evt->conn_latency;
    conn->bhc_supervision_timeout = evt->supervision_timeout;
    conn->bhc_master_clock_accuracy = evt->master_clk_acc;
    if (evt->role == BLE_HCI_LE_CONN_COMPLETE_ROLE_MASTER) {
        conn->bhc_cb = ble_gap_master.cb;
        conn->bhc_cb_arg = ble_gap_master.cb_arg;
        conn->bhc_flags |= BLE_HS_CONN_F_MASTER;
        conn->bhc_our_addr_type = ble_gap_master.conn.our_addr_type;
        ble_gap_master_reset_state();
    } else {
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
        if (!v1_evt && evt->sync_handle != 0xFFFF) {
            /* PAwR peripheral: application callback is on the periodic sync. */
            struct ble_hs_periodic_sync *psync;
            uint8_t own_addr_type;
#if MYNEWT_VAL(BLE_EXT_ADV)
            uint8_t random_addr[BLE_DEV_ADDR_LEN];
#endif

#if MYNEWT_VAL(BLE_EXT_ADV)
            rc = ble_gap_pawr_conn_our_addr(evt, &own_addr_type, random_addr);
#else
            rc = ble_gap_pawr_conn_our_addr(evt, &own_addr_type, NULL);
#endif
            if (rc == 0) {
                conn->bhc_our_addr_type = own_addr_type;
#if MYNEWT_VAL(BLE_EXT_ADV)
                if (ble_hs_misc_own_addr_type_to_id(own_addr_type) ==
                    BLE_ADDR_RANDOM) {
                    memcpy(conn->bhc_our_rnd_addr, random_addr,
                           BLE_DEV_ADDR_LEN);
                }
#endif
            }
            ble_hs_lock();
            psync = ble_hs_periodic_sync_find_by_handle(evt->sync_handle);
            if (psync != NULL) {
                conn->bhc_cb = psync->cb;
                conn->bhc_cb_arg = psync->cb_arg;
            }
            ble_hs_unlock();
        } else if (!v1_evt) {
            conn->bhc_cb = ble_gap_master.cb;
            conn->bhc_cb_arg = ble_gap_master.cb_arg;
            conn->bhc_our_addr_type = ble_gap_master.conn.our_addr_type;
            ble_gap_master_reset_state();
        } else {
            ble_hs_lock();
            conn->bhc_cb = ble_gap_slave[instance].cb;
            conn->bhc_cb_arg = ble_gap_slave[instance].cb_arg;
            conn->bhc_our_addr_type = ble_gap_slave[instance].our_addr_type;
#if MYNEWT_VAL(BLE_EXT_ADV)
            memcpy(conn->bhc_our_rnd_addr, ble_gap_slave[instance].rnd_addr, 6);
#endif
            ble_gap_slave_reset_state(instance);
            ble_hs_unlock();
        }
#else
        ble_hs_lock();
        conn->bhc_cb = ble_gap_slave[instance].cb;
        conn->bhc_cb_arg = ble_gap_slave[instance].cb_arg;
        conn->bhc_our_addr_type = ble_gap_slave[instance].our_addr_type;
#if MYNEWT_VAL(BLE_EXT_ADV)
        memcpy(conn->bhc_our_rnd_addr, ble_gap_slave[instance].rnd_addr, 6);
#endif
        ble_gap_slave_reset_state(instance);
        ble_hs_unlock();
#endif

        if (master_match) {
            conn->bhc_cb = ble_gap_master.cb;
            conn->bhc_cb_arg = ble_gap_master.cb_arg;
            ble_gap_master_reset_state();
        }
    }

    conn->bhc_peer_addr.type = evt->peer_addr_type;
    memcpy(conn->bhc_peer_addr.val, evt->peer_addr, 6);

    conn->bhc_our_rpa_addr.type = BLE_ADDR_RANDOM;
    memcpy(conn->bhc_our_rpa_addr.val, evt->local_rpa, 6);

    /* If peer RPA is not set in the event and peer address
     * is RPA then store the peer RPA address so when the peer
     * address is resolved, the RPA is not forgotten.
     */
    if (memcmp(BLE_ADDR_ANY->val, evt->peer_rpa, 6) == 0) {
        if (BLE_ADDR_IS_RPA(&conn->bhc_peer_addr)) {
            conn->bhc_peer_rpa_addr = conn->bhc_peer_addr;
        }
    } else {
        conn->bhc_peer_rpa_addr.type = BLE_ADDR_RANDOM;
        memcpy(conn->bhc_peer_rpa_addr.val, evt->peer_rpa, 6);
    }

    ble_hs_lock();

    ble_hs_conn_insert(conn);

    ble_hs_unlock();

    /* add gatt connection */
#if MYNEWT_VAL(BLE_GATT_CACHING)
    if (evt->role == BLE_HCI_LE_CONN_COMPLETE_ROLE_MASTER) {
        ble_hs_conn_addrs(conn, &addrs);
        rc = ble_gattc_cache_conn_create(conn->bhc_handle, addrs.peer_id_addr);
    } else {
        conn->bhc_gatt_svr.aware_state = true;
        conn->bhc_gatt_svr.half_aware = 0;
        /* This is also done when bonding is restored, so `conn` and `ble_gatts_conn_aware_states` need to be kept in sync */
        ble_hs_conn_addrs(conn, &addrs);
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
        if (ble_gatts_conn_aware_states == NULL) {
            /* GATTS was stopped; GATT database may have changed,
             * so treat all reconnecting bonded peers as unaware */
            conn->bhc_gatt_svr.aware_state = false;
        } else {
#endif
        for (int i = 0; i < MYNEWT_VAL(BLE_STORE_MAX_BONDS); i++) {
            if (memcmp(ble_gatts_conn_aware_states[i].peer_id_addr,
                              addrs.peer_id_addr.val, sizeof addrs.peer_id_addr.val) == 0) {
                conn->bhc_gatt_svr.half_aware = ble_gatts_conn_aware_states[i].half_aware;
                conn->bhc_gatt_svr.aware_state = ble_gatts_conn_aware_states[i].aware;
            }
        }
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
        }
#endif
    }
#endif
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    pawr_sync_handle = evt->sync_handle;
    pawr_adv_handle = evt->adv_handle;
#endif

    if (evt->role == BLE_HCI_LE_CONN_COMPLETE_ROLE_SLAVE) {
        ble_gap_rd_rem_ver_tx(evt->connection_handle);
    } else {
        ble_gap_rd_rem_sup_feat_tx(evt->connection_handle);
    }

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

void
ble_gap_event_connect_call(uint16_t conn_handle, int status)
{
    struct ble_gap_event event;
    uint16_t handle = le16toh(conn_handle);

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_CONNECT;
    event.connect.status = status;
    event.connect.conn_handle = handle;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    event.connect.sync_handle = pawr_sync_handle;
    event.connect.adv_handle  = pawr_adv_handle;
#endif

    ble_gap_event_listener_call(&event);
#if NIMBLE_BLE_CONNECT
    ble_gap_call_conn_event_cb(&event, handle);
#endif

//TODO : Remove duplication of event
    event.type = BLE_GAP_EVENT_LINK_ESTAB;
    event.link_estab.status = status;
    event.link_estab.conn_handle = handle;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    event.link_estab.sync_handle = pawr_sync_handle;
    event.link_estab.adv_handle  = pawr_adv_handle;
#endif

    ble_gap_event_listener_call(&event);
#if NIMBLE_BLE_CONNECT
    ble_gap_call_conn_event_cb(&event, handle);

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    /*
     * Application callbacks for CONNECT/LINK_ESTAB are complete.
     * Success: drain deferred GAP/ATT work in seq order.
     * Failure: drop the deferred queue; connection is not established.
     */
    ble_gap_mark_connect_delivered(handle);
    if (status == 0) {
        ble_gap_deferred_drain_start(handle);
    } else {
        struct ble_hs_conn *conn;

        ble_hs_lock();
        conn = ble_hs_conn_find(handle);
        if (conn != NULL) {
            ble_gap_conn_deferred_discard(conn);
        }
        ble_hs_unlock();
    }
#endif
#endif

    if (status == 0) {
        ble_hs_hci_util_set_data_len(le16toh(conn_handle),
                                     BLE_HCI_SUGG_DEF_DATALEN_TX_OCTETS_MAX,
                                     BLE_HCI_SUGG_DEF_DATALEN_TX_TIME_MAX);
    }
}

void
ble_gap_rx_rd_rem_sup_feat_complete(const struct ble_hci_ev_le_subev_rd_rem_used_feat *ev)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hs_conn *conn;

    ble_hs_lock();

    conn = ble_hs_conn_find(le16toh(ev->conn_handle));

    ble_hs_unlock();

    /* Only these statuses mean controller already dropped the ACL.
     * Other non-zero: link may still be up → continue rem-ver / notify app. */
    if (ev->status == BLE_ERR_CONN_ESTABLISHMENT ||
        ev->status == BLE_ERR_CONN_SPVN_TMO      ||
        ev->status == BLE_ERR_LMP_LL_RSP_TMO) {
        return;
    }

    if ((conn != NULL) && (conn->bhc_flags & BLE_HS_CONN_F_MASTER)) {
        if (ev->status == 0) {
#if MYNEWT_VAL(BT_NIMBLE_MEM_OPTIMIZATION)
            conn->supported_feat = !!(get_le32(ev->features) & BLE_HS_HCI_LE_FEAT_CONN_PARAM_REQUEST);
#else
            conn->supported_feat = get_le32(ev->features);
#endif
        }
        ble_gap_rd_rem_ver_tx(ev->conn_handle);
    } else {
        if (conn != NULL) {
            if (ev->status == 0) {
#if MYNEWT_VAL(BT_NIMBLE_MEM_OPTIMIZATION)
                conn->supported_feat = !!(get_le32(ev->features) & BLE_HS_HCI_LE_FEAT_CONN_PARAM_REQUEST);
#else
                conn->supported_feat = get_le32(ev->features);
#endif
            }
            ble_gap_event_connect_call(ev->conn_handle, ev->status);
            conn->slave_conn = 1;
        } else if (ev->status != 0) {
            ble_gap_event_connect_call(ev->conn_handle, ev->status);
        }
    }
#endif
}

void
ble_gap_rx_rd_rem_ver_info_complete(const struct ble_hci_ev_rd_rem_ver_info_cmp *ev)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hs_conn *conn;

    ble_hs_lock();

    conn = ble_hs_conn_find(le16toh(ev->conn_handle));

    ble_hs_unlock();

    /* 0x3E, 0x08, 0x22: controller tore down the link; do nothing and let
     * the guaranteed HCI_Disconnection_Complete notify the app. */
    if (ev->status == BLE_ERR_CONN_ESTABLISHMENT ||
        ev->status == BLE_ERR_CONN_SPVN_TMO      ||
        ev->status == BLE_ERR_LMP_LL_RSP_TMO) {
        return;
    }

    /* Check conn before dereferencing */
    if (conn == NULL) {
        return;
    }

    conn->bhc_rd_rem_ver_params.version = ev->version;
    conn->bhc_rd_rem_ver_params.manufacturer = le16toh(ev->manufacturer);
    conn->bhc_rd_rem_ver_params.subversion = le16toh(ev->subversion);

    if (!(conn->bhc_flags & BLE_HS_CONN_F_MASTER)) {
        ble_gap_rd_rem_sup_feat_tx(le16toh(ev->conn_handle));
    } else {
        ble_gap_event_connect_call(ev->conn_handle, 0);
    }
#endif
}

int
ble_gap_rx_l2cap_update_req(uint16_t conn_handle,
                            struct ble_gap_upd_params *params)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_event event;
    int rc;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    struct ble_hs_conn *conn;

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    if (conn != NULL && !conn->bhc_connect_delivered) {
        ble_hs_unlock();
        /*
         * Reject until BLE_GAP_EVENT_CONNECT is delivered.  Deferring and
         * returning success would auto-accept per ble_l2cap_sig_update_req_rx().
         */
        return BLE_HS_EREJECT;
    }
    ble_hs_unlock();
#endif

    struct ble_gap_upd_params self_params;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_L2CAP_UPDATE_REQ;
    event.conn_update_req.conn_handle = conn_handle;
    event.conn_update_req.peer_params = params;
    self_params = *params;
    event.conn_update_req.self_params = &self_params;

    ble_gap_event_listener_call(&event);
    rc = ble_gap_call_conn_event_cb(&event, conn_handle);
    *params = self_params;
    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

void
ble_gap_rx_phy_update_complete(const struct ble_hci_ev_le_subev_phy_update_complete *ev)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_event event;
    uint16_t conn_handle = le16toh(ev->conn_handle);

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_PHY_UPDATE_COMPLETE;
    event.phy_updated.status = ev->status ? BLE_HS_HCI_ERR(ev->status) : 0;
    event.phy_updated.conn_handle = conn_handle;
    event.phy_updated.tx_phy = ev->tx_phy;
    event.phy_updated.rx_phy = ev->rx_phy;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    ble_gap_notify_conn_event(conn_handle, &event);
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
#endif
}

void
ble_gap_rx_data_len_change(const struct ble_hci_ev_le_subev_data_len_chg *ev)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_event event;
    struct ble_hs_conn *conn;
    uint16_t conn_handle = le16toh(ev->conn_handle);

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_DATA_LEN_CHG;
    event.data_len_chg.conn_handle = conn_handle;
    event.data_len_chg.max_tx_octets = le16toh(ev->max_tx_octets);
    event.data_len_chg.max_rx_octets = le16toh(ev->max_rx_octets);
    event.data_len_chg.max_tx_time = le16toh(ev->max_tx_time);
    event.data_len_chg.max_rx_time = le16toh(ev->max_rx_time);

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    if (conn != NULL) {
        conn->bhc_max_tx_octets = event.data_len_chg.max_tx_octets;
        conn->bhc_max_rx_octets = event.data_len_chg.max_rx_octets;
        conn->bhc_max_tx_time = event.data_len_chg.max_tx_time;
        conn->bhc_max_rx_time = event.data_len_chg.max_rx_time;
    }
    ble_hs_unlock();

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    ble_gap_notify_conn_event(conn_handle, &event);
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
#endif
}

static int32_t
ble_gap_master_timer(void)
{
    uint32_t ticks_until_exp;
    uint8_t op;
#if NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES) && \
    (MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER))
    bool synchronized;
    bool timeout_cancel_pending;
#endif
#if NIMBLE_BLE_CONNECT || (NIMBLE_BLE_SCAN && !MYNEWT_VAL(BLE_EXT_ADV))
    int rc;
#endif

    ble_hs_lock();
    ticks_until_exp = ble_gap_master_ticks_until_exp();
    op = ble_gap_master.op;
#if NIMBLE_BLE_CONNECT && MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES) && \
    (MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER))
    synchronized = op == BLE_GAP_OP_M_CONN &&
                   ble_gap_master.conn.synchronized;
    timeout_cancel_pending = op == BLE_GAP_OP_M_CONN &&
                             ble_gap_master.conn.timeout_cancel_pending;
#endif
    ble_hs_unlock();

    if (ticks_until_exp != 0) {
        /* Timer not expired yet. */
        return ticks_until_exp;
    }

    /*** Timer expired; process event. */

    switch (op) {
#if NIMBLE_BLE_CONNECT
    case BLE_GAP_OP_M_CONN:
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES) && \
    (MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER))
        if (timeout_cancel_pending) {
            /*
             * The controller accepted the cancel but did not report its
             * connection-complete result within the grace period.
             */
            ble_hs_lock();
            ble_gap_master.exp_set = 0;
            ble_hs_unlock();

            ble_gap_master_connect_cancelled();
            break;
        }
#endif
        rc = ble_gap_conn_cancel_tx();
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
        if (rc == BLE_HS_HCI_ERR(BLE_ERR_CMD_DISALLOWED) ||
            rc == BLE_HS_HCI_ERR(BLE_ERR_UNKNOWN_HCI_CMD)) {
            /* The controller has no connection attempt pending, so no
             * connection complete event will follow the cancel.  Report the
             * timeout here instead of retrying the cancel forever.
             */
            ble_hs_lock();
            ble_gap_master.exp_set = 0;
            ble_hs_unlock();

            ble_gap_master_connect_cancelled();
            break;
        }
#endif
        if (rc != 0) {
            /* Failed to stop connecting; try again in 100 ms. */
            return ble_npl_time_ms_to_ticks32(BLE_GAP_CANCEL_RETRY_TIMEOUT_MS);
        } else {
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES) && \
    (MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER))
            /*
             * A synchronized create-connection controller can fail to send
             * the completion event after accepting cancel.  Allow the normal
             * event a short grace period, then complete the host procedure if
             * the controller remains silent.
             */
            if (synchronized) {
                uint32_t grace_ticks =
                    ble_npl_time_ms_to_ticks32(
                        BLE_GAP_CANCEL_RETRY_TIMEOUT_MS);

                ble_hs_lock();
                ble_gap_master.conn.timeout_cancel_pending = 1;
                ble_gap_master.exp_os_ticks =
                    ble_npl_time_get() + grace_ticks;
                ble_hs_unlock();
                return grace_ticks;
            }
#endif

            /* Stop the timer now that the cancel command has been acked. */
            ble_hs_lock();
            ble_gap_master.exp_set = 0;
            ble_hs_unlock();

            /* Timeout gets reported when we receive a connection complete
             * event indicating the connect procedure has been cancelled.
             */
            /* XXX: Set a timer to reset the controller if a connection
             * complete event isn't received within a reasonable interval.
             */
        }
        break;
#endif

    case BLE_GAP_OP_M_DISC:
#if NIMBLE_BLE_SCAN && !MYNEWT_VAL(BLE_EXT_ADV)
        /* When a discovery procedure times out, it is not a failure. */
        rc = ble_gap_disc_enable_tx(0, 0);
        if (rc != 0) {
            /* Failed to stop discovery; try again in 100 ms. */
            return ble_npl_time_ms_to_ticks32(BLE_GAP_CANCEL_RETRY_TIMEOUT_MS);
        }

        ble_gap_disc_complete();
#else
        assert(0);
#endif
        break;

    default:
        BLE_HS_DBG_ASSERT(0);
        break;
    }

    return BLE_HS_FOREVER;
}

#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
static int32_t
ble_gap_slave_timer(void)
{
    uint32_t ticks_until_exp;
    int rc;

    ticks_until_exp = ble_gap_slave_ticks_until_exp();
    if (ticks_until_exp != 0) {
        /* Timer not expired yet. */
        return ticks_until_exp;
    }

    /*** Timer expired; process event. */

    /* Stop advertising. */
    rc = ble_gap_adv_enable_tx(0);
    if (rc != 0) {
        /* Failed to stop advertising; try again in 100 ms. */
        return 100;
    }

    /* Indicate to application that advertising has stopped. */
    ble_gap_adv_finished(0, BLE_HS_ETIMEOUT, 0, 0);

    return BLE_HS_FOREVER;
}
#endif

static int32_t
ble_gap_update_timer(void)
{
    struct ble_gap_update_entry *entry;
    int32_t ticks_until_exp;
    uint16_t conn_handle;

    do {
        ble_hs_lock();

        conn_handle = ble_gap_update_next_exp(&ticks_until_exp);
        if (ticks_until_exp == 0) {
            entry = ble_gap_update_entry_remove(conn_handle);
        } else {
            entry = NULL;
        }

        ble_hs_unlock();

        if (entry != NULL) {
            ble_gap_update_entry_free(entry);
        }
    } while (entry != NULL);

    return ticks_until_exp;
}

int
ble_gap_set_event_cb(uint16_t conn_handle, ble_gap_event_fn *cb, void *cb_arg)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hs_conn *conn;

    ble_hs_lock();

    conn = ble_hs_conn_find(conn_handle);
    if (conn != NULL) {
        conn->bhc_cb = cb;
        conn->bhc_cb_arg = cb_arg;
    }

    ble_hs_unlock();

    if (conn == NULL) {
        return BLE_HS_ENOTCONN;
    }

    return 0;
#else
    return BLE_HS_ENOTCONN;
#endif
}

/**
 * Handles timed-out GAP procedures.
 *
 * @return                      The number of ticks until this function should
 *                                  be called again.
 */
int32_t
ble_gap_timer(void)
{
    int32_t update_ticks;
    int32_t master_ticks;
    int32_t min_ticks;

    master_ticks = ble_gap_master_timer();
    update_ticks = ble_gap_update_timer();

    min_ticks = min(master_ticks, update_ticks);

#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
    int32_t slave_ticks;

    slave_ticks = ble_gap_slave_timer();
    min_ticks = min(min_ticks, slave_ticks);
#endif

    return min_ticks;
}

/*****************************************************************************
 * $white list                                                               *
 *****************************************************************************/

#if MYNEWT_VAL(BLE_WHITELIST)
static int
ble_gap_wl_busy(void)
{

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    if (ble_host_rpa_enabled()) {
        return BLE_HS_ENOTSUP;
    }
#endif
    /* Check if an auto or selective connection establishment procedure is in
     * progress.
     */
    return ble_gap_master.op == BLE_GAP_OP_M_CONN &&
           ble_gap_master.conn.using_wl;
}

int
ble_gap_wl_tx_add(const ble_addr_t *addr)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }
    struct ble_hci_le_add_whte_list_cp cmd;

    if (addr->type > BLE_ADDR_RANDOM &&
        addr->type != BLE_ADDR_ANONYMOUS) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    memcpy(cmd.addr, addr->val, BLE_DEV_ADDR_LEN);
    cmd.addr_type = addr->type;

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_ADD_WHITE_LIST),
                             &cmd, sizeof(cmd), NULL, 0);
}

int
ble_gap_wl_tx_clear(void)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_CLEAR_WHITE_LIST),
                             NULL, 0, NULL, 0 );
}

int ble_gap_wl_read_size(uint8_t *size) {
    struct ble_hci_le_rd_white_list_rp rsp;
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    rc = ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                      BLE_HCI_OCF_LE_RD_WHITE_LIST_SIZE),
                           NULL, 0, &rsp, sizeof(rsp));

    if (rc == 0) {
        *size = rsp.size;
    }

    return rc;
}

int
ble_gap_wl_tx_rmv(const ble_addr_t *addr)
{
    struct ble_hci_le_rmv_white_list_cp cmd;

    if (addr->type > BLE_ADDR_RANDOM) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    memcpy(cmd.addr, addr->val, BLE_DEV_ADDR_LEN);
    cmd.addr_type = addr->type;

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_RMV_WHITE_LIST),
                             &cmd, sizeof(cmd), NULL, 0);
}
#endif

int
ble_gap_wl_set(const ble_addr_t *addrs, uint8_t white_list_count)
{
#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    if (ble_host_rpa_enabled()) {
        return BLE_HS_ENOTSUP;
    }
#endif

#if MYNEWT_VAL(BLE_WHITELIST)
    int rc;
    int i;

    STATS_INC(ble_gap_stats, wl_set);

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (white_list_count > 0 && addrs == NULL) {
        return BLE_HS_EINVAL;
    }

    ble_hs_lock();

    for (i = 0; i < white_list_count; i++) {
        if (addrs[i].type != BLE_ADDR_PUBLIC &&
            addrs[i].type != BLE_ADDR_RANDOM &&
            addrs[i].type != BLE_ADDR_ANONYMOUS) {

            rc = BLE_HS_EINVAL;
            goto done;
        }
    }

    if (ble_gap_wl_busy()) {
        rc = BLE_HS_EBUSY;
        goto done;
    }

    BLE_HS_LOG(INFO, "GAP procedure initiated: set whitelist; ");
    ble_gap_log_wl(addrs, white_list_count);
    BLE_HS_LOG(INFO, "\n");

    rc = ble_gap_wl_tx_clear();
    if (rc != 0) {
        goto done;
    }

    for (i = 0; i < white_list_count; i++) {
        rc = ble_gap_wl_tx_add(addrs + i);
        if (rc != 0) {
            goto done;
        }
    }

    rc = 0;

done:
    ble_hs_unlock();

    if (rc != 0) {
        STATS_INC(ble_gap_stats, wl_set_fail);
    }
    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

/*****************************************************************************
 * $stop advertise                                                           *
 *****************************************************************************/
#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
static int
ble_gap_adv_enable_tx(int enable)
{
    struct ble_hci_le_set_adv_enable_cp cmd;

    cmd.enable = !!enable;

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_SET_ADV_ENABLE),
                             &cmd, sizeof(cmd), NULL, 0);
}

static int
ble_gap_adv_stop_no_lock(void)
{
    bool active;
    int rc;

    BLE_HS_DBG_ASSERT(ble_hs_locked_by_cur_task());

    STATS_INC(ble_gap_stats, adv_stop);

    BLE_HS_LOG(INFO, "GAP procedure initiated: stop advertising.\n");

    active = ble_gap_adv_active();
    if (!active) {
        rc = BLE_HS_EALREADY;
        goto done;
    }

    rc = ble_gap_adv_enable_tx(0);
    if (rc != 0) {
        goto done;
    }

    ble_gap_slave_reset_state(0);

done:
    if (rc != 0) {
        STATS_INC(ble_gap_stats, adv_stop_fail);
    }

    return rc;
}
#endif

int
ble_gap_adv_stop(void)
{
#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();
    rc = ble_gap_adv_stop_no_lock();
    ble_hs_unlock();

    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

/*****************************************************************************
 * $advertise                                                                *
 *****************************************************************************/
#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
static int
ble_gap_adv_type(const struct ble_gap_adv_params *adv_params)
{
    switch (adv_params->conn_mode) {
    case BLE_GAP_CONN_MODE_NON:
        if (adv_params->disc_mode == BLE_GAP_DISC_MODE_NON) {
            return BLE_HCI_ADV_TYPE_ADV_NONCONN_IND;
        } else {
            return BLE_HCI_ADV_TYPE_ADV_SCAN_IND;
        }

    case BLE_GAP_CONN_MODE_UND:
        return BLE_HCI_ADV_TYPE_ADV_IND;

    case BLE_GAP_CONN_MODE_DIR:
        if (adv_params->high_duty_cycle) {
            return BLE_HCI_ADV_TYPE_ADV_DIRECT_IND_HD;
        } else {
            return BLE_HCI_ADV_TYPE_ADV_DIRECT_IND_LD;
        }

    default:
        BLE_HS_DBG_ASSERT(0);
        return BLE_HCI_ADV_TYPE_ADV_IND;
    }
}

static void
ble_gap_adv_dflt_itvls(uint8_t conn_mode,
                       uint16_t *out_itvl_min, uint16_t *out_itvl_max)
{
    switch (conn_mode) {
    case BLE_GAP_CONN_MODE_NON:
        *out_itvl_min = BLE_GAP_ADV_FAST_INTERVAL2_MIN;
        *out_itvl_max = BLE_GAP_ADV_FAST_INTERVAL2_MAX;
        break;

    case BLE_GAP_CONN_MODE_UND:
        *out_itvl_min = BLE_GAP_ADV_FAST_INTERVAL1_MIN;
        *out_itvl_max = BLE_GAP_ADV_FAST_INTERVAL1_MAX;
        break;

    case BLE_GAP_CONN_MODE_DIR:
        *out_itvl_min = BLE_GAP_ADV_FAST_INTERVAL1_MIN;
        *out_itvl_max = BLE_GAP_ADV_FAST_INTERVAL1_MAX;
        break;

    default:
        BLE_HS_DBG_ASSERT(0);
        *out_itvl_min = BLE_GAP_ADV_FAST_INTERVAL1_MIN;
        *out_itvl_max = BLE_GAP_ADV_FAST_INTERVAL1_MAX;
        break;
    }
}

static int
ble_gap_adv_params_tx(uint8_t own_addr_type, const ble_addr_t *peer_addr,
                      const struct ble_gap_adv_params *adv_params)

{
    const ble_addr_t *peer_any = BLE_ADDR_ANY;
    struct ble_hci_le_set_adv_params_cp cmd;
    uint16_t opcode;
    uint16_t min;
    uint16_t max;

    /* Fill optional fields if application did not specify them. */
    ble_gap_adv_dflt_itvls(adv_params->conn_mode, &min, &max);
    cmd.min_interval = htole16(adv_params->itvl_min ? adv_params->itvl_min : min);
    cmd.max_interval = htole16(adv_params->itvl_max ? adv_params->itvl_max : max);

    cmd.type = ble_gap_adv_type(adv_params);
    cmd.own_addr_type = own_addr_type;

    if (peer_addr == NULL) {
        peer_addr = peer_any;
    }

    cmd.peer_addr_type = peer_addr->type;
    memcpy(&cmd.peer_addr, peer_addr->val, sizeof(cmd.peer_addr));

    if (adv_params->channel_map == 0) {
        cmd.chan_map = BLE_GAP_ADV_DFLT_CHANNEL_MAP;
    } else {
        cmd.chan_map = adv_params->channel_map;
    }

    /* Zero is the default value for filter policy and high duty cycle */
    cmd.filter_policy = adv_params->filter_policy;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_ADV_PARAMS);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}

static int
ble_gap_adv_validate(uint8_t own_addr_type, const ble_addr_t *peer_addr,
                     const struct ble_gap_adv_params *adv_params)
{
    if (adv_params == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (own_addr_type > BLE_HCI_ADV_OWN_ADDR_MAX) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (adv_params->disc_mode >= BLE_GAP_DISC_MODE_MAX) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (ble_gap_slave[0].op != BLE_GAP_OP_NULL
#if MYNEWT_VAL(BLE_GAP_ALLOW_ADV_RESTART)
        && ble_gap_slave[0].op != BLE_GAP_OP_S_ADV
#endif
       ) {
        return BLE_HS_EALREADY;
    }

    if (adv_params->itvl_min &&
#if MYNEWT_VAL(BLE_HIGH_DUTY_ADV_ITVL)
       (adv_params->itvl_min < 0x5)
#else
       (adv_params->itvl_min < 0x20)
#endif
       ) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (adv_params->itvl_max && adv_params->itvl_max > 0x4000) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (adv_params->itvl_min && adv_params->itvl_max &&
        adv_params->itvl_min > adv_params->itvl_max) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    switch (adv_params->conn_mode) {
    case BLE_GAP_CONN_MODE_NON:
        /* High duty cycle only allowed for directed advertising. */
        if (adv_params->high_duty_cycle) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
        break;

    case BLE_GAP_CONN_MODE_UND:
        /* High duty cycle only allowed for directed advertising. */
        if (adv_params->high_duty_cycle) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }

#if NIMBLE_BLE_CONNECT
        /* Don't allow connectable advertising if we won't be able to allocate
         * a new connection.
         */
        if (!ble_hs_conn_can_alloc()) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
            return BLE_HS_ENOMEM;
        }
#endif
        break;

    case BLE_GAP_CONN_MODE_DIR:
        if (peer_addr == NULL) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }

        if (peer_addr->type != BLE_ADDR_PUBLIC &&
            peer_addr->type != BLE_ADDR_RANDOM &&
            peer_addr->type != BLE_ADDR_PUBLIC_ID &&
            peer_addr->type != BLE_ADDR_RANDOM_ID) {

            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }

        /* Don't allow connectable advertising if we won't be able to allocate
         * a new connection.
         */
        if (!ble_hs_conn_can_alloc()) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
            return BLE_HS_ENOMEM;
        }
        break;

    default:
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
static void
ble_gap_apply_deferred_pvcy_add(void)
{
    ble_addr_t addr;
    uint8_t irk[16];
    bool replace;
    int rc;

    if (!ble_gap_deferred_pvcy_add) {
        return;
    }

    addr = ble_gap_deferred_pvcy_addr;
    memcpy(irk, ble_gap_deferred_pvcy_irk, sizeof irk);
    replace = ble_gap_deferred_pvcy_replace;
    ble_gap_deferred_pvcy_add = false;
    ble_gap_deferred_pvcy_replace = false;

    /* The bond may have been removed (ble_gap_unpair) after the add was
     * deferred but before the connection finished tearing down. Do not
     * resurrect a deleted bond in the controller resolving list: only apply
     * the deferred add if the peer security record (with IRK) still exists.
     * This also guards every other caller of this function. */
    {
        struct ble_store_key_sec chk_key;
        struct ble_store_value_sec chk_val;

        memset(&chk_key, 0, sizeof chk_key);
        chk_key.peer_addr = addr;
        if (ble_store_read_peer_sec(&chk_key, &chk_val) != 0 ||
            !chk_val.irk_present) {
            return;
        }
    }

    if (replace) {
        /* Entry is expected to be present (e.g. already loaded by
         * ble_hs_misc_restore_irks at startup); use replace_entry which
         * removes then re-adds so it is idempotent.
         */
        rc = ble_hs_pvcy_replace_entry(addr.val, addr.type, irk);
    } else {
        /* First bond: entry should not be in the resolving list yet.
         * Attempt a plain add; if it fails because the entry is already
         * present (e.g. a sign-counter bump skipped the remove step to avoid
         * a resolution gap), fall back to replace_entry which is idempotent.
         * Controllers report CMD_DISALLOWED (0x0C) for a duplicate add per
         * Core Spec Vol 4 Part E §7.8.38; guard both that and the older
         * INV_HCI_CMD_PARMS (0x12) code seen on some implementations.
         */
        rc = ble_hs_pvcy_add_entry(addr.val, addr.type, irk);
        if (rc == BLE_HS_HCI_ERR(BLE_ERR_CMD_DISALLOWED) ||
            rc == BLE_HS_HCI_ERR(BLE_ERR_INV_HCI_CMD_PARMS)) {
            rc = ble_hs_pvcy_replace_entry(addr.val, addr.type, irk);
        }
    }

    if (rc != 0) {
        BLE_HS_LOG(WARN,
                   "failed to add deferred resolving-list entry before advertising; rc=%d\n",
                   rc);
    }
}

#if NIMBLE_BLE_CONNECT
static void
ble_gap_ensure_peer_rl_entry(const ble_addr_t *peer_addr)
{
    struct ble_store_key_sec key_sec;
    struct ble_store_value_sec value_sec;
    int rc;

    ble_gap_apply_deferred_pvcy_add();

    memset(&key_sec, 0, sizeof key_sec);
    key_sec.peer_addr = *peer_addr;
    rc = ble_store_read_peer_sec(&key_sec, &value_sec);
    if (rc != 0 || !value_sec.irk_present) {
        return;
    }

    rc = ble_hs_pvcy_add_entry(peer_addr->val, peer_addr->type, value_sec.irk);
    if (rc == BLE_HS_HCI_ERR(BLE_ERR_CMD_DISALLOWED) ||
        rc == BLE_HS_HCI_ERR(BLE_ERR_INV_HCI_CMD_PARMS)) {
        rc = ble_hs_pvcy_replace_entry(peer_addr->val, peer_addr->type,
                                       value_sec.irk);
    }
    if (rc != 0) {
        BLE_HS_LOG(DEBUG,
                   "resolving-list sync before set privacy mode; rc=%d\n", rc);
    }
}
#endif /* NIMBLE_BLE_CONNECT */
#endif

int
ble_gap_adv_start(uint8_t own_addr_type, const ble_addr_t *direct_addr,
                  int32_t duration_ms,
                  const struct ble_gap_adv_params *adv_params,
                  ble_gap_event_fn *cb, void *cb_arg)
{
#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
    uint32_t duration_ticks;
    int rc;

    STATS_INC(ble_gap_stats, adv_start);

    if (!ble_hs_is_enabled()) {
#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
        ble_adv_reattempt.retry = 0;
#endif
        return BLE_HS_EDISABLED;
    }

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_apply_deferred_pvcy_add();
#endif

    ble_hs_lock();

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    if (!ble_adv_reattempt.retry) {
#endif

    rc = ble_gap_adv_validate(own_addr_type, direct_addr, adv_params);
    if (rc != 0) {
        goto done;
    }

#if MYNEWT_VAL(BLE_GAP_ALLOW_ADV_RESTART)
    if (ble_gap_slave[0].op == BLE_GAP_OP_S_ADV) {
        rc = ble_gap_adv_stop_no_lock();
        if (rc != 0) {
            goto done;
        }
    }
#endif

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    }
#endif

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    ble_adv_reattempt.type = 0;
    ble_adv_reattempt.own_addr_type = own_addr_type;

    if (direct_addr) {
        memcpy(&ble_adv_reattempt.direct_addr, direct_addr, sizeof(ble_addr_t));
        ble_adv_reattempt.direct_addr_present = 1;
    } else {
        ble_adv_reattempt.direct_addr_present = 0;
    }

    ble_adv_reattempt.duration_ms = duration_ms;
    memcpy(&ble_adv_reattempt.adv_params , adv_params, sizeof(struct ble_gap_adv_params));
    ble_adv_reattempt.cb = cb;
    ble_adv_reattempt.cb_arg = cb_arg;
#endif

    if (duration_ms != BLE_HS_FOREVER) {
        rc = ble_npl_time_ms_to_ticks(duration_ms, &duration_ticks);
        if (rc != 0) {
            /* Duration too great. */
            rc = BLE_HS_EINVAL;
            goto done;
        }
    }

    if (ble_gap_is_preempted()) {
        rc = BLE_HS_EPREEMPTED;
        goto done;
    }

    rc = ble_hs_id_use_addr(own_addr_type);
    if (rc != 0) {
        goto done;
    }

    BLE_HS_LOG(INFO, "GAP procedure initiated: advertise; ");
#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    if (!ble_adv_reattempt.retry) {
#endif

    ble_gap_log_adv(own_addr_type, direct_addr, adv_params);
#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    }
#endif

    BLE_HS_LOG(INFO, "\n");

    ble_gap_slave[0].cb = cb;
    ble_gap_slave[0].cb_arg = cb_arg;
    ble_gap_slave[0].our_addr_type = own_addr_type;

    if (adv_params->conn_mode != BLE_GAP_CONN_MODE_NON) {
        ble_gap_slave[0].connectable = 1;
    } else {
        ble_gap_slave[0].connectable = 0;
    }

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    if (!ble_adv_reattempt.retry) {
#endif

    rc = ble_gap_adv_params_tx(own_addr_type, direct_addr, adv_params);
    if (rc != 0) {
        goto done;
    }

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    }
#endif


    ble_gap_slave[0].op = BLE_GAP_OP_S_ADV;

    rc = ble_gap_adv_enable_tx(1);
    if (rc != 0) {
        ble_gap_slave_reset_state(0);
        goto done;
    }

    if (duration_ms != BLE_HS_FOREVER) {
        ble_gap_slave_set_timer(duration_ticks);
    }

    rc = 0;
done:
#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    ble_adv_reattempt.retry = 0;
#endif
    ble_hs_unlock();

    if (rc != 0) {
        STATS_INC(ble_gap_stats, adv_start_fail);
    }
    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_adv_set_data(const uint8_t *data, int data_len)
{
#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
    struct ble_hci_le_set_adv_data_cp cmd = {0};
    uint16_t opcode;

    STATS_INC(ble_gap_stats, adv_set_data);

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (data_len < 0 || data_len > BLE_HCI_MAX_ADV_DATA_LEN ||
            ((data == NULL) && (data_len != 0))) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    if (data_len > 0) {
        memcpy(cmd.adv_data, data, data_len);
    }
    cmd.adv_data_len = data_len;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_ADV_DATA);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_adv_rsp_set_data(const uint8_t *data, int data_len)
{
#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
    struct ble_hci_le_set_scan_rsp_data_cp cmd = {0};
    uint16_t opcode;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    /* Check for valid parameters. Reject negative data_len (consistent with
     * sibling ble_gap_adv_set_data) before the data_len > 0 guard can mask it
     * by allowing execution to reach cmd.scan_rsp_len = data_len, which would
     * truncate a negative int to uint8_t and corrupt the HCI command. */
    if (data_len < 0 || data_len > BLE_HCI_MAX_SCAN_RSP_DATA_LEN ||
            ((data == NULL) && (data_len != 0))) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (data_len > 0) {
        memcpy(cmd.scan_rsp, data, data_len);
    }
    cmd.scan_rsp_len = data_len;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_SCAN_RSP_DATA);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_adv_set_fields(const struct ble_hs_adv_fields *adv_fields)
{
#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
    uint8_t buf[BLE_HS_ADV_MAX_SZ];
    uint8_t buf_sz;
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (adv_fields == NULL) {
        return BLE_HS_EINVAL;
    }

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    memcpy(&ble_adv_reattempt.fields, adv_fields, sizeof( struct ble_hs_adv_fields));
#endif

    rc = ble_hs_adv_set_fields(adv_fields, buf, &buf_sz, sizeof buf);
    if (rc != 0) {
        return rc;
    }

    rc = ble_gap_adv_set_data(buf, buf_sz);
    if (rc != 0) {
        return rc;
    }

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_adv_rsp_set_fields(const struct ble_hs_adv_fields *rsp_fields)
{
#if NIMBLE_BLE_ADVERTISE && !MYNEWT_VAL(BLE_EXT_ADV)
    uint8_t buf[BLE_HS_ADV_MAX_SZ];
    uint8_t buf_sz;
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (rsp_fields == NULL) {
        return BLE_HS_EINVAL;
    }

    rc = ble_hs_adv_set_fields(rsp_fields, buf, &buf_sz, sizeof buf);
    if (rc != 0) {
        return rc;
    }

    rc = ble_gap_adv_rsp_set_data(buf, buf_sz);
    if (rc != 0) {
        return rc;
    }

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_adv_active(void)
{
#if NIMBLE_BLE_ADVERTISE
#if MYNEWT_VAL(BLE_EXT_ADV)
    int i;

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (!ble_gap_vars) {
        return 0;
    }
#endif
    for (i = 0; i < BLE_ADV_INSTANCES; i++) {
        if (ble_gap_adv_active_instance(i)) {
            return 1;
        }
    }
    return 0;
#else
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (!ble_gap_vars) {
        return 0;
    }
#endif
    return ble_gap_adv_active_instance(0);
#endif
#else
    return 0;
#endif
}

#if MYNEWT_VAL(BLE_EXT_ADV)
static int
ble_gap_set_ext_adv_params(struct ble_hci_le_set_ext_adv_params_cp *cmd,
                           uint8_t instance, const struct ble_gap_ext_adv_params *params,
                           int8_t *selected_tx_power)
{
    cmd->adv_handle = instance;

    if (params->connectable) {
        cmd->props |= BLE_HCI_LE_SET_EXT_ADV_PROP_CONNECTABLE;
    }
    if (params->scannable) {
        cmd->props |= BLE_HCI_LE_SET_EXT_ADV_PROP_SCANNABLE;
    }
    if (params->directed) {
        cmd->props |= BLE_HCI_LE_SET_EXT_ADV_PROP_DIRECTED;
        cmd->peer_addr_type = params->peer.type;
        memcpy(cmd->peer_addr, params->peer.val, BLE_DEV_ADDR_LEN);
    }
    if (params->high_duty_directed) {
        cmd->props |= BLE_HCI_LE_SET_EXT_ADV_PROP_HD_DIRECTED;
    }
    if (params->anonymous) {
        cmd->props |= BLE_HCI_LE_SET_EXT_ADV_PROP_ANON_ADV;
    }
    if (params->include_tx_power) {
        cmd->props |= BLE_HCI_LE_SET_EXT_ADV_PROP_INC_TX_PWR;
    }
    if (params->legacy_pdu) {
        cmd->props |= BLE_HCI_LE_SET_EXT_ADV_PROP_LEGACY;

        /* check right away if the applied configuration is valid before handing
         * the command to the controller to improve error reporting */
        switch (cmd->props) {
            case BLE_HCI_LE_SET_EXT_ADV_PROP_LEGACY_IND:
            case BLE_HCI_LE_SET_EXT_ADV_PROP_LEGACY_LD_DIR:
            case BLE_HCI_LE_SET_EXT_ADV_PROP_LEGACY_HD_DIR:
            case BLE_HCI_LE_SET_EXT_ADV_PROP_LEGACY_SCAN:
            case BLE_HCI_LE_SET_EXT_ADV_PROP_LEGACY_NONCONN:
                break;
            default:
                BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
                return BLE_HS_EINVAL;
        }
    }

    /* Fill optional fields if application did not specify them. */
    if (params->itvl_min == 0 && params->itvl_max == 0) {
        /* TODO for now limited to legacy values*/
        put_le24(cmd->pri_itvl_min, BLE_GAP_ADV_FAST_INTERVAL1_MIN);
        put_le24(cmd->pri_itvl_max, BLE_GAP_ADV_FAST_INTERVAL2_MAX);
    } else {
        put_le24(cmd->pri_itvl_min, params->itvl_min);
        put_le24(cmd->pri_itvl_max, params->itvl_max);
    }

    if (params->channel_map == 0) {
        cmd->pri_chan_map = BLE_GAP_ADV_DFLT_CHANNEL_MAP;
    } else {
        cmd->pri_chan_map = params->channel_map;
    }

    /* Zero is the default value for filter policy and high duty cycle */
    cmd->filter_policy = params->filter_policy;
    cmd->tx_power = params->tx_power;

    if (params->legacy_pdu) {
        cmd->pri_phy = BLE_HCI_LE_PHY_1M;
        cmd->sec_phy = BLE_HCI_LE_PHY_1M;
    } else {
        cmd->pri_phy = params->primary_phy;
        cmd->sec_phy = params->secondary_phy;
    }

    cmd->own_addr_type = params->own_addr_type;
    cmd->sec_max_skip = 0;
    cmd->sid = params->sid;
    cmd->scan_req_notif = params->scan_req_notif;

    return 0;
}

static int
ble_gap_ext_adv_params_tx_v1(uint8_t instance,
                             const struct ble_gap_ext_adv_params *params,
                             int8_t *selected_tx_power)
{
    struct ble_hci_le_set_ext_adv_params_cp cmd;
    struct ble_hci_le_set_ext_adv_params_rp rsp;
    int rc;

    memset(&cmd, 0, sizeof(cmd));

    rc = ble_gap_set_ext_adv_params(&cmd, instance, params, selected_tx_power);

    if (rc != 0) {
        return rc;
    }

    rc = ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                           BLE_HCI_OCF_LE_SET_EXT_ADV_PARAM),
                           &cmd, sizeof(cmd), &rsp, sizeof(rsp));

    if (rc != 0) {
        return rc;
    }

    if (selected_tx_power) {
        *selected_tx_power = rsp.tx_power;
    }

    return 0;

}

#if MYNEWT_VAL(BLE_EXT_ADV_V2)
static int
ble_gap_ext_adv_params_tx_v2(uint8_t instance,
                             const struct ble_gap_ext_adv_params *params,
                             int8_t *selected_tx_power)
{

    struct ble_hci_le_set_ext_adv_params_v2_cp cmd;
    struct ble_hci_le_set_ext_adv_params_rp rsp;
    int rc;

    memset(&cmd, 0, sizeof(cmd));

    rc = ble_gap_set_ext_adv_params(&(cmd.cmd), instance, params, selected_tx_power);

    if (rc != 0) {
        return rc;
    }

    cmd.pri_phy_opt = params->primary_phy_opt;
    cmd.sec_phy_opt = params->secondary_phy_opt;

    rc = ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                  BLE_HCI_OCF_LE_SET_EXT_ADV_PARAM_V2),
                           &cmd, sizeof(cmd), &rsp, sizeof(rsp));

    if (rc != 0) {
        return rc;
    }

    if (selected_tx_power) {
        *selected_tx_power = rsp.tx_power;
    }

    return 0;
}
#endif

static int
ble_gap_ext_adv_params_tx(uint8_t instance,
                          const struct ble_gap_ext_adv_params *params,
                          int8_t *selected_tx_power)
{
    int rc = 0;

#if MYNEWT_VAL(BLE_EXT_ADV_V2)
    struct ble_hs_hci_sup_cmd sup_cmd;
    sup_cmd = ble_hs_hci_get_hci_supported_cmd();

    /* Return Error if phy is non-zero and controller doesn't support V2 */
    if (!((sup_cmd.commands[46] & 0x04) != 0) &&
        (params->primary_phy_opt || params->secondary_phy_opt)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if ((sup_cmd.commands[46] & 0x04) != 0) {
        rc = ble_gap_ext_adv_params_tx_v2(instance, params, selected_tx_power);
        return rc;
    }
#endif

    rc = ble_gap_ext_adv_params_tx_v1(instance, params, selected_tx_power);

    return rc;
}

static int
ble_gap_ext_adv_params_validate(const struct ble_gap_ext_adv_params *params)
{
    if (!params) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (params->own_addr_type > BLE_HCI_ADV_OWN_ADDR_MAX) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (params->itvl_min &&
#if MYNEWT_VAL(BLE_HIGH_DUTY_ADV_ITVL)
       (params->itvl_min < 0x5)
#else
       (params->itvl_min < 0x20)
#endif
       ) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (params->itvl_max && params->itvl_max > 0xFFFFFF) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if ((params->itvl_min == 0) != (params->itvl_max == 0)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (params->itvl_max &&
#if MYNEWT_VAL(BLE_HIGH_DUTY_ADV_ITVL)
       (params->itvl_max < 0x5)
#else
       (params->itvl_max < 0x20)
#endif
       ) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (params->itvl_min && params->itvl_max &&
        params->itvl_min > params->itvl_max) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* Don't allow connectable advertising if we won't be able to allocate
     * a new connection.
     */
    if (params->connectable && !ble_hs_conn_can_alloc()) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
        return BLE_HS_ENOMEM;
    }

    if (params->legacy_pdu) {
        /* not allowed for legacy PDUs */
        if (params->anonymous || params->include_tx_power) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
    }

    if (params->directed) {
        if (params->scannable && params->connectable) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
    }

    if (!params->legacy_pdu) {
        /* not allowed for extended advertising PDUs */
        if (params->connectable && params->scannable) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }

        /* HD directed advertising allowed only for legacy PDUs */
        if (params->high_duty_directed) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
    }

    return 0;
}

int
ble_gap_ext_adv_configure(uint8_t instance,
                          const struct ble_gap_ext_adv_params *params,
                          int8_t *selected_tx_power,
                          ble_gap_event_fn *cb, void *cb_arg)
{
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    rc = ble_gap_ext_adv_params_validate(params);
    if (rc) {
        return rc;
    }

    ble_hs_lock();

#if NIMBLE_BLE_ADVERTISE || NIMBLE_BLE_CONNECT
    if (ble_gap_adv_active_instance(instance)) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
        return BLE_HS_EBUSY;
    }
#endif

    rc = ble_gap_ext_adv_params_tx(instance, params, selected_tx_power);
    if (rc) {
        ble_hs_unlock();
        return rc;
    }

    ble_gap_slave[instance].configured = 1;
    ble_gap_slave[instance].cb = cb;
    ble_gap_slave[instance].cb_arg = cb_arg;
#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    ble_adv_reattempt.instance = instance;
    ble_adv_reattempt.cb = cb;
    ble_adv_reattempt.cb_arg = cb_arg;
#endif
    ble_gap_slave[instance].our_addr_type = params->own_addr_type;

    ble_gap_slave[instance].connectable = params->connectable;
    ble_gap_slave[instance].scannable = params->scannable;
    ble_gap_slave[instance].directed = params->directed;
    ble_gap_slave[instance].high_duty_directed = params->high_duty_directed;
    ble_gap_slave[instance].legacy_pdu = params->legacy_pdu;

    ble_hs_unlock();
    return 0;
}

static int
ble_gap_ext_adv_set_addr_no_lock(uint8_t instance, const uint8_t *addr)
{
    struct ble_hci_le_set_adv_set_rnd_addr_cp cmd;
    int rc;

    cmd.adv_handle = instance;
    memcpy(cmd.addr, addr, BLE_DEV_ADDR_LEN);

    rc = ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                      BLE_HCI_OCF_LE_SET_ADV_SET_RND_ADDR),
                           &cmd, sizeof(cmd), NULL, 0);
    if (rc != 0) {
        return rc;
    }

    ble_gap_slave[instance].rnd_addr_set = 1;
    memcpy(ble_gap_slave[instance].rnd_addr, addr, 6);

    return 0;
}

int
ble_gap_ext_adv_set_addr(uint8_t instance, const ble_addr_t *addr)
{
    int rc;
    ble_addr_t invalid_non_rpa_addr, invalid_static_rand_addr;

    if (addr == NULL || instance >= BLE_ADV_INSTANCES || addr->type != BLE_ADDR_RANDOM) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    /*
       A static address is a 48-bit randomly generated address and shall meet the following requirements:
       The two most significant bits of the address shall be equal to 1
       All bits of the random part of the address shall not be equal to 1
       All bits of the random part of the address shall not be equal to 0
     */

    memset(&invalid_non_rpa_addr.val, 0xff, BLE_DEV_ADDR_LEN);
    memset(&invalid_static_rand_addr.val, 0x00, BLE_DEV_ADDR_LEN);

    if ((addr->val[5] & BLE_STATIC_RAND_ADDR_MASK) == BLE_STATIC_RAND_ADDR_MASK) {
        invalid_static_rand_addr.val[5] = invalid_static_rand_addr.val[5] | BLE_STATIC_RAND_ADDR_MASK;

        if (memcmp(invalid_non_rpa_addr.val, addr->val, BLE_DEV_ADDR_LEN) == 0 ||
            memcmp(invalid_static_rand_addr.val, addr->val, BLE_DEV_ADDR_LEN) == 0) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
    } else if ((addr->val[5] | BLE_NON_RPA_MASK) == BLE_NON_RPA_MASK) {
        invalid_non_rpa_addr.val[5] = invalid_non_rpa_addr.val[5] & BLE_NON_RPA_MASK;

        if (memcmp(invalid_non_rpa_addr.val, addr->val, BLE_DEV_ADDR_LEN) == 0 ||
            memcmp(invalid_static_rand_addr.val, addr->val, BLE_DEV_ADDR_LEN) == 0) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
    } else {
        BLE_HS_LOG(ERROR, "Invalid random address \n");
        return BLE_HS_EINVAL;
    }

    ble_hs_lock();
    rc = ble_gap_ext_adv_set_addr_no_lock(instance, addr->val);
    ble_hs_unlock();

    return rc;
}

int
ble_gap_ext_adv_start(uint8_t instance, int duration, int max_events)
{
    struct ble_hci_le_set_ext_adv_enable_cp *cmd;
    uint8_t buf[sizeof(*cmd) + sizeof(cmd->sets[0])];
    const uint8_t *rnd_addr;
    uint16_t opcode;
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (duration < 0 || duration > 0xFFFF) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (max_events < 0 || max_events > 0xFF) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_apply_deferred_pvcy_add();
#endif

    ble_hs_lock();
    if (!ble_gap_slave[instance].configured) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /*
     * If extended advertising is already enabled for this instance, allow
     * sending HCI_LE_Set_Extended_Advertising_Enable again. Per Core Spec
     * (Vol 4, Part E, 7.8.56), re-sending enable while enabled resets the
     * duration timer and event counter, and applies any random address changes.
     *
     * If some other GAP procedure is in progress, still reject with EALREADY.
     */
    if (ble_gap_slave[instance].op != BLE_GAP_OP_NULL &&
        ble_gap_slave[instance].op != BLE_GAP_OP_S_ADV) {
        ble_hs_unlock();
        return BLE_HS_EALREADY;
    }

    /* HD directed duration shall not be 0 or larger than >1.28s */
    if (ble_gap_slave[instance].high_duty_directed &&
            ((duration == 0) || (duration > 128)) ) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* verify own address type if random address for instance wasn't explicitly
     * set
     */
    switch (ble_gap_slave[instance].our_addr_type) {
    case BLE_OWN_ADDR_RANDOM:
    case BLE_OWN_ADDR_RPA_RANDOM_DEFAULT:
        if (ble_gap_slave[instance].rnd_addr_set) {
            break;
        }
    /* fall through */
    case BLE_OWN_ADDR_PUBLIC:
    case BLE_OWN_ADDR_RPA_PUBLIC_DEFAULT:
    default:
        rc = ble_hs_id_use_addr(ble_gap_slave[instance].our_addr_type);
        if (rc) {
            ble_hs_unlock();
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
        break;
    }

    BLE_HS_LOG(INFO, "GAP procedure initiated: extended advertise; instance=%u\n", instance);

    /* fallback to ID static random address if using random address and instance
     * wasn't configured with own address
     */
    if (!ble_gap_slave[instance].rnd_addr_set) {
        switch (ble_gap_slave[instance].our_addr_type) {
        case BLE_OWN_ADDR_RANDOM:
        case BLE_OWN_ADDR_RPA_RANDOM_DEFAULT:
            rc = ble_hs_id_addr(BLE_ADDR_RANDOM, &rnd_addr, NULL);
            if (rc != 0) {
                ble_hs_unlock();
                return rc;
            }

            rc = ble_gap_ext_adv_set_addr_no_lock(instance, rnd_addr);
            if (rc != 0) {
                ble_hs_unlock();
                return rc;
            }
            break;
        default:
            break;
        }
    }

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    ble_adv_reattempt.type = 1;
    ble_adv_reattempt.instance = instance;
    ble_adv_reattempt.duration = duration;
    ble_adv_reattempt.max_events = max_events;
#endif

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_EXT_ADV_ENABLE);

    cmd = (void *) buf;

    cmd->enable = 0x01;
    cmd->num_sets = 1;

    cmd->sets[0].adv_handle = instance;
    cmd->sets[0].duration = htole16(duration);
    cmd->sets[0].max_events = max_events;

    rc = ble_hs_hci_cmd_tx(opcode, cmd, sizeof(buf), NULL, 0);
    if (rc != 0) {
        ble_hs_unlock();
        return rc;
    }

    ble_gap_slave[instance].op = BLE_GAP_OP_S_ADV;

    ble_hs_unlock();
    return 0;
}

static int
ble_gap_ext_adv_stop_no_lock(uint8_t instance)
{
    struct ble_hci_le_set_ext_adv_enable_cp *cmd;
    uint8_t buf[sizeof(*cmd) + sizeof(cmd->sets[0])];
    uint16_t opcode;
#if NIMBLE_BLE_ADVERTISE || NIMBLE_BLE_CONNECT
    bool active;
#endif
    int rc;

    if (!ble_gap_slave[instance].configured) {
        return BLE_HS_EINVAL;
    }

#if NIMBLE_BLE_ADVERTISE || NIMBLE_BLE_CONNECT
    active = ble_gap_adv_active_instance(instance);
#endif

    BLE_HS_LOG(INFO, "GAP procedure initiated: stop extended advertising.\n");

    cmd = (void *) buf;

    cmd->enable = 0x00;
    cmd->num_sets = 1;
    cmd->sets[0].adv_handle = instance;
    cmd->sets[0].duration = 0x0000;
    cmd->sets[0].max_events = 0x00;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_EXT_ADV_ENABLE);

    rc = ble_hs_hci_cmd_tx(opcode, cmd, sizeof(buf), NULL, 0);
    if (rc != 0) {
        return rc;
    }

    ble_gap_slave[instance].op = BLE_GAP_OP_NULL;

#if NIMBLE_BLE_ADVERTISE || NIMBLE_BLE_CONNECT
    if (!active) {
        return BLE_HS_EALREADY;
    } else {
        return 0;
    }
#endif

    return 0;
}

int
ble_gap_ext_adv_stop(uint8_t instance)
{
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    ble_hs_lock();
    rc = ble_gap_ext_adv_stop_no_lock(instance);
    ble_hs_unlock();

    return rc;
}


static int
ble_gap_ext_adv_set_data_validate(uint8_t instance, struct os_mbuf *data)
{
    uint16_t len;

    if (data == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    len = OS_MBUF_PKTLEN(data);

    if (!ble_gap_slave[instance].configured) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* not allowed with directed advertising for legacy*/
    if (ble_gap_slave[instance].legacy_pdu && ble_gap_slave[instance].directed) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* always allowed with legacy PDU but limited to legacy length */
    if (ble_gap_slave[instance].legacy_pdu) {
        if (len > BLE_HS_ADV_MAX_SZ) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }

        return 0;
    }

    if (len > MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* if already advertising, data must fit in single HCI command
     * as per BT 5.0 Vol 2, Part E, 7.8.54. Don't bother Controller with such
     * a request.
     */
    if (ble_gap_slave[instance].op == BLE_GAP_OP_S_ADV) {
        if (len > min(MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE), 251)) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
    }

    /* not allowed with scannable advertising */
    if (ble_gap_slave[instance].scannable) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    return 0;
}

static int
ble_gap_ext_adv_set(uint8_t instance, uint16_t opcode, struct os_mbuf **data)
{
    if (data == NULL || *data == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* in that case we always fit all data in single HCI command */
#if MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE) <= BLE_HCI_MAX_EXT_ADV_DATA_LEN
#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    static uint8_t ext_buf[sizeof(struct ble_hci_le_set_ext_adv_data_cp) + \
                       MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE)];
#endif /*MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC) */
    struct ble_hci_le_set_ext_adv_data_cp *cmd = (void *)ext_buf;
    uint16_t len = OS_MBUF_PKTLEN(*data);

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, opcode);
    cmd->adv_handle = instance;
    cmd->operation = BLE_HCI_LE_SET_DATA_OPER_COMPLETE;
    cmd->fragment_pref = 0;
    cmd->adv_data_len = len;
    os_mbuf_copydata(*data, 0, len, cmd->adv_data);

    os_mbuf_adj(*data, len);
    *data = os_mbuf_trim_front(*data);

    return ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + cmd->adv_data_len,
                             NULL, 0);
#else
#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    static uint8_t ext_buf[sizeof(struct ble_hci_le_set_ext_adv_data_cp) + \
                       BLE_HCI_MAX_EXT_ADV_DATA_LEN];
#endif /*MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC) */
    struct ble_hci_le_set_ext_adv_data_cp *cmd = (void *)ext_buf;
    uint16_t len = OS_MBUF_PKTLEN(*data);
    uint8_t op;
    int rc;

    opcode =  BLE_HCI_OP(BLE_HCI_OGF_LE, opcode);

    cmd->adv_handle = instance;

    /* complete data */
    if (len <= BLE_HCI_MAX_EXT_ADV_DATA_LEN) {
        cmd->operation = BLE_HCI_LE_SET_DATA_OPER_COMPLETE;
        cmd->fragment_pref = 0;
        cmd->adv_data_len = len;
        os_mbuf_copydata(*data, 0, len, cmd->adv_data);

        os_mbuf_adj(*data, len);
        *data = os_mbuf_trim_front(*data);

        rc = ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + cmd->adv_data_len,
                                 NULL, 0);
        goto done;
    }

    /* first fragment  */
    op = BLE_HCI_LE_SET_DATA_OPER_FIRST;

    do {
        cmd->operation = op;
        cmd->fragment_pref = 0;
        cmd->adv_data_len = BLE_HCI_MAX_EXT_ADV_DATA_LEN;
        os_mbuf_copydata(*data, 0, BLE_HCI_MAX_EXT_ADV_DATA_LEN, cmd->adv_data);

        os_mbuf_adj(*data, BLE_HCI_MAX_EXT_ADV_DATA_LEN);
        *data = os_mbuf_trim_front(*data);

        rc = ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + cmd->adv_data_len,
                               NULL, 0);
        if (rc) {
            goto done;
        }

        len -= BLE_HCI_MAX_EXT_ADV_DATA_LEN;
        op = BLE_HCI_LE_SET_DATA_OPER_INT;
    } while (len > BLE_HCI_MAX_EXT_ADV_DATA_LEN);

    /* last fragment */
    cmd->operation = BLE_HCI_LE_SET_DATA_OPER_LAST;
    cmd->fragment_pref = 0;
    cmd->adv_data_len = len;
    os_mbuf_copydata(*data, 0, len, cmd->adv_data);

    os_mbuf_adj(*data, len);
    *data = os_mbuf_trim_front(*data);

    rc = ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + cmd->adv_data_len,
                             NULL, 0);
    goto done;
done:
    return rc;
#endif
}

int
ble_gap_ext_adv_set_data(uint8_t instance, struct os_mbuf *data)
{
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        rc = BLE_HS_EINVAL;
        goto done;
    }

    if (!ble_hs_is_enabled()) {
        rc = BLE_HS_EDISABLED;
        goto done;
    }

    ble_hs_lock();
    rc = ble_gap_ext_adv_set_data_validate(instance, data);
    if (rc != 0) {
        ble_hs_unlock();
        goto done;
    }

    rc = ble_gap_ext_adv_set(instance, BLE_HCI_OCF_LE_SET_EXT_ADV_DATA, &data);

    ble_hs_unlock();

done:
    os_mbuf_free_chain(data);
    data = NULL;

    return rc;
}

static int
ble_gap_ext_adv_rsp_set_validate(uint8_t instance,  struct os_mbuf *data)
{
    uint16_t len;

    if (data != NULL) {
        len = OS_MBUF_PKTLEN(data);
    } else {
        len = 0;
    }

    if (!ble_gap_slave[instance].configured) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* not allowed with directed advertising */
    if (ble_gap_slave[instance].directed && ble_gap_slave[instance].connectable) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* only allowed with scannable advertising */
    if (!ble_gap_slave[instance].scannable) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* with legacy PDU limited to legacy length */
    if (ble_gap_slave[instance].legacy_pdu) {
        if (len > BLE_HS_ADV_MAX_SZ) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }

        return 0;
    }

    /* if already advertising, data must fit in single HCI command
     * as per BT 5.0 Vol 2, Part E, 7.8.55. Don't bother Controller with such
     * a request.
     */
    if (ble_gap_slave[instance].op == BLE_GAP_OP_S_ADV) {
        if (len > min(MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE), 251)) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
    }

    return 0;
}

int
ble_gap_ext_adv_rsp_set_data(uint8_t instance, struct os_mbuf *data)
{
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        rc = BLE_HS_EINVAL;
        goto done;
    }

    if (!ble_hs_is_enabled()) {
        rc = BLE_HS_EDISABLED;
        goto done;
    }

    ble_hs_lock();
    rc = ble_gap_ext_adv_rsp_set_validate(instance, data);
    if (rc != 0) {
        ble_hs_unlock();
        goto done;
    }

    rc = ble_gap_ext_adv_set(instance, BLE_HCI_OCF_LE_SET_EXT_SCAN_RSP_DATA,
                             &data);

    ble_hs_unlock();

done:
    os_mbuf_free_chain(data);
    return rc;
}

int
ble_gap_ext_adv_remove(uint8_t instance)
{
    struct ble_hci_le_remove_adv_set_cp cmd;
    uint16_t opcode;
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();
    if (!ble_gap_slave[instance].configured) {
        ble_hs_unlock();
        return BLE_HS_EALREADY;
    }

    if (ble_gap_slave[instance].op == BLE_GAP_OP_S_ADV) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
        return BLE_HS_EBUSY;
    }

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
    if (ble_gap_slave[instance].periodic_op == BLE_GAP_OP_S_PERIODIC_ADV) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
        return BLE_HS_EBUSY;
    }
#endif

    cmd.adv_handle = instance;
    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_REMOVE_ADV_SET);

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
    if (rc != 0) {
        ble_hs_unlock();
        return rc;
    }

    memset(&ble_gap_slave[instance], 0, sizeof(struct ble_gap_slave_state));
    ble_hs_unlock();

    return 0;
}

int
ble_gap_ext_adv_clear(void)
{
    int rc;
    uint8_t instance;
    uint16_t opcode;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    for (instance = 0; instance < BLE_ADV_INSTANCES; instance++) {
        /* If there is an active instance or periodic adv instance,
         * Don't send the command
         * */
        if (ble_gap_slave[instance].op == BLE_GAP_OP_S_ADV) {
            ble_hs_unlock();
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
            return BLE_HS_EBUSY;
        }

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
        if (ble_gap_slave[instance].periodic_op == BLE_GAP_OP_S_PERIODIC_ADV) {
            ble_hs_unlock();
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
            return BLE_HS_EBUSY;
        }
#endif
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_CLEAR_ADV_SETS);

    rc = ble_hs_hci_cmd_tx(opcode, NULL, 0, NULL, 0);
    if (rc != 0) {
        ble_hs_unlock();
        return rc;
    }

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    memset(ble_gap_slave, 0, BLE_ADV_INSTANCES * sizeof(struct ble_gap_slave_state));
#else
    memset(ble_gap_slave, 0, sizeof(ble_gap_slave));
#endif

    ble_hs_unlock();

    return 0;
}

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
static int
ble_gap_periodic_adv_params_tx(uint8_t instance,
                               const struct ble_gap_periodic_adv_params *params)

{
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    struct ble_hci_le_set_periodic_adv_params_v2 cmd;
#else
    struct ble_hci_le_set_periodic_adv_params_cp cmd;
#endif
    uint16_t opcode;

    cmd.adv_handle = instance;

    /* Fill optional fields if application did not specify them. */
    if (params->itvl_min == 0 && params->itvl_max == 0) {
        cmd.min_itvl = BLE_GAP_PERIODIC_ITVL_MS(30);
        cmd.max_itvl = BLE_GAP_PERIODIC_ITVL_MS(60);

    } else {
        cmd.min_itvl = htole16(params->itvl_min);
        cmd.max_itvl = htole16(params->itvl_max);
    }

    if (params->include_tx_power) {
        cmd.props = BLE_HCI_LE_SET_PERIODIC_ADV_PROP_INC_TX_PWR;
    } else {
        cmd.props = 0;
    }

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    cmd.num_subevents = params->num_subevents;
    cmd.subevent_interval = params->subevent_interval;
    cmd.response_slot_delay = params->response_slot_delay;
    cmd.response_slot_spacing = params->response_slot_spacing;
    cmd.num_response_slots = params->num_response_slots;
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_PARAMS_V2);
#else
    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_PARAMS);
#endif
    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}

static int
ble_gap_periodic_adv_params_validate(
        const struct ble_gap_periodic_adv_params *params)
{
    if (!params) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if ((params->itvl_min && params->itvl_min < 6) ||
        (params->itvl_max && params->itvl_max < 6)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (params->itvl_min && params->itvl_max && params->itvl_min > params->itvl_max) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if ((params->itvl_min == 0) != (params->itvl_max == 0)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    return 0;
}

int
ble_gap_periodic_adv_configure(uint8_t instance,
        const struct ble_gap_periodic_adv_params *params)
{
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    rc = ble_gap_periodic_adv_params_validate(params);
    if (rc) {
       return rc;
    }

    ble_hs_lock();

    /* The corresponding extended advertising instance should be configured */
    if (!ble_gap_slave[instance].configured) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* Periodic advertising shall not be configured while it is already
     * running.
     * Bluetooth Core Specification, Section 7.8.61
     */
    if (ble_gap_slave[instance].periodic_op == BLE_GAP_OP_S_PERIODIC_ADV) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
        return BLE_HS_EBUSY;
    }

    rc = ble_gap_periodic_adv_params_tx(instance, params);
    if (rc) {
        ble_hs_unlock();
        return rc;
    }

    ble_gap_slave[instance].periodic_configured = 1;

    ble_hs_unlock();

    return 0;
}

#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
int
ble_gap_periodic_adv_start(uint8_t instance, const struct ble_gap_periodic_adv_start_params *params)
#else
int
ble_gap_periodic_adv_start(uint8_t instance)
#endif
{
    struct ble_hci_le_set_periodic_adv_enable_cp cmd;
    uint16_t opcode;
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    /* Periodic advertising cannot start unless it is configured before */
    if (!ble_gap_slave[instance].periodic_configured) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_ENABLE);

    cmd.enable = 0x01;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
    if (params && params->include_adi) {
        SET_BIT(cmd.enable, 1);
    }
#endif
    cmd.adv_handle = instance;

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
    if (rc != 0) {
        ble_hs_unlock();
        return rc;
    }

    ble_gap_slave[instance].periodic_op = BLE_GAP_OP_S_PERIODIC_ADV;

    ble_hs_unlock();
    return 0;
}

#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
static int
ble_gap_periodic_adv_update_did(uint8_t instance)
{
    static uint8_t buf[sizeof(struct ble_hci_le_set_periodic_adv_data_cp)];
    struct ble_hci_le_set_periodic_adv_data_cp *cmd = (void *) buf;
    uint16_t opcode;

    memset(buf, 0, sizeof(buf));

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_DATA);

    cmd->adv_handle = instance;
    cmd->operation = BLE_HCI_LE_SET_DATA_OPER_UNCHANGED;
    cmd->adv_data_len = 0;
    return ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + cmd->adv_data_len,
                             NULL, 0);
}
#endif

static int
ble_gap_periodic_adv_set(uint8_t instance, struct os_mbuf **data)
{
    /* In that case we always fit all data in single HCI command */
#if MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE) <= BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN
#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    static uint8_t per_buf[sizeof(struct ble_hci_le_set_periodic_adv_data_cp) +
                       MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE)];
#endif /*MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC) */
    struct ble_hci_le_set_periodic_adv_data_cp *cmd = (void *) per_buf;
    uint16_t len = 0;
    uint16_t opcode;

    if (*data)
        len = OS_MBUF_PKTLEN(*data);

    if (len > MYNEWT_VAL(BLE_EXT_ADV_MAX_SIZE)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_DATA);

    cmd->adv_handle = instance;
    cmd->operation = BLE_HCI_LE_SET_DATA_OPER_COMPLETE;
    cmd->adv_data_len = len;

    if (len) {
        os_mbuf_copydata(*data, 0, len, cmd->adv_data);

        os_mbuf_adj(*data, len);
        *data = os_mbuf_trim_front(*data);
    }

    return ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + cmd->adv_data_len,
                             NULL, 0);
#else
#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    static uint8_t per_buf[sizeof(struct ble_hci_le_set_periodic_adv_data_cp) +
                       BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN];
#endif /*MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC) */
    struct ble_hci_le_set_periodic_adv_data_cp *cmd = (void *) per_buf;
    uint16_t len = 0;
    uint16_t opcode;
    uint8_t op;
    int rc;

    if (*data)
        len = OS_MBUF_PKTLEN(*data);

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_DATA);
    cmd->adv_handle = instance;

    /* Complete data */
    if (len <= BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN) {
        cmd->operation = BLE_HCI_LE_SET_DATA_OPER_COMPLETE;
        cmd->adv_data_len = len;

        if (len) {
            os_mbuf_copydata(*data, 0, len, cmd->adv_data);

            os_mbuf_adj(*data, len);
            *data = os_mbuf_trim_front(*data);
        }

        rc = ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + cmd->adv_data_len,
                                 NULL, 0);
        goto done;
    }

    /* If the periodic advertising is already enabled, the periodic advertising
     * the op code shall be nothing but 0x03
     * Bluetooth Core Specification, section 7.8.62
     */
    if (ble_gap_slave[instance].periodic_op == BLE_GAP_OP_S_PERIODIC_ADV) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* First fragment  */
    op = BLE_HCI_LE_SET_DATA_OPER_FIRST;

    do{
        cmd->operation = op;
        cmd->adv_data_len = BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN;
        os_mbuf_copydata(*data, 0, BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN,
                         cmd->adv_data);

        os_mbuf_adj(*data, BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN);
        *data = os_mbuf_trim_front(*data);

        rc = ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + cmd->adv_data_len,
                               NULL, 0);
        if (rc) {
            goto done;
        }

        len -= BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN;
        op = BLE_HCI_LE_SET_DATA_OPER_INT;
    } while (len > BLE_HCI_MAX_PERIODIC_ADV_DATA_LEN);

    /* Last fragment */
    cmd->operation = BLE_HCI_LE_SET_DATA_OPER_LAST;
    cmd->adv_data_len = len;
    os_mbuf_copydata(*data, 0, len, cmd->adv_data);

    os_mbuf_adj(*data, len);
    *data = os_mbuf_trim_front(*data);

    rc = ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + cmd->adv_data_len,
                             NULL, 0);
    goto done;
done:
    return rc;
#endif
}

static int
ble_gap_periodic_adv_set_data_validate(uint8_t instance,
                                       struct os_mbuf *data)
{
    /* The corresponding extended advertising instance should be configured */
    if (!ble_gap_slave[instance].configured) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (ble_gap_slave[instance].legacy_pdu) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* One more check states that if the periodic advertising is already
     * enabled, the operation shall be 0x03 (Complete).
     * This check is handled during sending the data to the controller, as the
     * length checks are already checked there, so this saves duplicate code
     */

    return 0;
}

#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
int
ble_gap_periodic_adv_set_data(uint8_t instance,
                              struct os_mbuf *data,
                              struct ble_gap_periodic_adv_set_data_params *params)
#else
int ble_gap_periodic_adv_set_data(uint8_t instance, struct os_mbuf *data)
#endif
{
    int rc;
    if (instance >= BLE_ADV_INSTANCES) {
        rc = BLE_HS_EINVAL;
        goto done;
    }

    if (!ble_hs_is_enabled()) {
        rc = BLE_HS_EDISABLED;
        goto done;
    }

#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
    /* update_did and data cannot be set at the same time */
    if (params && params->update_did && data) {
        rc = BLE_HS_EINVAL;
        goto done;
    }
#endif

    ble_hs_lock();

    rc = ble_gap_periodic_adv_set_data_validate(instance, data);
    if (rc != 0) {
        ble_hs_unlock();
        goto done;
    }

#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
    if (params && params->update_did) {
        rc = ble_gap_periodic_adv_update_did(instance);
    }
    else {
        rc = ble_gap_periodic_adv_set(instance, &data);
    }
#else
    rc = ble_gap_periodic_adv_set(instance, &data);
#endif

    ble_hs_unlock();

done:
    os_mbuf_free_chain(data);
    return rc;
}

static int
ble_gap_periodic_adv_stop_no_lock(uint8_t instance)
{
    struct ble_hci_le_set_periodic_adv_enable_cp cmd;
    uint16_t opcode;
    int rc;

    if (!ble_gap_slave[instance].periodic_configured) {
        return BLE_HS_EINVAL;
    }

    if (ble_gap_slave[instance].periodic_op != BLE_GAP_OP_S_PERIODIC_ADV) {
        return BLE_HS_EALREADY;
    }

    cmd.enable = 0x00;
    cmd.adv_handle = instance;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_ENABLE);

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
    if (rc != 0) {
        return rc;
    }

    ble_gap_slave[instance].periodic_op = BLE_GAP_OP_NULL;

    return 0;
}

int
ble_gap_periodic_adv_stop(uint8_t instance)
{
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();
    rc = ble_gap_periodic_adv_stop_no_lock(instance);
    ble_hs_unlock();

    return rc;
}

void
ble_gap_npl_sync_lost(struct ble_npl_event *ev)
{
    struct ble_hs_periodic_sync *psync;
    struct ble_gap_event event;
    ble_gap_event_fn *cb;
    void *cb_arg;

    /* this psync is no longer on list so no lock needed */
    psync = ble_npl_event_get_arg(ev);
    cb = psync->cb;
    cb_arg = psync->cb_arg;

    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_PERIODIC_SYNC_LOST;
    event.periodic_sync_lost.sync_handle = psync->sync_handle;
    event.periodic_sync_lost.reason = BLE_HS_EDONE;

    /* ble_hs_periodic_sync_free() requires host lock. */
    ble_hs_lock();
    ble_hs_periodic_sync_free(psync);
    ble_hs_unlock();

    ble_gap_event_listener_call(&event);
    if (cb) {
        cb(&event, cb_arg);
    }
}

int
ble_gap_periodic_adv_sync_create(const ble_addr_t *addr, uint8_t adv_sid,
                                 const struct ble_gap_periodic_sync_params *params,
                                 ble_gap_event_fn *cb, void *cb_arg)
{
    struct ble_hci_le_periodic_adv_create_sync_cp cmd;
    struct ble_hs_periodic_sync *psync;
    uint16_t opcode;
    int rc;

    if (addr && (addr->type > BLE_ADDR_RANDOM)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }
    if (adv_sid > 0x0f) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }
    if (params == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }
    if ((params->skip > 0x1f3) || (params->sync_timeout > 0x4000) ||
            (params->sync_timeout < 0x0A)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    /* No sync can be created if another sync is still pending */
    if (ble_gap_sync.op == BLE_GAP_OP_SYNC) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
        return BLE_HS_EBUSY;
    }

    /* cannot create another sync if already synchronized */
    if (ble_hs_periodic_sync_find(addr, adv_sid)) {
        ble_hs_unlock();
        return BLE_HS_EALREADY;
    }

    /* preallocate sync element */
    psync = ble_hs_periodic_sync_alloc();
    if (!psync) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
        return BLE_HS_ENOMEM;
    }

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    ble_conn_reattempt.adv_sid = adv_sid;

    if (addr != NULL ) {
        memcpy(&ble_conn_reattempt.periodic_addr, addr, sizeof(ble_addr_t));
    }
    if (params != NULL ) {
        memcpy(&ble_conn_reattempt.periodic_params, params, sizeof(struct ble_gap_periodic_sync_params));
    }
    ble_conn_reattempt.cb = cb;
    ble_conn_reattempt.cb_arg = cb_arg;
#endif
    ble_npl_event_init(&psync->lost_ev, ble_gap_npl_sync_lost, psync);

    if (addr) {
        cmd.options = 0x00;
        cmd.peer_addr_type = addr->type;
        memcpy(cmd.peer_addr, addr->val, BLE_DEV_ADDR_LEN);
    } else {
        cmd.options = 0x01;
        cmd.peer_addr_type = BLE_ADDR_ANY->type;
        memcpy(cmd.peer_addr, BLE_ADDR_ANY->val, BLE_DEV_ADDR_LEN);
    }

#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
    /* LE Periodic Advertising Create Sync command */
    if (params->reports_disabled) {
        SET_BIT(cmd.options, 1);
    }
    if (params->filter_duplicates) {
        SET_BIT(cmd.options, 2);
    }
#endif
    cmd.sid = adv_sid;
    cmd.skip = params->skip;
    cmd.sync_timeout = htole16(params->sync_timeout);
#if MYNEWT_VAL(BLE_AOA_AOD)
    cmd.sync_cte_type = params->sync_cte_type;
#else
    cmd.sync_cte_type = 0x00;
#endif

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_PERIODIC_ADV_CREATE_SYNC);
    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
    if (!rc) {
        /* This shall be reset upon receiving sync_established event,
         * or if the sync is cancelled before receiving that event.
         */
        ble_gap_sync.op = BLE_GAP_OP_SYNC;
        ble_gap_sync.cb = cb;
        ble_gap_sync.cb_arg = cb_arg;
        ble_gap_sync.psync = psync;
    } else {
        ble_hs_periodic_sync_free(psync);
    }

    ble_hs_unlock();

    return rc;
}

int
ble_gap_periodic_adv_sync_create_cancel(void)
{
    uint16_t opcode;
    int rc = 0;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    if (ble_gap_sync.op != BLE_GAP_OP_SYNC) {
        ble_hs_unlock();
        return BLE_HS_EALREADY;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE,
                        BLE_HCI_OCF_LE_PERIODIC_ADV_CREATE_SYNC_CANCEL);

    rc = ble_hs_hci_cmd_tx(opcode, NULL, 0, NULL, 0);

    ble_hs_unlock();

    return rc;
}

int
ble_gap_periodic_adv_sync_terminate(uint16_t sync_handle)
{
    struct ble_hci_le_periodic_adv_term_sync_cp cmd;
    struct ble_hs_periodic_sync *psync;
    uint16_t opcode;
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    if (ble_gap_sync.op == BLE_GAP_OP_SYNC) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
        return BLE_HS_EBUSY;
    }

    /* The handle must be in the list. If it doesn't exist, it means
     * that the sync may have been lost at the same moment in which
     * the app wants to terminate that sync handle
     */
    psync = ble_hs_periodic_sync_find_by_handle(sync_handle);
    if (!psync) {
        /* Sync already terminated.*/
        ble_hs_unlock();
        return BLE_HS_ENOTCONN;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_PERIODIC_ADV_TERM_SYNC);

    cmd.sync_handle = htole16(sync_handle);

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
    if (rc == 0) {
        /* Remove the handle from the list */
        ble_hs_periodic_sync_remove(psync);

        /* send sync_lost event, this is to mimic connection behavior and thus
         * simplify application error handling
         */
        ble_npl_eventq_put(ble_hs_evq_get(), &psync->lost_ev);
    }

    ble_hs_unlock();

    return rc;
}
#if MYNEWT_VAL(BLE_PERIODIC_ADV_SYNC_TRANSFER)
/* LE Set Periodic Advertising Receive Enable command */
#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
int
ble_gap_periodic_adv_sync_reporting(uint16_t sync_handle,
                                    bool enable,
                                    const struct ble_gap_periodic_adv_sync_reporting_params *params)
#else
int
ble_gap_periodic_adv_sync_reporting(uint16_t sync_handle, bool enable)
#endif
{
    struct ble_hci_le_periodic_adv_receive_enable_cp cmd;
    struct ble_hs_periodic_sync *psync;
    uint16_t opcode;
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    if (ble_gap_sync.op == BLE_GAP_OP_SYNC) {
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
        return BLE_HS_EBUSY;
    }

    psync = ble_hs_periodic_sync_find_by_handle(sync_handle);
    if (!psync) {
        ble_hs_unlock();
        return BLE_HS_ENOTCONN;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_PERIODIC_ADV_RECEIVE_ENABLE);

    cmd.sync_handle = htole16(sync_handle);
    cmd.enable = enable ? 0x01 : 0x00;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
    if (params && params->filter_duplicates) {
        SET_BIT(cmd.enable, 1);
    }
#endif

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);

    ble_hs_unlock();

    return rc;
}

int
ble_gap_periodic_adv_sync_transfer(uint16_t sync_handle, uint16_t conn_handle,
                                   uint16_t service_data)
{
    struct ble_hci_le_periodic_adv_sync_transfer_cp cmd;
    struct ble_hci_le_periodic_adv_sync_transfer_rp rsp;
    struct ble_hs_periodic_sync *psync;
    struct ble_hs_conn *conn;
    uint16_t opcode;
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    conn = ble_hs_conn_find(conn_handle);
    if (!conn) {
        ble_hs_unlock();
        return BLE_HS_ENOTCONN;
    }

    psync = ble_hs_periodic_sync_find_by_handle(sync_handle);
    if (!psync) {
        ble_hs_unlock();
        return BLE_HS_ENOTCONN;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_PERIODIC_ADV_SYNC_TRANSFER);

    cmd.conn_handle = htole16(conn_handle);
    cmd.sync_handle = htole16(sync_handle);
    cmd.service_data = htole16(service_data);

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), &rsp, sizeof(rsp));
    if (!rc) {
        BLE_HS_DBG_ASSERT(le16toh(rsp.conn_handle) == conn_handle);
    }

    ble_hs_unlock();

    return rc;
}

int
ble_gap_periodic_adv_sync_set_info(uint8_t instance, uint16_t conn_handle,
                                   uint16_t service_data)
{
    struct ble_hci_le_periodic_adv_set_info_transfer_cp cmd;
    struct ble_hci_le_periodic_adv_set_info_transfer_rp rsp;
    struct ble_hs_conn *conn;
    uint16_t opcode;
    int rc;

    if (instance >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();
    if (ble_gap_slave[instance].periodic_op != BLE_GAP_OP_S_PERIODIC_ADV) {
        /* periodic adv not enabled */
        ble_hs_unlock();
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    conn = ble_hs_conn_find(conn_handle);
    if (!conn) {
        ble_hs_unlock();
        return BLE_HS_ENOTCONN;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_PERIODIC_ADV_SET_INFO_TRANSFER);

    cmd.conn_handle = htole16(conn_handle);
    cmd.adv_handle = instance;
    cmd.service_data = htole16(service_data);

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), &rsp, sizeof(rsp));
    if (!rc) {
        BLE_HS_DBG_ASSERT(le16toh(rsp.conn_handle) == conn_handle);
    }

    ble_hs_unlock();

    return rc;
}

/* LE Set Periodic Advertising Sync Transfer Parameters command */
static int
periodic_adv_transfer_enable(uint16_t conn_handle,
                             const struct ble_gap_periodic_sync_params *params)
{
    struct ble_hci_le_periodic_adv_sync_transfer_params_cp cmd;
    struct ble_hci_le_periodic_adv_sync_transfer_params_rp rsp;
    uint16_t opcode;
    int rc;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_PERIODIC_ADV_SYNC_TRANSFER_PARAMS);

    memset(&cmd, 0, sizeof(cmd));
    cmd.conn_handle = htole16(conn_handle);

    if (params != NULL) {
#if MYNEWT_VAL(BLE_AOA_AOD)
        cmd.sync_cte_type = params->sync_cte_type;
#else
        cmd.sync_cte_type = 0x00;
#endif
        cmd.mode = params->reports_disabled ? 0x01 : 0x02;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
        if (!params->reports_disabled && params->filter_duplicates) {
            cmd.mode = 0x03;
        }
#endif

        cmd.skip = htole16(params->skip);
        cmd.sync_timeout = htole16(params->sync_timeout);
    } else {
        /* params == NULL: enable with reporting (mode=2) and minimum valid
         * sync_timeout per BT spec. Mode=0 would disable sync, contradicting
         * this function's enable semantics. */
        cmd.mode = 0x02;
        cmd.sync_timeout = htole16(0x000A);
    }

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), &rsp, sizeof(rsp));
    if (!rc) {
        BLE_HS_DBG_ASSERT(le16toh(rsp.conn_handle) == conn_handle);
    }

    return rc;
}

int
periodic_adv_set_default_sync_params(const struct ble_gap_periodic_sync_params *params)
{
    struct ble_hci_le_set_default_periodic_sync_transfer_params_cp cmd;
    uint16_t opcode;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_DEFAULT_SYNC_TRANSFER_PARAMS);

    memset(&cmd, 0, sizeof(cmd));

    if (params != NULL) {
#if MYNEWT_VAL(BLE_AOA_AOD)
        cmd.sync_cte_type = params->sync_cte_type;
#else
        cmd.sync_cte_type = 0x00;
#endif
        cmd.mode = params->reports_disabled ? 0x01 : 0x02;

#if MYNEWT_VAL(BLE_PERIODIC_ADV_ENH)
        if (!params->reports_disabled && params->filter_duplicates) {
            cmd.mode = 0x03;
        }
#endif

        cmd.skip = htole16(params->skip);
        cmd.sync_timeout = htole16(params->sync_timeout);
    }

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}

int
ble_gap_periodic_adv_sync_receive(uint16_t conn_handle,
                                  const struct ble_gap_periodic_sync_params *params,
                                  ble_gap_event_fn *cb, void *cb_arg)
{
    struct ble_hs_conn *conn;
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (params) {
        if ((params->skip > 0x1f3) || (params->sync_timeout > 0x4000) ||
                (params->sync_timeout < 0x0A)) {
            return BLE_HS_EINVAL;
        }
    }

    ble_hs_lock();

    conn = ble_hs_conn_find(conn_handle);
    if (!conn) {
        ble_hs_unlock();
        return BLE_HS_ENOTCONN;
    }

    if (params) {
        if (conn->psync) {
            ble_hs_unlock();
            return BLE_HS_EALREADY;
        }

        conn->psync = ble_hs_periodic_sync_alloc();
        if (!conn->psync) {
            ble_hs_unlock();
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_ENOMEM);
            return BLE_HS_ENOMEM;
        }

        rc = periodic_adv_transfer_enable(conn_handle, params);
        if (rc) {
            ble_hs_periodic_sync_free(conn->psync);
            conn->psync = NULL;
        } else {
            conn->psync->cb = cb;
            conn->psync->cb_arg = cb_arg;
            ble_npl_event_init(&conn->psync->lost_ev, ble_gap_npl_sync_lost,
                               conn->psync);
        }
    } else {
        if (!conn->psync) {
            ble_hs_unlock();
            return BLE_HS_EALREADY;
        }

        rc = periodic_adv_transfer_disable(conn_handle);
        if (!rc) {
            ble_hs_periodic_sync_free(conn->psync);
            conn->psync = NULL;
        }
    }

    ble_hs_unlock();

    return rc;
}
#endif

int
ble_gap_add_dev_to_periodic_adv_list(const ble_addr_t *peer_addr,
                                     uint8_t adv_sid)
{
    struct ble_hci_le_add_dev_to_periodic_adv_list_cp cmd;
    uint16_t opcode;

    if (peer_addr == NULL || (adv_sid > 0x0f)) {
        return BLE_HS_EINVAL;
    }

    if (peer_addr->type > BLE_ADDR_RANDOM_ID) {
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    /* Map identity address types to HCI-compliant values */
    if (peer_addr->type == BLE_ADDR_PUBLIC_ID) {
        cmd.peer_addr_type = BLE_ADDR_PUBLIC;
    } else if (peer_addr->type == BLE_ADDR_RANDOM_ID) {
        cmd.peer_addr_type = BLE_ADDR_RANDOM;
    } else {
        cmd.peer_addr_type = peer_addr->type;
    }
    memcpy(cmd.peer_addr, peer_addr->val, BLE_DEV_ADDR_LEN);
    cmd.sid = adv_sid;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE,
                        BLE_HCI_OCF_LE_ADD_DEV_TO_PERIODIC_ADV_LIST);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}

int
ble_gap_rem_dev_from_periodic_adv_list(const ble_addr_t *peer_addr, uint8_t adv_sid)
{
    struct ble_hci_le_rem_dev_from_periodic_adv_list_cp cmd;
    uint16_t opcode;

    if (peer_addr == NULL || (adv_sid > 0x0f)) {
        return BLE_HS_EINVAL;
    }

    if (peer_addr->type > BLE_ADDR_RANDOM_ID) {
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    /* Map identity address types to HCI-compliant values */
    if (peer_addr->type == BLE_ADDR_PUBLIC_ID) {
        cmd.peer_addr_type = BLE_ADDR_PUBLIC;
    } else if (peer_addr->type == BLE_ADDR_RANDOM_ID) {
        cmd.peer_addr_type = BLE_ADDR_RANDOM;
    } else {
        cmd.peer_addr_type = peer_addr->type;
    }
    memcpy(cmd.peer_addr, peer_addr->val, BLE_DEV_ADDR_LEN);
    cmd.sid = adv_sid;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE,
                        BLE_HCI_OCF_LE_REM_DEV_FROM_PERIODIC_ADV_LIST);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}

int
ble_gap_clear_periodic_adv_list(void)
{
    uint16_t opcode;
    int rc = 0;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_CLEAR_PERIODIC_ADV_LIST);

    rc = ble_hs_hci_cmd_tx(opcode, NULL, 0, NULL, 0);

    return rc;
}

int
ble_gap_read_periodic_adv_list_size(uint8_t *per_adv_list_size)
{
    struct ble_hci_le_rd_periodic_adv_list_size_rp rsp;
    uint16_t opcode;
    int rc = 0;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (per_adv_list_size == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_RD_PERIODIC_ADV_LIST_SIZE);

    rc = ble_hs_hci_cmd_tx(opcode, NULL, 0, &rsp, sizeof(rsp));
    if (rc != 0) {
        return rc;
    }

    *per_adv_list_size = rsp.list_size;

    return 0;
}
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
static int
ble_gap_calc_periodic_adv_data_size(uint8_t num_subevents,
                                    const struct ble_gap_set_periodic_adv_subev_data_params *params) {
    int len = 0;
    const struct ble_gap_set_periodic_adv_subev_data_params *param;
    uint8_t raw_subev_size = sizeof(struct periodic_adv_subevents);

    for(int i = 0; i < num_subevents; i++) {
        param = params + i;
        len += raw_subev_size;
        len += OS_MBUF_PKTLEN(param->data);
    }
    return len;
}

int
ble_gap_set_periodic_adv_subev_data(uint8_t instance, uint8_t num_subevents,
                                    const struct ble_gap_set_periodic_adv_subev_data_params *params)
{
    struct ble_hci_le_set_periodic_adv_subev_data_cp *cmd;
    struct periodic_adv_subevents *subevents;
    uint16_t cmd_len;

    if (num_subevents > 0 && params == NULL) {
        return BLE_HS_EINVAL;
    }

    cmd_len = ble_gap_calc_periodic_adv_data_size(num_subevents, params) + 2;
    uint16_t opcode;
    uint8_t buf_size;
    uint8_t param_size;
    uint8_t buf_offset;
    int rc;

    /* Check if we can set all of data in one hci command. */
    if (cmd_len >= 0xff) {
        buf_size = 0xff;
    } else {
        buf_size = cmd_len;
    }
    uint8_t buf[buf_size];

    if (instance >= BLE_ADV_INSTANCES) {
        rc = BLE_HS_EINVAL;
        goto done;
    }

    if (!ble_hs_is_enabled()) {
        rc = BLE_HS_EDISABLED;
        goto done;
    }

    ble_hs_lock();

    /* Periodic advertising cannot start unless it is configured before */
    if (!ble_gap_slave[instance].periodic_configured) {
        ble_hs_unlock();
        rc = BLE_HS_EINVAL;
        goto done;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_SUBEV_DATA);

    cmd = (void *) buf;
    param_size = sizeof(struct periodic_adv_subevents);

    subevents = cmd->subevents;
    cmd->adv_handle = instance;
    cmd->num_subevents = 0;
    buf_offset = 0;
    for (int i = 0; i < num_subevents; i++) {
        if (!params[i].data || OS_MBUF_PKTLEN(params[i].data) > UINT8_MAX) {
            ble_hs_unlock();
            rc = BLE_HS_EINVAL;
            goto done;
        }
        if ((2 + buf_offset + OS_MBUF_PKTLEN(params[i].data) + param_size) > buf_size) {
            if (!cmd->num_subevents) {
                ble_hs_unlock();
                rc = BLE_HS_EINVAL;
                goto done;
            } else {
                rc = ble_hs_hci_cmd_tx(opcode, cmd, buf_offset + 2, NULL, 0);
                if (rc != 0) {
                    ble_hs_unlock();
                    goto done;
                }
                subevents = cmd->subevents;
                cmd->num_subevents = 0;
                buf_offset = 0;
            }
        }
        buf_offset += OS_MBUF_PKTLEN(params[i].data) + param_size;
        subevents->subevent = params[i].subevent;
        subevents->response_slot_start = params[i].response_slot_start;
        subevents->response_slot_count = params[i].response_slot_count;
        cmd->num_subevents ++;
        rc = ble_hs_mbuf_to_flat(params[i].data, subevents->subevent_data,
                                 OS_MBUF_PKTLEN(params[i].data), NULL);
        if (rc != 0) {
            ble_hs_unlock();
            goto done;
        }
   	    subevents->subevent_data_length = OS_MBUF_PKTLEN(params[i].data);
        subevents = (struct periodic_adv_subevents *)(
                        (uintptr_t)subevents + sizeof(struct periodic_adv_subevents) +
                        OS_MBUF_PKTLEN(params[i].data));
   	}

    rc = ble_hs_hci_cmd_tx(opcode, cmd, buf_offset + 2, NULL, 0);
    if (rc != 0) {
        ble_hs_unlock();
        goto done;
    }

    ble_gap_slave[instance].periodic_op = BLE_GAP_OP_S_PERIODIC_ADV;

    ble_hs_unlock();

done:
    for (int i = 0; i < num_subevents; i++) {
        os_mbuf_free_chain(params[i].data);
    }
    return rc;
}

int ble_gap_periodic_adv_set_response_data(uint16_t sync_handle,
				    struct ble_gap_periodic_adv_response_params *param,
				    struct os_mbuf *data)
{
    if (param == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    struct ble_hci_le_set_periodic_adv_response_data *cmd;
    uint16_t opcode;
    int len = sizeof(*cmd);
    int data_len = 0;
    if (data) {
        data_len = OS_MBUF_PKTLEN(data);
    }

    if (len + data_len > 255) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    uint8_t buf[len + data_len];

    //!TODO: Check if we can set all of data in one hci command.

    cmd = (void *) buf;

	(void)memset(cmd, 0, sizeof(*cmd));
	put_le16(&cmd->sync_handle, sync_handle);
	put_le16(&cmd->request_event, param->request_event);
	cmd->request_subevent = param->request_subevent;
	cmd->response_subevent = param->response_subevent;
	cmd->response_slot = param->response_slot;
	cmd->response_data_length = data_len;
    if (data_len) {
        ble_hs_mbuf_to_flat(data, cmd->response_data, data_len, NULL);
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_RESPONSE_DATA);

    return ble_hs_hci_cmd_tx(opcode, cmd, len + data_len, NULL, 0);
}

int ble_gap_periodic_adv_sync_subev(uint16_t sync_handle, uint8_t include_tx_power,
                                    uint8_t num_subevents, uint8_t *subevents)
{
    struct ble_hci_le_set_periodic_adv_sync_subevent *cmd;
    struct ble_hci_le_set_periodic_adv_sync_subevent_rp rsp;
    struct ble_hs_periodic_sync *psync;
    uint16_t opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PERIODIC_ADV_SYNC_SUBEVENT);
    int rc;

    if (num_subevents > 0 && subevents == NULL) {
        return BLE_HS_EINVAL;
    }

    if (num_subevents == 0 || num_subevents > 128) {
        return BLE_HS_EINVAL;
    }

    uint8_t cmd_buf[sizeof(struct ble_hci_le_set_periodic_adv_sync_subevent) + num_subevents];

    ble_hs_lock();
    psync = ble_hs_periodic_sync_find_by_handle(sync_handle);
    ble_hs_unlock();

    if (!psync) {
        return BLE_HS_ENOTCONN;
    }

    cmd = (void *)cmd_buf;

    put_le16(&cmd->sync_handle, sync_handle);
    put_le16(&cmd->periodic_adv_properties, (uint16_t)(include_tx_power << 6));
    cmd->num_subevents = num_subevents;
    memcpy(cmd->subevents, subevents, num_subevents);

    rc = ble_hs_hci_cmd_tx(opcode, cmd, sizeof(*cmd) + num_subevents, &rsp, sizeof(rsp));
    if (!rc) {
        BLE_HS_DBG_ASSERT(le16toh(rsp.sync_handle) == sync_handle);
    }
    return rc;
}
#endif
#endif

/*****************************************************************************
 * $discovery procedures                                                     *
 *****************************************************************************/

#if MYNEWT_VAL(BLE_EXT_ADV) && NIMBLE_BLE_SCAN
static int
ble_gap_ext_disc_tx_params(uint8_t own_addr_type, uint8_t filter_policy,
                       const struct ble_hs_hci_ext_scan_param *uncoded_params,
                       const struct ble_hs_hci_ext_scan_param *coded_params)
{
    struct ble_hci_le_set_ext_scan_params_cp *cmd;
    struct scan_params *params;
    uint8_t buf[sizeof(*cmd) + 2 * sizeof(*params)];
    uint8_t len = sizeof(*cmd);

    /* Check own addr type */
    if (own_addr_type > BLE_HCI_ADV_OWN_ADDR_MAX) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    /* Check scanner filter policy */
    if (filter_policy > BLE_HCI_SCAN_FILT_MAX) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    cmd = (void *) buf;
    params = cmd->scans;

    cmd->filter_policy = filter_policy;
    cmd->own_addr_type = own_addr_type;
    cmd->phys = 0;

    if (uncoded_params) {
        cmd->phys |= BLE_HCI_LE_PHY_1M_PREF_MASK;

        params->type = uncoded_params->scan_type;
        params->itvl = htole16(uncoded_params->scan_itvl);
        params->window = htole16(uncoded_params->scan_window);

        len += sizeof(*params);
        params++;
    }

    if (coded_params) {
        cmd->phys |= BLE_HCI_LE_PHY_CODED_PREF_MASK;

        params->type = coded_params->scan_type;
        params->itvl = htole16(coded_params->scan_itvl);
        params->window = htole16(coded_params->scan_window);

        len += sizeof(*params);
        params++;
    }

    if (!cmd->phys) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_SET_EXT_SCAN_PARAM),
                             cmd, len, NULL, 0);
}

static int
ble_gap_ext_disc_enable_tx(uint8_t enable, uint8_t filter_duplicates,
                           uint16_t duration, uint16_t period)
{
    struct ble_hci_le_set_ext_scan_enable_cp cmd;

    cmd.enable = enable;
    cmd.filter_dup = filter_duplicates;
    cmd.duration = htole16(duration);
    cmd.period = htole16(period);

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_SET_EXT_SCAN_ENABLE),
                             &cmd, sizeof(cmd), NULL, 0);
}
#endif

#if MYNEWT_VAL(BLE_AOA_AOD)
int
ble_gap_set_connless_cte_transmit_params(uint8_t instance, const struct ble_gap_periodic_adv_cte_params *params)
{
    if (params == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    uint8_t switching_pattern_len;

    if (params->switching_pattern_length < 0x02 ||
        params->switching_pattern_length > 0x4B) {
        return BLE_HS_EINVAL;
    }
    if (params->antenna_ids == NULL) {
        return BLE_HS_EINVAL;
    }
    switching_pattern_len = params->switching_pattern_length;

    if (instance >= BLE_ADV_INSTANCES) {
        return BLE_HS_EINVAL;
    }

    uint8_t buf[sizeof(struct ble_hci_le_set_connless_cte_tx_params_cp) +
                switching_pattern_len];
    struct ble_hci_le_set_connless_cte_tx_params_cp *cmd = (void *)buf;
    uint8_t len = sizeof(buf);
    uint16_t opcode;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_CONNLESS_CTE_TX_PARAMS);

    cmd->adv_handle = instance;
    cmd->cte_length = params->cte_length;
    cmd->cte_type = params->cte_type;
    cmd->cte_count = params->cte_count;
    cmd->switching_pattern_len = switching_pattern_len;
    memcpy(cmd->switching_pattern, params->antenna_ids, switching_pattern_len);

    return ble_hs_hci_cmd_tx(opcode, cmd, len, NULL, 0);
}

int
ble_gap_set_connless_cte_transmit_enable(uint8_t instance, uint8_t cte_enable)
{
    struct ble_hci_le_set_connless_cte_tx_enable_cp cmd;
    uint16_t opcode;

    if (instance >= BLE_ADV_INSTANCES) {
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_CONNLESS_CTE_TX_ENABLE);

    cmd.adv_handle = instance;
    cmd.cte_enable = cte_enable;

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}

int
ble_gap_set_connless_iq_sampling_enable(uint16_t sync_handle, uint8_t sampling_enable, uint8_t max_sampled_ctes,
                                        const struct ble_gap_cte_sampling_params *cte_sampling_params)
{
    if (cte_sampling_params == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (sampling_enable) {
        if (cte_sampling_params->switching_pattern_length < 0x02 ||
            cte_sampling_params->switching_pattern_length > 0x4B) {
            return BLE_HS_EINVAL;
        }
        if (cte_sampling_params->antenna_ids == NULL) {
            return BLE_HS_EINVAL;
        }
    }

    uint8_t buf[sizeof(struct ble_hci_le_set_connless_iq_sampling_enable_cp) +
            (sampling_enable ? cte_sampling_params->switching_pattern_length : 0)];
    struct ble_hci_le_set_connless_iq_sampling_enable_cp *cmd = (struct ble_hci_le_set_connless_iq_sampling_enable_cp*)buf;
    struct ble_hci_le_set_connless_iq_sampling_enable_rp rsp;
    uint8_t len = sizeof(buf);
    uint16_t opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_CONNLESS_IQ_SAMPLING_ENABLE);

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    cmd->sync_handle = htole16(sync_handle);
    cmd->sampling_enable = sampling_enable;
    cmd->max_sampled_ctes = max_sampled_ctes;
    cmd->slot_durations = cte_sampling_params->slot_durations;
    if (sampling_enable) {
        cmd->switching_pattern_len = cte_sampling_params->switching_pattern_length;
        memcpy(cmd->antenna_ids, cte_sampling_params->antenna_ids,
               cte_sampling_params->switching_pattern_length);
    } else {
        cmd->switching_pattern_len = 0;
    }

    return ble_hs_hci_cmd_tx(opcode, cmd, len, &rsp, sizeof(rsp));
}

int
ble_gap_set_conn_cte_recv_param(uint16_t conn_handle, uint8_t sampling_enable, const struct ble_gap_cte_sampling_params *cte_sampling_params)
{
    if (cte_sampling_params == NULL) {
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (sampling_enable) {
        if (cte_sampling_params->switching_pattern_length < 0x02 ||
            cte_sampling_params->switching_pattern_length > 0x4B) {
            return BLE_HS_EINVAL;
        }
        if (cte_sampling_params->antenna_ids == NULL) {
            return BLE_HS_EINVAL;
        }
    }

    uint8_t buf[sizeof(struct ble_hci_le_set_conn_cte_rx_params_cp) +
                (sampling_enable ? cte_sampling_params->switching_pattern_length : 0)];
    struct ble_hci_le_set_conn_cte_rx_params_cp *cmd = (void *)buf;
    struct ble_hci_le_set_conn_cte_rx_params_rp rsp;
    uint8_t len = sizeof(buf);
    uint16_t opcode;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_CONN_CTE_RX_PARAMS);

    cmd->conn_handle = htole16(conn_handle);
    cmd->sampling_enable = sampling_enable;
    cmd->slot_durations = cte_sampling_params->slot_durations;
    if (sampling_enable) {
        cmd->switching_pattern_len = cte_sampling_params->switching_pattern_length;
        memcpy(cmd->antenna_ids, cte_sampling_params->antenna_ids,
               cte_sampling_params->switching_pattern_length);
    } else {
        cmd->switching_pattern_len = 0;
    }

    return ble_hs_hci_cmd_tx(opcode, cmd, len, &rsp, sizeof(rsp));
}

int
ble_gap_set_conn_cte_transmit_param(uint16_t conn_handle, uint8_t cte_types, uint8_t switching_pattern_len, const uint8_t *antenna_ids)
{
    if (switching_pattern_len > 0x4B) {
        return BLE_HS_EINVAL;
    }

    uint8_t buf[sizeof(struct ble_hci_le_set_conn_cte_tx_params_cp) + switching_pattern_len];
    struct ble_hci_le_set_conn_cte_tx_params_cp *cmd = (void *)buf;
    struct ble_hci_le_set_conn_cte_tx_params_rp rsp;
    uint8_t len = sizeof(buf);
    uint16_t opcode;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_CONN_CTE_TX_PARAMS);

    cmd->conn_handle = htole16(conn_handle);
    cmd->cte_types = cte_types;
    if (cmd->cte_types != BIT(0) && switching_pattern_len == 0) {
        BLE_HS_LOG(ERROR, "Invalid antenna_ids!\n");
        return BLE_HS_EINVAL;
    }
    if (switching_pattern_len > 0 && antenna_ids == NULL) {
        BLE_HS_LOG(ERROR, "Invalid antenna_ids!\n");
        return BLE_HS_EINVAL;
    }
    cmd->switching_pattern_len = switching_pattern_len;
    if (switching_pattern_len > 0) {
        memcpy(cmd->antenna_ids, antenna_ids, switching_pattern_len);
    }


    return ble_hs_hci_cmd_tx(opcode, cmd, len, &rsp, sizeof(rsp));
}

int
ble_gap_conn_cte_req_enable(uint16_t conn_handle, uint8_t enable, uint16_t cte_request_interval,
                                       uint8_t requested_cte_length, uint8_t requested_cte_type)
{
    uint8_t buf[sizeof(struct ble_gap_conn_cte_req_enable_cp)];
    struct ble_gap_conn_cte_req_enable_cp *cmd = (void *)buf;
    struct ble_gap_conn_cte_req_enable_rp rsp;
    uint8_t len = sizeof(buf);
    uint16_t opcode;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_CONN_CTE_REQ_ENABLE);

    cmd->conn_handle = htole16(conn_handle);
    cmd->enable = enable;
    cmd->cte_request_interval = htole16(cte_request_interval);
    cmd->requested_cte_length = requested_cte_length;
    cmd->requested_cte_type = requested_cte_type;

    return ble_hs_hci_cmd_tx(opcode, cmd, len, &rsp, sizeof(rsp));
}

int
ble_gap_conn_cte_rsp_enable(uint16_t conn_handle, uint8_t enable)
{
    struct ble_hci_le_set_conn_cte_rsp_enable_cp cmd;
    struct ble_hci_le_set_conn_cte_rsp_enable_rp rsp;
    uint16_t opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_CONN_CTE_RESP_ENABLE);

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    cmd.conn_handle = htole16(conn_handle);
    cmd.enable = enable;

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), &rsp, sizeof(rsp));
}

int
ble_gap_read_antenna_information(uint8_t *switch_sampling_rates, uint8_t *num_antennae, uint8_t *max_switch_pattern_len, uint8_t *max_cte_len)
{
    struct ble_hci_le_rd_antenna_info_rp rsp;
    uint16_t opcode;
    int rc = 0;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (switch_sampling_rates == NULL || num_antennae == NULL ||
        max_switch_pattern_len == NULL || max_cte_len == NULL) {
        return BLE_HS_EINVAL;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_RD_ANTENNA_INFO);

    rc = ble_hs_hci_cmd_tx(opcode, NULL, 0, &rsp, sizeof(rsp));

    if (rc != 0) {
        return rc;
    }

    *switch_sampling_rates = rsp.switch_sampling_rates;
    *num_antennae = rsp.num_antennae;
    *max_switch_pattern_len = rsp.max_switch_pattern_len;
    *max_cte_len = rsp.max_cte_len;

    return 0;
}

#endif // MYNEWT_VAL(BLE_AOA_AOD)

#endif

#if NIMBLE_BLE_SCAN
#if !MYNEWT_VAL(BLE_EXT_ADV)
static int
ble_gap_disc_enable_tx(int enable, int filter_duplicates)
{
    struct ble_hci_le_set_scan_enable_cp cmd;
    uint16_t opcode;

    cmd.enable = !!enable;
    cmd.filter_duplicates = !!filter_duplicates;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_SCAN_ENABLE);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}

static int
ble_gap_disc_tx_params(uint8_t own_addr_type,
                       const struct ble_gap_disc_params *disc_params)
{
    struct ble_hci_le_set_scan_params_cp cmd;
    uint16_t opcode;

    if (disc_params->passive) {
        cmd.scan_type = BLE_HCI_SCAN_TYPE_PASSIVE;
    } else {
        cmd.scan_type = BLE_HCI_SCAN_TYPE_ACTIVE;
    }

    cmd.scan_itvl = htole16(disc_params->itvl);
    cmd.scan_window = htole16(disc_params->window);
    cmd.own_addr_type = own_addr_type;
    cmd.filter_policy = disc_params->filter_policy;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_SCAN_PARAMS);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}
#endif

static int
ble_gap_disc_disable_tx(void)
{
#if MYNEWT_VAL(BLE_EXT_ADV)
    return ble_gap_ext_disc_enable_tx(0, 0, 0, 0);
#else
    return ble_gap_disc_enable_tx(0, 0);
#endif
}

static int
ble_gap_disc_cancel_no_lock(void)
{
    int rc;

    STATS_INC(ble_gap_stats, discover_cancel);

#if !MYNEWT_VAL(BLE_HOST_ALLOW_CONNECT_WITH_SCAN)
    if (!ble_gap_disc_active()) {
        rc = BLE_HS_EALREADY;
        goto done;
    }
#endif

    rc = ble_gap_disc_disable_tx();
    if (rc != 0) {
        goto done;
    }

    ble_gap_master_reset_state();

done:
    if (rc != 0) {
        STATS_INC(ble_gap_stats, discover_cancel_fail);
    }

    return rc;
}
#endif

int
ble_gap_disc_cancel(void)
{
#if NIMBLE_BLE_SCAN
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

#if MYNEWT_VAL(BLE_QUEUE_CONG_CHECK)
    ble_adv_list_refresh();
#endif

    ble_hs_lock();
    rc = ble_gap_disc_cancel_no_lock();
    ble_hs_unlock();

    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

#if NIMBLE_BLE_SCAN
static int
ble_gap_disc_ext_validate(uint8_t own_addr_type)
{
    if (own_addr_type > BLE_HCI_ADV_OWN_ADDR_MAX) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (ble_gap_conn_active()) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EBUSY);
        return BLE_HS_EBUSY;
    }

    if (ble_gap_disc_active()) {
        return BLE_HS_EALREADY;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (ble_gap_is_preempted()) {
        return BLE_HS_EPREEMPTED;
    }

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_EXT_ADV) && NIMBLE_BLE_SCAN
static void
ble_gap_ext_disc_fill_dflts(uint8_t limited,
                            struct ble_hs_hci_ext_scan_param *disc_params)
{
   if (disc_params->scan_itvl == 0) {
        if (limited) {
            disc_params->scan_itvl = BLE_GAP_LIM_DISC_SCAN_INT;
        } else {
            disc_params->scan_itvl = BLE_GAP_SCAN_FAST_INTERVAL_MIN;
        }
    }

    if (disc_params->scan_window == 0) {
        if (limited) {
            disc_params->scan_window = BLE_GAP_LIM_DISC_SCAN_WINDOW;
        } else {
            disc_params->scan_window = BLE_GAP_SCAN_FAST_WINDOW;
        }
    }
}

static void
ble_gap_ext_scan_params_to_hci(const struct ble_gap_ext_disc_params *params,
                               struct ble_hs_hci_ext_scan_param *hci_params)
{

    memset(hci_params, 0, sizeof(*hci_params));

    if (params->passive) {
        hci_params->scan_type =  BLE_HCI_SCAN_TYPE_PASSIVE;
    } else {
        hci_params->scan_type = BLE_HCI_SCAN_TYPE_ACTIVE;
    }

    hci_params->scan_itvl = params->itvl;
    hci_params->scan_window = params->window;
}
#endif

int
ble_gap_ext_disc(uint8_t own_addr_type, uint16_t duration, uint16_t period,
                 uint8_t filter_duplicates, uint8_t filter_policy,
                 uint8_t limited,
                 const struct ble_gap_ext_disc_params *uncoded_params,
                 const struct ble_gap_ext_disc_params *coded_params,
                 ble_gap_event_fn *cb, void *cb_arg)
{
#if NIMBLE_BLE_SCAN && MYNEWT_VAL(BLE_EXT_ADV)
    struct ble_hs_hci_ext_scan_param ucp;
    struct ble_hs_hci_ext_scan_param cp;
    int rc;

    STATS_INC(ble_gap_stats, discover);

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_apply_deferred_pvcy_add();
#endif

    ble_hs_lock();

    rc = ble_gap_disc_ext_validate(own_addr_type);
    if (rc != 0) {
        goto done;
    }

    /* Make a copy of the parameter structure and fill unspecified values with
     * defaults.
     */

    ble_gap_master.disc.observer = 0;

    if (uncoded_params) {
        ble_gap_ext_scan_params_to_hci(uncoded_params, &ucp);
        ble_gap_ext_disc_fill_dflts(limited, &ucp);

        if (ucp.scan_window > ucp.scan_itvl) {
            rc = BLE_HS_EINVAL;
            goto done;
        }

        ble_gap_master.disc.observer |= !uncoded_params->disable_observer_mode;

        /* XXX: We should do it only once */
        if (!uncoded_params->passive) {
            rc = ble_hs_id_use_addr(own_addr_type);
            if (rc != 0) {
                goto done;
            }
        }
    }

    if (coded_params) {
        ble_gap_ext_scan_params_to_hci(coded_params, &cp);
        ble_gap_ext_disc_fill_dflts(limited, &cp);

        if (cp.scan_window > cp.scan_itvl) {
            rc = BLE_HS_EINVAL;
            goto done;
        }

        ble_gap_master.disc.observer |= !coded_params->disable_observer_mode;

        /* XXX: We should do it only once */
        if (!coded_params->passive) {
            rc = ble_hs_id_use_addr(own_addr_type);
            if (rc != 0) {
                goto done;
            }
        }
    }

    ble_gap_master.disc.limited = limited;
    ble_gap_master.cb = cb;
    ble_gap_master.cb_arg = cb_arg;

    BLE_HS_LOG(INFO, "GAP procedure initiated: extended discovery; \n");

    rc = ble_gap_ext_disc_tx_params(own_addr_type, filter_policy,
                                    uncoded_params ? &ucp : NULL,
                                    coded_params ? &cp : NULL);
    if (rc != 0) {
        goto done;
    }

    ble_gap_master.op = BLE_GAP_OP_M_DISC;

    rc = ble_gap_ext_disc_enable_tx(1, filter_duplicates, duration, period);
    if (rc != 0) {
        ble_gap_master_reset_state();
        goto done;
    }

    rc = 0;

done:
    ble_hs_unlock();

    if (rc != 0) {
        STATS_INC(ble_gap_stats, discover_fail);
    }
    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

#if NIMBLE_BLE_SCAN && !MYNEWT_VAL(BLE_EXT_ADV)
static void
ble_gap_disc_fill_dflts(struct ble_gap_disc_params *disc_params)
{
   if (disc_params->itvl == 0) {
        if (disc_params->limited) {
            disc_params->itvl = BLE_GAP_LIM_DISC_SCAN_INT;
        } else {
            disc_params->itvl = BLE_GAP_SCAN_FAST_INTERVAL_MIN;
        }
    }

    if (disc_params->window == 0) {
        if (disc_params->limited) {
            disc_params->window = BLE_GAP_LIM_DISC_SCAN_WINDOW;
        } else {
            disc_params->window = BLE_GAP_SCAN_FAST_WINDOW;
        }
    }
}

static int
ble_gap_disc_validate(uint8_t own_addr_type,
                      const struct ble_gap_disc_params *disc_params)
{
    if (disc_params == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* Check interval and window */
    if ((disc_params->itvl < BLE_HCI_SCAN_ITVL_MIN) ||
        (disc_params->itvl > BLE_HCI_SCAN_ITVL_MAX) ||
        (disc_params->window < BLE_HCI_SCAN_WINDOW_MIN) ||
        (disc_params->window > BLE_HCI_SCAN_WINDOW_MAX) ||
        (disc_params->itvl < disc_params->window)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    /* Check scanner filter policy */
    if (disc_params->filter_policy > BLE_HCI_SCAN_FILT_MAX) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    return ble_gap_disc_ext_validate(own_addr_type);
}
#endif

int
ble_gap_disc(uint8_t own_addr_type, int32_t duration_ms,
             const struct ble_gap_disc_params *disc_params,
             ble_gap_event_fn *cb, void *cb_arg)
{
#if NIMBLE_BLE_SCAN

#if MYNEWT_VAL(BLE_QUEUE_CONG_CHECK)
    ble_adv_list_refresh();
#endif

    if (duration_ms < 0) {
        return BLE_HS_EINVAL;
    }

#if MYNEWT_VAL(BLE_EXT_ADV)
    struct ble_gap_ext_disc_params p = {0};

    if (disc_params == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    p.itvl = disc_params->itvl;
    p.passive = disc_params->passive;
    p.window = disc_params->window;
    p.disable_observer_mode = disc_params->disable_observer_mode;

    if (duration_ms == BLE_HS_FOREVER) {
        duration_ms = 0;
    } else if (duration_ms == 0) {
        duration_ms = BLE_GAP_DISC_DUR_DFLT;
    }

    return ble_gap_ext_disc(own_addr_type, duration_ms/10, 0,
                          disc_params->filter_duplicates,
                          disc_params->filter_policy, disc_params->limited,
                          &p, NULL, cb, cb_arg);
#else
    struct ble_gap_disc_params params;
    uint32_t duration_ticks = 0;
    int rc;

    STATS_INC(ble_gap_stats, discover);

    if (disc_params == NULL) {
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_apply_deferred_pvcy_add();
#endif

    ble_hs_lock();

    /* Make a copy of the parameter strcuture and fill unspecified values with
     * defaults.
     */
    params = *disc_params;
    ble_gap_disc_fill_dflts(&params);

    rc = ble_gap_disc_validate(own_addr_type, &params);
    if (rc != 0) {
        goto done;
    }

    if (duration_ms == 0) {
        duration_ms = BLE_GAP_DISC_DUR_DFLT;
    }

    if (duration_ms != BLE_HS_FOREVER) {
        rc = ble_npl_time_ms_to_ticks(duration_ms, &duration_ticks);
        if (rc != 0) {
            /* Duration too great. */
            rc = BLE_HS_EINVAL;
            goto done;
        }
    }

    if (!params.passive) {
        rc = ble_hs_id_use_addr(own_addr_type);
        if (rc != 0) {
            goto done;
        }
    }

    ble_gap_master.disc.limited = params.limited;
    ble_gap_master.disc.observer = !params.disable_observer_mode;
    ble_gap_master.cb = cb;
    ble_gap_master.cb_arg = cb_arg;

    BLE_HS_LOG(INFO, "GAP procedure initiated: discovery; ");
    ble_gap_log_disc(own_addr_type, duration_ms, &params);
    BLE_HS_LOG(INFO, "\n");

    rc = ble_gap_disc_tx_params(own_addr_type, &params);
    if (rc != 0) {
        goto done;
    }

    ble_gap_master.op = BLE_GAP_OP_M_DISC;

    rc = ble_gap_disc_enable_tx(1, params.filter_duplicates);
    if (rc != 0) {
        ble_gap_master_reset_state();
        goto done;
    }

    if (duration_ms != BLE_HS_FOREVER) {
        ble_gap_master_set_timer(duration_ticks);
    }

    rc = 0;

done:
    ble_hs_unlock();

    if (rc != 0) {
        STATS_INC(ble_gap_stats, discover_fail);
    }
    return rc;
#endif
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_disc_active(void)
{
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (ble_gap_vars == NULL) {
        return 0;
    }
#endif
    /* Assume read is atomic; mutex not necessary. */
    return ble_gap_master.op == BLE_GAP_OP_M_DISC;
#else
    return 0;
#endif
}

#if MYNEWT_VAL(BLE_ROLE_CENTRAL) && !MYNEWT_VAL(BLE_EXT_ADV)
/*****************************************************************************
 * $connection establishment procedures                                      *
 *****************************************************************************/

static int
ble_gap_conn_create_tx(uint8_t own_addr_type, const ble_addr_t *peer_addr,
                       const struct ble_gap_conn_params *params)
{
    struct ble_hci_le_create_conn_cp cmd;
    uint16_t opcode;

    cmd.scan_itvl = htole16(params->scan_itvl);
    cmd.scan_window = htole16(params->scan_window);
    if (peer_addr == NULL) {
        /* Application wants to connect to any device in the white list.  The
         * peer address type and peer address fields are ignored by the
         * controller; fill them with dummy values.
         */
        cmd.filter_policy = BLE_HCI_CONN_FILT_USE_WL;
        cmd.peer_addr_type = 0;
        memset(cmd.peer_addr, 0, sizeof(cmd.peer_addr));
    } else {
        cmd.filter_policy = BLE_HCI_CONN_FILT_NO_WL;
        cmd.peer_addr_type = peer_addr->type;
        memcpy(cmd.peer_addr, peer_addr->val, sizeof(cmd.peer_addr));
    }

    cmd.own_addr_type = own_addr_type;
    cmd.min_conn_itvl = htole16(params->itvl_min);
    cmd.max_conn_itvl = htole16(params->itvl_max);
    cmd.conn_latency = htole16(params->latency);
    cmd.tmo = htole16(params->supervision_timeout);
    cmd.min_ce = htole16(params->min_ce_len);
    cmd.max_ce = htole16(params->max_ce_len);

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_CREATE_CONN);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}
#endif

#if MYNEWT_VAL(BLE_CONN_SUBRATING)
int
ble_gap_set_default_subrate(uint16_t subrate_min, uint16_t subrate_max, uint16_t max_latency,
                            uint16_t cont_num, uint16_t supervision_tmo)
{
    struct ble_hci_le_set_default_subrate_cp cmd;
    uint16_t opcode;

    cmd.subrate_min = htole16(subrate_min);
    cmd.subrate_max = htole16(subrate_max);
    cmd.max_latency = htole16(max_latency);
    cmd.cont_num = htole16(cont_num);
    cmd.supervision_tmo = htole16(supervision_tmo);

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_DEFAULT_SUBRATE);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}

int
ble_gap_subrate_req(uint16_t conn_handle, uint16_t subrate_min, uint16_t subrate_max,
                    uint16_t max_latency, uint16_t cont_num,
                    uint16_t supervision_tmo)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }
    struct ble_hci_le_subrate_req_cp cmd;
    uint16_t opcode;

    cmd.conn_handle = htole16(conn_handle);
    cmd.subrate_min = htole16(subrate_min);
    cmd.subrate_max = htole16(subrate_max);
    cmd.max_latency = htole16(max_latency);
    cmd.cont_num = htole16(cont_num);
    cmd.supervision_tmo = htole16(supervision_tmo);

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SUBRATE_REQ);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES) || (MYNEWT_VAL(BLE_EXT_ADV) && MYNEWT_VAL(BLE_ROLE_CENTRAL))
static int
ble_gap_check_conn_params(uint8_t phy, const struct ble_gap_conn_params *params)
{
    if (phy != BLE_HCI_LE_PHY_2M) {
        /* Check scan interval and window */
        if ((params->scan_itvl < BLE_HCI_SCAN_ITVL_MIN) ||
            (params->scan_itvl > BLE_HCI_SCAN_ITVL_MAX) ||
            (params->scan_window < BLE_HCI_SCAN_WINDOW_MIN) ||
            (params->scan_window > BLE_HCI_SCAN_WINDOW_MAX) ||
            (params->scan_itvl < params->scan_window)) {
            return BLE_ERR_INV_HCI_CMD_PARMS;
        }
    }
        /* Check connection interval min */
    if ((params->itvl_min < BLE_HOST_CONN_PARAM_ITVL_MIN) ||
        (params->itvl_min > BLE_HCI_CONN_ITVL_MAX)) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }
    /* Check connection interval max */
    if ((params->itvl_max < BLE_HOST_CONN_PARAM_ITVL_MIN) ||
        (params->itvl_max > BLE_HCI_CONN_ITVL_MAX) ||
        (params->itvl_max < params->itvl_min)) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    /* Check connection latency */
    if (params->latency > BLE_HCI_CONN_LATENCY_MAX) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    /* Check supervision timeout */
    if ((params->supervision_timeout < BLE_HCI_CONN_SPVN_TIMEOUT_MIN) ||
        (params->supervision_timeout > BLE_HCI_CONN_SPVN_TIMEOUT_MAX)) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    /* supervision_timeout (in 10ms units) must be > (1 + latency) * itvl_max * 1.25ms * 2
     * i.e. supervision_timeout * 4 > (1 + latency) * itvl_max */
    if ((uint32_t)params->supervision_timeout * 4 <=
        (uint32_t)(1 + params->latency) * params->itvl_max) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    /* Check connection event length */
    if (params->min_ce_len > params->max_ce_len) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    return 0;
}
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
static int
ble_gap_ext_conn_create_conn_synced_tx(uint8_t own_addr_type,
    uint8_t advertising_handle, uint8_t subevent,
    const ble_addr_t *peer_addr, uint8_t phy_mask,
    const struct ble_gap_conn_params *phy_1m_conn_params,
    const struct ble_gap_conn_params *phy_2m_conn_params,
    const struct ble_gap_conn_params *phy_coded_conn_params)
{
    struct ble_hci_le_ext_create_conn_v2_cp *cmd;
    struct conn_params *params;
    uint8_t buf[sizeof(*cmd) + 3 * sizeof(*params)];
    uint8_t len = sizeof(*cmd);
    int rc;

    /* Check own addr type */
    if (own_addr_type > BLE_HCI_ADV_OWN_ADDR_MAX) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    if (phy_mask > (BLE_HCI_LE_PHY_1M_PREF_MASK |
                    BLE_HCI_LE_PHY_2M_PREF_MASK |
                    BLE_HCI_LE_PHY_CODED_PREF_MASK)) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    cmd = (void *) buf;
    params = cmd->conn_params;
    if (peer_addr == NULL) {
        /* Application wants to connect to any device in the white list.  The
         * peer address type and peer address fields are ignored by the
         * controller; fill them with dummy values.
         */
        cmd->filter_policy = BLE_HCI_CONN_FILT_USE_WL;
        cmd->peer_addr_type = 0;
        memset(cmd->peer_addr, 0, sizeof(cmd->peer_addr));
    } else {
        /* Check peer addr type */
        if (peer_addr->type > BLE_HCI_CONN_PEER_ADDR_MAX) {
            return BLE_ERR_INV_HCI_CMD_PARMS;
        }

        cmd->filter_policy = BLE_HCI_CONN_FILT_NO_WL;
        cmd->peer_addr_type = peer_addr->type;
        memcpy(cmd->peer_addr, peer_addr->val, sizeof(cmd->peer_addr));
    }

    cmd->own_addr_type = own_addr_type;
    cmd->init_phy_mask = phy_mask;

    cmd->adv_handle = advertising_handle;
    cmd->subevent = subevent;

    if (phy_mask & BLE_GAP_LE_PHY_1M_MASK) {
        rc = ble_gap_check_conn_params(BLE_HCI_LE_PHY_1M, phy_1m_conn_params);
        if (rc) {
            return rc;
        }

        params->scan_itvl = htole16(phy_1m_conn_params->scan_itvl);
        params->scan_window = htole16(phy_1m_conn_params->scan_window);
        params->conn_min_itvl = htole16(phy_1m_conn_params->itvl_min);
        params->conn_max_itvl = htole16(phy_1m_conn_params->itvl_max);
        params->conn_latency = htole16(phy_1m_conn_params->latency);
        params->supervision_timeout = htole16(phy_1m_conn_params->supervision_timeout);
        params->min_ce = htole16(phy_1m_conn_params->min_ce_len);
        params->max_ce = htole16(phy_1m_conn_params->max_ce_len);

        params++;
        len += sizeof(*params);
    }

    if (phy_mask & BLE_GAP_LE_PHY_2M_MASK) {
        rc = ble_gap_check_conn_params(BLE_HCI_LE_PHY_2M, phy_2m_conn_params);
        if (rc) {
            return rc;
        }

        params->scan_itvl = htole16(phy_2m_conn_params->scan_itvl);
        params->scan_window = htole16(phy_2m_conn_params->scan_window);
        params->conn_min_itvl = htole16(phy_2m_conn_params->itvl_min);
        params->conn_max_itvl = htole16(phy_2m_conn_params->itvl_max);
        params->conn_latency = htole16(phy_2m_conn_params->latency);
        params->supervision_timeout = htole16(phy_2m_conn_params->supervision_timeout);
        params->min_ce = htole16(phy_2m_conn_params->min_ce_len);
        params->max_ce = htole16(phy_2m_conn_params->max_ce_len);

        params++;
        len += sizeof(*params);
    }

    if (phy_mask & BLE_GAP_LE_PHY_CODED_MASK) {
        rc = ble_gap_check_conn_params(BLE_HCI_LE_PHY_CODED, phy_coded_conn_params);
        if (rc) {
            return rc;
        }

        params->scan_itvl = htole16(phy_coded_conn_params->scan_itvl);
        params->scan_window = htole16(phy_coded_conn_params->scan_window);
        params->conn_min_itvl = htole16(phy_coded_conn_params->itvl_min);
        params->conn_max_itvl = htole16(phy_coded_conn_params->itvl_max);
        params->conn_latency = htole16(phy_coded_conn_params->latency);
        params->supervision_timeout = htole16(phy_coded_conn_params->supervision_timeout);
        params->min_ce = htole16(phy_coded_conn_params->min_ce_len);
        params->max_ce = htole16(phy_coded_conn_params->max_ce_len);

        params++;
        len += sizeof(*params);
    }

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                       BLE_HCI_LE_EXT_CREATE_CONN_V2),
                                       cmd, len, NULL, 0);
}


int
ble_gap_connect_with_synced(uint8_t own_addr_type, uint8_t advertising_handle,
                uint8_t subevent, const ble_addr_t *peer_addr,
                int32_t duration_ms, uint8_t phy_mask,
                const struct ble_gap_conn_params *phy_1m_conn_params,
                const struct ble_gap_conn_params *phy_2m_conn_params,
                const struct ble_gap_conn_params *phy_coded_conn_params,
                ble_gap_event_fn *cb, void *cb_arg)
{
    uint32_t duration_ticks = 0;
    int rc;

    STATS_INC(ble_gap_stats, initiate);

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_apply_deferred_pvcy_add();
#endif

    ble_hs_lock();

    if (ble_gap_conn_active()) {
        rc = BLE_HS_EALREADY;
        goto done;
    }

    if (ble_gap_disc_active()) {
        rc = BLE_HS_EBUSY;
        goto done;
    }

    if (!ble_hs_is_enabled()) {
        rc = BLE_HS_EDISABLED;
	goto done;
    }

    if (ble_gap_is_preempted()) {
        rc = BLE_HS_EPREEMPTED;
        goto done;
    }

    if (!ble_hs_conn_can_alloc()) {
        rc = BLE_HS_ENOMEM;
        goto done;
    }

    if (peer_addr &&
        peer_addr->type != BLE_ADDR_PUBLIC &&
        peer_addr->type != BLE_ADDR_RANDOM &&
        peer_addr->type != BLE_ADDR_PUBLIC_ID &&
        peer_addr->type != BLE_ADDR_RANDOM_ID) {

        rc = BLE_HS_EINVAL;
        goto done;
    }

    if ((phy_mask & BLE_GAP_LE_PHY_1M_MASK) && phy_1m_conn_params == NULL) {
        phy_1m_conn_params = &ble_gap_conn_params_dflt;
    }

    if ((phy_mask & BLE_GAP_LE_PHY_2M_MASK) && phy_2m_conn_params == NULL) {
        phy_2m_conn_params = &ble_gap_conn_params_dflt;
    }

    if ((phy_mask & BLE_GAP_LE_PHY_CODED_MASK) &&
        phy_coded_conn_params == NULL) {

        phy_coded_conn_params = &ble_gap_conn_params_dflt;
    }

    if (duration_ms == 0) {
        duration_ms = BLE_GAP_CONN_DUR_DFLT;
    }

    /* The controller reports the outcome of a synchronized connection attempt
     * within a periodic interval, but a controller that never reports it would
     * otherwise leave the initiate procedure pending forever with no event for
     * the application.  Keep the host timeout as a recovery path; callers that
     * do not want it can pass BLE_HS_FOREVER.
     */
    if (duration_ms != BLE_HS_FOREVER) {
        rc = ble_npl_time_ms_to_ticks(duration_ms, &duration_ticks);
        if (rc != 0) {
            /* Duration too great. */
            rc = BLE_HS_EINVAL;
            goto done;
        }
    }

    /* Verify peer not already connected. */
    if (ble_hs_conn_find_by_addr(peer_addr) != NULL) {
        rc = BLE_HS_EDONE;
        goto done;
    }

    /* XXX: Verify conn_params. */

    rc = ble_hs_id_use_addr(own_addr_type);
    if (rc != 0) {
        goto done;
    }

    BLE_HS_LOG(INFO, "GAP procedure initiated: extended connect; \n");

    ble_gap_master.cb = cb;
    ble_gap_master.cb_arg = cb_arg;
    ble_gap_master.conn.using_wl = peer_addr == NULL;
    ble_gap_master.conn.our_addr_type = own_addr_type;
    ble_gap_master.conn.synchronized = 1;
    if (peer_addr != NULL) {
        ble_gap_master.conn.peer_addr = *peer_addr;
    } else {
        memset(&ble_gap_master.conn.peer_addr, 0,
               sizeof(ble_gap_master.conn.peer_addr));
    }

    ble_gap_master.op = BLE_GAP_OP_M_CONN;

    rc = ble_gap_ext_conn_create_conn_synced_tx(own_addr_type,advertising_handle,subevent, peer_addr, phy_mask,
                                    phy_1m_conn_params, phy_2m_conn_params,
                                    phy_coded_conn_params);
    if (rc != 0) {
        ble_gap_master_reset_state();
        goto done;
    }

#if MYNEWT_VAL(BLE_ROLE_CENTRAL)
    if (duration_ms != BLE_HS_FOREVER) {
        ble_gap_master_set_timer(duration_ticks);
    }
#endif

    rc = 0;

done:
    ble_hs_unlock();

    if (rc != 0) {
        STATS_INC(ble_gap_stats, initiate_fail);
    }
    return rc;

}
#endif

#if MYNEWT_VAL(BLE_EXT_ADV)
#if MYNEWT_VAL(BLE_ROLE_CENTRAL)

static int
ble_gap_ext_conn_create_tx(
    uint8_t own_addr_type, const ble_addr_t *peer_addr, uint8_t phy_mask,
    const struct ble_gap_conn_params *phy_1m_conn_params,
    const struct ble_gap_conn_params *phy_2m_conn_params,
    const struct ble_gap_conn_params *phy_coded_conn_params)
{
    struct ble_hci_le_ext_create_conn_cp *cmd;
    struct conn_params *params;
    uint8_t buf[sizeof(*cmd) + 3 * sizeof(*params)];
    uint8_t len = sizeof(*cmd);
    int rc;

    /* Check own addr type */
    if (own_addr_type > BLE_HCI_ADV_OWN_ADDR_MAX) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    if (phy_mask > (BLE_HCI_LE_PHY_1M_PREF_MASK |
                    BLE_HCI_LE_PHY_2M_PREF_MASK |
                    BLE_HCI_LE_PHY_CODED_PREF_MASK)) {
        return BLE_ERR_INV_HCI_CMD_PARMS;
    }

    cmd = (void *) buf;
    params = cmd->conn_params;

    if (peer_addr == NULL) {
        /* Application wants to connect to any device in the white list.  The
         * peer address type and peer address fields are ignored by the
         * controller; fill them with dummy values.
         */
        cmd->filter_policy = BLE_HCI_CONN_FILT_USE_WL;
        cmd->peer_addr_type = 0;
        memset(cmd->peer_addr, 0, sizeof(cmd->peer_addr));
    } else {
        /* Check peer addr type */
        if (peer_addr->type > BLE_HCI_CONN_PEER_ADDR_MAX) {
            return BLE_ERR_INV_HCI_CMD_PARMS;
        }

        cmd->filter_policy = BLE_HCI_CONN_FILT_NO_WL;
        cmd->peer_addr_type = peer_addr->type;
        memcpy(cmd->peer_addr, peer_addr->val, sizeof(cmd->peer_addr));
    }

    cmd->own_addr_type = own_addr_type;
    cmd->init_phy_mask = phy_mask;

    if (phy_mask & BLE_GAP_LE_PHY_1M_MASK) {
        rc = ble_gap_check_conn_params(BLE_HCI_LE_PHY_1M, phy_1m_conn_params);
        if (rc) {
            return rc;
        }

        params->scan_itvl = htole16(phy_1m_conn_params->scan_itvl);
        params->scan_window = htole16(phy_1m_conn_params->scan_window);
        params->conn_min_itvl = htole16(phy_1m_conn_params->itvl_min);
        params->conn_max_itvl = htole16(phy_1m_conn_params->itvl_max);
        params->conn_latency = htole16(phy_1m_conn_params->latency);
        params->supervision_timeout = htole16(phy_1m_conn_params->supervision_timeout);
        params->min_ce = htole16(phy_1m_conn_params->min_ce_len);
        params->max_ce = htole16(phy_1m_conn_params->max_ce_len);

        params++;
        len += sizeof(*params);
    }

    if (phy_mask & BLE_GAP_LE_PHY_2M_MASK) {
        rc = ble_gap_check_conn_params(BLE_HCI_LE_PHY_2M, phy_2m_conn_params);
        if (rc) {
            return rc;
        }

        params->scan_itvl = htole16(phy_2m_conn_params->scan_itvl);
        params->scan_window = htole16(phy_2m_conn_params->scan_window);
        params->conn_min_itvl = htole16(phy_2m_conn_params->itvl_min);
        params->conn_max_itvl = htole16(phy_2m_conn_params->itvl_max);
        params->conn_latency = htole16(phy_2m_conn_params->latency);
        params->supervision_timeout = htole16(phy_2m_conn_params->supervision_timeout);
        params->min_ce = htole16(phy_2m_conn_params->min_ce_len);
        params->max_ce = htole16(phy_2m_conn_params->max_ce_len);

        params++;
        len += sizeof(*params);
    }

    if (phy_mask & BLE_GAP_LE_PHY_CODED_MASK) {
        rc = ble_gap_check_conn_params(BLE_HCI_LE_PHY_CODED, phy_coded_conn_params);
        if (rc) {
            return rc;
        }

        params->scan_itvl = htole16(phy_coded_conn_params->scan_itvl);
        params->scan_window = htole16(phy_coded_conn_params->scan_window);
        params->conn_min_itvl = htole16(phy_coded_conn_params->itvl_min);
        params->conn_max_itvl = htole16(phy_coded_conn_params->itvl_max);
        params->conn_latency = htole16(phy_coded_conn_params->latency);
        params->supervision_timeout = htole16(phy_coded_conn_params->supervision_timeout);
        params->min_ce = htole16(phy_coded_conn_params->min_ce_len);
        params->max_ce = htole16(phy_coded_conn_params->max_ce_len);

        params++;
        len += sizeof(*params);
    }

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_EXT_CREATE_CONN),
                                       cmd, len, NULL, 0);
}

/**
 * Initiates a connect procedure.
 *
 * @param own_addr_type         The type of address the stack should use for
 *                                  itself during connection establishment.
 *                                      o BLE_OWN_ADDR_PUBLIC
 *                                      o BLE_OWN_ADDR_RANDOM
 *                                      o BLE_OWN_ADDR_RPA_PUBLIC_DEFAULT
 *                                      o BLE_OWN_ADDR_RPA_RANDOM_DEFAULT
 * @param peer_addr             The address of the peer to connect to.
 *                                  If this parameter is NULL, the white list
 *                                  is used.
 * @param duration_ms           The duration of the discovery procedure.
 *                                  On expiration, the procedure ends and a
 *                                  BLE_GAP_EVENT_DISC_COMPLETE event is
 *                                  reported.  Units are milliseconds.
 * @param phy_mask              Define on which PHYs connection attempt should
 *                                  be done
 * @param phy_1m_conn_params     Additional arguments specifying the
 *                                  particulars of the connect procedure. When
 *                                  BLE_GAP_LE_PHY_1M_MASK is set in phy_mask
 *                                  this parameter can be specify to null for
 *                                  default values.
 * @param phy_2m_conn_params     Additional arguments specifying the
 *                                  particulars of the connect procedure. When
 *                                  BLE_GAP_LE_PHY_2M_MASK is set in phy_mask
 *                                  this parameter can be specify to null for
 *                                  default values.
 * @param phy_coded_conn_params  Additional arguments specifying the
 *                                  particulars of the connect procedure. When
 *                                  BLE_GAP_LE_PHY_CODED_MASK is set in
 *                                  phy_mask this parameter can be specify to
 *                                  null for default values.
 * @param cb                    The callback to associate with this connect
 *                                  procedure.  When the connect procedure
 *                                  completes, the result is reported through
 *                                  this callback.  If the connect procedure
 *                                  succeeds, the connection inherits this
 *                                  callback as its event-reporting mechanism.
 * @param cb_arg                The optional argument to pass to the callback
 *                                  function.
 *
 * @return                      0 on success;
 *                              BLE_HS_EALREADY if a connection attempt is
 *                                  already in progress;
 *                              BLE_HS_EBUSY if initiating a connection is not
 *                                  possible because scanning is in progress;
 *                              BLE_HS_EDONE if the specified peer is already
 *                                  connected;
 *                              Other nonzero on error.
 */

#endif // MYNEWT_VAL(BLE_ROLE_CENTRAL)

/**
 * Initiates a connect procedure.
 *
 * @param own_addr_type         The type of address the stack should use for
 *                                  itself during connection establishment.
 *                                      o BLE_OWN_ADDR_PUBLIC
 *                                      o BLE_OWN_ADDR_RANDOM
 *                                      o BLE_OWN_ADDR_RPA_PUBLIC_DEFAULT
 *                                      o BLE_OWN_ADDR_RPA_RANDOM_DEFAULT
 * @param peer_addr             The address of the peer to connect to.
 *                                  If this parameter is NULL, the white list
 *                                  is used.
 * @param duration_ms           The duration of the discovery procedure.
 *                                  On expiration, the procedure ends and a
 *                                  BLE_GAP_EVENT_DISC_COMPLETE event is
 *                                  reported.  Units are milliseconds.
 * @param phy_mask              Define on which PHYs connection attempt should
 *                                  be done
 * @param phy_1m_conn_params     Additional arguments specifying the
 *                                  particulars of the connect procedure. When
 *                                  BLE_GAP_LE_PHY_1M_MASK is set in phy_mask
 *                                  this parameter can be specify to null for
 *                                  default values.
 * @param phy_2m_conn_params     Additional arguments specifying the
 *                                  particulars of the connect procedure. When
 *                                  BLE_GAP_LE_PHY_2M_MASK is set in phy_mask
 *                                  this parameter can be specify to null for
 *                                  default values.
 * @param phy_coded_conn_params  Additional arguments specifying the
 *                                  particulars of the connect procedure. When
 *                                  BLE_GAP_LE_PHY_CODED_MASK is set in
 *                                  phy_mask this parameter can be specify to
 *                                  null for default values.
 * @param cb                    The callback to associate with this connect
 *                                  procedure.  When the connect procedure
 *                                  completes, the result is reported through
 *                                  this callback.  If the connect procedure
 *                                  succeeds, the connection inherits this
 *                                  callback as its event-reporting mechanism.
 * @param cb_arg                The optional argument to pass to the callback
 *                                  function.
 *
 * @return                      0 on success;
 *                              BLE_HS_EALREADY if a connection attempt is
 *                                  already in progress;
 *                              BLE_HS_EBUSY if initiating a connection is not
 *                                  possible because scanning is in progress;
 *                              BLE_HS_EDONE if the specified peer is already
 *                                  connected;
 *                              Other nonzero on error.
 */
int
ble_gap_ext_connect(uint8_t own_addr_type, const ble_addr_t *peer_addr,
                int32_t duration_ms, uint8_t phy_mask,
                const struct ble_gap_conn_params *phy_1m_conn_params,
                const struct ble_gap_conn_params *phy_2m_conn_params,
                const struct ble_gap_conn_params *phy_coded_conn_params,
                ble_gap_event_fn *cb, void *cb_arg)
{
#if MYNEWT_VAL(BLE_ROLE_CENTRAL)
    ble_npl_time_t duration_ticks;
    int rc;

    STATS_INC(ble_gap_stats, initiate);

#if MYNEWT_VAL(OPTIMIZE_MULTI_CONN)
    /* If the optimization is enabled, we disallow to invoke this API directly.
     * See @ble_gap_multi_connect()
     */
    if (ble_gap_multi_conn.enabled && !ble_gap_multi_conn.scheduling_len_set) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }
#endif // MYNEWT_VAL(OPTIMIZE_MULTI_CONN)

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_apply_deferred_pvcy_add();
#endif

    ble_hs_lock();

    if (ble_gap_conn_active()) {
        rc = BLE_HS_EALREADY;
        goto done;
    }

#if !MYNEWT_VAL(BLE_HOST_ALLOW_CONNECT_WITH_SCAN)
    if (ble_gap_disc_active()) {
        rc = BLE_HS_EBUSY;
        goto done;
    }
#endif

    if (!ble_hs_is_enabled()) {
        rc = BLE_HS_EDISABLED;
        goto done;
    }

    if (ble_gap_is_preempted()) {
        rc = BLE_HS_EPREEMPTED;
        goto done;
    }

    if (!ble_hs_conn_can_alloc()) {
        rc = BLE_HS_ENOMEM;
        goto done;
    }

    if (peer_addr &&
        peer_addr->type != BLE_ADDR_PUBLIC &&
        peer_addr->type != BLE_ADDR_RANDOM &&
        peer_addr->type != BLE_ADDR_PUBLIC_ID &&
        peer_addr->type != BLE_ADDR_RANDOM_ID) {

        rc = BLE_HS_EINVAL;
        goto done;
    }

    if (phy_mask == 0) {
        rc = BLE_HS_EINVAL;
        goto done;
    }

    if ((phy_mask & BLE_GAP_LE_PHY_1M_MASK) && phy_1m_conn_params == NULL) {
        phy_1m_conn_params = &ble_gap_conn_params_dflt;
    }

    if ((phy_mask & BLE_GAP_LE_PHY_2M_MASK) && phy_2m_conn_params == NULL) {
        phy_2m_conn_params = &ble_gap_conn_params_dflt;
    }

    if ((phy_mask & BLE_GAP_LE_PHY_CODED_MASK) &&
        phy_coded_conn_params == NULL) {

        phy_coded_conn_params = &ble_gap_conn_params_dflt;
    }

    if (duration_ms < 0) {
        rc = BLE_HS_EINVAL;
        goto done;
    }

    if (duration_ms == 0) {
        duration_ms = BLE_GAP_CONN_DUR_DFLT;
    }

    if (duration_ms != BLE_HS_FOREVER) {
        rc = ble_npl_time_ms_to_ticks(duration_ms, &duration_ticks);
        if (rc != 0) {
            /* Duration too great. */
            rc = BLE_HS_EINVAL;
            goto done;
        }
    }

    /* Verify peer not already connected. */
    if (ble_hs_conn_find_by_addr(peer_addr) != NULL) {
        rc = BLE_HS_EDONE;
        goto done;
    }

    /* XXX: Verify conn_params. */

    rc = ble_hs_id_use_addr(own_addr_type);
    if (rc != 0) {
        goto done;
    }

    BLE_HS_LOG(INFO, "GAP procedure initiated: extended connect; \n");

    ble_gap_master.cb = cb;
    ble_gap_master.cb_arg = cb_arg;
    ble_gap_master.conn.using_wl = peer_addr == NULL;
    ble_gap_master.conn.our_addr_type = own_addr_type;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    ble_gap_master.conn.synchronized = 0;
#endif
    if (peer_addr != NULL) {
        ble_gap_master.conn.peer_addr = *peer_addr;
    } else {
        memset(&ble_gap_master.conn.peer_addr, 0,
               sizeof(ble_gap_master.conn.peer_addr));
    }

    ble_gap_master.op = BLE_GAP_OP_M_CONN;

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    ble_conn_reattempt.own_addr_type = own_addr_type;

    if (peer_addr != NULL) {
        ble_conn_reattempt.peer_addr_present = 1;
        memcpy(&ble_conn_reattempt.peer_addr, peer_addr, sizeof(ble_addr_t));
    } else {
        ble_conn_reattempt.peer_addr_present = 0;
        memset(&ble_conn_reattempt.peer_addr, 0, sizeof(ble_addr_t));
    }

    ble_conn_reattempt.duration_ms = duration_ms;
    ble_conn_reattempt.phy_mask = phy_mask;

    if (phy_mask & BLE_GAP_LE_PHY_1M_MASK) {
        memcpy(&ble_conn_reattempt.conn_params_1m,
               phy_1m_conn_params,
               sizeof(struct ble_gap_conn_params));
    }

    if (phy_mask & BLE_GAP_LE_PHY_2M_MASK) {
         memcpy(&ble_conn_reattempt.conn_params_2m,
               phy_2m_conn_params,
               sizeof(struct ble_gap_conn_params));
    }

    if (phy_mask & BLE_GAP_LE_PHY_CODED_MASK) {
        memcpy(&ble_conn_reattempt.conn_params_coded,
               phy_coded_conn_params,
               sizeof(struct ble_gap_conn_params));
    }

    ble_conn_reattempt.cb = cb;
    ble_conn_reattempt.cb_arg = cb_arg;
#endif


    rc = ble_gap_ext_conn_create_tx(own_addr_type, peer_addr, phy_mask,
                                    phy_1m_conn_params, phy_2m_conn_params,
                                    phy_coded_conn_params);
    if (rc != 0) {
        ble_gap_master_reset_state();
        goto done;
    }

    if (duration_ms != BLE_HS_FOREVER) {
        ble_gap_master_set_timer(duration_ticks);
    }

    rc = 0;

done:
    ble_hs_unlock();

    if (rc != 0) {
        STATS_INC(ble_gap_stats, initiate_fail);
    }
    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif

}
#endif

int
ble_gap_connect(uint8_t own_addr_type, const ble_addr_t *peer_addr,
                int32_t duration_ms,
                const struct ble_gap_conn_params *conn_params,
                ble_gap_event_fn *cb, void *cb_arg)
{
#if MYNEWT_VAL(BLE_ROLE_CENTRAL)
#if MYNEWT_VAL(BLE_EXT_ADV)
    return ble_gap_ext_connect(own_addr_type, peer_addr, duration_ms,
                               BLE_GAP_LE_PHY_1M_MASK,
                               conn_params, NULL, NULL, cb, cb_arg);
#else
    uint32_t duration_ticks;
    ble_addr_t bhc_peer_addr;
    int rc;

    STATS_INC(ble_gap_stats, initiate);

#if MYNEWT_VAL(OPTIMIZE_MULTI_CONN)
    /* If the optimization is enabled, we disallow to invoke this API directly.
     * See @ble_gap_multi_connect()
     */
    if (ble_gap_multi_conn.enabled && !ble_gap_multi_conn.scheduling_len_set) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }
#endif // MYNEWT_VAL(OPTIMIZE_MULTI_CONN)

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_apply_deferred_pvcy_add();
#endif

    ble_hs_lock();

    if (ble_gap_conn_active()) {
        rc = BLE_HS_EALREADY;
        goto done;
    }

#if !MYNEWT_VAL(BLE_HOST_ALLOW_CONNECT_WITH_SCAN)
    if (ble_gap_disc_active()) {
        rc = BLE_HS_EBUSY;
        goto done;
    }
#endif

    if (!ble_hs_is_enabled()) {
        rc = BLE_HS_EDISABLED;
        goto done;
    }

    if (ble_gap_is_preempted()) {
        rc = BLE_HS_EPREEMPTED;
        goto done;
    }

    if (!ble_hs_conn_can_alloc()) {
        rc = BLE_HS_ENOMEM;
        goto done;
    }

    if (peer_addr &&
        peer_addr->type != BLE_ADDR_PUBLIC &&
        peer_addr->type != BLE_ADDR_RANDOM &&
        peer_addr->type != BLE_ADDR_PUBLIC_ID &&
        peer_addr->type != BLE_ADDR_RANDOM_ID) {

        rc = BLE_HS_EINVAL;
        goto done;
    }

    if (conn_params == NULL) {
        conn_params = &ble_gap_conn_params_dflt;
    }

    if (duration_ms == 0) {
        duration_ms = BLE_GAP_CONN_DUR_DFLT;
    }

    if (duration_ms != BLE_HS_FOREVER) {
        rc = ble_npl_time_ms_to_ticks(duration_ms, &duration_ticks);
        if (rc != 0) {
            /* Duration too great. */
            rc = BLE_HS_EINVAL;
            goto done;
        }
    }

    /* Verify peer not already connected. */
    if (ble_hs_conn_find_by_addr(peer_addr) != NULL) {
        rc = BLE_HS_EDONE;
        goto done;
    }

    /* XXX: Verify conn_params. */

    rc = ble_hs_id_use_addr(own_addr_type);
    if (rc != 0) {
        goto done;
    }

    BLE_HS_LOG(INFO, "GAP procedure initiated: connect; ");
    ble_gap_log_conn(own_addr_type, peer_addr, conn_params);
    BLE_HS_LOG(INFO, "\n");

    ble_gap_master.cb = cb;
    ble_gap_master.cb_arg = cb_arg;
    ble_gap_master.conn.using_wl = peer_addr == NULL;
    ble_gap_master.conn.our_addr_type = own_addr_type;
#if MYNEWT_VAL(BLE_PERIODIC_ADV_WITH_RESPONSES)
    ble_gap_master.conn.synchronized = 0;
#endif
    if (peer_addr != NULL) {
        ble_gap_master.conn.peer_addr = *peer_addr;
    } else {
        memset(&ble_gap_master.conn.peer_addr, 0,
               sizeof(ble_gap_master.conn.peer_addr));
    }

    ble_gap_master.op = BLE_GAP_OP_M_CONN;

    if (peer_addr != NULL) {
        bhc_peer_addr.type = peer_addr->type;
        memcpy(bhc_peer_addr.val, peer_addr->val, BLE_DEV_ADDR_LEN);

#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    if (ble_host_rpa_enabled())
    {
        struct ble_hs_resolv_entry *rl = NULL;
        rl = ble_hs_resolv_list_find(bhc_peer_addr.val);

        if (rl != NULL && rl->rl_isrpa) {
            memcpy(bhc_peer_addr.val, rl->rl_peer_rpa, BLE_DEV_ADDR_LEN);
            bhc_peer_addr.type = BLE_ADDR_RANDOM;
        }
    }
#endif
    } else {
        memset(&bhc_peer_addr, 0, sizeof bhc_peer_addr);
    }

#if MYNEWT_VAL(BLE_ENABLE_CONN_REATTEMPT) && NIMBLE_BLE_CONNECT
    ble_conn_reattempt.own_addr_type = own_addr_type;
    if (peer_addr != NULL) {
        ble_conn_reattempt.peer_addr_present = 1;
        memcpy(&ble_conn_reattempt.peer_addr, &bhc_peer_addr,
               sizeof(ble_addr_t));
    } else {
        ble_conn_reattempt.peer_addr_present = 0;
        memset(&ble_conn_reattempt.peer_addr, 0,
               sizeof(ble_addr_t));
    }

    ble_conn_reattempt.duration_ms = duration_ms;
    memcpy(&ble_conn_reattempt.conn_params_1m,
           conn_params,
           sizeof(struct ble_gap_conn_params));
    ble_conn_reattempt.cb = cb;
    ble_conn_reattempt.cb_arg = cb_arg;
#endif

    if (peer_addr != NULL) {
        rc = ble_gap_conn_create_tx(own_addr_type, &bhc_peer_addr,
                                    conn_params);
    } else {
        rc = ble_gap_conn_create_tx(own_addr_type, NULL,
                                    conn_params);
    }
    if (rc != 0) {
        ble_gap_master_reset_state();
        goto done;
    }

    if (duration_ms != BLE_HS_FOREVER) {
        ble_gap_master_set_timer(duration_ticks);
    }

    rc = 0;

done:
    ble_hs_unlock();

    if (rc != 0) {
        STATS_INC(ble_gap_stats, initiate_fail);
    }
    return rc;
#endif
#else
    return BLE_HS_ENOTSUP;
#endif
}

#if MYNEWT_VAL(OPTIMIZE_MULTI_CONN)
static bool
ble_gap_interval_is_integer_multiple(uint32_t min_itvl, uint32_t max_itvl)
{
    if (max_itvl < ble_gap_multi_conn.common_factor) {
        return false;
    }

    max_itvl = max_itvl - (max_itvl % ble_gap_multi_conn.common_factor);
    if (max_itvl >= min_itvl) {
        return true;
    }
    return false;
}

int
ble_gap_common_factor_set(bool enable, uint32_t common_factor)
{
    int rc;
    uint8_t vs_cmd[5];

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (enable) {
        if (common_factor == 0) {
            return BLE_HS_EINVAL;
        }
        vs_cmd[0] = common_factor & 0xfful;
        vs_cmd[1] = (common_factor >> 8) & 0xfful;
        vs_cmd[2] = (common_factor >> 16) & 0xfful;
        vs_cmd[3] = (common_factor >> 24) & 0xfful;
        vs_cmd[4] = 1;
    } else {
        memset(vs_cmd, 0, sizeof(vs_cmd));
    }

    rc = ble_hs_hci_send_vs_cmd(0x10f, (const void *)vs_cmd, sizeof(vs_cmd), NULL, 0);
    if (rc == 0) {
        if (enable) {
            ble_gap_multi_conn.enabled = true;
            ble_gap_multi_conn.common_factor = common_factor;
        } else {
            ble_gap_multi_conn.enabled = false;
            ble_gap_multi_conn.common_factor = 0;
        }
    }

    return rc;
}

#if MYNEWT_VAL(BLE_ROLE_CENTRAL)
int
ble_gap_multi_connect(struct ble_gap_multi_conn_params *multi_conn_params,
                      ble_gap_event_fn *cb, void *cb_arg)
{
    int rc;
    uint8_t vs_cmd[5];
    uint32_t scheduling_len_us;
    const struct ble_gap_conn_params *conn_params;
#if MYNEWT_VAL(BLE_EXT_ADV)
    uint8_t phy_mask;
#endif // MYNEWT_VAL(BLE_EXT_ADV)

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (!ble_gap_multi_conn.enabled || (multi_conn_params == NULL)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

#if MYNEWT_VAL(BLE_EXT_ADV)
    phy_mask = multi_conn_params->phy_mask;
    if (phy_mask == 0) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }
#endif // MYNEWT_VAL(BLE_EXT_ADV)

    scheduling_len_us = multi_conn_params->scheduling_len_us;

    /* `scheduling_len_us == 0` is allowed.  It indicates that the optimization for this connection
     * is disabled. The connection interval must be an integer multiple of `common factor`.  Note
     * that the unit of the connection interval is 1.25ms, while the common factor's unit is 0.625ms.
     */
    if (scheduling_len_us != 0) {
#if MYNEWT_VAL(BLE_EXT_ADV)
        if (phy_mask & BLE_GAP_LE_PHY_1M_MASK) {
            conn_params = multi_conn_params->phy_1m_conn_params;
            if ((conn_params == NULL) ||
                !ble_gap_interval_is_integer_multiple(conn_params->itvl_min << 1,
                                                      conn_params->itvl_max << 1)) {
                BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
                return BLE_HS_EINVAL;
            }
        }
        if (phy_mask & BLE_GAP_LE_PHY_2M_MASK) {
            conn_params = multi_conn_params->phy_2m_conn_params;
            if ((conn_params == NULL) ||
                !ble_gap_interval_is_integer_multiple(conn_params->itvl_min << 1,
                                                      conn_params->itvl_max << 1)) {
                BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
                return BLE_HS_EINVAL;
            }
        }
        if (phy_mask & BLE_GAP_LE_PHY_CODED_MASK) {
            conn_params = multi_conn_params->phy_coded_conn_params;
            if ((conn_params == NULL) ||
                !ble_gap_interval_is_integer_multiple(conn_params->itvl_min << 1,
                                                      conn_params->itvl_max << 1)) {
                BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
                return BLE_HS_EINVAL;
            }
        }
#else
        conn_params = multi_conn_params->phy_1m_conn_params;
        if ((conn_params == NULL) ||
            !ble_gap_interval_is_integer_multiple(conn_params->itvl_min << 1,
                                                  conn_params->itvl_max << 1)) {
            BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
            return BLE_HS_EINVAL;
        }
#endif // MYNEWT_VAL(BLE_EXT_ADV)
    }

    vs_cmd[0] = 0;
    vs_cmd[1] = scheduling_len_us & 0xfful;
    vs_cmd[2] = (scheduling_len_us >> 8) & 0xfful;
    vs_cmd[3] = (scheduling_len_us >> 16) & 0xfful;
    vs_cmd[4] = (scheduling_len_us >> 24) & 0xfful;
    rc = ble_hs_hci_send_vs_cmd(0x110, (const void *)vs_cmd, sizeof(vs_cmd), NULL, 0);
    if (rc != 0) {
        return rc;
    }

    ble_gap_multi_conn.scheduling_len_set = true;
#if MYNEWT_VAL(BLE_EXT_ADV)
    rc = ble_gap_ext_connect(multi_conn_params->own_addr_type, multi_conn_params->peer_addr,
                             multi_conn_params->duration_ms, multi_conn_params->phy_mask,
                             multi_conn_params->phy_1m_conn_params,
                             multi_conn_params->phy_2m_conn_params,
                             multi_conn_params->phy_coded_conn_params, cb, cb_arg);
#else
    rc = ble_gap_connect(multi_conn_params->own_addr_type, multi_conn_params->peer_addr,
                             multi_conn_params->duration_ms, multi_conn_params->phy_1m_conn_params,
                             cb, cb_arg);
#endif // MYNEWT_VAL(BLE_EXT_ADV)
    ble_gap_multi_conn.scheduling_len_set = false;

    return rc;
}
#endif // MYNEWT_VAL(BLE_ROLE_CENTRAL)
#endif

int
ble_gap_conn_active(void)
{
#if MYNEWT_VAL(BLE_ROLE_CENTRAL) || MYNEWT_VAL(BLE_ROLE_OBSERVER)
    /* Assume read is atomic; mutex not necessary. */
    return ble_gap_master.op == BLE_GAP_OP_M_CONN;
#else
    return 0;
#endif
}

/*****************************************************************************
 * $terminate connection procedure                                           *
 *****************************************************************************/
int
ble_gap_terminate_with_conn(struct ble_hs_conn *conn, uint8_t hci_reason)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hci_lc_disconnect_cp cmd;
    int rc;

    BLE_HS_DBG_ASSERT(ble_hs_locked_by_cur_task());
    if (conn->bhc_flags & BLE_HS_CONN_F_TERMINATING) {
        return BLE_HS_EALREADY;
    }

    BLE_HS_LOG(INFO, "GAP procedure initiated: terminate connection; "
                     "conn_handle=%d hci_reason=%d\n",
                     conn->bhc_handle, hci_reason);

    cmd.conn_handle = htole16(conn->bhc_handle);
    cmd.reason = hci_reason;

    rc = ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LINK_CTRL,
                                      BLE_HCI_OCF_DISCONNECT_CMD),
                                      &cmd, sizeof(cmd), NULL, 0);
    if (rc != 0) {
        return rc;
    }

    conn->bhc_flags |= BLE_HS_CONN_F_TERMINATING;
    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_terminate(uint16_t conn_handle, uint8_t hci_reason)
{
#if NIMBLE_BLE_CONNECT
    struct ble_hs_conn *conn;
    int rc;

    STATS_INC(ble_gap_stats, terminate);

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    conn = ble_hs_conn_find(conn_handle);
    if (conn == NULL) {
        BLE_HS_LOG(INFO, "GAP terminate: connection not found; "
                   "conn_handle=0x%04x\n", conn_handle);
        rc = BLE_HS_ENOTCONN;
        goto done;
    }

    rc = ble_gap_terminate_with_conn(conn, hci_reason);

done:
    ble_hs_unlock();

    if (rc != 0) {
        STATS_INC(ble_gap_stats, terminate_fail);
    }
    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

/*****************************************************************************
 * $cancel                                                                   *
 *****************************************************************************/

#if NIMBLE_BLE_CONNECT
static int
ble_gap_conn_cancel_tx(void)
{
    int rc;

    rc = ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                      BLE_HCI_OCF_LE_CREATE_CONN_CANCEL),
                           NULL, 0, NULL, 0);
    if (rc != 0) {
        return rc;
    }

    return 0;
}

static int
ble_gap_conn_cancel_no_lock(void)
{
    int rc;

    STATS_INC(ble_gap_stats, cancel);

    if (!ble_gap_conn_active()) {
        rc = BLE_HS_EALREADY;
        goto done;
    }

    BLE_HS_LOG(INFO, "GAP procedure initiated: cancel connection\n");

    rc = ble_gap_conn_cancel_tx();
    if (rc != 0) {
        goto done;
    }

    ble_gap_master.conn.cancel = 1;
    rc = 0;

done:
    if (rc != 0) {
        STATS_INC(ble_gap_stats, cancel_fail);
    }

    return rc;
}
#endif

int
ble_gap_conn_cancel(void)
{
#if MYNEWT_VAL(BLE_ROLE_CENTRAL)
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();
    rc = ble_gap_conn_cancel_no_lock();
    ble_hs_unlock();

    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif

}

/*****************************************************************************
 * $update connection parameters                                             *
 *****************************************************************************/

#if NIMBLE_BLE_CONNECT
static struct ble_gap_update_entry *
ble_gap_update_entry_alloc(void)
{
    struct ble_gap_update_entry *entry;

    entry = os_memblock_get(&ble_gap_update_entry_pool);

    if (entry != NULL) {
        memset(entry, 0, sizeof *entry);
    }

    return entry;
}
#endif

static void
ble_gap_update_entry_free(struct ble_gap_update_entry *entry)
{
#if NIMBLE_BLE_CONNECT
    int rc;

    if (entry != NULL) {
#if MYNEWT_VAL(BLE_HS_DEBUG)
        memset(entry, 0xff, sizeof *entry);
#endif

        rc = os_memblock_put(&ble_gap_update_entry_pool, entry);

	BLE_HS_DBG_ASSERT_EVAL(rc == 0);
    }
#endif
}


#if NIMBLE_BLE_CONNECT || MYNEWT_VAL(BLE_HS_DEBUG)
static struct ble_gap_update_entry *
ble_gap_update_entry_find(uint16_t conn_handle,
                          struct ble_gap_update_entry **out_prev)
{
    struct ble_gap_update_entry *entry = NULL;
    struct ble_gap_update_entry *prev;

    BLE_HS_DBG_ASSERT(ble_hs_locked_by_cur_task());

    prev = NULL;
    SLIST_FOREACH(entry, &ble_gap_update_entries, next) {
        if (entry->conn_handle == conn_handle) {
            break;
        }

        prev = entry;
    }

    if (out_prev != NULL) {
        *out_prev = prev;
    }

    return entry;
}
#endif

static struct ble_gap_update_entry *
ble_gap_update_entry_remove(uint16_t conn_handle)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_update_entry *entry;
    struct ble_gap_update_entry *prev;

    entry = ble_gap_update_entry_find(conn_handle, &prev);
    if (entry != NULL) {
        if (prev == NULL) {
            SLIST_REMOVE_HEAD(&ble_gap_update_entries, next);
        } else {
            SLIST_NEXT(prev, next) = SLIST_NEXT(entry, next);
        }
        ble_hs_timer_resched();
    }

    return entry;
#else
    return NULL;
#endif
}

#if NIMBLE_BLE_CONNECT
static void
ble_gap_update_l2cap_cb(uint16_t conn_handle, int status, void *arg)
{
    struct ble_gap_update_entry *entry;

    /* Report failures and rejections.  Success gets reported when the
     * controller sends the connection update complete event.
     */

    ble_hs_lock();
    entry = ble_gap_update_entry_remove(conn_handle);
    ble_hs_unlock();

    if (entry != NULL) {
        ble_gap_update_entry_free(entry);
        if (status != 0) {
            ble_gap_update_notify(conn_handle, status);
        }
        /* On success let's wait for the controller to notify about update */
    }
}

static int
ble_gap_tx_param_pos_reply(uint16_t conn_handle,
                           struct ble_gap_upd_params *params)
{
    struct ble_hci_le_rem_conn_param_rr_cp cmd;

    cmd.conn_handle = htole16(conn_handle);
    cmd.conn_itvl_min = htole16(params->itvl_min);
    cmd.conn_itvl_max = htole16(params->itvl_max);
    cmd.conn_latency = htole16(params->latency);
    cmd.supervision_timeout = htole16(params->supervision_timeout);
    cmd.min_ce = htole16(params->min_ce_len);
    cmd.max_ce = htole16(params->max_ce_len);

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_REM_CONN_PARAM_RR),
                             &cmd, sizeof(cmd), NULL, 0);
}

static int
ble_gap_tx_param_neg_reply(uint16_t conn_handle, uint8_t reject_reason)
{
    struct ble_hci_le_rem_conn_params_nrr_cp cmd;

    cmd.conn_handle = htole16(conn_handle);
    cmd.reason = reject_reason;

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_REM_CONN_PARAM_NRR),
                                     &cmd, sizeof(cmd), NULL, 0);
}
#endif

void
ble_gap_rx_param_req(const struct ble_hci_ev_le_subev_rem_conn_param_req *ev)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_upd_params peer_params;
    struct ble_gap_upd_params self_params;
    struct ble_gap_event event;
    uint16_t conn_handle;
    int rc;

    peer_params.itvl_min = le16toh(ev->min_interval);
    peer_params.itvl_max = le16toh(ev->max_interval);
    peer_params.latency = le16toh(ev->latency);
    peer_params.supervision_timeout = le16toh(ev->timeout);
    peer_params.min_ce_len = 0;
    peer_params.max_ce_len = 0;

    /* Copy the peer params into the self params to make it easy on the
     * application.  The application callback will change only the fields which
     * it finds unsuitable.
     */
    self_params = peer_params;

    conn_handle = le16toh(ev->conn_handle);

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_CONN_UPDATE_REQ;
    event.conn_update_req.conn_handle = conn_handle;
    event.conn_update_req.self_params = &self_params;
    event.conn_update_req.peer_params = &peer_params;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    {
        struct ble_gap_defer_meta meta;
        struct ble_hs_conn *conn;
        enum ble_gap_defer_result defer_rc;
        bool defer_app_cb;

        ble_hs_lock();
        conn = ble_hs_conn_find(conn_handle);
        defer_app_cb = (conn != NULL && !conn->bhc_connect_delivered);
        ble_hs_unlock();

        if (defer_app_cb) {
            memset(&meta, 0, sizeof meta);
            meta.upd_peer = &peer_params;
            meta.upd_self = &self_params;

            defer_rc = ble_gap_defer_event(conn_handle, &event, &meta);
            if (defer_rc == BLE_GAP_DEFER_QUEUED) {
                /*
                 * Vol 6 Part B §5.1.7.2 / HCI §7.7.65.6: reply to the Controller
                 * after queuing; deliver the application callback when the
                 * deferred events are drained.
                 */
                rc = ble_gap_tx_param_pos_reply(conn_handle, &self_params);
                if (rc != 0) {
                    ble_gap_update_failed(conn_handle, rc);
                }
                return;
            }
            if (defer_rc == BLE_GAP_DEFER_FAILED) {
                BLE_HS_LOG(ERROR,
                           "ble_gap_rx_param_req: defer failed; conn=%u\n",
                           conn_handle);
                if (!ble_gap_connect_delivered(conn_handle)) {
                    rc = ble_gap_tx_param_neg_reply(conn_handle, BLE_ERR_CONN_PARMS);
                    if (rc != 0) {
                        BLE_HS_LOG(ERROR,
                                   "ble_gap_rx_param_req: negative reply failed; "
                                   "conn=%u rc=%d\n",
                                   conn_handle, rc);
                    }
                    return;
                }
            }

            /* NOT_NEEDED, or FAILED after CONNECT was delivered: normal path. */
        }
    }
#endif

    rc = ble_gap_call_conn_event_cb(&event, conn_handle);
    if (rc == BLE_HS_ENOTCONN) {
        ble_gap_tx_param_neg_reply(conn_handle, BLE_ERR_CONN_PARMS);
        return;
    }
    if (rc == 0) {
        rc = ble_gap_tx_param_pos_reply(conn_handle, &self_params);
        if (rc != 0) {
            ble_gap_update_failed(conn_handle, rc);
        }
    } else {
        ble_gap_tx_param_neg_reply(conn_handle, BLE_ERR_CONN_PARMS);
    }
#endif
}

#if NIMBLE_BLE_CONNECT
static int
ble_gap_update_tx(uint16_t conn_handle,
                  const struct ble_gap_upd_params *params)
{
    struct ble_hci_le_conn_update_cp cmd;

    cmd.conn_handle = htole16(conn_handle);
    cmd.conn_itvl_min = htole16(params->itvl_min);
    cmd.conn_itvl_max = htole16(params->itvl_max);
    cmd.conn_latency = htole16(params->latency);
    cmd.supervision_timeout = htole16(params->supervision_timeout);
    cmd.min_ce_len = htole16(params->min_ce_len);
    cmd.max_ce_len = htole16(params->max_ce_len);

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                                        BLE_HCI_OCF_LE_CONN_UPDATE),
                                        &cmd, sizeof(cmd), NULL, 0);
}

static bool
ble_gap_validate_conn_params(const struct ble_gap_upd_params *params)
{

    /* Requirements from Bluetooth spec. v4.2 [Vol 2, Part E], 7.8.18 */
    if (params->itvl_min > params->itvl_max) {
        return false;
    }

    if (params->itvl_min < BLE_HOST_CONN_PARAM_ITVL_MIN ||
        params->itvl_max > BLE_HCI_CONN_ITVL_MAX) {
        return false;
    }

    if (params->latency > 0x01F3) {
        return false;
    }

    /* According to specification mentioned above we should make sure that:
     * supervision_timeout_ms > (1 + latency) * 2 * max_interval_ms
     *    =>
     * supervision_timeout * 10 ms > (1 + latency) * 2 * itvl_max * 1.25ms
     */
    if (params->supervision_timeout <=
                   (((1 + params->latency) * params->itvl_max) / 4)) {
        return false;
    }

    if (params->supervision_timeout < 0x000A || params->supervision_timeout > 0xC80) {
        return false;
    }

    if (params->min_ce_len > params->max_ce_len) {
        return false;
    }

    return true;
}
#endif

int
ble_gap_update_params(uint16_t conn_handle,
                      const struct ble_gap_upd_params *params)
{
#if NIMBLE_BLE_CONNECT
    struct ble_l2cap_sig_update_params l2cap_params;
    struct ble_gap_update_entry *entry;
    struct ble_gap_update_entry *dup;
    struct ble_hs_conn *conn;
    int l2cap_update;
    int rc;

    l2cap_update = 0;

    if (params == NULL) {
        return BLE_HS_EINVAL;
    }

    /* Validate parameters with a spec */
    if (!ble_gap_validate_conn_params(params)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    STATS_INC(ble_gap_stats, update);
    memset(&l2cap_params, 0, sizeof l2cap_params);
    entry = NULL;

    ble_hs_lock();

    conn = ble_hs_conn_find(conn_handle);
    if (conn == NULL) {
        BLE_HS_LOG(INFO, "GAP update_params: connection not found; "
                   "conn_handle=0x%04x\n", conn_handle);
        rc = BLE_HS_ENOTCONN;
        goto done;
    }

    /* Don't allow two concurrent updates to the same connection. */
    dup = ble_gap_update_entry_find(conn_handle, NULL);
    if (dup != NULL) {
        BLE_HS_LOG(INFO, "GAP update_params: update already in progress; "
                   "conn_handle=0x%04x\n", conn_handle);
        rc = BLE_HS_EALREADY;
        goto done;
    }

    entry = ble_gap_update_entry_alloc();
    if (entry == NULL) {
        BLE_HS_LOG(INFO, "GAP update_params: entry alloc failed; "
                   "conn_handle=0x%04x\n", conn_handle);
        rc = BLE_HS_ENOMEM;
        goto done;
    }

    entry->conn_handle = conn_handle;
    entry->params = *params;

    entry->exp_os_ticks = ble_npl_time_get() +
                          ble_npl_time_ms_to_ticks32(BLE_GAP_UPDATE_TIMEOUT_MS);

    BLE_HS_LOG(INFO, "GAP procedure initiated: ");
    ble_gap_log_update(conn_handle, params);
    BLE_HS_LOG(INFO, "\n");

    /*
     * If LL update procedure is not supported on this connection and we are
     * the slave, fail over to the L2CAP update procedure.
     */
#if MYNEWT_VAL(BT_NIMBLE_MEM_OPTIMIZATION)
    if (conn->supported_feat == 0 &&
            !(conn->bhc_flags & BLE_HS_CONN_F_MASTER)) {
#else
    if ((conn->supported_feat & BLE_HS_HCI_LE_FEAT_CONN_PARAM_REQUEST) == 0 &&
            !(conn->bhc_flags & BLE_HS_CONN_F_MASTER)) {
#endif
        l2cap_update = 1;
        rc = 0;
    } else {
        rc = ble_gap_update_tx(conn_handle, params);
    }

done:
    ble_hs_unlock();

    if (!l2cap_update) {
        ble_hs_timer_resched();
    } else {
        ble_gap_update_to_l2cap(params, &l2cap_params);

        rc = ble_l2cap_sig_update(conn_handle, &l2cap_params,
                                              ble_gap_update_l2cap_cb, NULL);
    }

    ble_hs_lock();
    dup = ble_gap_update_entry_find(conn_handle, NULL);
    if (rc == 0 && dup == NULL) {
        SLIST_INSERT_HEAD(&ble_gap_update_entries, entry, next);
    } else {
        ble_gap_update_entry_free(entry);
        if (dup != NULL) {
            rc = BLE_HS_EALREADY;
        }
        STATS_INC(ble_gap_stats, update_fail);
    }
    ble_hs_unlock();

    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

#if NIMBLE_BLE_CONNECT
int
ble_gap_set_data_len(uint16_t conn_handle, uint16_t tx_octets,
                     uint16_t tx_time)
{
    /* Check if host has triggered Set data len for same parameters
     * which are currently set in controller.
     * If yes, then just return event to host indicating success
     * since controller will not send any event in this scenario
     */
    struct ble_hs_conn *conn;

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    ble_hs_unlock();

    if (conn != NULL && conn->bhc_max_tx_time == tx_time && conn->bhc_max_tx_octets == tx_octets) {
        struct ble_gap_event event;

        memset(&event, 0, sizeof event);
        event.type = BLE_GAP_EVENT_DATA_LEN_CHG;
        event.data_len_chg.max_tx_octets = conn->bhc_max_tx_octets;
        event.data_len_chg.max_rx_octets = conn->bhc_max_rx_octets;
        event.data_len_chg.max_tx_time = conn->bhc_max_tx_time;
        event.data_len_chg.max_rx_time = conn->bhc_max_rx_time;
        event.data_len_chg.conn_handle = conn_handle;

        ble_gap_event_listener_call(&event);
        ble_gap_call_conn_event_cb(&event, conn_handle);
	return 0;
    }

    return ble_hs_hci_util_set_data_len(conn_handle, tx_octets, tx_time);
}
#endif

int
ble_gap_read_sugg_def_data_len(uint16_t *out_sugg_max_tx_octets,
                               uint16_t *out_sugg_max_tx_time)
{
#if NIMBLE_BLE_CONNECT
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }
    return ble_hs_hci_util_read_sugg_def_data_len(out_sugg_max_tx_octets,
                                                  out_sugg_max_tx_time);
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_write_sugg_def_data_len(uint16_t sugg_max_tx_octets,
                                uint16_t sugg_max_tx_time)
{
#if NIMBLE_BLE_CONNECT
    return ble_hs_hci_util_write_sugg_def_data_len(sugg_max_tx_octets,
                                                   sugg_max_tx_time);
#else
    return BLE_HS_ENOTSUP;
#endif
}

/*****************************************************************************
* $security                                                                  *
*****************************************************************************/
int
ble_gap_security_initiate(uint16_t conn_handle)
{
#if NIMBLE_BLE_SM
    struct ble_store_value_sec value_sec;
    struct ble_store_key_sec key_sec;
    struct ble_hs_conn_addrs addrs;
    ble_hs_conn_flags_t conn_flags;
    struct ble_hs_conn *conn;
    int rc;

    STATS_INC(ble_gap_stats, security_initiate);

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();

    conn = ble_hs_conn_find(conn_handle);
    if (conn != NULL) {
        conn_flags = conn->bhc_flags;
        ble_hs_conn_addrs(conn, &addrs);

        memset(&key_sec, 0, sizeof key_sec);
        key_sec.peer_addr = addrs.peer_id_addr;
    }
    ble_hs_unlock();

    if (conn == NULL) {
        rc = BLE_HS_ENOTCONN;
        goto done;
    }

    if (conn_flags & BLE_HS_CONN_F_MASTER) {
        /* Search the security database for an LTK for this peer.  If one
         * is found, perform the encryption procedure rather than the pairing
         * procedure.
         */
        rc = ble_store_read_peer_sec(&key_sec, &value_sec);
        if (rc == 0 && value_sec.ltk_present) {
            rc = ble_sm_enc_initiate(conn_handle, value_sec.key_size,
                                     value_sec.ltk, value_sec.ediv,
                                     value_sec.rand_num,
                                     value_sec.authenticated);
            if (rc != 0) {
                goto done;
            }
        } else {
            rc = ble_sm_pair_initiate(conn_handle);
            if (rc != 0) {
                goto done;
            }
        }
    } else {
        rc = ble_sm_slave_initiate(conn_handle);
        if (rc != 0) {
            goto done;
        }
    }

    rc = 0;

done:
    if (rc != 0) {
        STATS_INC(ble_gap_stats, security_initiate_fail);
    }

    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_dev_authorization(uint16_t conn_handle, bool authorized)
{
#if NIMBLE_BLE_SM
    struct ble_hs_conn *conn;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);

    if (conn != NULL) {
        if (!(conn->bhc_sec_state.authenticated)) {
           // Device should be authenticated before authorization
           BLE_HS_LOG(ERROR, "Authorized should occur after successful Authentication(MITM protection) \n");
           ble_hs_unlock();
           BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EAUTHOR);
           return BLE_HS_EAUTHOR;
        }

        // Update connection security flags
        if (authorized) {
            conn->bhc_sec_state.authorize = 1;
        } else {
            conn->bhc_sec_state.authorize = 0;
        }

    }
    ble_hs_unlock();

    if (conn == NULL) {
        // Connection handle not found
        BLE_HS_LOG(ERROR, "Can't find connection \n");
        return BLE_HS_ENOTCONN;
    }

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_pair_initiate(uint16_t conn_handle)
{
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    rc = ble_hs_atomic_conn_flags(conn_handle, NULL);
    if (rc != 0) {
        return rc;
    }

    rc = ble_sm_pair_initiate(conn_handle);

    return rc;
}

int
ble_gap_encryption_initiate(uint16_t conn_handle,
                            uint8_t key_size,
                            const uint8_t *ltk,
                            uint16_t ediv,
                            uint64_t rand_val,
                            int auth)
{
#if NIMBLE_BLE_SM
    ble_hs_conn_flags_t conn_flags;
    int rc;

    if (ltk == NULL) {
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    rc = ble_hs_atomic_conn_flags(conn_handle, &conn_flags);
    if (rc != 0) {
        return rc;
    }

    if (!(conn_flags & BLE_HS_CONN_F_MASTER)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EROLE);
        return BLE_HS_EROLE;
    }

    rc = ble_sm_enc_initiate(conn_handle, key_size, ltk,
                             ediv, rand_val, auth);
    return rc;
#else
    return BLE_HS_ENOTSUP;
#endif
}

#if NIMBLE_BLE_SM && MYNEWT_VAL(BLE_SMP_ID_RESET) && (MYNEWT_VAL(BLE_STORE_MAX_BONDS) > 0)
static void
ble_gap_reset_irk(void)
{
    ble_addr_t oldest_peer_id_addr[MYNEWT_VAL(BLE_STORE_MAX_BONDS)];
    struct ble_store_value_local_irk  value_local_irk;
    struct ble_store_key_local_irk key_local_irk;
    uint8_t local_id[BLE_DEV_ADDR_LEN];
    int have_local_id;
    int rc, num_peers;
    uint8_t tmp_addr[6];

    num_peers = 0;
    rc = ble_store_util_bonded_peers(&oldest_peer_id_addr[0], &num_peers,
                                     MYNEWT_VAL(BLE_STORE_MAX_BONDS));
    if (rc != 0) {
        return;
    }

    if (num_peers != 0) {
        return ;
    }

    memset(&key_local_irk, 0, sizeof key_local_irk);
    memset(&value_local_irk, 0x0, sizeof value_local_irk);

    rc = ble_hs_id_copy_addr(BLE_ADDR_PUBLIC, local_id, NULL);
    have_local_id = (rc == 0);

    if (have_local_id) {
        memcpy(key_local_irk.addr.val, local_id, BLE_DEV_ADDR_LEN);
    }

    key_local_irk.addr.type = BLE_ADDR_PUBLIC;

    ble_store_delete_local_irk(&key_local_irk);

#if MYNEWT_VAL(BLE_HS_PVCY)
    ble_hs_pvcy_set_default_irk();

    /* For controller-based privacy, HCI LE_Remove_Device_From_Resolving_List
     * cannot run while advertising or scanning is active. Host-based privacy
     * uses a software resolving list and needs no preemption.
     */
#if !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_preempt();
#endif

    //Remove the previous entry pertaining to 00:00:00:00:00:00 address
    memset(tmp_addr, 0, 6);
    rc = ble_hs_pvcy_remove_entry(0, tmp_addr);
#if !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    ble_gap_preempt_done();
#endif
    if (rc != 0) {
        BLE_HS_LOG(INFO, "Failed to remove old all zero IRK");
        return;
    }

    ble_hs_pvcy_set_our_irk(NULL);

    BLE_HS_LOG(INFO,"Local IRK Reset");
#endif
}
#endif

static int
ble_gap_unpair_ex(const ble_addr_t *peer_addr, bool terminate)
{

#if NIMBLE_BLE_SM
    int rc, err = 0;
    struct ble_hs_conn *conn;
    union ble_store_value value;
    union ble_store_key key;
    ble_addr_t *new_addr = (ble_addr_t *) peer_addr;
#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    int defer_add_pending = 0;
#endif

    if (peer_addr == NULL) {
        return BLE_HS_EINVAL;
    }

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if (ble_addr_cmp(peer_addr, BLE_ADDR_ANY) == 0) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    ble_hs_lock();

    conn = ble_hs_conn_find_by_addr(peer_addr);
    if (conn != NULL) {
#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && MYNEWT_VAL(BLE_HS_PVCY) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
        /* The peer IRK add was deferred and has not been pushed to the
         * controller resolving list yet. Cancel the pending deferred add so it
         * is not resurrected at disconnect, and remember that there is nothing
         * to remove from the controller resolving list. */
        if (conn->bhc_deferred_pvcy_add) {
            conn->bhc_deferred_pvcy_add = 0;
            conn->bhc_deferred_pvcy_replace = 0;
            defer_add_pending = 1;
        }
#endif
        if (terminate) {
            ble_gap_terminate_with_conn(conn, BLE_ERR_REM_USER_CONN_TERM);
        }
    }

    ble_hs_unlock();

    memset(&key,0,sizeof(key));
    key.rpa_rec.peer_rpa_addr = *peer_addr;

    rc = ble_store_read(BLE_STORE_OBJ_TYPE_PEER_ADDR, &key, &value);

    if (!rc) {
        new_addr = &(value.rpa_rec.peer_addr);
#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
        /* Host privacy may lack peer_dev_rec while the identity still sits on
         * the software RL (e.g. partial bond). Remove by resolved identity
         * here so delete_peer cannot miss it.
         */
        ble_hs_pvcy_remove_entry(new_addr->type, new_addr->val);
#endif
    } else {
#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
        /* No rpa_rec — remove using the address the app passed. */
        ble_hs_pvcy_remove_entry(peer_addr->type, peer_addr->val);
#endif
    }

    memset(&key, 0, sizeof(key));
    key.sec.peer_addr = *new_addr;

    rc = ble_store_read(BLE_STORE_OBJ_TYPE_PEER_SEC, &key, &value);

    /* Prefer peer_sec for IRK removal; fall back to our_sec existence check.
     * Always attempt delete_peer so partial/asymmetric bond records are cleared.
     */
    if (!rc) {
        if (value.sec.irk_present) {
#if MYNEWT_VAL(BLE_HS_PVCY)
#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) && !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
            /* If the peer IRK add was deferred and never applied to the
             * controller resolving list, there is nothing to remove; issuing
             * the HCI remove would only fail with Unknown Connection
             * Identifier (0x02). Skip it in that case. */
            if (!defer_add_pending)
#endif
            {
                /* For controller-based privacy, the HCI LE_Remove_Device_From_
                 * Resolving_List command cannot be issued while advertising or
                 * scanning is active.  Preempt GAP procedures temporarily to
                 * satisfy this constraint, mirroring ble_hs_pvcy_add_entry().
                 * For host-based privacy the resolving list is a software list,
                 * so no preemption is required. */
#if !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
                ble_gap_preempt();
#endif
                rc = ble_hs_pvcy_remove_entry(key.sec.peer_addr.type,key.sec.peer_addr.val);
#if !MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
                ble_gap_preempt_done();
#endif
                if (rc != 0) {
                    BLE_HS_LOG(ERROR, "Error while removing IRK , rc = %x\n",rc);
                }
            }
#endif
        }
    } else {
        rc = ble_store_read(BLE_STORE_OBJ_TYPE_OUR_SEC, &key, &value);
        if (rc != 0) {
            BLE_HS_LOG(ERROR, "No record found for the given address in ble store, rc = %x\n",
                       rc);
            err = rc;
        }
    }

    rc = ble_store_util_delete_peer(&key.sec.peer_addr);
    if (rc != 0) {
        BLE_HS_LOG(ERROR, "Error while removing peer records , rc = %x\n", rc);
        if (err == 0) {
            err = rc;
        }
    }

#if MYNEWT_VAL(BLE_SMP_ID_RESET) && (MYNEWT_VAL(BLE_STORE_MAX_BONDS) > 0)
    /* There are tracking risks associated with using a fixed or static IRK.
     * A best-practices approach, when all pairing and bonding records are deleted,
     * assign a new randomly-generated IRK.
     */
    ble_gap_reset_irk();
#endif

    if (err) {
        return err;
    }

    return 0;
#else
    (void)terminate;
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_unpair(const ble_addr_t *peer_addr)
{
    return ble_gap_unpair_ex(peer_addr, true);
}

int
ble_gap_unpair_keep_conn(const ble_addr_t *peer_addr)
{
    return ble_gap_unpair_ex(peer_addr, false);
}

int
ble_gap_unpair_oldest_peer(void)
{
#if NIMBLE_BLE_SM && MYNEWT_VAL(BLE_STORE_MAX_BONDS)
    ble_addr_t oldest_peer_id_addr[MYNEWT_VAL(BLE_STORE_MAX_BONDS)];
    int num_peers;
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    rc = ble_store_util_bonded_peers(
            &oldest_peer_id_addr[0], &num_peers, MYNEWT_VAL(BLE_STORE_MAX_BONDS));
    if (rc != 0) {
        return rc;
    }

    if (num_peers == 0) {
        return BLE_HS_ENOENT;
    }

    rc = ble_gap_unpair(&oldest_peer_id_addr[0]);
    if (rc != 0) {
        return rc;
    }

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_unpair_oldest_except(const ble_addr_t *peer_addr)
{
#if NIMBLE_BLE_SM
#if MYNEWT_VAL(BLE_STORE_MAX_BONDS)
    ble_addr_t peer_id_addrs[MYNEWT_VAL(BLE_STORE_MAX_BONDS)];
    int num_peers;
    int rc, i;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    rc = ble_store_util_bonded_peers(
            &peer_id_addrs[0], &num_peers, MYNEWT_VAL(BLE_STORE_MAX_BONDS));
    if (rc != 0) {
        return rc;
    }

    if (num_peers == 0) {
        return BLE_HS_ENOENT;
    }

    for (i = 0; i < num_peers; i++) {
        if (ble_addr_cmp(peer_addr, &peer_id_addrs[i]) != 0) {
            break;
        }
    }

    if (i >= num_peers) {
        return BLE_HS_ENOENT;
    }

    return ble_gap_unpair(&peer_id_addrs[i]);
#else
    return BLE_HS_ENOTSUP;
#endif
#else
    return BLE_HS_ENOTSUP;
#endif
}

void
ble_gap_passkey_event(uint16_t conn_handle,
                      struct ble_gap_passkey_params *passkey_params)
{
#if NIMBLE_BLE_SM && NIMBLE_BLE_CONNECT
    struct ble_gap_event event;

    BLE_HS_LOG(DEBUG, "send passkey action request %d\n",
               passkey_params->action);
#if MYNEWT_VAL(STATIC_PASSKEY)
    /* Check if static passkey is configured and handle automatically */
    if (ble_hs_cfg.sm_static_passkey) {
        struct ble_sm_io pk;
        int rc;

        if (passkey_params->action == BLE_SM_IOACT_STATIC) {
            pk.action = BLE_SM_IOACT_STATIC;
            pk.passkey = ble_hs_cfg.sm_static_passkey_val;
            rc = ble_sm_inject_io(conn_handle, &pk);
            if (rc == 0) {
                BLE_HS_LOG(INFO, "static passkey injected");
                return;
            }
        }
    }
#endif

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_PASSKEY_ACTION;
    event.passkey.conn_handle = conn_handle;
    event.passkey.params = *passkey_params;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    switch (ble_gap_defer_event(conn_handle, &event, NULL)) {
    case BLE_GAP_DEFER_QUEUED:
        return;
    case BLE_GAP_DEFER_NOT_NEEDED:
        ble_gap_event_listener_call(&event);
        ble_gap_call_conn_event_cb(&event, conn_handle);
        break;
    case BLE_GAP_DEFER_FAILED:
        BLE_HS_LOG(ERROR,
                   "ble_gap_passkey_event: defer failed; conn=%u\n",
                   conn_handle);
        if (!ble_gap_connect_delivered(conn_handle)) {
            struct ble_sm_result res;

            memset(&res, 0, sizeof res);
            res.sm_err = BLE_SM_ERR_UNSPECIFIED;
            res.app_status = BLE_HS_SM_US_ERR(BLE_SM_ERR_UNSPECIFIED);
            res.enc_cb = 1;
            ble_sm_process_result(conn_handle, &res, true);
            return;
        }
        ble_gap_event_listener_call(&event);
        ble_gap_call_conn_event_cb(&event, conn_handle);
        break;
    }
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
#endif
}

void
ble_gap_enc_event(uint16_t conn_handle, int status,
                  int security_restored, int bonded)
{
#if NIMBLE_BLE_SM && NIMBLE_BLE_CONNECT
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_ENC_CHANGE;
    event.enc_change.conn_handle = conn_handle;
    event.enc_change.status = status;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    {
        struct ble_gap_defer_meta meta;

        memset(&meta, 0, sizeof meta);
        meta.enc_security_restored = security_restored;
        meta.enc_bonded = bonded;

        switch (ble_gap_defer_event(conn_handle, &event, &meta)) {
        case BLE_GAP_DEFER_QUEUED:
            return;
        case BLE_GAP_DEFER_NOT_NEEDED:
            break;
        case BLE_GAP_DEFER_FAILED:
            BLE_HS_LOG(ERROR,
                       "ble_gap_enc_event: defer failed; conn=%u status=%d\n",
                       conn_handle, status);
            if (!ble_gap_connect_delivered(conn_handle)) {
                ble_gap_enc_side_effects(conn_handle, status,
                                         security_restored, bonded);
                return;
            }
            break;
        }
    }
#endif

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
    ble_gap_enc_side_effects(conn_handle, status, security_restored, bonded);
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);

#if MYNEWT_VAL(BLE_GATTC) && MYNEWT_VAL(BLE_GATTC_AUTO_PAIR)
    ble_gattc_recover_gatt_proc(conn_handle, status);
#endif

    if (status != 0) {
        return;
    }

    /* If encryption succeeded and encryption has been restored for bonded device,
     * notify gatt server so it has chance to send notification/indication if needed.
     */
#if MYNEWT_VAL(BLE_GATTS)
    if (security_restored) {
        ble_gatts_bonding_restored(conn_handle);
#if MYNEWT_VAL(BLE_GATT_CACHING)
        ble_gattc_cache_conn_bonding_restored(conn_handle);
#endif
        return;
    }
#endif

    /* If this is fresh pairing and bonding has been established,
     * notify gatt server about that so previous subscriptions (before bonding)
     * can be stored.
     */
#if MYNEWT_VAL(BLE_GATTS)
    if (bonded) {
        ble_gatts_bonding_established(conn_handle);
#if MYNEWT_VAL(BLE_GATT_CACHING)
        ble_gattc_cache_conn_bonding_established(conn_handle);
#endif
    }

#endif
#endif /* MYNEWT_VAL(BLE_DEFER_CONN_EVENTS) */

#endif
}

void
ble_gap_identity_event(uint16_t conn_handle, const ble_addr_t *peer_id_addr)
{
#if NIMBLE_BLE_SM && NIMBLE_BLE_CONNECT
    struct ble_gap_event event;

    BLE_HS_LOG(DEBUG, "send identity changed");

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_IDENTITY_RESOLVED;
    event.identity_resolved.conn_handle = conn_handle;
    event.identity_resolved.peer_id_addr = *peer_id_addr;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    ble_gap_notify_conn_event(conn_handle, &event);
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
#endif
}

int
ble_gap_repeat_pairing_event(const struct ble_gap_repeat_pairing *rp)
{
#if NIMBLE_BLE_SM && NIMBLE_BLE_CONNECT
   int rc;

#if MYNEWT_VAL(BLE_HANDLE_REPEAT_PAIRING_DELETION)
    /* Delete pairing internally instead of expecting host to do so */
    struct ble_gap_conn_desc desc;
    rc = ble_gap_conn_find(rp->conn_handle, &desc);
    assert(rc == 0);
    rc = ble_store_util_delete_peer(&desc.peer_id_addr);
    if (rc != 0) {
        return BLE_GAP_REPEAT_PAIRING_IGNORE;
    }
    return BLE_GAP_REPEAT_PAIRING_RETRY;
#else
    struct ble_gap_event event;
    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_REPEAT_PAIRING;
    event.repeat_pairing = *rp;
    rc = ble_gap_call_conn_event_cb(&event, rp->conn_handle);
    return rc;
#endif
#else
    return 0;
#endif
}

void
ble_gap_pairing_complete_event(uint16_t conn_handle, int status)
{
#if NIMBLE_BLE_SM && NIMBLE_BLE_CONNECT
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_PARING_COMPLETE;
    event.pairing_complete.conn_handle = conn_handle;
    event.pairing_complete.status = status;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    switch (ble_gap_defer_event(conn_handle, &event, NULL)) {
    case BLE_GAP_DEFER_QUEUED:
        return;
    case BLE_GAP_DEFER_NOT_NEEDED:
        ble_gap_event_listener_call(&event);
        ble_gap_call_conn_event_cb(&event, conn_handle);
        break;
    case BLE_GAP_DEFER_FAILED:
        BLE_HS_LOG(ERROR,
                   "ble_gap_pairing_complete_event: defer failed; conn=%u\n",
                   conn_handle);
        if (!ble_gap_connect_delivered(conn_handle)) {
            return;
        }
        ble_gap_event_listener_call(&event);
        ble_gap_call_conn_event_cb(&event, conn_handle);
        break;
    }
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
#endif
}
/*****************************************************************************
 * $cache                                                                     *
 *****************************************************************************/
#if MYNEWT_VAL(BLE_GATT_CACHING_ASSOC_ENABLE)
void
ble_gap_assoc_event(uint16_t conn_handle, int status, uint8_t cache_state)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_CACHE_ASSOC;
    event.cache_assoc.conn_handle = conn_handle;
    event.cache_assoc.status = status;
    event.cache_assoc.cache_state = cache_state;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    switch (ble_gap_defer_event(conn_handle, &event, NULL)) {
    case BLE_GAP_DEFER_QUEUED:
        return;
    case BLE_GAP_DEFER_NOT_NEEDED:
        ble_gap_call_conn_event_cb(&event, conn_handle);
        break;
    case BLE_GAP_DEFER_FAILED:
        BLE_HS_LOG(ERROR,
                   "ble_gap_assoc_event: defer failed; conn=%u\n",
                   conn_handle);
        if (!ble_gap_connect_delivered(conn_handle)) {
            return;
        }
        ble_gap_call_conn_event_cb(&event, conn_handle);
        break;
    }
#else
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
#endif
}
#endif

/*****************************************************************************
 * $rssi                                                                     *
 *****************************************************************************/

int
ble_gap_conn_rssi(uint16_t conn_handle, int8_t *out_rssi)
{
    int rc;

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    rc = ble_hs_hci_util_read_rssi(conn_handle, out_rssi);
    return rc;
}

/*****************************************************************************
 * $notify                                                                   *
 *****************************************************************************/

void
ble_gap_notify_rx_event(uint16_t conn_handle, uint16_t attr_handle,
                        struct os_mbuf *om, int is_indication)
{
#if (MYNEWT_VAL(BLE_GATT_NOTIFY) || MYNEWT_VAL(BLE_GATT_INDICATE)) && NIMBLE_BLE_CONNECT

    struct ble_gap_event event;

#if MYNEWT_VAL(BLE_GATT_CACHING) && MYNEWT_VAL(BLE_GATTC)
    uint16_t start_handle;
    uint16_t end_handle;

    uint16_t svc_changed_handle = ble_gattc_cache_conn_get_svc_changed_handle(conn_handle);
#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    if (svc_changed_handle != 0 && attr_handle == svc_changed_handle && OS_MBUF_PKTLEN(om) >= 4) {
#else
    if (svc_changed_handle != 0xFFFF && attr_handle == svc_changed_handle && OS_MBUF_PKTLEN(om) >= 4) {
#endif
        uint8_t buf[4];
        os_mbuf_copydata(om, 0, 4, buf);
        start_handle = get_le16(buf);
        end_handle = get_le16(buf + 2);
        ble_gattc_cache_conn_update(conn_handle, start_handle, end_handle);
    }
#endif

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_NOTIFY_RX;
    event.notify_rx.conn_handle = conn_handle;
    event.notify_rx.attr_handle = attr_handle;
    event.notify_rx.om = om;
    event.notify_rx.indication = is_indication;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    {
        enum ble_gap_defer_result defer_rc;

        defer_rc = ble_gap_defer_event(conn_handle, &event, NULL);
        if (defer_rc == BLE_GAP_DEFER_QUEUED) {
            return;
        }
        if (defer_rc == BLE_GAP_DEFER_FAILED) {
            BLE_HS_LOG(ERROR,
                       "ble_gap_notify_rx_event: defer failed; conn=%u\n",
                       conn_handle);
            if (!ble_gap_connect_delivered(conn_handle)) {
                os_mbuf_free_chain(event.notify_rx.om);
                return;
            }
        }
    }
#endif

    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);

    os_mbuf_free_chain(event.notify_rx.om);
#else
    os_mbuf_free_chain(om);
#endif
}

void
ble_gap_notify_tx_event(int status, uint16_t conn_handle, uint16_t attr_handle,
                        int is_indication)
{
#if (MYNEWT_VAL(BLE_GATT_NOTIFY) || MYNEWT_VAL(BLE_GATT_INDICATE)) && NIMBLE_BLE_CONNECT
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_NOTIFY_TX;
    event.notify_tx.conn_handle = conn_handle;
    event.notify_tx.status = status;
    event.notify_tx.attr_handle = attr_handle;
    event.notify_tx.indication = is_indication;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    ble_gap_notify_conn_event(conn_handle, &event);
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
#endif
}

/*****************************************************************************
 * $subscribe                                                                *
 *****************************************************************************/

void
ble_gap_subscribe_event(uint16_t conn_handle, uint16_t attr_handle,
                        uint8_t reason,
                        uint8_t prev_notify, uint8_t cur_notify,
                        uint8_t prev_indicate, uint8_t cur_indicate)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_event event;

    BLE_HS_DBG_ASSERT(prev_notify != cur_notify ||
                      prev_indicate != cur_indicate);
    BLE_HS_DBG_ASSERT(reason == BLE_GAP_SUBSCRIBE_REASON_WRITE ||
                      reason == BLE_GAP_SUBSCRIBE_REASON_TERM  ||
                      reason == BLE_GAP_SUBSCRIBE_REASON_RESTORE);

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_SUBSCRIBE;
    event.subscribe.conn_handle = conn_handle;
    event.subscribe.attr_handle = attr_handle;
    event.subscribe.reason = reason;
    event.subscribe.prev_notify = !!prev_notify;
    event.subscribe.cur_notify = !!cur_notify;
    event.subscribe.prev_indicate = !!prev_indicate;
    event.subscribe.cur_indicate = !!cur_indicate;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    ble_gap_notify_conn_event(conn_handle, &event);
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
#endif
}

/*****************************************************************************
 * $mtu                                                                      *
 *****************************************************************************/

void
ble_gap_mtu_event(uint16_t conn_handle, uint16_t cid, uint16_t mtu)
{
#if NIMBLE_BLE_CONNECT
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_MTU;
    event.mtu.conn_handle = conn_handle;
    event.mtu.channel_id = cid;
    event.mtu.value = mtu;

#if MYNEWT_VAL(BLE_DEFER_CONN_EVENTS)
    ble_gap_notify_conn_event(conn_handle, &event);
#else
    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
#endif
}

#if MYNEWT_VAL(BLE_HCI_VS)
void
ble_gap_vs_hci_event(const void *buf, uint8_t len)
{
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_VS_HCI;
    event.vs_hci.ev = buf;
    event.vs_hci.length = len;

    ble_gap_event_listener_call(&event);
}

int
ble_hs_send_vs_event_mask(uint32_t event_mask)
{
    struct ble_hci_vs_set_event_mask_cp cmd;

    /* Populate command */
    cmd.event_mask = htole32(event_mask);

    /* Send command via HCI */
    return ble_hs_hci_send_vs_cmd(BLE_HCI_OCF_VS_SET_EVT_MASK,
                           &cmd, sizeof(cmd), NULL, 0);
}
#endif

#if MYNEWT_VAL(BT_NIMBLE_MEM_OPTIMIZATION)
uint8_t
ble_gap_authorize_event(uint16_t conn_handle, uint16_t attr_handle,
                        uint8_t is_read)
#else
int
ble_gap_authorize_event(uint16_t conn_handle, uint16_t attr_handle,
                        int is_read)
#endif
{
#if MYNEWT_VAL(BLE_ROLE_PERIPHERAL)
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_AUTHORIZE;
    event.authorize.conn_handle = conn_handle;
    event.authorize.attr_handle = attr_handle;
    event.authorize.is_read = is_read;

    ble_gap_call_conn_event_cb(&event, conn_handle);

    /* Make sure reject is sent back if the application
     * sets response to anything but accept.
     */
    if (event.authorize.out_response != BLE_GAP_AUTHORIZE_ACCEPT) {
        return BLE_GAP_AUTHORIZE_REJECT;
    }
    return event.authorize.out_response;
#endif
    return BLE_GAP_AUTHORIZE_REJECT;
}

#if MYNEWT_VAL(BLE_DTM_MODE_TEST)
void
ble_gap_rx_test_evt(const void *buf, uint8_t len)
{
    struct ble_gap_event event;
    struct ble_hci_ev_command_complete *cmd_complete = (void *) buf;
    uint8_t status;

    if (buf == NULL || len < sizeof(*cmd_complete)) {
        return;
    }

    status = cmd_complete->status;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_TEST_UPDATE;
    event.dtm_state.status = status ;
    event.dtm_state.update_evt = BLE_GAP_DTM_RX_START_EVT;
    event.dtm_state.num_pkt = 0;

    ble_gap_event_listener_call(&event);
}

void
ble_gap_tx_test_evt(const void *buf, uint8_t len)
{
    struct ble_gap_event event;
    struct ble_hci_ev_command_complete *cmd_complete = (void *) buf;
    uint8_t status;

    if (buf == NULL || len < sizeof(*cmd_complete)) {
        return;
    }

    status = cmd_complete->status;

    memset(&event, 0, sizeof event);

    event.type = BLE_GAP_EVENT_TEST_UPDATE;
    event.dtm_state.status = status ;
    event.dtm_state.update_evt = BLE_GAP_DTM_TX_START_EVT;
    event.dtm_state.num_pkt = 0;

    ble_gap_event_listener_call(&event);
}

void
ble_gap_end_test_evt(const void *buf, uint8_t len)
{
    struct ble_gap_event event;
    struct ble_hci_ev_command_complete *cmd_complete = (void *) buf;
    uint8_t status;
    uint16_t num_pkt;

    if (buf == NULL || len < sizeof(*cmd_complete)) {
        return;
    }

    status = cmd_complete->status;
    num_pkt = 0;
    if (len >= sizeof(*cmd_complete) + sizeof(num_pkt)) {
        num_pkt = get_le16(cmd_complete->return_params);
    }

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_TEST_UPDATE;
    event.dtm_state.status = status ;
    event.dtm_state.update_evt = BLE_GAP_DTM_END_EVT;
    event.dtm_state.num_pkt = num_pkt;

    ble_gap_event_listener_call(&event);
}
#endif

/*****************************************************************************
 * EATT                                                                      *
 *****************************************************************************/
void
ble_gap_eatt_event(uint16_t conn_handle, uint8_t status, uint16_t cid)
{
#if MYNEWT_VAL(BLE_EATT_CHAN_NUM) > 0
    struct ble_gap_event event;

    memset(&event, 0, sizeof event);
    event.type = BLE_GAP_EVENT_EATT;

    event.eatt.conn_handle = conn_handle;
    event.eatt.status = status;
    event.eatt.cid = cid;

    ble_gap_event_listener_call(&event);
    ble_gap_call_conn_event_cb(&event, conn_handle);
#endif
}

/*****************************************************************************
 * $preempt                                                                  *
 *****************************************************************************/

void
ble_gap_preempt_no_lock(void)
{
    int rc;
    int i;

    (void)rc;
    (void)i;

#if NIMBLE_BLE_ADVERTISE
#if MYNEWT_VAL(BLE_EXT_ADV)
    for (i = 0; i < BLE_ADV_INSTANCES; i++) {
        rc = ble_gap_ext_adv_stop_no_lock(i);
        if (rc == 0) {
            ble_gap_slave[i].preempted = 1;
        }
    }
#else
    rc = ble_gap_adv_stop_no_lock();
    if (rc == 0) {
        ble_gap_slave[0].preempted = 1;
    }
#endif
#endif

#if NIMBLE_BLE_CONNECT
    rc = ble_gap_conn_cancel_no_lock();
    if (rc == 0) {
        ble_gap_master.preempted_op = BLE_GAP_OP_M_CONN;
    }
#endif

#if NIMBLE_BLE_SCAN
    ble_gap_event_fn *preempt_disc_cb;
    void *preempt_disc_cb_arg;

    preempt_disc_cb = NULL;
    preempt_disc_cb_arg = NULL;
    if (ble_gap_master.op == BLE_GAP_OP_M_DISC) {
        preempt_disc_cb = ble_gap_master.cb;
        preempt_disc_cb_arg = ble_gap_master.cb_arg;
    }
    rc = ble_gap_disc_cancel_no_lock();
    if (rc == 0) {
        ble_gap_master.preempted_op = BLE_GAP_OP_M_DISC;
        ble_gap_master.cb = preempt_disc_cb;
        ble_gap_master.cb_arg = preempt_disc_cb_arg;
    }
#endif
}

/**
 * @brief Preempts the GAP if it is not already preempted.
 *
 * Aborts all active GAP procedures and prevents new ones from being started.
 * This function is used to ensure an idle GAP so that the controller's
 * resolving list can be modified.  When done accessing the resolving list, the
 * caller must call `ble_gap_preempt_done()` to permit new GAP procedures.
 *
 * On preemption, all aborted GAP procedures are reported with a status or
 * reason code of BLE_HS_EPREEMPTED.  An attempt to initiate a new GAP
 * procedure during preemption fails with a return code of BLE_HS_EPREEMPTED.
 */
void
ble_gap_preempt(void)
{
    ble_hs_lock();

    if (!ble_gap_is_preempted()) {
        ble_gap_preempt_no_lock();
    }

    ble_hs_unlock();
}

/**
 * Takes GAP out of the preempted state, allowing new GAP procedures to be
 * initiated.  This function should only be called after a call to
 * `ble_gap_preempt()`.
 */

#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
static struct ble_npl_mutex preempt_done_mutex;
#endif

static bool gap_preempt_mutex_initialized;

void
ble_gap_preempt_done(void)
{
    struct ble_gap_event event;
    ble_gap_event_fn *master_cb;
    void *master_arg;
    int disc_preempted;
    int i;
#if !MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    static struct {
        ble_gap_event_fn *cb;
        void *arg;
    } slaves[BLE_ADV_INSTANCES];
#endif

    if (!gap_preempt_mutex_initialized) {
        return;
    }

    master_cb = NULL;
    master_arg = NULL;

    disc_preempted = 0;

    /* Protects slaves from accessing by multiple threads */
    ble_npl_mutex_pend(&preempt_done_mutex, 0xFFFFFFFF);

    memset(slaves, 0, sizeof(slaves));

    ble_hs_lock();

    for (i = 0; i < BLE_ADV_INSTANCES; i++) {
        if (ble_gap_slave[i].preempted) {
            ble_gap_slave[i].preempted = 0;
            slaves[i].cb = ble_gap_slave[i].cb;
            slaves[i].arg = ble_gap_slave[i].cb_arg;
        }
    }

    if (ble_gap_master.preempted_op == BLE_GAP_OP_M_DISC) {
        ble_gap_master.preempted_op = BLE_GAP_OP_NULL;
        disc_preempted = 1;
        master_cb = ble_gap_master.cb;
        master_arg = ble_gap_master.cb_arg;
    }

    ble_hs_unlock();

    event.type = BLE_GAP_EVENT_ADV_COMPLETE;
    event.adv_complete.reason = BLE_HS_EPREEMPTED;

    for (i = 0; i < BLE_ADV_INSTANCES; i++) {
        if (slaves[i].cb) {
#if MYNEWT_VAL(BLE_EXT_ADV)
            event.adv_complete.instance = i;
            event.adv_complete.conn_handle = BLE_HS_CONN_HANDLE_NONE;
#endif
            ble_gap_call_event_cb(&event, slaves[i].cb, slaves[i].arg);
        }
    }
    ble_npl_mutex_release(&preempt_done_mutex);

    if (disc_preempted) {
        event.type = BLE_GAP_EVENT_DISC_COMPLETE;
        event.disc_complete.reason = BLE_HS_EPREEMPTED;
        ble_gap_call_event_cb(&event, master_cb, master_arg);
    }
}

int
ble_gap_event_listener_register(struct ble_gap_event_listener *listener,
                                ble_gap_event_fn *fn, void *arg)
{
    struct ble_gap_event_listener *evl = NULL;
    int rc;

    SLIST_FOREACH(evl, &ble_gap_event_listener_list, link) {
        if (evl == listener) {
            break;
        }
    }

    if (!evl) {
        if (fn) {
            memset(listener, 0, sizeof(*listener));
            listener->fn = fn;
            listener->arg = arg;
            SLIST_INSERT_HEAD(&ble_gap_event_listener_list, listener, link);
            rc = 0;
        } else {
            rc = BLE_HS_EINVAL;
        }
    } else {
        rc = BLE_HS_EALREADY;
    }

    return rc;
}

int
ble_gap_event_listener_unregister(struct ble_gap_event_listener *listener)
{
    struct ble_gap_event_listener *evl;
    struct ble_gap_event_listener *prev;

    /*
     * We check if element exists on the list only for sanity to let caller
     * know whether it registered its listener before.
     */

    prev = NULL;
    SLIST_FOREACH(evl, &ble_gap_event_listener_list, link) {
        if (evl == listener) {
            if (prev == NULL) {
                SLIST_REMOVE_HEAD(&ble_gap_event_listener_list, link);
            } else {
                SLIST_NEXT(prev, link) = SLIST_NEXT(evl, link);
            }
            return 0;
        }
        prev = evl;
    }

    return BLE_HS_ENOENT;
}

static int
ble_gap_event_listener_call(struct ble_gap_event *event)
{
    struct ble_gap_event_listener *evl = NULL;
    struct ble_gap_event_listener *evl_next;

    SLIST_FOREACH_SAFE(evl, &ble_gap_event_listener_list, link, evl_next) {
        evl->fn(event, evl->arg);
    }

    return 0;
}

#if MYNEWT_VAL(BLE_ISO)
int
ble_gap_create_cis(uint8_t cis_cnt, const struct ble_hci_le_create_cis_params *params,
                   ble_gap_event_fn *cb, void *cb_arg)
{
    int rc;

    ble_hs_lock();

    rc = ble_hs_hci_create_cis(cis_cnt, params);
    if (!rc) {
        ble_gap_cis.cb = cb;
        ble_gap_cis.cb_arg = cb_arg;
    }

    ble_hs_unlock();

    return rc;
}

int
ble_gap_accept_cis_request(uint16_t cis_handle, ble_gap_event_fn *cb, void *cb_arg)
{
    int rc;

    ble_hs_lock();

    rc = ble_hs_hci_accept_cis_request(cis_handle);
    if (!rc) {
        ble_gap_cis.cb = cb;
        ble_gap_cis.cb_arg = cb_arg;
    }

    ble_hs_unlock();

    return rc;
}

int
ble_gap_reject_cis_request(uint16_t cis_handle, uint8_t reason)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }
    int rc;

    ble_hs_lock();

    rc = ble_hs_hci_reject_cis_request(cis_handle, reason);

    ble_hs_unlock();

    return rc;
}

int
ble_gap_iso_disconnect(uint16_t cis_handle, uint8_t reason)
{
    struct ble_hci_lc_disconnect_cp cmd;
    int rc;

    ble_hs_lock();

    cmd.conn_handle = htole16(cis_handle);
    cmd.reason = reason;

    rc = ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LINK_CTRL,
                                      BLE_HCI_OCF_DISCONNECT_CMD),
                                      &cmd, sizeof(cmd), NULL, 0);

    ble_hs_unlock();

    return rc;
}

int
ble_gap_create_big(uint8_t big_handle, uint8_t adv_handle, uint8_t num_bis,
                   uint32_t sdu_interval, uint16_t max_sdu, uint16_t max_transport_latency,
                   uint8_t rtn, uint8_t phy, uint8_t packing, uint8_t framing,
                   uint8_t encryption, uint8_t broadcast_code[16],
                   ble_gap_event_fn *cb, void *cb_arg)
{
    int rc;

    if (num_bis == 0 || num_bis > MYNEWT_VAL(BLE_ISO_BIS_PER_BIG)) {
        return BLE_HS_EINVAL;
    }

    ble_hs_lock();

    rc = ble_hs_hci_create_big(big_handle, adv_handle, num_bis, sdu_interval,
                               max_sdu, max_transport_latency, rtn, phy,
                               packing, framing, encryption, broadcast_code);
    if (!rc) {
        ble_gap_big_brd.cb = cb;
        ble_gap_big_brd.cb_arg = cb_arg;
    }

    ble_hs_unlock();

    return rc;
}

#if MYNEWT_VAL(BLE_ISO_TEST)
int
ble_gap_create_big_test(uint8_t big_handle, uint8_t adv_handle, uint8_t num_bis,
                        uint32_t sdu_interval, uint16_t iso_interval, uint8_t nse,
                        uint16_t max_sdu, uint16_t max_pdu, uint8_t phy,
                        uint8_t packing, uint8_t framing, uint8_t bn, uint8_t irc,
                        uint8_t pto, uint8_t encryption, uint8_t broadcast_code[16],
                        ble_gap_event_fn *cb, void *cb_arg)
{
    int rc;

    if (num_bis == 0 || num_bis > MYNEWT_VAL(BLE_ISO_BIS_PER_BIG)) {
        return BLE_HS_EINVAL;
    }

    ble_hs_lock();

    rc = ble_hs_hci_create_big_test(big_handle, adv_handle, num_bis, sdu_interval,
                                    iso_interval, nse, max_sdu, max_pdu, phy,
                                    packing, framing, bn, irc, pto, encryption,
                                    broadcast_code);
    if (!rc) {
        ble_gap_big_brd.cb = cb;
        ble_gap_big_brd.cb_arg = cb_arg;
    }

    ble_hs_unlock();

    return rc;
}
#endif /* MYNEWT_VAL(BLE_ISO_TEST) */

int
ble_gap_terminate_big(uint8_t big_handle, uint8_t reason)
{
    int rc;

    ble_hs_lock();

    rc = ble_hs_hci_terminate_big(big_handle, reason);

    ble_hs_unlock();

    return rc;
}

int
ble_gap_big_create_sync(uint8_t big_handle, uint16_t sync_handle,
                        uint8_t encryption, uint8_t broadcast_code[16],
                        uint8_t mse, uint16_t sync_timeout,
                        uint8_t num_bis, uint8_t *bis_index,
                        ble_gap_event_fn *cb, void *cb_arg)
{
    int rc;

    ble_hs_lock();

    rc = ble_hs_hci_big_create_sync(big_handle, sync_handle, encryption,
                                    broadcast_code, mse, sync_timeout,
                                    num_bis, bis_index);
    if (!rc) {
        ble_gap_big_snc.cb = cb;
        ble_gap_big_snc.cb_arg = cb_arg;
    }

    ble_hs_unlock();

    return rc;
}

int
ble_gap_big_terminate_sync(uint8_t big_handle)
{
    int rc;

    ble_hs_lock();

    rc = ble_hs_hci_big_terminate_sync(big_handle);
    if (rc == 0) {
        ble_gap_big_snc.cb = NULL;
        ble_gap_big_snc.cb_arg = NULL;
    }

    ble_hs_unlock();

    return rc;
}
#endif /* MYNEWT_VAL(BLE_ISO) */

/*****************************************************************************
 * $init                                                                     *
 *****************************************************************************/

int
ble_gap_init(void)
{
    int rc;

    if (gap_preempt_mutex_initialized) {
        return 0;
    }

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (ble_gap_vars == NULL) {
        ble_gap_vars = nimble_platform_mem_calloc(1, sizeof(ble_gap_vars_t));
        if (ble_gap_vars == NULL) {
            rc = BLE_HS_ENOMEM;
            goto err;
        }
    }

#if !MYNEWT_VAL(MP_RUNTIME_ALLOC)
    size_t update_entry_mem_size = OS_MEMPOOL_SIZE(MYNEWT_VAL(BLE_GAP_MAX_PENDING_CONN_PARAM_UPDATE),
                                   sizeof(struct ble_gap_update_entry)) * sizeof(os_membuf_t);

    if (!ble_gap_update_entry_mem) {
        ble_gap_update_entry_mem = nimble_platform_mem_calloc(1, update_entry_mem_size);
        if (!ble_gap_update_entry_mem) {
            rc = BLE_HS_ENOMEM;
            goto err;
        }
    }
#endif
#endif

    memset(ble_gap_slave, 0, sizeof(ble_gap_slave));

#if MYNEWT_VAL(OPTIMIZE_MULTI_CONN)
    memset(&ble_gap_multi_conn, 0, sizeof(ble_gap_multi_conn));
#endif

#if MYNEWT_VAL(BLE_PERIODIC_ADV)
    memset(&ble_gap_sync, 0, sizeof(ble_gap_sync));
#endif

#if MYNEWT_VAL(BLE_ISO)
    memset(&ble_gap_cis, 0, sizeof(ble_gap_cis));
    memset(&ble_gap_big_brd, 0, sizeof(ble_gap_big_brd));
    memset(&ble_gap_big_snc, 0, sizeof(ble_gap_big_snc));
#endif /* MYNEWT_VAL(BLE_ISO) */

    rc = ble_npl_mutex_init(&preempt_done_mutex);

    if (rc) {
        BLE_HS_LOG(ERROR, "mutex init failed with reason %d \n", rc);
        goto err;
    }
    gap_preempt_mutex_initialized = true;

    SLIST_INIT(&ble_gap_update_entries);
    SLIST_INIT(&ble_gap_event_listener_list);

    rc = os_mempool_init(&ble_gap_update_entry_pool,
                         MYNEWT_VAL(BLE_GAP_MAX_PENDING_CONN_PARAM_UPDATE),
                         sizeof (struct ble_gap_update_entry),
                         ble_gap_update_entry_mem,
                         "ble_gap_update");
    if (rc != 0) {
        switch (rc) {
        case OS_ENOMEM:
            rc = BLE_HS_ENOMEM;
            break;
        default:
            rc = BLE_HS_EOS;
            break;
        }
        goto err;
    }

    rc = stats_init_and_reg(
        STATS_HDR(ble_gap_stats), STATS_SIZE_INIT_PARMS(ble_gap_stats,
        STATS_SIZE_32), STATS_NAME_INIT_PARMS(ble_gap_stats), "ble_gap");
    if (rc != 0) {
        goto err;
    }

    return 0;

err:
    if (gap_preempt_mutex_initialized) {
        gap_preempt_mutex_initialized = false;
        ble_npl_mutex_deinit(&preempt_done_mutex);
    }
#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (ble_gap_vars != NULL) {
#if !MYNEWT_VAL(MP_RUNTIME_ALLOC) // Doubt
        if (ble_gap_update_entry_mem != NULL) {
            nimble_platform_mem_free(ble_gap_update_entry_mem);
            ble_gap_update_entry_mem = NULL;
        }
#endif
        os_mempool_unregister(&ble_gap_update_entry_pool);
        nimble_platform_mem_free(ble_gap_vars);
        ble_gap_vars = NULL;
    }
#endif
    return rc;
}

int
ble_gap_enh_read_transmit_power_level(uint16_t conn_handle, uint8_t phy, uint8_t *out_status, uint8_t *out_phy ,
				      uint8_t *out_curr_tx_power_level, uint8_t *out_max_tx_power_level)

{
#if MYNEWT_VAL(BLE_POWER_CONTROL)
    struct ble_hci_le_enh_read_transmit_power_level_cp cmd;
    struct ble_hci_le_enh_read_transmit_power_level_rp rsp;
    uint16_t opcode;
    int rc;

    if (out_status == NULL || out_phy == NULL ||
        out_curr_tx_power_level == NULL || out_max_tx_power_level == NULL) {
        return BLE_HS_EINVAL;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_ENH_READ_TRANSMIT_POWER_LEVEL);

    cmd.conn_handle = htole16(conn_handle);
    cmd.phy = phy;

    *out_status = 0;
    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), &rsp, sizeof(rsp));
    if (rc != 0) {
        if (rc >= BLE_HS_ERR_HCI_BASE && rc < BLE_HS_ERR_HCI_BASE + 0x100) {
            *out_status = rc - BLE_HS_ERR_HCI_BASE;
        }
        return rc;
    }
    *out_status = 0;

    *out_phy = rsp.phy;
    *out_curr_tx_power_level = rsp.curr_tx_power_level;
    *out_max_tx_power_level = rsp.max_tx_power_level;

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_read_remote_transmit_power_level(uint16_t conn_handle,
				      uint8_t phy)
{
#if MYNEWT_VAL(BLE_POWER_CONTROL)
    struct ble_hci_le_read_remote_transmit_power_level_cp cmd;
    uint16_t opcode;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_READ_REMOTE_TRANSMIT_POWER_LEVEL);

    cmd.conn_handle = htole16(conn_handle);
    cmd.phy = phy;

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_set_path_loss_reporting_param(uint16_t conn_handle,
				      uint8_t high_threshold,
				      uint8_t high_hysteresis,
				      uint8_t low_threshold,
				      uint8_t low_hysteresis,
				      uint16_t min_time_spent)
{
#if MYNEWT_VAL(BLE_POWER_CONTROL)
    struct ble_hci_le_set_path_loss_report_param_cp cmd;
    uint16_t opcode;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PATH_LOSS_REPORT_PARAM);

    cmd.conn_handle = htole16(conn_handle);
    cmd.high_threshold = high_threshold;
    cmd.high_hysteresis = high_hysteresis;
    cmd.low_threshold = low_threshold;
    cmd.low_hysteresis = low_hysteresis;
    cmd.min_time_spent = htole16(min_time_spent);

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_set_path_loss_reporting_enable(uint16_t conn_handle,
				       uint8_t enable)
{
#if MYNEWT_VAL(BLE_POWER_CONTROL)
    struct ble_hci_le_set_path_loss_report_enable_cp cmd;
    uint16_t opcode;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_PATH_LOSS_REPORT_ENABLE);

    cmd.conn_handle = htole16(conn_handle);
    cmd.enable = enable;

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
#else
    return BLE_HS_ENOTSUP;
#endif
}

int
ble_gap_set_transmit_power_reporting_enable(uint16_t conn_handle,
					    uint8_t local_enable,
					    uint8_t remote_enable)
{
#if MYNEWT_VAL(BLE_POWER_CONTROL)
    struct ble_hci_le_set_transmit_power_report_enable_cp cmd;
    uint16_t opcode;

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_SET_TRANS_PWR_REPORT_ENABLE);

    cmd.conn_handle = htole16(conn_handle);
    cmd.local_enable = local_enable;
    cmd.remote_enable = remote_enable;

    return ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), NULL, 0);
#else
    return BLE_HS_ENOTSUP;
#endif
}

#if MYNEWT_VAL(BLE_UTIL_API)
int
ble_gap_rd_local_resolv_addr(uint8_t peer_addr_type, const ble_addr_t *peer_addr,
		             uint8_t *out_addr)
{
    struct ble_hci_le_rd_local_resolv_addr_cp cmd;
    struct ble_hci_le_rd_local_resolv_addr_rp rsp;
    uint16_t opcode;
    int rc;

    if (peer_addr == NULL || out_addr == NULL) {
        return BLE_HS_EINVAL;
    }

    opcode = BLE_HCI_OP(BLE_HCI_OGF_LE, BLE_HCI_OCF_LE_RD_LOCAL_RESOLV_ADDR);

    cmd.peer_addr_type = peer_addr_type;
    memcpy(&cmd.peer_id_addr, peer_addr->val, sizeof(cmd.peer_id_addr));

    rc = ble_hs_hci_cmd_tx(opcode, &cmd, sizeof(cmd), &rsp, sizeof(rsp));

    if (rc!=0) {
        return rc;
    }

    memcpy(out_addr, &rsp.rpa, sizeof(rsp.rpa));

    return 0;
}
#endif

int
ble_gap_read_local_irk(uint8_t * out_irk)
{
#if MYNEWT_VAL(BLE_HS_PVCY)
    const uint8_t * local_irk;
    int rc;

    if (out_irk == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    rc = ble_hs_pvcy_our_irk(&local_irk);
    if (rc != 0) {
        return rc;
    }
    memcpy(out_irk, local_irk, 16);

    return 0;
#else
    return BLE_HS_ENOTSUP;
#endif
}

#if MYNEWT_VAL(BLE_HCI_VS)
#if MYNEWT_VAL(BLE_POWER_CONTROL)
static int
ble_gap_pcl_param_validate(struct ble_gap_set_auto_pcl_params *params)
{
   int8_t eff_upper, eff_lower;

   if (params == NULL) {
       return BLE_HS_EINVAL;
   }

   eff_lower = params->m1_lower_limit ? params->m1_lower_limit : ESP_1M_LOW;
   eff_upper = params->m1_upper_limit ? params->m1_upper_limit : ESP_1M_HIGH;
   if (eff_upper < eff_lower) {
       BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
       return BLE_HS_EINVAL;
   }

#if MYNEWT_VAL(BLE_LL_CFG_FEAT_LE_2M_PHY)
   eff_lower = params->m2_lower_limit ? params->m2_lower_limit : ESP_2M_LOW;
   eff_upper = params->m2_upper_limit ? params->m2_upper_limit : ESP_2M_HIGH;
   if (eff_upper < eff_lower) {
       BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
       return BLE_HS_EINVAL;
   }
#endif

#if MYNEWT_VAL(BLE_LL_CFG_FEAT_LE_CODED_PHY)
    eff_lower = params->s2_lower_limit ? params->s2_lower_limit : ESP_S2_LOW;
    eff_upper = params->s2_upper_limit ? params->s2_upper_limit : ESP_S2_HIGH;
    if (eff_upper < eff_lower) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    eff_lower = params->s8_lower_limit ? params->s8_lower_limit : ESP_S8_LOW;
    eff_upper = params->s8_upper_limit ? params->s8_upper_limit : ESP_S8_HIGH;
    if (eff_upper < eff_lower) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }
#endif

   return 0;
}

int
ble_gap_set_auto_pcl_param(struct ble_gap_set_auto_pcl_params *params)
 {
    int8_t vs_cmd[11] = { 0, 0,
	                 ESP_1M_LOW, ESP_1M_HIGH,
		         ESP_2M_LOW, ESP_2M_HIGH,
		         ESP_S2_LOW, ESP_S2_HIGH,
		         ESP_S8_LOW, ESP_S8_HIGH,
			 ESP_MIN_TIME };

    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    if(ble_gap_pcl_param_validate(params)) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    vs_cmd[0] = (uint8_t)(params->conn_handle & 0xFF);
    vs_cmd[1] = (uint8_t)((params->conn_handle >> 8) & 0xFF);

    if(params->m1_lower_limit)
        vs_cmd[2] = params->m1_lower_limit;

    if(params->m1_upper_limit)
        vs_cmd[3] = params->m1_upper_limit;

#if MYNEWT_VAL(BLE_LL_CFG_FEAT_LE_2M_PHY)
    if(params->m2_lower_limit)
        vs_cmd[4] = params->m2_lower_limit;

    if(params->m2_upper_limit)
        vs_cmd[5] = params->m2_upper_limit;
#endif

#if MYNEWT_VAL(BLE_LL_CFG_FEAT_LE_CODED_PHY)
    if(params->s2_lower_limit)
        vs_cmd[6] = params->s2_lower_limit;

    if(params->s2_upper_limit)
        vs_cmd[7] = params->s2_upper_limit;

    if(params->s8_lower_limit)
        vs_cmd[8] = params->s8_lower_limit;

    if(params->s8_upper_limit)
        vs_cmd[9] = params->s8_upper_limit;
#endif

    if(params->min_time_spent)
        vs_cmd[10] = params->min_time_spent;

    return ble_hs_hci_send_vs_cmd(BLE_HCI_OCF_VS_PCL_SET_RSSI ,
                           &vs_cmd, sizeof(vs_cmd), NULL, 0);
}
#endif

int
ble_gap_duplicate_exception_list(uint8_t subcode, uint32_t type, uint8_t *value, void *cb)
{
    uint8_t device_info_array[1 + 4 + BLE_DEV_ADDR_LEN] = {0};

    /* value is only required for types that copy data from it */
    if (!value &&
        (type == BLE_DUPLICATE_SCAN_EXCEPTIONAL_INFO_ADV_ADDR ||
         type == BLE_DUPLICATE_SCAN_EXCEPTIONAL_INFO_MESH_LINK_ID)) {
        return BLE_HS_EINVAL;
    }

    device_info_array[0] = subcode;
    device_info_array[1] = type & 0xff;
    device_info_array[2] = (type >> 8) & 0xff;
    device_info_array[3] = (type >> 16) & 0xff;
    device_info_array[4] = (type >> 24) & 0xff;
    switch (type)
    {
        case BLE_DUPLICATE_SCAN_EXCEPTIONAL_INFO_ADV_ADDR:
            swap_buf(&device_info_array[5], value, BLE_DEV_ADDR_LEN);
            break;
        case BLE_DUPLICATE_SCAN_EXCEPTIONAL_INFO_MESH_LINK_ID:
            memcpy(&device_info_array[5], value, 4);
            break;
        case BLE_DUPLICATE_SCAN_EXCEPTIONAL_INFO_MESH_BEACON_TYPE:
            //do nothing
            break;
        case BLE_DUPLICATE_SCAN_EXCEPTIONAL_INFO_MESH_PROV_SRV_ADV:
            //do nothing
            break;
        case BLE_DUPLICATE_SCAN_EXCEPTIONAL_INFO_MESH_PROXY_SRV_ADV:
            //do nothing
            break;
        default:
            //do nothing
            break;
    }

    return ble_hs_hci_send_vs_cmd(BLE_HCI_OCF_VS_DUPLICATE_EXCEPTION_LIST,
                                &device_info_array, sizeof(device_info_array), NULL, 0);
}

int ble_gap_clear_legacy_adv(void)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    return ble_hs_hci_send_vs_cmd(BLE_HCI_OCF_VS_LEGACY_ADV_CLEAR,
		            NULL, 0, NULL, 0);
}

int ble_gap_set_chan_select(uint8_t select)
{
     return ble_hs_hci_send_vs_cmd(BLE_HCI_OCF_VS_SET_CHAN_SELECT,
                            &select, 1, NULL, 0);
}

int ble_gap_set_scan_chan(uint8_t state, uint8_t *bitmap)
{
    uint8_t vs_cmd[6];
    memset(vs_cmd, 0x0, sizeof(vs_cmd));

    vs_cmd[0] = state;

    if (bitmap == NULL) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }
    memcpy(&vs_cmd[1], bitmap, 5);

    return ble_hs_hci_send_vs_cmd(BLE_HCI_OCF_VS_SET_SCAN_CHAN,
		           &vs_cmd, sizeof(vs_cmd), NULL, 0);
}

#if MYNEWT_VAL(BLE_ADV_SEND_CONSTANT_DID)
int ble_gap_set_adv_constant_did(uint16_t handle, uint8_t enable, uint16_t did)
{
    /* Manually serialize to avoid struct-padding issues (uint8_t enable followed
     * by uint16_t did would get a padding byte without __packed). Consistent with
     * the pattern used by other VS commands in this file. */
    uint8_t vs_cmd[5];
    put_le16(vs_cmd + 0, handle);
    vs_cmd[2] = enable;
    put_le16(vs_cmd + 3, did);
    return ble_hs_hci_send_vs_cmd(BLE_HCI_OCF_VS_SET_ADV_DID,
                                  vs_cmd, sizeof(vs_cmd), NULL, 0);
}
#endif // MYNEWT_VAL(BLE_ADV_SEND_CONSTANT_DID)

#if MYNEWT_VAL(BLE_SCAN_ALLOW_ENH_ADI_FILTER)
/* filter list in format struct ble_gap_adi_filter_entry */
int ble_gap_config_ext_scan_adi_filter(uint8_t enable, uint8_t did_filter, uint8_t sid_cnt,
                                        struct ble_gap_adi_filter_entry *filter_list[])
{
    uint8_t vs_cmd[64];

    memset(vs_cmd, 0x0, sizeof(vs_cmd));
    if (sid_cnt > 15) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    vs_cmd[0] = enable;
    vs_cmd[1] = did_filter;
    vs_cmd[2] = sid_cnt;
    memcpy(&vs_cmd[3], filter_list, sid_cnt * sizeof(struct ble_gap_adi_filter_entry *));

    return ble_hs_hci_send_vs_cmd(BLE_HCI_OCF_VS_SET_SCAN_SID,
		           &vs_cmd, sid_cnt * sizeof(struct ble_gap_adi_filter_entry *) + 3, NULL, 0);
}
#endif // MYNEWT_VAL(BLE_SCAN_ALLOW_ENH_ADI_FILTER)
#endif

#if MYNEWT_VAL(BLE_UTIL_API)
int
ble_gap_set_data_related_addr_change_param(uint8_t adv_handle, uint8_t change_reason)
{
    int rc;

    if (!ble_hs_is_enabled()) {
         return BLE_HS_EDISABLED;
    }

    if (adv_handle >= BLE_ADV_INSTANCES) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    ble_hs_lock();
    rc = ble_hs_hci_util_set_data_addr_change(adv_handle, change_reason);
    ble_hs_unlock();

    return rc;
}
#endif

#if MYNEWT_VAL(BLE_DTM_MODE_TEST)
int
ble_gap_dtm_tx_start(uint8_t tx_chan, uint8_t test_data_len, uint8_t payload)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    return ble_hs_hci_dtm_tx_start(tx_chan, test_data_len, payload);
}

int
ble_gap_dtm_rx_start(uint8_t rx_chan)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    return ble_hs_hci_dtm_rx_start(rx_chan);
}

int
ble_gap_dtm_stop(void)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    return ble_hs_hci_dtm_stop();
}

int
ble_gap_dtm_enh_tx_start(uint8_t tx_chan, uint8_t test_data_len, uint8_t payload,
		         uint8_t phy)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    return ble_hs_hci_dtm_enh_tx_start(tx_chan, test_data_len, payload, phy);
}

int
ble_gap_dtm_enh_rx_start(uint8_t rx_chan, uint8_t index, uint8_t phy)
{
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }

    return ble_hs_hci_dtm_enh_rx_start(rx_chan, index, phy);
}
#endif

int
ble_gap_rd_all_local_supp_features(uint8_t *status, uint8_t *max_page, uint8_t *le_features)
{
    return ble_hs_hci_rd_all_local_supp_features(status, max_page, le_features);
}

int
ble_gap_rd_all_remote_features(uint16_t conn_handle, uint8_t page_requested)
{
    return ble_hs_hci_rd_all_remote_features(conn_handle, page_requested);
}

void
ble_gap_deinit(void)
{
    if (gap_preempt_mutex_initialized) {
        gap_preempt_mutex_initialized = false;
        ble_npl_mutex_deinit(&preempt_done_mutex);
    }

#if MYNEWT_VAL(BLE_STATIC_TO_DYNAMIC)
    if (ble_gap_vars != NULL) {
#if !MYNEWT_VAL(MP_RUNTIME_ALLOC) // Doubt
        if (ble_gap_update_entry_mem != NULL) {
            nimble_platform_mem_free(ble_gap_update_entry_mem);
            ble_gap_update_entry_mem = NULL;
        }
#endif
        os_mempool_unregister(&ble_gap_update_entry_pool);
        nimble_platform_mem_free(ble_gap_vars);
        ble_gap_vars = NULL;
    }
#endif
}

#if MYNEWT_VAL(BLE_HOST_STATUS)
int
ble_gap_host_check_status(void)
{
    int status = 0;

    struct ble_hs_conn *conn;
#if MYNEWT_VAL(BLE_STORE_MAX_BONDS)
    ble_addr_t oldest_peer_id_addr[MYNEWT_VAL(BLE_STORE_MAX_BONDS)];
    int num_peers = 0;
#endif

    /* Stop Advertising */
#if MYNEWT_VAL(BLE_EXT_ADV)
    int i;

    for (i=0; i< BLE_ADV_INSTANCES; i++) {
	if (ble_gap_ext_adv_active(i)) {
	    BLE_HS_LOG(ERROR, "Ext adv in progress for instance %d \n", i);
	    status |= BIT(BLE_GAP_STATUS_EXT_ADV);
	    break;
        }
    }

#else
#if NIMBLE_BLE_ADVERTISE || NIMBLE_BLE_CONNECT
    if (ble_gap_adv_active_instance(0)) {
        BLE_HS_LOG(ERROR, "Gap Advertising is active \n");
	status |= BIT(BLE_GAP_STATUS_ADV);
    }
#endif
#endif

    /* Stop scanning */
    if (ble_gap_disc_active()) {
        BLE_HS_LOG(ERROR, "Scanning in progress \n");
	status |= BIT(BLE_GAP_STATUS_SCAN);
    }

    /* Terminate links */
    ble_hs_lock();
    conn = ble_hs_conn_first();
    ble_hs_unlock();
    if (conn != NULL) {
        BLE_HS_LOG(ERROR, "Connection exists \n");
        status |= BIT(BLE_GAP_STATUS_CONN);
    }

#if MYNEWT_VAL(BLE_STORE_MAX_BONDS)
    /* Check for paired devices*/
    ble_store_util_bonded_peers(&oldest_peer_id_addr[0],
		    &num_peers, MYNEWT_VAL(BLE_STORE_MAX_BONDS));

    if (num_peers) {
        BLE_HS_LOG(ERROR, "Unpaired device exists\n");
	status |= BIT(BLE_GAP_STATUS_PAIRED);
    }
#endif

    /* gatts reset */
    if (ble_gatts_get_cfgable_chrs()) {
        BLE_HS_LOG(ERROR, "Gatt reset not done \n");
        status |= BIT(BLE_GAP_STATUS_GATTS);
    }

    /* Check if privacy is disabled */
#if MYNEWT_VAL(BLE_HOST_BASED_PRIVACY)
    if (is_ble_hs_resolv_enabled()) {
        BLE_HS_LOG(ERROR, "Host based Privacy not disabled \n");
        status |= BIT(BLE_GAP_STATUS_HOST_PRIVACY);
    }
#endif

    /* Periodic adv termination */
#if MYNEWT_VAL(BLE_PERIODIC_ADV)
    struct ble_hs_periodic_sync *psync;

    psync = ble_hs_periodic_sync_first();

    if (psync != NULL) {
        BLE_HS_LOG(ERROR, "Periodic adv not disabled \n");
        status |= BIT(BLE_GAP_STATUS_PERIODIC);
    }
#endif

    return status;
}
#endif

int ble_gap_set_host_feat(uint8_t bit_num, uint8_t bit_val)
{
    struct ble_hci_le_set_host_feature_cp cmd;

    if (bit_val > 0x01) {
        BLE_HS_LOG(ERROR, "%s rc=%d\n", __func__, BLE_HS_EINVAL);
        return BLE_HS_EINVAL;
    }

    cmd.bit_num=bit_num;
    cmd.bit_val=bit_val;

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                             BLE_HCI_OCF_LE_SET_HOST_FEATURE),&cmd, sizeof(cmd), NULL, 0);
}

/* Check if input is an RPA (Resolvable Private Address) */
static inline bool is_rpa(const uint8_t *addr)
{
    /* prand = 3 MSB bytes of address */
    return ((addr[5] & 0xC0) == 0x40);
}

bool ble_gap_rpa_resolve(uint8_t *rpa, uint8_t *ida, uint8_t *addr_type)
{
    if (!rpa || !ida || !addr_type) {
        return false;
    }

    if (!is_rpa(rpa)) {
        return false; /* reject public / static random / non-RPA */
    }

    /* ---- Step 1: Try peer IRKs ---- */
#if MYNEWT_VAL(BLE_STORE_MAX_BONDS) > 0
    int rc;
    int count = 0;
    ble_addr_t peer_id_addrs[MYNEWT_VAL(BLE_STORE_MAX_BONDS)];

    rc = ble_store_util_bonded_peers(&peer_id_addrs[0], &count, MYNEWT_VAL(BLE_STORE_MAX_BONDS));

    if (rc == 0 && count > 0) {
        for (int i = 0; i < count; i++) {
            struct ble_store_value_sec sec = {0};
            struct ble_store_key_sec key = {0};

            key.peer_addr = peer_id_addrs[i];
            rc = ble_store_read_peer_sec(&key, &sec);
            if (rc == 0 && sec.irk_present) {
                if (ble_hs_pvcy_resolve_with_irk(rpa, sec.irk)) {
                    /* Found a match -> copy peer identity address */
                    memcpy(ida, sec.peer_addr.val, 6);
                    *addr_type = sec.peer_addr.type; /* set type */
                    return true;
                }
            }
        }
    }
#endif

    /* ---- Step 2: Try our (local) IRKs ---- */
    struct ble_store_value_local_irk value = {0};
    struct ble_store_key_local_irk key = {0};

    if (ble_store_read_local_irk(&key, &value) == 0 &&
        ble_hs_pvcy_resolve_with_irk(rpa, value.irk)) {
        /* Match with local IRK -> return ida = 00:00:00:00:00:00 */
        memset(ida, 0, 6);
        *addr_type = BLE_ADDR_PUBLIC; /* default type */
        return true;
    }

    return false; /* No match */
}

#if MYNEWT_VAL(BLE_FRAME_SPACE_UPDATE)
int
ble_gap_frame_space_update(uint16_t conn_handle,
                           uint16_t frame_space_min,
                           uint16_t frame_space_max,
                           uint8_t phys,
                           uint16_t spacing_types)
{
#if NIMBLE_BLE_CONNECT
    if (!ble_hs_is_enabled()) {
        return BLE_HS_EDISABLED;
    }
    struct ble_hci_le_frame_space_update_cp cmd;
    struct ble_hs_conn *conn;

    ble_hs_lock();
    conn = ble_hs_conn_find(conn_handle);
    ble_hs_unlock();

    if (conn == NULL) {
        return BLE_HS_ENOTCONN;
    }

    if (frame_space_min > 10000 || frame_space_max > 10000) {
        return BLE_HS_EINVAL;
    }

    if (frame_space_min > frame_space_max) {
        return BLE_HS_EINVAL;
    }

    if ((phys & ~0x07) || (phys == 0)) {
        return BLE_HS_EINVAL;
    }

    if ((spacing_types & ~0x1F) || (spacing_types == 0)) {
        return BLE_HS_EINVAL;
    }

    cmd.conn_handle = htole16(conn_handle);
    cmd.frame_space_min = htole16(frame_space_min);
    cmd.frame_space_max = htole16(frame_space_max);
    cmd.phys = phys;
    cmd.spacing_types = htole16(spacing_types);

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                             BLE_HCI_OCF_LE_FRAME_SPACE_UPDATE), &cmd, sizeof(cmd), NULL, 0);
#else
    return BLE_HS_ENOTSUP;
#endif
}
#endif

#if MYNEWT_VAL(BLE_UTP_OTA)
int
ble_gap_enable_utp_ota_mode(uint8_t enable)
{
    struct ble_hci_le_enable_utp_ota_mode_cp cmd;

    if (enable > 1) {
        return BLE_HS_EINVAL;
    }

    cmd.enable = enable;

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                             BLE_HCI_OCF_LE_ENABLE_UTP_OTA_MODE), &cmd, sizeof(cmd), NULL, 0);
}

int
ble_gap_utp_send(uint8_t len, const uint8_t *data)
{
    uint8_t buf[sizeof(struct ble_hci_le_utp_send_cp) + 254];
    struct ble_hci_le_utp_send_cp *cmd = (void *)buf;

    if (len == 0 || len > 254) {
        return BLE_HS_EINVAL;
    }

    cmd->len = len;

    if (data == NULL)
    {
        return BLE_HS_EINVAL;
    }
    memcpy(buf + sizeof(*cmd), data, len);

    return ble_hs_hci_cmd_tx(BLE_HCI_OP(BLE_HCI_OGF_LE,
                             BLE_HCI_OCF_LE_UTP_SEND), cmd, sizeof(*cmd) + len, NULL, 0);
}
#endif

#endif /* __riscv */
