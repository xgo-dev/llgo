/* esp_wifi public-API glue for the S31 blob on llgo.
 *
 * Most public esp_wifi_* functions live in the closed-source libs here
 * (checked against the pinned blob's symbol table: esp_wifi_set_mode,
 * esp_wifi_start/stop, esp_wifi_scan_start, esp_wifi_scan_get_ap_records/
 * ap_num, esp_wifi_set_config, esp_wifi_get_mac, esp_wifi_*_internal).
 * The pieces that IDF ships as open source and the blob therefore expects
 * from its host are provided below:
 *
 *   - esp_wifi_init/deinit: the public init path (IDF's wifi_init.c, minus
 *     the light-sleep/PM/PSRAM branches this OSAL does not have, and minus
 *     esp_supplicant_init - the S31 blob carries no supplicant, so WPA
 *     handshakes are out of P1 scope; init/scan do not need it),
 *   - esp_wifi_connect/disconnect public wrappers (libmesh references them),
 *   - esp_event_handler_register/unregister + WIFI_EVENT/SC_EVENT bases
 *     (the library posts WiFi events through them; the bridge routes into
 *     the Go event dispatcher in osal/events.go),
 *   - esp_mesh_send_event_internal: weak no-op (no mesh in P1),
 *   - regulatory tables: copied verbatim from the pinned IDF
 *     (components/esp_wifi/regulatory/esp_wifi_regulatory.c - the blob
 *     reads regdomain_table/regulatory_data directly),
 *   - the wifi_init_config_t default (WIFI_INIT_CONFIG_DEFAULT shape) and
 *     scan/sta-config builders so Go callers never see C struct layouts.
 */

#include <stdbool.h>
#include <stdint.h>
#include <stddef.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

/* Console lines go through the device's retargeted write (fd 1); see
 * osi_osal.c for why the stdio FILE* path stays unused. */
static void osal_print_line(const char *s) {
    write(1, s, strlen(s));
}

#include "esp_private/wifi_os_adapter.h"
#include "private/esp_coexist_adapter.h"
#include "esp_wifi_types.h"
/* The real esp_wifi.h (wifi_init_config_t + the CONFIG defaults this file
 * mirrors) lives next to the shimmed flat copy; quoted relative include so
 * the shim esp_wifi.h does not shadow it here. */
#include "../../idfparts/include/esp_wifi/esp_wifi.h"

/* Go-side bridge (bridge.go / wifi.go) */
extern int32_t llgo_osal_event_handler_register(const char *base, int32_t id,
                                                void *fn, void *arg);
extern int32_t llgo_osal_event_handler_unregister(const char *base, int32_t id,
                                                  void *fn, void *arg);

/* Closed-source entries the wrappers call (verified blob symbols). */
extern int esp_wifi_init_internal(const wifi_init_config_t *config);
extern int esp_wifi_deinit_internal(void);
extern int esp_wifi_connect_internal(void);
extern int esp_wifi_disconnect_internal(void);
extern int esp_wifi_set_mode(uint32_t mode);
extern int esp_wifi_start(void);
extern int esp_wifi_stop(void);
extern int esp_wifi_scan_start(const wifi_scan_config_t *config, bool block);
extern int esp_wifi_scan_get_ap_num(uint16_t *number);
extern int esp_wifi_scan_get_ap_records(uint16_t *number, wifi_ap_record_t *records);
extern int esp_wifi_set_config(uint32_t ifx, wifi_config_t *conf);
extern int esp_wifi_get_config(uint32_t ifx, wifi_config_t *conf);
extern int esp_wifi_get_mac(uint32_t ifx, uint8_t mac[6]);
extern int esp_wifi_set_storage(uint32_t storage);

/* esp_phy's libphy.a (esp_phy_init.h); pulls the phy_init member with the
 * parameter tables. */
void phy_init_param_set(uint8_t param);

/* libcoexist.a: the IDF wifi_init coex branch (CONFIG_ESP_COEX_SW_COEXIST
 * builds) arms the coexist environment with exactly this sequence before
 * esp_wifi_init_internal. */
esp_err_t esp_coex_adapter_register(coex_adapter_funcs_t *funcs);
esp_err_t coex_pre_init(void);
int coex_init(void);

/* Regulatory tables from the pinned IDF (kept verbatim; see header). */
extern const wifi_regdomain_t regdomain_table[];
extern const wifi_regulatory_t regulatory_data[];

/* Defined in osi_osal.c (the coex os-adapter table libcoexist needs). */
extern coex_adapter_funcs_t g_coex_adapter_funcs;

/* ---- event bases ---- */

/* esp_event bases: pointer VARIABLES whose value is a unique string address
 * (the IDF ESP_EVENT_DEFINE_BASE shape). The blob's compiled code reads the
 * symbol and compares base values, so the array form would hand it garbage -
 * this must stay a variable, not an array. */
#include "esp_event_base.h"
esp_event_base_t const WIFI_EVENT = "WIFI_EVENT";
esp_event_base_t const SC_EVENT = "SC_EVENT";

/* Base values for the Go side (event registration compares pointers). */
uintptr_t llgo_wifi_event_base(void) { return (uintptr_t)WIFI_EVENT; }

int esp_event_handler_register(const char *event_base, int32_t event_id,
                               void *handler, void *arg) {
    return llgo_osal_event_handler_register(event_base, event_id, handler, arg);
}

int esp_event_handler_unregister(const char *event_base, int32_t event_id,
                                 void *handler, void *arg) {
    return llgo_osal_event_handler_unregister(event_base, event_id, handler, arg);
}

void esp_mesh_send_event_internal(int evt_id, void *data) {
    /* mesh is not part of P1; libmesh references this symbol but a link that
     * never runs mesh code never reaches it. */
    (void)evt_id;
    (void)data;
}

/* ---- init config ---- */

/* g_wifi_default_wpa_crypto_funcs stand-in: correct size/version, NULL
 * vectors. The blob stores the table at init; without a supplicant (P1) it
 * is never called - a connect attempt would fail at the 4-way handshake,
 * which is exactly the documented P1 boundary. */
/* NULL crypto vectors: correct size/version but no implementations. The
 * blob stores the table at init; without a supplicant (P1) it is never
 * called - a connect attempt would fail at the 4-way handshake, which is
 * exactly the documented P1 boundary. */
static const wpa_crypto_funcs_t g_osal_wpa_crypto_funcs = {
    .size = sizeof(wpa_crypto_funcs_t),
    .version = 1,
};

/* The WIFI_INIT_CONFIG_DEFAULT macro from the pinned esp_wifi.h, expanded
 * through the same sdkconfig.h the blob was built against. The crypto
 * table is filled at call time (a struct copy of a variable is not a
 * static-initializer constant in C). */
static const wifi_init_config_t g_osal_wifi_default_config = {
    .osi_funcs = &g_wifi_osi_funcs,
    .wpa_crypto_funcs = {0},
    .static_rx_buf_num = CONFIG_ESP_WIFI_STATIC_RX_BUFFER_NUM,
    .dynamic_rx_buf_num = CONFIG_ESP_WIFI_DYNAMIC_RX_BUFFER_NUM,
    .tx_buf_type = CONFIG_ESP_WIFI_TX_BUFFER_TYPE,
#ifdef CONFIG_ESP_WIFI_STATIC_TX_BUFFER_NUM
    .static_tx_buf_num = CONFIG_ESP_WIFI_STATIC_TX_BUFFER_NUM,
#else
    .static_tx_buf_num = 0,
#endif
    .dynamic_tx_buf_num = CONFIG_ESP_WIFI_DYNAMIC_TX_BUFFER_NUM,
    .rx_mgmt_buf_type = CONFIG_ESP_WIFI_DYNAMIC_RX_MGMT_BUF,
    .rx_mgmt_buf_num = CONFIG_ESP_WIFI_RX_MGMT_BUF_NUM_DEF,
    .cache_tx_buf_num = WIFI_CACHE_TX_BUFFER_NUM,
    .csi_enable = 0,
    .ampdu_rx_enable = 1,
    .ampdu_tx_enable = 1,
    .amsdu_tx_enable = 0,
    .nvs_enable = 0, /* NVS entries are P1 stubs; keep the blob off that path */
    .nano_enable = 0,
    .rx_ba_win = 6,
    .wifi_task_core_id = 0, /* single-hart scheduler */
    .beacon_max_len = WIFI_SOFTAP_BEACON_MAX_LEN,
    .mgmt_sbuf_num = CONFIG_ESP_WIFI_MGMT_SBUF_NUM,
    .feature_caps = 0, /* no SAE/OWE/GCMP/FTM/11R/CSI/... on P1 */
    .sta_disconnected_pm = false,
    .espnow_max_encrypt_num = 7,
    .tx_hetb_queue_num = 1,
    .dump_hesigb_enable = false,
    .privacy_enhancements = true,
    .rmac_auto_reset_int = 0,
    .wifi_task_stack_size = 3584, /* advisory: fiber stacks grow on demand */
    .magic = WIFI_INIT_CONFIG_MAGIC,
};

