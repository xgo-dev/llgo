/* Host coverage harness for lwip/_wrap/dhcps.c. lwIP's UDP/pbuf API is
 * stubbed with in-memory packet buffers so DISCOVER/OFFER, REQUEST/ACK/NAK,
 * RELEASE, option parsing and lease recycling can be exercised directly. */
#include "../../../lwip/_wrap/dhcps.c"
#include <stdio.h>

const ip_addr_t ip_addr_any = {0};

/* ---- lwIP stubs ---- */
static uint8_t rx_pkt[600];
static struct pbuf rx_pbuf;
static struct pbuf tx_pbuf;
static uint8_t tx_buf[600];
static struct udp_pcb fake_pcb;
static struct udp_pcb *udp_new_ret;
static int udp_new_calls, udp_remove_calls, udp_bind_calls, udp_recv_calls, udp_bind_netif_calls;
static err_t udp_bind_rc;
static int pbuf_alloc_calls, pbuf_free_calls, pbuf_take_calls, copy_partial_calls;
static int pbuf_alloc_fail;
static int sendto_calls, sendto_if_calls;
static uint16_t last_send_port;
static struct pbuf *last_sent;
static struct netif *last_send_if;
static int set_option_calls;
static int assigned_calls;
static uint8_t assigned_mac[6];
static uint32_t assigned_ip;

struct pbuf *pbuf_alloc(pbuf_layer l, u16_t len, pbuf_type t) {
    (void)l; (void)t;
    pbuf_alloc_calls++;
    if (pbuf_alloc_fail) return NULL;
    memset(&tx_pbuf, 0, sizeof tx_pbuf);
    tx_pbuf.len = len;
    tx_pbuf.tot_len = len;
    tx_pbuf.payload = tx_buf;
    return &tx_pbuf;
}
err_t pbuf_take(struct pbuf *p, const void *data, u16_t len) {
    pbuf_take_calls++;
    memcpy(p->payload, data, len);
    return ERR_OK;
}
u8_t pbuf_free(struct pbuf *p) { (void)p; pbuf_free_calls++; return 1; }
u16_t pbuf_copy_partial(const struct pbuf *p, void *dataptr, u16_t len, u16_t offset) {
    (void)p;
    copy_partial_calls++;
    memcpy(dataptr, rx_pkt + offset, len);
    return len;
}
struct udp_pcb *udp_new(void) { udp_new_calls++; return udp_new_ret; }
void udp_remove(struct udp_pcb *pcb) { (void)pcb; udp_remove_calls++; }
err_t udp_bind(struct udp_pcb *pcb, const ip_addr_t *ipaddr, u16_t port) {
    (void)pcb; (void)ipaddr; (void)port;
    udp_bind_calls++;
    return udp_bind_rc;
}
void udp_bind_netif(struct udp_pcb *pcb, const struct netif *netif) {
    (void)pcb; (void)netif;
    udp_bind_netif_calls++;
}
void udp_recv(struct udp_pcb *pcb, udp_recv_fn recv, void *recv_arg) {
    (void)pcb; (void)recv; (void)recv_arg;
    udp_recv_calls++;
}
err_t udp_sendto(struct udp_pcb *pcb, struct pbuf *p, const ip_addr_t *dst_ip, u16_t dst_port) {
    (void)pcb; (void)dst_ip;
    sendto_calls++;
    last_sent = p;
    last_send_port = dst_port;
    return ERR_OK;
}
err_t udp_sendto_if(struct udp_pcb *pcb, struct pbuf *p, const ip_addr_t *dst_ip,
                    u16_t dst_port, struct netif *netif) {
    (void)pcb; (void)dst_ip;
    sendto_if_calls++;
    last_sent = p;
    last_send_port = dst_port;
    last_send_if = netif;
    return ERR_OK;
}

