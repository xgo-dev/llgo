/* Host coverage harness for lwip/_wrap/netif_wifi.c. lwIP's netif/pbuf/dns
 * entry points are stubbed so the link-up/down flows, RX hooks, linkoutput
 * paths and status callback can be driven directly. */
#include "../../../lwip/_wrap/netif_wifi.c"
#include <stdio.h>

/* ---- lwIP data stubs ---- */
const ip_addr_t ip_addr_any = {0};
const ip_addr_t ip_addr_any_type = {0};

/* ---- lwIP stubs ---- */
static struct pbuf *pbuf_alloc_ret;
static int pbuf_alloc_calls;
static int pbuf_take_rc;
static int pbuf_free_calls;
static err_t tcpip_input_rc;
static int tcpip_input_calls;
static struct netif *tcpip_input_netif;
static err_t netifapi_add_rc;
static int netifapi_add_calls;
static netif_init_fn add_init_fn;
static void *add_state;
static int set_default_calls, set_link_up_calls, set_up_calls, set_link_down_calls, set_down_calls, set_addr_calls;
static err_t dhcp_start_rc;
static int dhcp_start_calls, dhcp_stop_calls;
static int tcpip_callback_calls;
static void (*tcpip_cb_fn)(void *);
static void *tcpip_cb_arg;
static ip_addr_t dns_server;
static int dns_setserver_calls;
static int etharp_output_calls;

struct pbuf *pbuf_alloc(pbuf_layer l, u16_t len, pbuf_type t) {
    (void)l; (void)len; (void)t;
    pbuf_alloc_calls++;
    return pbuf_alloc_ret;
}
err_t pbuf_take(struct pbuf *p, const void *data, u16_t len) {
    (void)p; (void)data; (void)len;
    return pbuf_take_rc;
}
u8_t pbuf_free(struct pbuf *p) { (void)p; pbuf_free_calls++; return 1; }
err_t tcpip_input(struct pbuf *p, struct netif *inp) {
    (void)p;
    tcpip_input_calls++;
    tcpip_input_netif = inp;
    return tcpip_input_rc;
}
err_t netifapi_netif_add(struct netif *netif, const ip4_addr_t *ipaddr,
                         const ip4_addr_t *netmask, const ip4_addr_t *gw,
                         void *state, netif_init_fn init, netif_input_fn input) {
    (void)ipaddr; (void)netmask; (void)gw; (void)input;
    netifapi_add_calls++;
    add_state = state;
    add_init_fn = init;
    if (netifapi_add_rc != ERR_OK) {
        return netifapi_add_rc;
    }
    return init(netif);
}
/* lwIP's netifapi_* wrappers are macros over netifapi_netif_common with
 * the netif_* / dhcp_* worker functions as arguments. Stub the workers
 * and the common entry so each macro expands normally. */
void netif_set_default(struct netif *netif) { (void)netif; set_default_calls++; }
void netif_set_link_up(struct netif *netif) { (void)netif; set_link_up_calls++; }
void netif_set_up(struct netif *netif) { (void)netif; set_up_calls++; }
void netif_set_link_down(struct netif *netif) { (void)netif; set_link_down_calls++; }
void netif_set_down(struct netif *netif) { (void)netif; set_down_calls++; }
void netif_remove(struct netif *netif) { (void)netif; }
void netif_set_status_callback(struct netif *netif, netif_status_callback_fn cb) { (void)netif; (void)cb; }
err_t dhcp_start(struct netif *netif) { (void)netif; dhcp_start_calls++; return dhcp_start_rc; }
void dhcp_stop(struct netif *netif) { (void)netif; dhcp_stop_calls++; }
void dhcp_inform(struct netif *netif) { (void)netif; }
err_t netifapi_netif_common(struct netif *netif, netifapi_void_fn voidfunc,
                            netifapi_errt_fn errtfunc) {
    if (voidfunc) {
        voidfunc(netif);
        return ERR_OK;
    }
    if (errtfunc == dhcp_start) {
        return errtfunc(netif);
    }
    if (errtfunc) {
        return errtfunc(netif);
    }
    return ERR_OK;
}
err_t netifapi_netif_set_addr(struct netif *netif, const ip4_addr_t *ipaddr,
                              const ip4_addr_t *netmask, const ip4_addr_t *gw) {
    (void)netif; (void)ipaddr; (void)netmask; (void)gw;
    set_addr_calls++;
    return ERR_OK;
}
err_t tcpip_callback(tcpip_callback_fn fn, void *ctx) {
    tcpip_callback_calls++;
    tcpip_cb_fn = fn;
    tcpip_cb_arg = ctx;
    return ERR_OK;
}
const ip_addr_t *dns_getserver(u8_t numdns) { (void)numdns; return &dns_server; }
void dns_setserver(u8_t numdns, const ip_addr_t *a) {
    (void)numdns; (void)a;
    dns_setserver_calls++;
}
err_t etharp_output(struct netif *netif, struct pbuf *q, const ip4_addr_t *ipaddr) {
    (void)netif; (void)q; (void)ipaddr;
    etharp_output_calls++;
    return ERR_OK;
}