/* ---- public init path ---- */

static bool s_wifi_inited;

int esp_wifi_init(const wifi_init_config_t *config) {
    /* Cribbed from IDF wifi_init.c esp_wifi_init with every branch that
     * needs IDF-only infrastructure removed (psram check, light-sleep
     * params, tickless retention, beacon monitor, supplicant). Those
     * features are all off in this build's sdkconfig anyway. */
    if (s_wifi_inited) {
        return 0x1030; /* ESP_ERR_WIFI_INIT_STATE */
    }
    /* esp_phy's system-side init, reduced to the one step the ROM PHY code
     * hard-depends on: phy_init_param_set installs the PHY parameter table
     * (it writes the ROM slot phy_param_rom, which the tsens/calibration
     * paths dereference - left NULL it faults on the first store, seen as a
     * crash inside phy_tsens_temp_read_local during wifi_sta_start). */
    phy_init_param_set(1);
    /* Arm coexist exactly like the IDF wifi_init coex branch: register the
     * adapter table, bring the scheduler env up, then coex_init. The blob
     * calls phy_acquire_grant_protect unconditionally around every RF
     * re-tune (start and scan channel switch), and that request dispatches
     * through the ROM coexist_funcs table that coex_init fills - un-armed
     * slots fault on the first tx-gain calibration. The OSI layer's _coex_*
     * entries stay no-op stubs: libcoexist's own core init is a no-op
     * (returns 0 immediately), so re-arming through them would be dead
     * code; only this direct sequence produces a valid dispatch table. */
    esp_coex_adapter_register(&g_coex_adapter_funcs);
    coex_pre_init();
    coex_init();
    int r = esp_wifi_init_internal(config);
    if (r != 0) {
        char msg[48];
        snprintf(msg, sizeof(msg), "[osal] esp_wifi_init_internal failed: 0x%x\n", r);
        osal_print_line(msg);
        return r;
    }
    s_wifi_inited = true;
    /* The blob's wifi_log drops messages when *(g_ic+0x5c) (the internal log
     * level) is below the message level. Its connect state machine
     * (cnx_sta_connect_cmd, cnx_start_handoff_cb, the auth rounds) logs at
     * level 4, which is silently filtered. Raise it to 5 so the join chain
     * narrates itself on the console. The anchor must be the linked g_ic
     * symbol, not a frozen address: every blob address moves with the
     * build, and a stale constant writes 5 into whatever now lives there. */
    {
        extern uint8_t g_ic[];
        *(volatile uint8_t *)(void *)(g_ic + 0x5c) = 5;
    }
    return 0;
}

int esp_wifi_deinit(void) {
    if (!s_wifi_inited) {
        return 0x1030;
    }
    int r = esp_wifi_deinit_internal();
    if (r == 0) {
        s_wifi_inited = false;
    }
    return r;
}

/* Public connect wrappers (libmesh's reconnect path calls these). */
int esp_wifi_connect(void) { return esp_wifi_connect_internal(); }
int esp_wifi_disconnect(void) { return esp_wifi_disconnect_internal(); }

/* ---- Go-facing shims (wifi.go's linkname externs) ---- */

int llgo_wifi_init(void) {
    wifi_init_config_t cfg = g_osal_wifi_default_config;
    cfg.wpa_crypto_funcs = g_osal_wpa_crypto_funcs;
    return esp_wifi_init(&cfg);
}

int llgo_wifi_deinit(void) { return esp_wifi_deinit(); }

int llgo_wifi_connect(void) { return esp_wifi_connect_internal(); }
int llgo_wifi_disconnect(void) { return esp_wifi_disconnect_internal(); }

/* llgo_wifi_set_sta_config: build a wifi_sta_config_t from two C strings.
 * Zeroed defaults + SSID/password + PMF-capable (the emu's default AP is a
 * WPA2/WPA3 transition AP; PMF-capable lets a WPA3 handshake be attempted
 * once a supplicant lands; P1 stays at open/PSK-observable only). */
int llgo_wifi_set_sta_config(const char *ssid, const char *pass) {
    wifi_sta_config_t cfg;
    memset(&cfg, 0, sizeof(cfg));
    if (ssid != 0) {
        strncpy((char *)cfg.ssid, ssid, sizeof(cfg.ssid));
    }
    if (pass != 0) {
        strncpy((char *)cfg.password, pass, sizeof(cfg.password));
    }
    cfg.scan_method = 0;           /* WIFI_FAST_SCAN */
    cfg.sort_method = 0;           /* WIFI_CONNECT_AP_BY_SIGNAL */
    cfg.threshold.rssi = -127;
    cfg.threshold.authmode = 0;    /* WIFI_AUTH_OPEN: accept anything */
    cfg.pmf_cfg.capable = true;
    cfg.pmf_cfg.required = false;
    cfg.listen_interval = 3;
    cfg.failure_retry_cnt = 3;
    return esp_wifi_set_config(0 /* WIFI_IF_STA */, (wifi_config_t *)&cfg);
}

/* llgo_wifi_scan_start: build a wifi_scan_config_t. channel==0 scans all
 * channels (the demo's gate-3 flow); active scan with default times. */
/* IDF's esp_wifi_init wrapper (components/esp_wifi/src/wifi_init.c) calls
 * the three sleep-timing setters between init and start; the S31 blob keeps
 * them in libnet80211 (esp_wifi_set_* veneers -> ic_set_* in libpp). Our
 * bare-metal path skipped them, leaving part of the ic context - including
 * the pointer at g_ic+0x1bc that scan dereferences - NULL. Defaults mirror
 * the CONFIG_ESP_WIFI_SLP_DEFAULT_* values IDF builds with. */
extern int esp_wifi_set_sleep_min_active_time(uint32_t time_us);
extern int esp_wifi_set_keep_alive_time(uint64_t time_us);
extern int esp_wifi_set_sleep_wait_broadcast_data_time(uint32_t time_us);
extern uint8_t g_ic[];

/* Supplicant callback table.  IDF's esp_wifi_init() ends with
 * esp_supplicant_init(), which builds struct wpa_funcs (esp_wifi_driver.h)
 * and registers it through esp_wifi_register_wpa_cb_internal().  The blob
 * stores that pointer at g_ic+0x1bc and dereferences it all over the scan
 * and connection paths (wpa_sta_rx_mgmt sits at +0x54); without the
 * registration g_ic+0x1bc stays NULL and scan_add_ssid_do faults loading
 * NULL+0x54.  Field order is copied verbatim from esp_wifi_driver.h; every
 * entry is a stub: open-network scanning never needs the supplicant beyond
 * the IE-parse hooks, which report "unsupported". */
typedef struct wpa_funcs_osal {
    int (*wpa_sta_init)(void);
    int (*wpa_sta_deinit)(void);
    int (*wpa_sta_connect)(void *bssid);
    void (*wpa_sta_connected_cb)(void *bssid);
    void (*wpa_sta_disconnected_cb)(unsigned reason_code);
    int (*wpa_sta_rx_eapol)(unsigned char *src, unsigned char *buf, unsigned len);
    int (*wpa_sta_in_4way_handshake)(void);
    void *(*wpa_ap_init)(void);
    int (*wpa_ap_deinit)(void *data);
    int (*wpa_ap_join)(void *join);
    int (*wpa_ap_remove)(void *bssid);
    unsigned char *(*wpa_ap_get_wpa_ie)(void *len);
    int (*wpa_ap_rx_eapol)(void *hapd, void *sm, unsigned char *data, unsigned len);
    void (*wpa_ap_get_peer_spp_msg)(void *sm, int *spp_cap, int *spp_req);
    char *(*wpa_config_parse_string)(const char *value, void *len);
    int (*wpa_parse_wpa_ie)(const unsigned char *ie, unsigned ie_len, void *data);
    int (*wpa_config_bss)(void *bssid);
    int (*wpa_michael_mic_failure)(unsigned is_unicast);
    unsigned char *(*wpa3_build_sae_msg)(void *bssid, unsigned type, void *len);
    int (*wpa3_parse_sae_msg)(void *buf, unsigned len, unsigned type, unsigned short status);
    int (*wpa3_hostap_handle_auth)(void *buf, unsigned len, unsigned type, unsigned short status, void *bssid);
    int (*wpa_sta_rx_mgmt)(unsigned char type, unsigned char *frame, unsigned len,
                           unsigned char *sender, signed char rssi,
                           unsigned char channel, unsigned long long current_tsf);
    void (*wpa_config_done)(void);
    unsigned char *(*owe_build_dhie)(unsigned short group);
    int (*owe_process_assoc_resp)(const unsigned char *rsn_ie, unsigned rsn_len,
                                  const unsigned char *dh_ie, unsigned dh_len);
    void (*wpa_sta_clear_curr_pmksa)(void);
    void (*wpa_config_reload)(void);
    int (*wpa_parse_wpa_ie_scan_only)(const unsigned char *ie, unsigned ie_len, void *data);
} wpa_funcs_osal_t;