/* espradio callback */
void espradio_on_ap_sta_ip_assigned(const uint8_t *mac, uint32_t ip_be) {
    assigned_calls++;
    memcpy(assigned_mac, mac, 6);
    assigned_ip = ip_be;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static void put_opt(uint8_t *pkt, int *off, uint8_t code, uint8_t len, const uint8_t *val) {
    pkt[(*off)++] = code;
    pkt[(*off)++] = len;
    if (val) {
        memcpy(&pkt[*off], val, len);
    }
    *off += len;
}

static void build_request(uint8_t *pkt, uint8_t msg_type, const uint8_t *mac,
                          const uint8_t *req_ip, const uint8_t *ciaddr) {
    memset(pkt, 0, 576);
    pkt[0] = DHCP_OP_REQUEST;
    pkt[4] = 0x11; pkt[5] = 0x22; pkt[6] = 0x33; pkt[7] = 0x44;
    pkt[10] = 0x80;
    if (ciaddr) memcpy(&pkt[12], ciaddr, 4);
    memcpy(&pkt[28], mac, 6);
    pkt[236] = 99; pkt[237] = 130; pkt[238] = 83; pkt[239] = 99;
    int off = 240;
    uint8_t mt = msg_type;
    put_opt(pkt, &off, DHCP_OPT_MSG_TYPE, 1, &mt);
    if (req_ip) put_opt(pkt, &off, DHCP_OPT_REQ_IP, 4, req_ip);
    pkt[off++] = DHCP_OPT_END;
}

static void deliver(const uint8_t *pkt, u16_t len) {
    memcpy(rx_pkt, pkt, len);
    rx_pbuf.tot_len = len;
    dhcps_recv(NULL, &fake_pcb, &rx_pbuf, NULL, 0);
}

int main(void) {
    uint8_t mac1[6] = {1, 0, 0, 0, 0, 1};
    uint8_t mac2[6] = {1, 0, 0, 0, 0, 2};
    uint8_t mac3[6] = {1, 0, 0, 0, 0, 3};
    uint8_t mac4[6] = {1, 0, 0, 0, 0, 4};
    uint8_t mac5[6] = {1, 0, 0, 0, 0, 5};
    uint8_t pkt[576];

    /* ---- lease helpers ---- */
    llgo_dhcps_release_mac(NULL);
    CHECK(llgo_dhcps_lookup_ip(NULL) == 0);
    CHECK(llgo_dhcps_lookup_ip(mac1) == 0);
    uint8_t oct = dhcps_alloc_octet(mac1);
    CHECK(oct == 2);
    CHECK(dhcps_alloc_octet(mac1) == 2); /* existing lease */
    uint32_t ip1 = llgo_dhcps_lookup_ip(mac1);
    CHECK(ip1 == ap_ip_be(2));
    CHECK(ap_ip_be(5) == 0x0504a8c0u);
    CHECK(dhcps_alloc_octet(mac2) == 3);
    CHECK(dhcps_alloc_octet(mac3) == 4);
    CHECK(dhcps_alloc_octet(mac4) == 5);
    CHECK(dhcps_alloc_octet(mac5) == 2); /* pool full: recycles slot 0 */
    CHECK(llgo_dhcps_lookup_ip(mac5) == ap_ip_be(2));
    CHECK(llgo_dhcps_lookup_ip(mac2) == ap_ip_be(3));
    llgo_dhcps_release_mac(mac2);
    CHECK(llgo_dhcps_lookup_ip(mac2) == 0);
    llgo_dhcps_release_mac(mac3);
    llgo_dhcps_release_mac(mac4);
    llgo_dhcps_release_mac(mac5);

    /* ---- start/stop ---- */
    struct netif ap_netif;
    memset(&ap_netif, 0, sizeof ap_netif);
    udp_new_ret = NULL;
    llgo_dhcps_start(&ap_netif);
    CHECK(s_pcb == NULL && udp_new_calls == 1);
    udp_new_ret = &fake_pcb;
    udp_bind_rc = ERR_MEM;
    llgo_dhcps_start(&ap_netif);
    CHECK(s_pcb == NULL && udp_bind_calls == 1 && udp_remove_calls == 1);
    udp_bind_rc = ERR_OK;
    udp_recv_calls = udp_bind_netif_calls = 0;
    llgo_dhcps_start(&ap_netif);
    CHECK(s_pcb == &fake_pcb && udp_recv_calls == 1 && udp_bind_netif_calls == 1);
    int new_before = udp_new_calls;
    llgo_dhcps_start(&ap_netif); /* already running */
    CHECK(udp_new_calls == new_before);
    llgo_dhcps_stop();
    CHECK(s_pcb == NULL && udp_remove_calls == 2 && s_ap_if == NULL);
    llgo_dhcps_stop(); /* idempotent */
    CHECK(udp_remove_calls == 2);
    /* Start without netif: skips udp_bind_netif. */
    udp_bind_netif_calls = 0;
    llgo_dhcps_start(NULL);
    CHECK(s_pcb == &fake_pcb && udp_bind_netif_calls == 0 && s_ap_if == NULL);

    /* ---- recv: malformed / ignored packets ---- */
    pbuf_alloc_fail = 0;
    sendto_calls = sendto_if_calls = 0;
    dhcps_recv(NULL, &fake_pcb, NULL, NULL, 0);
    rx_pbuf.tot_len = 100;
    dhcps_recv(NULL, &fake_pcb, &rx_pbuf, NULL, 0);
    CHECK(pbuf_free_calls == 1);
    build_request(pkt, DHCP_MSG_DISCOVER, mac1, NULL, NULL);
    pkt[0] = 2; /* not a request */
    deliver(pkt, 300);
    CHECK(sendto_calls == 0 && sendto_if_calls == 0);
    build_request(pkt, DHCP_MSG_DISCOVER, mac1, NULL, NULL);
    pkt[236] = 0; /* bad magic */
    deliver(pkt, 300);
    CHECK(sendto_calls == 0 && sendto_if_calls == 0);

    /* Option parser edge cases: zero pad, truncated option, unknown code. */
    build_request(pkt, DHCP_MSG_DISCOVER, mac1, NULL, NULL);
    int off = 240;
    pkt[off++] = 0; /* pad */
    pkt[off++] = 99; pkt[off++] = 2; pkt[off++] = 0; pkt[off++] = 0; /* unknown */
    pkt[off++] = DHCP_OPT_MSG_TYPE; pkt[off++] = 1; pkt[off++] = DHCP_MSG_DISCOVER;
    pkt[off++] = DHCP_OPT_END;
    deliver(pkt, (u16_t)off);
    CHECK(sendto_calls == 1 && last_send_port == 68);
    CHECK(last_sent != NULL && tx_buf[240] == DHCP_OPT_MSG_TYPE && tx_buf[242] == DHCP_MSG_OFFER);

    /* truncated option header / length: msg type missing -> ignored */
    build_request(pkt, DHCP_MSG_DISCOVER, mac1, NULL, NULL);
    pkt[240] = 99; pkt[241] = 1; /* says one byte follows */
    deliver(pkt, 242);
    CHECK(sendto_calls == 1);
    build_request(pkt, DHCP_MSG_DISCOVER, mac1, NULL, NULL);
    deliver(pkt, 241); /* off >= copy_len after code */
    CHECK(sendto_calls == 1);

    /* RELEASE releases the lease; other msg types ignored. */
    CHECK(llgo_dhcps_lookup_ip(mac1) != 0);
    build_request(pkt, DHCP_MSG_RELEASE, mac1, NULL, NULL);
    deliver(pkt, 300);
    CHECK(llgo_dhcps_lookup_ip(mac1) == 0 && sendto_calls == 1);
    build_request(pkt, DHCP_MSG_ACK, mac1, NULL, NULL);
    deliver(pkt, 300);
    CHECK(sendto_calls == 1);

    /* ---- REQUEST / ACK, matching IP (via option 50) ---- */
    build_request(pkt, DHCP_MSG_REQUEST, mac1, NULL, NULL);
    deliver(pkt, 300);
    /* No req_ip/ciaddr: treated as fresh, gets ACK. */
    CHECK(sendto_calls == 2 && tx_buf[242] == DHCP_MSG_ACK);
    CHECK(assigned_calls == 1 && memcmp(assigned_mac, mac1, 6) == 0);
    CHECK(assigned_ip == ap_ip_be(2));
    uint32_t yi;
    memcpy(&yi, &tx_buf[16], 4);
    CHECK(yi == ap_ip_be(2));
    memcpy(&yi, &tx_buf[20], 4);
    CHECK(yi == ap_ip_be(1));
    CHECK(tx_buf[243] == DHCP_OPT_SERVER_ID && tx_buf[244] == 4);
    CHECK(tx_buf[249] == DHCP_OPT_LEASE_TIME && tx_buf[250] == 4);
    CHECK(tx_buf[251] == (DHCPS_LEASE_SEC >> 24) && tx_buf[254] == (DHCPS_LEASE_SEC & 0xff));

    /* Matching requested IP (192.168.4.2) -> ACK. */
    uint8_t req_ok[4] = {192, 168, 4, 2};
    build_request(pkt, DHCP_MSG_REQUEST, mac1, req_ok, NULL);
    deliver(pkt, 300);
    CHECK(sendto_calls == 3 && tx_buf[242] == DHCP_MSG_ACK);

    /* Mismatched requested IP -> NAK (no assignment callback). */
    uint8_t req_bad[4] = {192, 168, 4, 99};
    int assigned_before = assigned_calls;
    build_request(pkt, DHCP_MSG_REQUEST, mac1, req_bad, NULL);
    deliver(pkt, 300);
    CHECK(sendto_calls == 4 && tx_buf[242] == DHCP_MSG_NAK);
    CHECK(assigned_calls == assigned_before);
    CHECK(tx_buf[0] == DHCP_OP_REPLY && tx_buf[236] == 99 && tx_buf[239] == 99);

    /* NAK path with s_ap_if set goes through udp_sendto_if. */
    llgo_dhcps_start(&ap_netif);
    CHECK(s_ap_if == &ap_netif);
    sendto_if_calls = 0;
    sendto_calls = 0;
    build_request(pkt, DHCP_MSG_REQUEST, mac1, req_bad, NULL);
    deliver(pkt, 300);
    CHECK(sendto_if_calls == 1 && sendto_calls == 0 && last_send_if == &ap_netif);
    /* ACK path with s_ap_if set. */
    build_request(pkt, DHCP_MSG_REQUEST, mac1, req_ok, NULL);
    deliver(pkt, 300);
    CHECK(sendto_if_calls == 2 && sendto_calls == 0);

    /* ciaddr used when option 50 is absent. */
    uint8_t ci_bad[4] = {10, 0, 0, 7};
    sendto_if_calls = 0;
    build_request(pkt, DHCP_MSG_REQUEST, mac1, NULL, ci_bad);
    deliver(pkt, 300);
    CHECK(sendto_if_calls == 1 && tx_buf[242] == DHCP_MSG_NAK);
    uint8_t ci_ok[4] = {192, 168, 4, 2};
    sendto_if_calls = 0;
    build_request(pkt, DHCP_MSG_REQUEST, mac1, NULL, ci_ok);
    deliver(pkt, 300);
    CHECK(sendto_if_calls == 1 && tx_buf[242] == DHCP_MSG_ACK);

    /* Allocation failure on the reply path: no send, no crash. */
    pbuf_alloc_fail = 1;
    sendto_if_calls = 0;
    build_request(pkt, DHCP_MSG_DISCOVER, mac1, NULL, NULL);
    deliver(pkt, 300);
    CHECK(sendto_if_calls == 0);
    pbuf_alloc_fail = 0;

    /* Oversized pbuf is clamped to the packet buffer size. */
    build_request(pkt, DHCP_MSG_DISCOVER, mac1, NULL, NULL);
    memcpy(rx_pkt, pkt, 576);
    rx_pbuf.tot_len = 1000;
    sendto_if_calls = 0;
    dhcps_recv(NULL, &fake_pcb, &rx_pbuf, NULL, 0);
    CHECK(sendto_if_calls == 1);

    llgo_dhcps_stop();
    printf("lwip_dhcps_test ok\n");
    return 0;
}