/* ---- espradio stubs ---- */
static espradio_rx_hook_t rx_hook, ap_rx_hook;
static int set_rx_hook_calls, set_ap_rx_hook_calls;
static int netif_tx_rc, netif_ap_tx_rc;
static int netif_tx_calls, netif_ap_tx_calls;
static uint16_t last_tx_len;
static int got_ip_calls, lost_ip_calls;
static uint32_t last_got_ip;
static int dhcps_start_calls, dhcps_stop_calls;

void espradio_netif_set_rx_hook(espradio_rx_hook_t cb) { rx_hook = cb; set_rx_hook_calls++; }
void espradio_netif_set_ap_rx_hook(espradio_rx_hook_t cb) { ap_rx_hook = cb; set_ap_rx_hook_calls++; }
int espradio_netif_tx(void *buf, uint16_t len) {
    (void)buf; last_tx_len = len; netif_tx_calls++; return netif_tx_rc;
}
int espradio_netif_ap_tx(void *buf, uint16_t len) {
    (void)buf; last_tx_len = len; netif_ap_tx_calls++; return netif_ap_tx_rc;
}
void espradio_on_got_ip(uint32_t ip_be) { got_ip_calls++; last_got_ip = ip_be; }
void espradio_on_lost_ip(void) { lost_ip_calls++; }
void llgo_dhcps_start(struct netif *ap_netif) { (void)ap_netif; dhcps_start_calls++; }
void llgo_dhcps_stop(void) { dhcps_stop_calls++; }

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static struct pbuf fake_pbuf;
static uint8_t payload_a[4] = {1, 2, 3, 4};
static uint8_t payload_b[3] = {5, 6, 7};