static int osal_wpa_stub_ok(void) { return 0; }
static int osal_wpa_stub_false(void) { return 0; }
static void osal_wpa_stub_void(void) {}
static int osal_wpa_ie_unsupported(const unsigned char *ie, unsigned len, void *data) {
    (void)ie; (void)len; (void)data;
    return -1; /* no WPA information available from the supplicant */
}
static int osal_wpa_rx_mgmt(unsigned char type, unsigned char *frame, unsigned len,
                            unsigned char *sender, signed char rssi,
                            unsigned char channel, unsigned long long tsf) {
    (void)type; (void)frame; (void)len; (void)sender; (void)rssi; (void)channel; (void)tsf;
    return 0; /* the blob keeps its own bss table; nothing to hand off */
}

/* The blob's handoff machine calls wpa_funcs.wpa_sta_connect(bssid) as the
 * gate between "AP chosen" and the MLME auth round; the real supplicant
 * finishes it with a call back into libnet80211 that runs
 * cnx_connect_to_bss -> cnx_connect_op -> ieee80211_mlme_connect_bss ->
 * ieee80211_sta_new_state (open-system auth). Returning 0 from a stub makes
 * the machine wait for an auth frame nobody sends - connect parked in
 * wdev[0x140]=1 forever. Call the blob's own connect-to-bss entry with the
 * record the bssid pointer sits in (handoff passes rc+4).
 *
 * cnx_connect_to_bss is a local symbol in the pinned libnet80211, but the
 * whole blob is PC-relative code: its placement in the final image moves
 * whenever our wrapper code size changes, so hardcoding its address is
 * build-fragile (the last hardcoded value landed mid-function and faulted).
 * Its intra-library offset to the exported cnx_assoc_timeout is fixed by
 * the pinned archive, so resolve it relative to the linked symbol. */
extern int cnx_assoc_timeout(void);
#define CNX_CONNECT_TO_BSS() \
    ((int (*)(void *))((uintptr_t)&cnx_assoc_timeout + 0x2acu))
static int osal_wpa_sta_connect(unsigned char *bssid) {
    if ((uintptr_t)bssid < 4) {
        return -1;
    }
    /* cnx_connect_to_bss returns 2 when the MLME round is kicked off (its
     * own "initiated" status, async) - the handoff machine reads any
     * nonzero from wpa_sta_connect as "this AP failed" and blacklists it
     * with reason 201. The real supplicant also reports plain success
     * here; the auth outcome arrives through the MLME callbacks. */
    CNX_CONNECT_TO_BSS()(bssid - 4);
    return 0;
}

static wpa_funcs_osal_t s_wpa_cb;

extern int esp_wifi_register_wpa_cb_internal(void *cb);

uint32_t llgo_osal_mtvec_now(void) {
    uint32_t v;
    __asm__ volatile("csrr %0, mtvec" : "=r"(v));
    return v;
}

/* Probe: the jump-table function at 0x40064fe4 writes coex_schm_env+0x10
 * (the schm scheme) when called with category in 3..10 and arg1 == 0.
 * Setting it to 0 selects the WIFI callback the blob registered, instead
 * of the static value 2 (I154) whose slot has no writer at all. */
void llgo_osal_coex_schm_scheme_probe(void) {
    volatile unsigned *env = 0; /* S31 coex-env debug read, dropped on C3 */ (void)env;
    char b[96];
    int n = snprintf(b, sizeof b, "wifi-raw: scheme probe before=%x\n",
                     (unsigned)env[4]);
    write(1, b, (size_t)n);
    ((void (*)(int, int, int))0x40064fe4)(3, 0, 0);
    n = snprintf(b, sizeof b, "wifi-raw: scheme probe after=%x\n",
                 (unsigned)env[4]);
    write(1, b, (size_t)n);
}

int llgo_wifi_supplicant_init(void) {
    s_wpa_cb.wpa_sta_init = (int (*)(void))osal_wpa_stub_ok;
    s_wpa_cb.wpa_sta_deinit = (int (*)(void))osal_wpa_stub_ok;
    s_wpa_cb.wpa_sta_connect = (int (*)(void *))osal_wpa_sta_connect;
    s_wpa_cb.wpa_sta_connected_cb = (void (*)(void *))osal_wpa_stub_void;
    s_wpa_cb.wpa_sta_disconnected_cb = (void (*)(unsigned))osal_wpa_stub_void;
    s_wpa_cb.wpa_sta_rx_eapol = (int (*)(unsigned char *, unsigned char *, unsigned))osal_wpa_stub_ok;
    s_wpa_cb.wpa_sta_in_4way_handshake = (int (*)(void))osal_wpa_stub_false;
    s_wpa_cb.wpa_ap_init = (void *(*)(void))osal_wpa_stub_void;
    s_wpa_cb.wpa_ap_deinit = (int (*)(void *))osal_wpa_stub_false;
    s_wpa_cb.wpa_ap_join = (int (*)(void *))osal_wpa_stub_false;
    s_wpa_cb.wpa_ap_remove = (int (*)(void *))osal_wpa_stub_false;
    s_wpa_cb.wpa_ap_get_wpa_ie = (unsigned char *(*)(void *))osal_wpa_stub_void;
    s_wpa_cb.wpa_ap_rx_eapol = (int (*)(void *, void *, unsigned char *, unsigned))osal_wpa_stub_false;
    s_wpa_cb.wpa_ap_get_peer_spp_msg = (void (*)(void *, int *, int *))osal_wpa_stub_void;
    s_wpa_cb.wpa_config_parse_string = (char *(*)(const char *, void *))osal_wpa_stub_void;
    s_wpa_cb.wpa_parse_wpa_ie = (int (*)(const unsigned char *, unsigned, void *))osal_wpa_ie_unsupported;
    s_wpa_cb.wpa_config_bss = (int (*)(void *))osal_wpa_stub_ok;
    s_wpa_cb.wpa_michael_mic_failure = (int (*)(unsigned))osal_wpa_stub_ok;
    s_wpa_cb.wpa3_build_sae_msg = (unsigned char *(*)(void *, unsigned, void *))osal_wpa_stub_void;
    s_wpa_cb.wpa3_parse_sae_msg = (int (*)(void *, unsigned, unsigned, unsigned short))osal_wpa_stub_ok;
    s_wpa_cb.wpa3_hostap_handle_auth = (int (*)(void *, unsigned, unsigned, unsigned short, void *))osal_wpa_stub_ok;
    s_wpa_cb.wpa_sta_rx_mgmt = (int (*)(unsigned char, unsigned char *, unsigned, unsigned char *, signed char, unsigned char, unsigned long long))osal_wpa_rx_mgmt;
    s_wpa_cb.wpa_config_done = (void (*)(void))osal_wpa_stub_void;
    s_wpa_cb.owe_build_dhie = (unsigned char *(*)(unsigned short))osal_wpa_stub_void;
    s_wpa_cb.owe_process_assoc_resp = (int (*)(const unsigned char *, unsigned, const unsigned char *, unsigned))osal_wpa_stub_ok;
    s_wpa_cb.wpa_sta_clear_curr_pmksa = (void (*)(void))osal_wpa_stub_void;
    s_wpa_cb.wpa_config_reload = (void (*)(void))osal_wpa_stub_void;
    s_wpa_cb.wpa_parse_wpa_ie_scan_only = (int (*)(const unsigned char *, unsigned, void *))osal_wpa_ie_unsupported;
    char b2[80];
    int n2 = snprintf(b2, sizeof b2, "wifi-raw: mtvec=%x\n",
                      (unsigned)llgo_osal_mtvec_now());
    write(1, b2, (size_t)n2);
    extern void llgo_osal_mtvec_reinstall(void);
    llgo_osal_mtvec_reinstall(); /* the ROM intc helpers re-point it */
    int r = esp_wifi_register_wpa_cb_internal(&s_wpa_cb);
    {
        char b3[96];
        unsigned e1 = 0; /* S31 g_ic debug reads: not portable, dropped on C3 */
        unsigned e2 = 0;
        int n3 = snprintf(b3, sizeof b3,
                          "wifi-raw: schm_env[1]=%x [2]=%x after schm_init\n",
                          e1, e2);
        write(1, b3, (size_t)n3);
    }
    char b[96];
    int n = snprintf(b, sizeof b,
                     "wifi-raw: wpa-cb registered rc=%x ic+1bc=%x ic+1b0=%x ic+1ac=%x\n",
                     (unsigned)r, (unsigned)(uintptr_t)*(void **)(void *)(g_ic + 0x1bc),
                     (unsigned)(uintptr_t)*(void **)(void *)(g_ic + 0x1b0),
                     (unsigned)(uintptr_t)*(void **)(void *)(g_ic + 0x1ac));
    write(1, b, (size_t)n);
    return r;
}

int llgo_wifi_sleep_defaults(void) {
    char b[96];
    int n;
    n = snprintf(b, sizeof b, "wifi-raw: pre-setters ic+1bc=%x\n",
                 (unsigned)(uintptr_t)*(void **)(void *)(g_ic + 0x1bc));
    write(1, b, (size_t)n);
    int r = 0;
    r |= esp_wifi_set_sleep_min_active_time(15000);      /* 15 * 1000 */
    r |= esp_wifi_set_keep_alive_time(10000000ull);      /* 10 * 1000 * 1000 */
    r |= esp_wifi_set_sleep_wait_broadcast_data_time(10000); /* 10 * 1000 */
    n = snprintf(b, sizeof b, "wifi-raw: post-setters ic+1bc=%x rc=%x\n",
                 (unsigned)(uintptr_t)*(void **)(void *)(g_ic + 0x1bc), (unsigned)r);
    write(1, b, (size_t)n);
    return r;
}

void llgo_wifi_coex_slot_dump(const char *tag) {
    extern void *coexist_funcs;
    char b[96];
    unsigned f0 = *(volatile unsigned *)(void *)&coexist_funcs;
    int n = snprintf(b, sizeof b, "wifi-raw-c3: coex[%s] funcs0=%x\n",
                     tag, f0);
    write(1, b, (size_t)n);
}

/* The S31 probe code range-checked blob pointers against the S31 heap
 * (0x2f000000..0x2f080000). On C3 the blob's dispatch tables live in the
 * SRAM data window. */
#define OSAL_BLOB_DRAM(v) \
    ((uintptr_t)(v) >= 0x3fc80000u && (uintptr_t)(v) < 0x3fd00000u)

/* The coexist_funcs dispatch table (ROM slot 0x2f07ff9c) backs every
 * indirect call on the scan channel-switch path: ROM coex_schm_interval_set
 * jumps through +0x28 and ROM coex_hw_timer_set through +0x30 (both fault as
 * fetch@0 when the slot is NULL). libcoexist's init fills it via
 * coex_rom_osi_funcs_init; dumping the window per stats tick shows which
 * slot is still NULL when scan walks the path. */
void llgo_wifi_coexist_funcs_dump(void) {
    extern void *coexist_funcs;
    volatile unsigned *slot = (volatile unsigned *)(void *)&coexist_funcs;
    unsigned t = *slot;
    char b[176];
    /* One-line snapshot: pointer plus a nonzero-slot count and the two slots
     * the ROM coex_schm_interval_set / coex_hw_timer_set paths call, so the
     * periodic stats line shows the table being armed (init) and any later
     * point where it reads back zeroed. */
    {
        unsigned nz = 0, s28 = 0, s2c = 0;
        if (t >= 0x3fc80000u && t < 0x3fd00000u) {
            volatile unsigned *w = (volatile unsigned *)t;
            for (int i = 0; i < 12; i++) {
                if (w[i] != 0) {
                    nz++;
                }
            }
            s28 = w[0x28 / 4];
            s2c = w[0x2c / 4];
        }
        int m = snprintf(b, sizeof b, "wifi-raw-c3: COEXT %x nz=%u s28=%x s2c=%x\n",
                         (unsigned)t, nz, s28, s2c);
        write(1, b, (size_t)m);
    }
    int n;
    if (t < 0x3fc80000u || t >= 0x3fd00000u) {
        return;
    }
    volatile unsigned *w = (volatile unsigned *)t;
    for (int off = 0; off < 0x38; off += 32) {
        n = snprintf(b, sizeof b, "wifi-raw: COEXF +%02x:", off);
        for (int i = 0; i < 8; i++) {
            n += snprintf(b + n, sizeof b - (size_t)n, " %08x",
                          (unsigned)w[(off + i * 4) / 4]);
        }
        n += snprintf(b + n, sizeof b - (size_t)n, "\n");
        write(1, b, (size_t)n);
    }
    /* live schm env (ROM slot coex_schm_env_ptr target; +0x10 is the lock
     * sem coex_schm_lock dereferences before every dispatch). S31 read the
     * env address straight off the S31 heap; the C3 slot is the
     * coex_schm_env_ptr data symbol. */
    extern void *coex_schm_env_ptr;
    volatile unsigned *env =
        (volatile unsigned *)(void *)(uintptr_t)*(uint32_t *)&coex_schm_env_ptr;
    if (!OSAL_BLOB_DRAM(env)) {
        return; /* scheme env not live yet */
    }
    for (int off = 0; off < 0x30; off += 32) {
        n = snprintf(b, sizeof b, "wifi-raw: SCHME +%02x:", off);
        for (int i = 0; i < 8; i++) {
            n += snprintf(b + n, sizeof b - (size_t)n, " %08x",
                          (unsigned)env[(off + i * 4) / 4]);
        }
        n += snprintf(b + n, sizeof b - (size_t)n, "\n");
        write(1, b, (size_t)n);
    }
}

void llgo_wifi_wdev_win_dump(void) {
    extern void *pp_wdev_funcs;
    volatile unsigned *pp = (volatile unsigned *)(void *)&pp_wdev_funcs;
    unsigned wf = *pp;
    if (!OSAL_BLOB_DRAM(wf)) {
        return;
    }
    volatile unsigned *w = (volatile unsigned *)wf;
    char b[160];
    for (int off = 0x400; off < 0x500; off += 32) {
        int n = snprintf(b, sizeof b, "wifi-raw: WDEV +%03x:", off);
        for (int i = 0; i < 8; i++) {
            n += snprintf(b + n, sizeof b - (size_t)n, " %08x",
                          (unsigned)w[(off + i * 4) / 4]);
        }
        n += snprintf(b + n, sizeof b - (size_t)n, "\n");
        write(1, b, (size_t)n);
    }
}