int main(void) {
    uint8_t mac[6] = {0x11, 0x22, 0x33, 0x44, 0x55, 0x66};
    uint8_t mac2[6] = {1, 1, 1, 1, 1, 1};

    /* ---- STA link up: first add, then re-link with a new MAC ---- */
    netifapi_add_rc = ERR_MEM;
    CHECK(llgo_lwip_sta_link_up(mac) == ERR_MEM);
    CHECK(s_netif_added == 0 && netifapi_add_calls == 1);
    netifapi_add_rc = ERR_OK;
    CHECK(llgo_lwip_sta_link_up(mac) == ERR_OK);
    CHECK(s_netif_added == 1 && netifapi_add_calls == 2);
    CHECK(memcmp(s_mac, mac, 6) == 0 && memcmp(s_sta_netif.hwaddr, mac, 6) == 0);
    CHECK(add_init_fn == sta_if_init && add_state == NULL);
    CHECK(set_default_calls == 1 && set_link_up_calls == 1 && set_up_calls == 1);
    CHECK(rx_hook == lwip_rx_hook && set_rx_hook_calls == 1);
    CHECK(dhcp_start_calls == 1 && dhcp_start_rc == ERR_OK);
    dhcp_start_rc = ERR_IF;
    CHECK(llgo_lwip_sta_link_up(mac2) == ERR_IF);
    CHECK(netifapi_add_calls == 2 && memcmp(s_sta_netif.hwaddr, mac2, 6) == 0);
    CHECK(memcmp(s_mac, mac2, 6) == 0);
    dhcp_start_rc = ERR_OK;

    /* if_init callback sets netif fields and status callback. */
    struct netif ni;
    memset(&ni, 0, sizeof ni);
    CHECK(sta_if_init(&ni) == ERR_OK);
    CHECK(ni.name[0] == 'w' && ni.name[1] == '0' && ni.mtu == 1500 &&
          ni.output == etharp_output && ni.linkoutput == sta_linkoutput);
    CHECK(memcmp(ni.hwaddr, s_mac, 6) == 0 && ni.hwaddr_len == ETH_HWADDR_LEN);
    CHECK(ni.flags & NETIF_FLAG_ETHERNET);

    /* linkoutput: single and chained pbufs, too large, TX error. */
    fake_pbuf.tot_len = 4;
    fake_pbuf.len = 4;
    fake_pbuf.payload = payload_a;
    fake_pbuf.next = NULL;
    netif_tx_rc = 0;
    netif_tx_calls = 0;
    CHECK(sta_linkoutput(&s_sta_netif, &fake_pbuf) == ERR_OK);
    CHECK(netif_tx_calls == 1 && last_tx_len == 4 && s_tx_frames == 1);
    struct pbuf second;
    memset(&second, 0, sizeof second);
    second.len = 3;
    second.payload = payload_b;
    fake_pbuf.next = &second;
    fake_pbuf.tot_len = 7;
    CHECK(sta_linkoutput(&s_sta_netif, &fake_pbuf) == ERR_OK);
    CHECK(last_tx_len == 7 && s_tx_frames == 2);
    fake_pbuf.next = NULL;
    fake_pbuf.tot_len = TX_FRAME_MAX + 1;
    CHECK(sta_linkoutput(&s_sta_netif, &fake_pbuf) == ERR_IF);
    fake_pbuf.tot_len = 4;
    netif_tx_rc = -1;
    CHECK(sta_linkoutput(&s_sta_netif, &fake_pbuf) == ERR_IF);
    CHECK(s_tx_errors == 1);
    netif_tx_rc = 0;

    /* RX hook: bad length, alloc fail, take fail, input fail, success. */
    s_rx_frames = s_rx_drop_pool = s_rx_drop_mbox = 0;
    rx_hook(payload_a, 0);
    CHECK(s_rx_drop_pool == 1);
    rx_hook(payload_a, TX_FRAME_MAX + 1);
    CHECK(s_rx_drop_pool == 2);
    pbuf_alloc_ret = NULL;
    rx_hook(payload_a, 4);
    CHECK(s_rx_drop_pool == 3);
    pbuf_alloc_ret = &fake_pbuf;
    pbuf_take_rc = ERR_MEM;
    rx_hook(payload_a, 4);
    CHECK(s_rx_drop_pool == 4 && pbuf_free_calls == 1);
    pbuf_take_rc = ERR_OK;
    tcpip_input_rc = ERR_MEM;
    rx_hook(payload_a, 4);
    CHECK(s_rx_drop_mbox == 1 && pbuf_free_calls == 2);
    tcpip_input_rc = ERR_OK;
    rx_hook(payload_a, 4);
    CHECK(s_rx_frames == 6 && tcpip_input_calls == 2 && tcpip_input_netif == &s_sta_netif);

    /* status callback: got IP with DNS fallback to gateway, no change,
     * lost IP. */
    ip4_addr_t any = {0};
    ip4_addr_t gw;
    IP4_ADDR(&gw, 192, 168, 1, 1);
    ip4_addr_set_u32(ip_2_ip4(&s_sta_netif.ip_addr), 0);
    ip4_addr_set_u32(ip_2_ip4(&s_sta_netif.gw), 0);
    dns_server = any;
    s_last_ip = 0;
    got_ip_calls = lost_ip_calls = 0;
    sta_status_cb(&s_sta_netif); /* ip 0, no change */
    CHECK(got_ip_calls == 0 && lost_ip_calls == 0);
    uint32_t ip = PP_HTONL(LWIP_MAKEU32(192, 168, 1, 50));
    ip4_addr_set_u32(ip_2_ip4(&s_sta_netif.ip_addr), ip);
    ip_addr_copy_from_ip4(s_sta_netif.gw, gw);
    dns_setserver_calls = 0;
    sta_status_cb(&s_sta_netif);
    CHECK(got_ip_calls == 1 && last_got_ip == ip && dns_setserver_calls == 1);
    CHECK(s_last_ip == ip);
    sta_status_cb(&s_sta_netif); /* unchanged */
    CHECK(got_ip_calls == 1 && dns_setserver_calls == 1);
    /* Non-empty DNS server: no fallback. */
    ip_addr_copy_from_ip4(s_sta_netif.ip_addr, gw);
    dns_server = gw;
    sta_status_cb(&s_sta_netif);
    CHECK(got_ip_calls == 2 && dns_setserver_calls == 1);
    /* Lost IP. */
    ip4_addr_set_u32(ip_2_ip4(&s_sta_netif.ip_addr), 0);
    sta_status_cb(&s_sta_netif);
    CHECK(lost_ip_calls == 1 && s_last_ip == 0);

    /* ---- STA link down ---- */
    set_rx_hook_calls = 0;
    llgo_lwip_sta_link_down();
    CHECK(rx_hook == NULL && dhcp_stop_calls == 1 && set_link_down_calls == 1);
    CHECK(set_addr_calls == 1 && tcpip_callback_calls == 1);
    CHECK(tcpip_cb_fn == dns_clear_cb && tcpip_cb_arg == NULL);
    dns_setserver_calls = 0;
    tcpip_cb_fn(tcpip_cb_arg);
    CHECK(dns_setserver_calls == 1);
    /* link down when never added: only clears the hook/last IP. */
    s_netif_added = 0;
    set_link_down_calls = 0;
    llgo_lwip_sta_link_down();
    CHECK(set_link_down_calls == 0 && rx_hook == NULL);

    /* ---- AP link up/down ---- */
    netifapi_add_rc = ERR_MEM;
    CHECK(llgo_lwip_ap_link_up(mac) == ERR_MEM);
    CHECK(s_ap_netif_added == 0);
    netifapi_add_rc = ERR_OK;
    CHECK(llgo_lwip_ap_link_up(mac) == 0);
    CHECK(s_ap_netif_added == 1 && memcmp(s_ap_mac, mac, 6) == 0);
    CHECK(memcmp(s_ap_netif.hwaddr, mac, 6) == 0);
    CHECK(ap_rx_hook == lwip_ap_rx_hook && set_ap_rx_hook_calls == 1);
    CHECK(tcpip_cb_fn == dhcps_start_cb && tcpip_cb_arg == &s_ap_netif);
    tcpip_cb_fn(tcpip_cb_arg);
    CHECK(dhcps_start_calls == 1);
    /* Re-link path updates addr and default (when STA not added). */
    s_netif_added = 0;
    int add_before = netifapi_add_calls;
    CHECK(llgo_lwip_ap_link_up(mac2) == 0);
    CHECK(netifapi_add_calls == add_before && set_addr_calls == 2);
    CHECK(memcmp(s_ap_netif.hwaddr, mac2, 6) == 0);
    CHECK(set_default_calls == 4);

    struct netif api;
    memset(&api, 0, sizeof api);
    CHECK(ap_if_init(&api) == ERR_OK);
    CHECK(api.name[0] == 'a' && api.name[1] == 'p' && api.mtu == 1500 &&
          api.output == etharp_output && api.linkoutput == ap_linkoutput);
    CHECK(memcmp(api.hwaddr, s_ap_mac, 6) == 0);

    /* AP linkoutput + RX hook. */
    fake_pbuf.tot_len = 4;
    fake_pbuf.len = 4;
    fake_pbuf.payload = payload_a;
    fake_pbuf.next = NULL;
    netif_ap_tx_rc = 0;
    netif_ap_tx_calls = 0;
    CHECK(ap_linkoutput(&s_ap_netif, &fake_pbuf) == ERR_OK);
    CHECK(netif_ap_tx_calls == 1 && last_tx_len == 4);
    fake_pbuf.tot_len = TX_FRAME_MAX + 1;
    CHECK(ap_linkoutput(&s_ap_netif, &fake_pbuf) == ERR_IF);
    fake_pbuf.tot_len = 4;
    netif_ap_tx_rc = -1;
    CHECK(ap_linkoutput(&s_ap_netif, &fake_pbuf) == ERR_IF);
    netif_ap_tx_rc = 0;

    s_rx_frames = s_rx_drop_pool = s_rx_drop_mbox = 0;
    pbuf_alloc_ret = &fake_pbuf;
    pbuf_take_rc = ERR_OK;
    tcpip_input_rc = ERR_OK;
    ap_rx_hook(payload_a, 0);
    ap_rx_hook(payload_a, 4);
    CHECK(s_rx_frames == 2 && tcpip_input_calls == 3 && tcpip_input_netif == &s_ap_netif);
    pbuf_alloc_ret = NULL;
    ap_rx_hook(payload_a, 4);
    CHECK(s_rx_drop_pool == 2);
    pbuf_alloc_ret = &fake_pbuf;
    pbuf_take_rc = ERR_MEM;
    ap_rx_hook(payload_a, 4);
    CHECK(s_rx_drop_pool == 3);
    pbuf_take_rc = ERR_OK;
    tcpip_input_rc = ERR_MEM;
    ap_rx_hook(payload_a, 4);
    CHECK(s_rx_drop_mbox == 1);

    /* AP link down: hook cleared, dhcps stopped, netif down. */
    tcpip_cb_fn = NULL;
    set_ap_rx_hook_calls = 0;
    set_down_calls = 0;
    llgo_lwip_ap_link_down();
    CHECK(ap_rx_hook == NULL && tcpip_cb_fn == dhcps_stop_cb);
    tcpip_cb_fn(NULL);
    CHECK(dhcps_stop_calls == 1 && set_down_calls == 1);

    /* stats formatting */
    char out[128];
    int32_t n = llgo_lwip_netif_stats(out, sizeof out);
    CHECK(n > 0 && strstr(out, "tx=") != NULL && strstr(out, "drop=") != NULL);

    printf("lwip_netif_wifi_test ok\n");
    return 0;
}