void llgo_wifi_wdev_probe(void) {
    extern uint8_t g_ic[];
    char b[160];
    extern void *pp_wdev_funcs;
    volatile unsigned *pp = (volatile unsigned *)(void *)&pp_wdev_funcs;
    unsigned wf = *pp;
    {
        volatile unsigned *sl = (volatile unsigned *)((uintptr_t)&pp_wdev_funcs + 0x28u);
        char b4[160];
        int n4 = snprintf(b4, sizeof b4,
                          "wifi-raw: romslots 70..8c: %x %x %x %x %x %x %x %x\n",
                          (unsigned)sl[0], (unsigned)sl[1], (unsigned)sl[2],
                          (unsigned)sl[3], (unsigned)sl[4], (unsigned)sl[5],
                          (unsigned)sl[6], (unsigned)sl[7]);
        write(1, b4, (size_t)n4);
    }
    {
        extern void *g_osi_funcs_p;
    volatile unsigned *osp = (volatile unsigned *)(void *)&g_osi_funcs_p;
        unsigned t = *osp;
        char b2[128];
        int n2 = snprintf(b2, sizeof b2, "wifi-raw: osi_tbl=%x [0..5]=%x %x %x %x %x %x\n",
                          (unsigned)t,
                          OSAL_BLOB_DRAM(t) ? ((volatile unsigned *)t)[0] : 0,
                          OSAL_BLOB_DRAM(t) ? ((volatile unsigned *)t)[1] : 0,
                          OSAL_BLOB_DRAM(t) ? ((volatile unsigned *)t)[2] : 0,
                          OSAL_BLOB_DRAM(t) ? ((volatile unsigned *)t)[3] : 0,
                          OSAL_BLOB_DRAM(t) ? ((volatile unsigned *)t)[4] : 0,
                          OSAL_BLOB_DRAM(t) ? ((volatile unsigned *)t)[5] : 0);
        write(1, b2, (size_t)n2);
    }
    {
        static unsigned prev[16];
        static unsigned prev_wf;
        volatile unsigned *w = (volatile unsigned *)(OSAL_BLOB_DRAM(wf) ? wf : 0);
        if (w) {
            if (prev_wf != wf) {
                char bb[64];
                int nn = snprintf(bb, sizeof bb, "wifi-raw: wf changed %x -> %x\n",
                                  (unsigned)prev_wf, (unsigned)wf);
                write(1, bb, (size_t)nn);
                prev_wf = wf;
                for (int i = 0; i < 16; i++) prev[i] = 0xdeadbeef;
            }
            for (int i = 0; i < 16; i++) {
                unsigned v = w[(0x4c0 + i * 4) / 4];
                if (prev[i] != 0xdeadbeef && prev[i] != v) {
                    char bb[80];
                    int nn = snprintf(bb, sizeof bb,
                                      "wifi-raw: wdev+%03x: %x -> %x\n",
                                      0x4c0 + i * 4, (unsigned)prev[i], (unsigned)v);
                    write(1, bb, (size_t)nn);
                }
                prev[i] = v;
            }
        }
    }
    /* Full wdev funcs dump (0x618 bytes) */
    if (OSAL_BLOB_DRAM(wf)) {
        volatile unsigned *w = (volatile unsigned *)wf;
        char b6[160];
        for (int off = 0; off < 0x618; off += 32) {
            int n6 = snprintf(b6, sizeof b6, "wifi-raw: WDEVF +%03x:", off);
            for (int j = 0; j < 8; j++) {
                n6 += snprintf(b6 + n6, sizeof b6 - (size_t)n6, " %08x",
                               (unsigned)w[(off + j * 4) / 4]);
            }
            n6 += snprintf(b6 + n6, sizeof b6 - (size_t)n6, "\n");
            write(1, b6, (size_t)n6);
        }
    }
    unsigned f4d0 = (OSAL_BLOB_DRAM(wf))
                        ? ((volatile unsigned *)wf)[0x4d0 / 4] : 0xdeadbeefu;
    int n = snprintf(b, sizeof b, "wifi-raw: wdev4d0=%x\n", (unsigned)f4d0);
    write(1, b, (size_t)n);
    n = snprintf(b, sizeof b,
                     "wifi-raw: wdev pp=%x ic330=%x %x %x %x %x %x %x\n",
                     (unsigned)wf,
                     *(unsigned *)(void *)(g_ic + 0x330),
                     *(unsigned *)(void *)(g_ic + 0x334),
                     *(unsigned *)(void *)(g_ic + 0x338),
                     *(unsigned *)(void *)(g_ic + 0x33c),
                     *(unsigned *)(void *)(g_ic + 0x340),
                     *(unsigned *)(void *)(g_ic + 0x344),
                     (unsigned)0);
    write(1, b, (size_t)n);
    if (OSAL_BLOB_DRAM(wf)) {
        volatile unsigned *w = (volatile unsigned *)wf;
        n = snprintf(b, sizeof b,
                     "wifi-raw: wdev[0..7]=%x %x %x %x %x %x %x %x\n",
                     (unsigned)w[0], (unsigned)w[1], (unsigned)w[2],
                     (unsigned)w[3], (unsigned)w[4], (unsigned)w[5],
                     (unsigned)w[6], (unsigned)w[7]);
        write(1, b, (size_t)n);
    }
}

void llgo_wifi_gic_dump(void) {
    extern uint8_t g_ic[];
    char b[160];
    for (int off = 0; off < 0x800; off += 32) {
        int n = snprintf(b, sizeof b, "wifi-raw: GIC +%03x:", off);
        for (int i = 0; i < 8; i++) {
            uint32_t v = *(uint32_t *)(void *)(g_ic + off + i * 4);
            n += snprintf(b + n, sizeof b - (size_t)n, " %08x", (unsigned)v);
        }
        n += snprintf(b + n, sizeof b - (size_t)n, "\n");
        write(1, b, (size_t)n);
    }
}

/* Targeted dump of the connect state machine fields the ROM scan-done
 * continuation reads (s0 = g_ic+0x1190 continuation base, ic = *(0x2f000804),
 * rc = ic-style record whose pointer sits in the s0+0x10 list head). */
void llgo_wifi_cnx_state_dump(void) {
    extern uint8_t g_ic[];
    uint8_t *base = g_ic; /* linked g_ic == 0x2f00457c == continuation s0 */
    extern void *g_ic_ptr;
    uint8_t **icp = (uint8_t **)(void *)&g_ic_ptr;
    uint8_t *ic = *icp;
    char b[160];
    int n = snprintf(b, sizeof b, "wifi-raw: CNXDUMP base=%p ic=%p\n", (void *)base, (void *)ic);
    write(1, b, (size_t)n);
    n = snprintf(b, sizeof b, "wifi-raw: CNXDUMP s0+10=%08x s0+14=%08x s0+144?\n",
                 *(uint32_t *)(void *)(base + 0x10), *(uint32_t *)(void *)(base + 0x14));
    write(1, b, (size_t)n);
    uint32_t rc = *(uint32_t *)(void *)(base + 0x10);
    if (OSAL_BLOB_DRAM(rc)) {
        n = snprintf(b, sizeof b, "wifi-raw: CNXDUMP rc=%08x rc+140:", rc);
        for (int i = 0; i < 6; i++) {
            uint32_t v = *(uint32_t *)(void *)(rc + 0x140 + i * 4);
            n += snprintf(b + n, sizeof b - (size_t)n, " %08x", (unsigned)v);
        }
        n += snprintf(b + n, sizeof b - (size_t)n, "\n");
        write(1, b, (size_t)n);
    }
    n = snprintf(b, sizeof b, "wifi-raw: CNXDUMP s0+2b0:");
    for (int i = 0; i < 8; i++) {
        n += snprintf(b + n, sizeof b - (size_t)n, " %02x", (unsigned)base[0x2b0 + i]);
    }
    n += snprintf(b + n, sizeof b - (size_t)n, " s0+2b8:");
    for (int i = 0; i < 8; i++) {
        n += snprintf(b + n, sizeof b - (size_t)n, " %02x", (unsigned)base[0x2b8 + i]);
    }
    n += snprintf(b + n, sizeof b - (size_t)n, "\n");
    write(1, b, (size_t)n);
    {
        /* set/get roundtrip: verify the STA config the blob actually holds */
        uint8_t buf[256];
        memset(buf, 0, sizeof buf);
        int grc = esp_wifi_get_config(0, (wifi_config_t *)buf);
        n = snprintf(b, sizeof b, "wifi-raw: CNXDUMP getcfg rc=%d ssid=", grc);
        for (int i = 0; i < 8; i++) {
            n += snprintf(b + n, sizeof b - (size_t)n, "%c",
                          (buf[i] >= 0x20 && buf[i] < 0x7f) ? buf[i] : '.');
        }
        n += snprintf(b + n, sizeof b - (size_t)n, " b32=");
        for (int i = 32; i < 44; i++) {
            n += snprintf(b + n, sizeof b - (size_t)n, " %02x", (unsigned)buf[i]);
        }
        n += snprintf(b + n, sizeof b - (size_t)n, "\n");
        write(1, b, (size_t)n);
    }
    n = snprintf(b, sizeof b, "wifi-raw: CNXDUMP scanflags=%08x sub140=%02x suba4=%08x",
                 *(uint32_t *)(void *)0x2f005138,
                 *(uint8_t *)(void *)(0x2f0261dc + 0x140),
                 *(uint32_t *)(void *)(0x2f0261dc + 0xa4));
    n += snprintf(b + n, sizeof b - (size_t)n, " act684=%02x pas67c=%02x s0+74=%08x\n",
                  *(uint8_t *)(void *)0x2f001684, *(uint8_t *)(void *)0x2f00167c,
                  *(uint32_t *)(void *)(base + 0x74));
    write(1, b, (size_t)n);
    {
        /* wifi_connect_process branch inputs: the connect command struct
         * (wifi_nvs_get) state byte and SSID, the g_ic+0xd5 feature flag
         * that picks the scan-table walk vs the direct sta_connect path,
         * and the g_ic+0x5e4 pending flag the process clears. */
        n = snprintf(b, sizeof b,
                     "wifi-raw: CNXDUMP cproc b0=%02x b1=%02x len=%08x ssid=",
                     ic ? ic[0] : 0xEE, ic ? ic[1] : 0xEE,
                     ic ? *(uint32_t *)(void *)(ic + 4) : 0);
        for (int i = 0; i < 8 && ic; i++) {
            n += snprintf(b + n, sizeof b - (size_t)n, "%c",
                          (ic[8 + i] >= 0x20 && ic[8 + i] < 0x7f) ? ic[8 + i] : '.');
        }
        n += snprintf(b + n, sizeof b - (size_t)n, " flagD5=%02x p5e4=%08x",
                      *(uint8_t *)(void *)(base + 0xd5),
                      *(uint32_t *)(void *)(base + 0x5e4));
        if (ic) {
            n += snprintf(b + n, sizeof b - (size_t)n, " tbl+9c:");
            for (int i = 0; i < 12; i++) {
                n += snprintf(b + n, sizeof b - (size_t)n, " %02x",
                              (unsigned)ic[0x9c + i]);
            }
        }
        n += snprintf(b + n, sizeof b - (size_t)n, "\n");
        write(1, b, (size_t)n);
    }
    {
        /* ieee80211_sta_connect gates: the started/connecting state bytes
         * (0x2f004871/72), its scan-timer preconditions (0x2f004ccd byte,
         * 0x2f0046f0 word), and the lmac-init inputs (0x2f0045f0 word). */
        n = snprintf(b, sizeof b,
                     "wifi-raw: CNXDUMP gate st1=%02x st2=%02x ccd=%02x f0=%08x lmac=%08x rmac=%02x s7e5=%02x\n",
                     *(uint8_t *)(void *)(base + 0x2f5),
                     *(uint8_t *)(void *)(base + 0x2f6),
                     *(uint8_t *)(void *)(base + 0x751),
                     *(uint32_t *)(void *)(base + 0x174),
                     *(uint32_t *)(void *)(base + 0x74),
                     *(uint8_t *)(void *)(base + 0x195),
                     *(uint8_t *)(void *)(base + 0x269));
        write(1, b, (size_t)n);
    }
    {
        /* The connect-scan retry machine: the wdev connecting-state byte
         * (sta_connect sets 1, the handoff machine 3), the cached-AP
         * chooser inputs (bss table at g_ic+0x2ec, per-entry flags at
         * +0x30a), and the connect command struct's stored-AP table at
         * ic+0xa0 (each entry: len byte then SSID bytes). */
        uint32_t wdev = *(uint32_t *)(void *)(base + 0x10);
        n = snprintf(b, sizeof b, "wifi-raw: CNXDUMP wdev=%08x w140=%02x b679=%02x bss:",
                     wdev,
                     OSAL_BLOB_DRAM(wdev)
                         ? *(uint8_t *)(void *)(wdev + 0x140) : 0xEE,
                     *(uint8_t *)(void *)(base + 0xfd));
        for (int i = 0; i < 36; i++) {
            n += snprintf(b + n, sizeof b - (size_t)n, " %02x",
                          (unsigned)base[0x2ec + i]);
        }
        n += snprintf(b + n, sizeof b - (size_t)n, " ap:");
        if (ic) {
            for (int i = 0; i < 16; i++) {
                n += snprintf(b + n, sizeof b - (size_t)n, " %02x",
                              (unsigned)ic[0xa0 + i]);
            }
        }
        n += snprintf(b + n, sizeof b - (size_t)n, "\n");
        write(1, b, (size_t)n);
    }
    if (ic != 0 && OSAL_BLOB_DRAM(ic)) {
        n = snprintf(b, sizeof b, "wifi-raw: CNXDUMP ic+9c:");
        for (int i = 0; i < 4; i++) {
            n += snprintf(b + n, sizeof b - (size_t)n, " %02x", (unsigned)ic[0x9c + i]);
        }
        n += snprintf(b + n, sizeof b - (size_t)n, " ic+49c:");
        for (int i = 0; i < 20; i++) {
            n += snprintf(b + n, sizeof b - (size_t)n, " %02x", (unsigned)ic[0x49c + i]);
        }
        n += snprintf(b + n, sizeof b - (size_t)n, "\n");
        write(1, b, (size_t)n);
    }
}

static int gic_ops_stub(void) { return 0; }

/* Experiment: the six mask-ROM ops pointers at g_ic+0x330..0x344 are zero
 * here while IDF has them filled. Install a benign stub so a NULL call
 * through that table cannot fault; if the scan-boundary crash disappears,
 * the table is the missing initializer's output. */
/* Saved pp_wdev_funcs: the slot at 0x2f07ff48 gets cleared during scan
 * operation (the blob's internal deinit clears it without restoring), so
 * scan_start must re-arm it before the blob walks the wdev ops table. */
static unsigned s_saved_wdev_funcs;

void llgo_wifi_wdev_funcs_save(unsigned wf) {
    /* called from gic_ops_probe after validating wf */
    extern unsigned llgo_osal_wdev_funcs_saved;
    llgo_osal_wdev_funcs_saved = wf;
}
unsigned llgo_osal_wdev_funcs_saved;

void llgo_wifi_wdev_funcs_guard(void) {
    extern void *pp_wdev_funcs;
    volatile unsigned *pp = (volatile unsigned *)(void *)&pp_wdev_funcs;
    if (llgo_osal_wdev_funcs_saved != 0 && *pp != llgo_osal_wdev_funcs_saved) {
        char b[96];
        int n = snprintf(b, sizeof b, "wifi-raw: wdev_funcs guard: %x -> %x\n",
                         (unsigned)*pp, (unsigned)llgo_osal_wdev_funcs_saved);
        write(1, b, (size_t)n);
        *pp = llgo_osal_wdev_funcs_saved;
    }
}

void llgo_wifi_gic_ops_probe(void) {
    extern uint8_t g_ic[];
    char b[128];
    int n = snprintf(b, sizeof b, "wifi-raw: gic ops before: %08x %08x\n",
                     *(unsigned *)(void *)(g_ic + 0x330),
                     *(unsigned *)(void *)(g_ic + 0x344));
    write(1, b, (size_t)n);
    /* Copy the six wdev ops the blob itself installed into
     * pp_wdev_funcs, instead of a constant stub. */
    {
        extern void *pp_wdev_funcs;
    volatile unsigned *pp = (volatile unsigned *)(void *)&pp_wdev_funcs;
        unsigned wf = *pp;
        if (OSAL_BLOB_DRAM(wf)) {
            volatile unsigned *w = (volatile unsigned *)wf;
            for (int i = 0; i < 6; i++) {
                if (w[i] != 0) {
                    *(unsigned *)(void *)(g_ic + 0x330 + i * 4) = (unsigned)w[i];
                }
            }
            /* save for the guard */
            {
                extern void llgo_wifi_wdev_funcs_save(unsigned wf);
                llgo_wifi_wdev_funcs_save(wf);
            }
        }
    }
    n = snprintf(b, sizeof b, "wifi-raw: gic ops installed\n");
    write(1, b, (size_t)n);
}

/* Self-check: prove the assembly exception entry actually reports. Pin the
 * vector, then fault on purpose; the reporter must print "EXC mc=...". */
void llgo_wifi_exc_selftest(void) {
    {
        char b[64];
        int n = snprintf(b, sizeof b, "wifi-raw: exc selftest begin\n");
        write(1, b, (size_t)n);
    }
    extern void llgo_osal_mtvec_pin_pub(void);
    llgo_osal_mtvec_pin_pub();
    volatile int *p = (volatile int *)0;
    *p = 1; /* fault on purpose */
}

int llgo_wifi_scan_start(uint32_t channel, int32_t show_hidden, int32_t block) {
    {
        char dbg[48];
        extern void llgo_osal_mtvec_reinstall(void);
        llgo_osal_mtvec_reinstall(); /* the ROM intc helpers re-point it */
        extern uint32_t llgo_osal_mtvec_now(void);
        extern void *coexist_funcs;
        extern void *pp_wdev_funcs;
        unsigned cf0 = *(volatile unsigned *)(void *)&coexist_funcs;
        unsigned wfp = *(volatile unsigned *)(void *)&pp_wdev_funcs;
        unsigned w4d0 = (OSAL_BLOB_DRAM(wfp))
                            ? ((volatile unsigned *)wfp)[0x4d0 / 4] : 0;
        {
            char bb[96];
            int nn = snprintf(bb, sizeof bb, "wifi-raw: scan_entry wf=%x w4d0=%x\n",
                              (unsigned)wfp, (unsigned)w4d0);
            write(1, bb, (size_t)nn);
        }
        extern void llgo_wifi_wdev_funcs_guard(void);
        llgo_wifi_wdev_funcs_guard();
        int n = snprintf(dbg, sizeof(dbg), "wifi-raw: scan_start ch=%u blk=%d mtvec=%x cf0=%x\n",
                         (unsigned)channel, (int)block, (unsigned)llgo_osal_mtvec_now(), cf0);
        write(1, dbg, (size_t)n);
    }
    /* The vendor IDF scan example passes config=NULL for an all-channel
     * active scan, and that path is the one proven to work on emu. The
     * struct branch additionally dereferences wifi_scan_config_t fields
     * whose ABI we cannot fully pin against the closed blob, so mirror the
     * vendor example: NULL unless a specific channel was requested. */
    if (channel == 0 && show_hidden == 0) {
        return esp_wifi_scan_start(NULL, block != 0);
    }
    wifi_scan_config_t cfg;
    memset(&cfg, 0, sizeof(cfg));
    cfg.channel = (uint8_t)channel;
    cfg.show_hidden = show_hidden != 0;
    cfg.scan_type = 0; /* WIFI_SCAN_TYPE_ACTIVE */
    cfg.scan_time.active.min = 0;
    cfg.scan_time.active.max = 120;
    return esp_wifi_scan_start(&cfg, block != 0);
}

/* llgo_wifi_scan_records: fetch up to max full wifi_ap_record_t from the
 * blob and write the simplified view the Go API returns (the full record
 * contains bitfields and nested structs; the ABI stays on this side). */
typedef struct {
    uint8_t ssid[33];
    int8_t rssi;
    uint8_t channel;
    uint8_t authmode;
} llgo_wifi_ap_view_t;

int llgo_wifi_scan_records(uint32_t max, llgo_wifi_ap_view_t *out) {
    if (max > 32) {
        max = 32;
    }
    uint16_t number = (uint16_t)max;
    wifi_ap_record_t records[32];
    int r = esp_wifi_scan_get_ap_records(&number, records);
    if (r != 0) {
        return r << 16;
    }
    for (uint16_t i = 0; i < number; i++) {
        memset(&out[i], 0, sizeof(out[i]));
        strncpy((char *)out[i].ssid, (const char *)records[i].ssid, 32);
        out[i].rssi = records[i].rssi;
        out[i].channel = records[i].primary;
        out[i].authmode = (uint8_t)records[i].authmode;
    }
    return (int)number; /* count in the low half, rc 0 in the high half */
}

int llgo_wifi_scan_get_ap_num(uint16_t *n) {
    return esp_wifi_scan_get_ap_num(n);
}

/* Arbitration probe: writes one g_ic word (the scan-timing defaults
 * 120/360/30 at +0x42c/+0x430/+0x434 in the S31 gate flow). The base is
 * the C3 g_ic data symbol - the S31 literal (0x2f0033ec, the S31 heap
 * address the probe had hard-coded) is unmapped here and stored its way
 * into an unmapped-address fault on the first write. */
void llgo_probe_gic_write(uint32_t off, uint32_t v) {
    extern uint8_t g_ic[];
    *(volatile uint32_t *)(void *)(g_ic + off) = v;
}

/* Controlled experiment: the chm state machine's first word pair reads
 * (ic_ptr, 0xff) after association while the AP sits on channel 1; if the
 * pending-TXQ drain is gated on the chm home-channel state, forcing the
 * channel byte should let the queued DHCP frames reach the MAC. Temporary
 * probe - the real fix must restore the legit chm completion path. */
int32_t llgo_probe_chm_write(uint32_t off, uint32_t v) {
    extern char g_chm[];
    uintptr_t chm = *(volatile uintptr_t *)(void *)g_chm;
    if (chm == 0) {
        return -1;
    }
    *(volatile uint32_t *)(chm + off) = v;
    return 0;
}

uint32_t llgo_probe_chm_read(uint32_t off) {
    extern char g_chm[];
    uintptr_t chm = *(volatile uintptr_t *)(void *)g_chm;
    if (chm == 0) {
        return 0xffffffffu;
    }
    return *(volatile uint32_t *)(chm + off);
}

/* Experiment 2: the wdev header (ic+0x10 deref) is all-zero after
 * association, including the current-channel bytes at +0x24/+0x38 that
 * chm_is_at_home_channel consults (decoded: s8=*(ic+0x10), bytes 56/57).
 * chm_set_current_channel would fill them via the blob's +0xe4 op fn.
 * Poke them to the AP's channel to test whether the pending-TXQ drain
 * is gated on exactly these bytes. */
int32_t llgo_probe_wdev_write(uint32_t off, uint32_t v) {
    extern uint8_t g_ic[];
    uintptr_t ic = *(volatile uintptr_t *)(void *)g_ic;
    if (ic == 0) {
        return -1;
    }
    uintptr_t wdev = *(volatile uintptr_t *)(ic + 0x10);
    if (wdev == 0) {
        return -2;
    }
    *(volatile uint32_t *)(wdev + off) = v;
    return 0;
}

uint32_t llgo_probe_wdev_read(uint32_t off) {
    extern uint8_t g_ic[];
    uintptr_t ic = *(volatile uintptr_t *)(void *)g_ic;
    if (ic == 0) {
        return 0xffffffffu;
    }
    uintptr_t wdev = *(volatile uintptr_t *)(ic + 0x10);
    if (wdev == 0) {
        return 0xfffffffeu;
    }
    return *(volatile uint32_t *)(wdev + off);
}

/* ---- DHCP data path (REPORT round 9) ----
 *
 * The blob carries no TCP/IP; the DHCP client lives in Go and ships plain
 * Ethernet frames through the pp data plane:
 *
 *   TX: ROM esp_wifi_internal_tx(ifx, frame, len) - the ROM 'A' export at
 *       0x2f800c44 is a constant jump thunk (the blob stores the same
 *       0x2f8xxxxx class of addresses into its dispatch tables), so the
 *       address can be hardcoded, unlike the PC-relative RAM locals.
 *   RX: ppRegisterRxCallback(fn, 0) - the same registration table IDF's
 *       esp_wifi_internal_reg_rxcb feeds (ic_register_rx_cb tail-jumps
 *       there), callback shape (buf, len u16, eb) -> esp_err_t per the
 *       esp-radio recv_cb_sta binding.
 *
 * The RX capture is a single-slot mailbox the pp task fills and Go polls:
 * no Go allocation runs on the pp task's C stack. esp_wifi_internal_free_rx_buffer
 * is not exported by this blob; frames are NOT freed for now (DHCP exchanges
 * are a handful of buffers; revisit if the pp rx pool ever exhausts).
 */
/* TX: the C3 blob exports esp_wifi_internal_tx as a normal symbol
 * (libnet80211.a ieee80211_output.o); the S31 demo had to jump through a
 * heap veneer address. Same raw-frame contract the S31 gate-4 rounds
 * pinned down: it takes the frame pointer, not a pbuf structure.
 */
extern int esp_wifi_internal_tx(int ifx, void *buf, uint16_t len);
extern int esp_wifi_internal_free_rx_buffer(void *buffer);

typedef int32_t (*wifi_rx_cb_t)(void *buf, uint32_t len, void *eb);
extern int32_t llgo_osal_wifi_rx_cb(void *buf, uint32_t len, void *eb);
extern int esp_wifi_internal_reg_rxcb(int ifx, wifi_rx_cb_t fn);
extern int ppRegisterRxCallback(void *fn, int type);

static uint8_t s_rx_frame[1600];
static volatile int32_t s_rx_len;
static volatile uint32_t s_rx_seq;

int32_t llgo_osal_wifi_rx_cb(void *buf, uint32_t len, void *eb) {
    (void)eb;
    if (buf != NULL && len > 0 && len <= sizeof s_rx_frame && s_rx_len == 0) {
        memcpy(s_rx_frame, buf, len);
        s_rx_len = (int32_t)len;
        s_rx_seq++;
    }
    return 0;
}

void llgo_wifi_rx_mailbox_dump(void) {
    volatile int i;
    printf("wifi-raw: rx mailbox seq=%d len=%d first64:\n", (int)s_rx_seq, (int)s_rx_len);
    if (s_rx_len > 0) {
        int n = s_rx_len < 64 ? s_rx_len : 64;
        for (i = 0; i < n; i++) {
            printf("%02x%s", s_rx_frame[i], (i % 16 == 15) ? "\n" : " ");
        }
        printf("\n");
    }
}

int32_t llgo_wifi_rx_register(void) {
    s_rx_len = 0;
    s_rx_seq = 0;
    /* IDF's netif glue registers the STA data RX through
     * esp_wifi_internal_reg_rxcb (libnet80211) - it fills both the pp
     * callback table and the ROM sta_rxcb slot; the raw
     * ppRegisterRxCallback only fills the table. */
    return esp_wifi_internal_reg_rxcb(0 /* WIFI_IF_STA */,
                                      (wifi_rx_cb_t)llgo_osal_wifi_rx_cb);
}

int32_t llgo_wifi_rx_poll(void *out, int32_t cap) {
    int32_t n = s_rx_len;
    if (n <= 0 || n > cap) {
        s_rx_len = 0;
        return -1;
    }
    memcpy(out, s_rx_frame, n);
    s_rx_len = 0;
    return n;
}

int32_t llgo_wifi_rx_seq(void) { return (int32_t)s_rx_seq; }

/* The S31 ROM's esp_wifi_internal_tx consumes the buffer as a lwIP pbuf:
 * the thunk tail-jumps into ieee80211_output with only (ifx, buf), the
 * helper reads the payload pointer at +4, sniffs +12/+13 for the EAPOL
 * ether type, and derives the frame length from the header itself - the
 * len register argument is only used for the coarse 1560-byte sanity
 * check in output_do. Passing a raw frame pointer therefore hands the
 * blob a garbage length/payload and the frame silently never reaches the
 * tx cache FIFO (the golden passes real lwIP pbufs and works). Wrap the
 * raw frame in a minimal pbuf-shaped header; the blob copies the payload
 * asynchronously (the tx cache FIFO holds 48-byte headers only), so both
 * the header and a copy of the frame stay alive until the STA tx callback
 * reports completion for that buffer. */
/* The blob consumes the frame bytes directly: the golden firmware passes
 * esp_wifi_internal_tx the raw Ethernet frame pointer (a1 = frame start,
 * len = frame length; verified under gdb - there is no pbuf header). The
 * only lifetime requirement is that the bytes stay put until the STA tx
 * callback reports the buffer back, hence the fixed pool of copies. */
#define OSAL_TX_PBUF_MAX 4
static uint8_t s_tx_payloads[OSAL_TX_PBUF_MAX][1600];
static volatile uint32_t s_tx_pbuf_inflight;
static volatile uint32_t s_tx_pbuf_txseen;

/* TX-side counters: whether the pp reports our pbufs back through the
 * registered STA tx callback (a frame that reaches the DMA gets one). */
static volatile uint32_t s_txcb_hits;
static uint32_t s_txcb_stack[4];

int32_t llgo_osal_wifi_tx_cb(void *buf, uint32_t len, void *ctx, int32_t status) {
    s_txcb_hits++;
    s_txcb_stack[0] = (uint32_t)(uintptr_t)buf;
    s_txcb_stack[1] = len;
    s_txcb_stack[2] = (uint32_t)(uintptr_t)ctx;
    s_txcb_stack[3] = (uint32_t)status;
    for (int i = 0; i < OSAL_TX_PBUF_MAX; i++) {
        if ((void *)s_tx_payloads[i] == buf) {
            s_tx_pbuf_txseen++;
            s_tx_pbuf_inflight &= ~(1u << i);
            break;
        }
    }
    return 0;
}

int32_t llgo_wifi_data_tx(void *frame, int32_t len) {
    if (frame == NULL || len <= 0 || len > 1600) {
        return -1;
    }
    int slot = -1;
    for (int i = 0; i < OSAL_TX_PBUF_MAX; i++) {
        if (!(s_tx_pbuf_inflight & (1u << i))) {
            slot = i;
            break;
        }
    }
    if (slot < 0) {
        return -2; /* all pbufs still awaiting their tx callback */
    }
    memcpy(s_tx_payloads[slot], frame, (size_t)len);
    s_tx_pbuf_inflight |= 1u << slot;
    return esp_wifi_internal_tx(0 /* WIFI_IF_STA */, s_tx_payloads[slot],
                                (uint16_t)len);
}

/* One-shot ROM word probe: verify the export slots look like code (the
 * first halfword of an rv32c thunk is a jump encoding, low bits != 0 in
 * the high halfword pattern) before the first TX goes out. */
void llgo_wifi_rom_probe(uint32_t *out4) {
    extern int ppRegisterTxCallback(void *fn, int type, int flag);
    out4[0] = (uint32_t)(uintptr_t)&esp_wifi_internal_tx;
    out4[1] = (uint32_t)(uintptr_t)&esp_wifi_internal_free_rx_buffer;
    out4[2] = (uint32_t)(uintptr_t)&ppRegisterRxCallback;
    out4[3] = (uint32_t)(uintptr_t)&ppRegisterTxCallback;
}

extern int ppRegisterTxCallback(void *fn, int type, int flag);

int32_t llgo_wifi_tx_register(void) {
    s_txcb_hits = 0;
    return ppRegisterTxCallback((void *)llgo_osal_wifi_tx_cb, 0, 1);
}

/* ---- netstack registration (the esp_wifi_internal_tx gate) ----
 *
 * The ROM esp_wifi_internal_tx early-exits (rc=2, traced under gdb) while
 * s_netstack_ref (0x2f07ff68, esp32s31.rom.net80211.ld) is NULL. IDF fills
 * it in the STA_START default handler (wifi_default.c wifi_start) via
 * esp_wifi_internal_reg_netstack_buf_cb(ref, free) - the buffer lifecycle
 * shims lwip provides. Our data plane copies frames out of the pp RX
 * callback into a mailbox, so both shims are no-ops; the pp buffer handed
 * to the RX callback is released by the net80211 RX path itself
 * (sta_input), matching esp-radio's free-on-receive flow.
 */
extern int esp_wifi_internal_reg_netstack_buf_cb(void (*ref)(void *),
                                                 void (*free)(void *));
static void osal_netstack_ref(void *p) { (void)p; }
static void osal_netstack_free(void *p) { (void)p; }

int32_t llgo_wifi_netstack_register(void) {
    return esp_wifi_internal_reg_netstack_buf_cb(osal_netstack_ref,
                                                 osal_netstack_free);
}

/* Power save off, esp-radio style (PowerSaveMode::None is their default).
 * esp_wifi_set_ps ships in the linked libnet80211.a but has no public
 * caller in this OSAL yet; the pp parks queued data frames waiting for
 * DTIM wakeups while PS is active, which starves the DHCP exchange on the
 * emulator. */
int32_t llgo_wifi_set_ps(int32_t ps) {
    return esp_wifi_set_ps((wifi_ps_type_t)ps);
}

uint32_t llgo_wifi_tx_hits(uint32_t *out4) {
    if (out4 != NULL) {
        out4[0] = s_txcb_stack[0];
        out4[1] = s_txcb_stack[1];
        out4[2] = s_txcb_stack[2];
        out4[3] = s_txcb_stack[3];
    }
    return s_txcb_hits;
}

/* Read back what the pp callback tables hold for the STA (type 0) slots:
 * table base *(0x2f07ff58), rx slot base+0x3f0+8, tx slot base+0x3a4+4. */
void llgo_wifi_cbtable_probe(uint32_t *out3) {
    uintptr_t base = 0; /* S31 tx-guard slot, dropped on C3 */
    out3[0] = (uint32_t)base;
    out3[1] = base ? *(volatile uint32_t *)(base + 0x3f0 + 8) : 0;
    out3[2] = base ? *(volatile uint32_t *)(base + 0xe8 * 4 + 4) : 0;
}

/* Slots the ROM esp_wifi_internal_tx guard chain reads (static decode of
 * the 41-instruction early exit): ptr=*(0x2f07ff90) then *(ptr+0xf8), and
 * *(0x2f07ff68). Probe them live so we can see which one is zero. */
void llgo_wifi_txguard_probe(uint32_t *out4) {
    extern void *net80211_funcs;
    uintptr_t p90 = *(volatile uintptr_t *)(void *)&net80211_funcs;
    out4[0] = (uint32_t)p90;
    out4[1] = (p90 != 0) ? *(volatile uint32_t *)(p90 + 0xf8) : 0xffffffffu;
    out4[2] = 0; /* S31 netstack-ref slot, dropped on C3 */
    out4[3] = 0; /* S31 netstack-free slot, dropped on C3 */
}
