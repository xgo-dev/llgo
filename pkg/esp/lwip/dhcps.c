//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

/* Minimal bare-metal RFC 2131 DHCP Server over lwIP raw UDP PCB (port 67).
 *
 * Serves a fixed 4-slot lease pool (192.168.4.2 .. 192.168.4.5) for the
 * SoftAP netif (192.168.4.1/24). Zero extra tasks, zero dynamic heap churn.
 */
#include <stdint.h>
#include <string.h>

#include "lwip/opt.h"
#include "lwip/udp.h"
#include "lwip/pbuf.h"
#include "lwip/netif.h"
#include "lwip/ip4_addr.h"

extern void espradio_on_ap_sta_ip_assigned(const uint8_t *mac, uint32_t ip_be);

#define DHCPS_SERVER_PORT   67
#define DHCPS_CLIENT_PORT   68
#define DHCPS_MAX_LEASES    4
#define DHCPS_LEASE_SEC     3600u

#define DHCP_OP_REQUEST     1
#define DHCP_OP_REPLY       2
#define DHCP_MSG_DISCOVER   1
#define DHCP_MSG_OFFER      2
#define DHCP_MSG_REQUEST    3
#define DHCP_MSG_DECLINE    4
#define DHCP_MSG_ACK        5
#define DHCP_MSG_NAK        6
#define DHCP_MSG_RELEASE    7

#define DHCP_OPT_SUBNET     1
#define DHCP_OPT_ROUTER     3
#define DHCP_OPT_DNS        6
#define DHCP_OPT_LEASE_TIME 51
#define DHCP_OPT_REQ_IP     50
#define DHCP_OPT_MSG_TYPE   53
#define DHCP_OPT_SERVER_ID  54
#define DHCP_OPT_END        255

typedef struct {
    uint8_t used;
    uint8_t mac[6];
    uint8_t last_octet; /* 2..5 */
} dhcps_lease_t;

static struct udp_pcb *s_pcb;
static struct netif   *s_ap_if;
#if defined(__ELF__)
#define DHCPS_PSRAM_BSS __attribute__((section(".psram_bss.lwipdhcp")))
#else
/* Host coverage builds have no .psram_bss output section. */
#define DHCPS_PSRAM_BSS
#endif
static dhcps_lease_t   s_leases[DHCPS_MAX_LEASES] DHCPS_PSRAM_BSS; /* AP-only staging, PSRAM park */

/* 192.168.4.<octet> in network byte order. */
static inline uint32_t ap_ip_be(uint8_t last_octet) {
    return ((uint32_t)192u) | ((uint32_t)168u << 8) | ((uint32_t)4u << 16) | ((uint32_t)last_octet << 24);
}

static uint8_t dhcps_alloc_octet(const uint8_t mac[6]) {
    for (int i = 0; i < DHCPS_MAX_LEASES; i++) {
        if (s_leases[i].used && memcmp(s_leases[i].mac, mac, 6) == 0) {
            return s_leases[i].last_octet;
        }
    }
    for (int i = 0; i < DHCPS_MAX_LEASES; i++) {
        if (!s_leases[i].used) {
            s_leases[i].used = 1;
            memcpy(s_leases[i].mac, mac, 6);
            s_leases[i].last_octet = (uint8_t)(2 + i);
            return s_leases[i].last_octet;
        }
    }
    /* Recycle slot 0 if pool is full. */
    memcpy(s_leases[0].mac, mac, 6);
    s_leases[0].last_octet = 2;
    return 2;
}

void llgo_dhcps_release_mac(const uint8_t mac[6]) {
    if (mac == NULL) return;
    for (int i = 0; i < DHCPS_MAX_LEASES; i++) {
        if (s_leases[i].used && memcmp(s_leases[i].mac, mac, 6) == 0) {
            s_leases[i].used = 0;
        }
    }
}

uint32_t llgo_dhcps_lookup_ip(const uint8_t mac[6]) {
    if (mac == NULL) return 0;
    for (int i = 0; i < DHCPS_MAX_LEASES; i++) {
        if (s_leases[i].used && memcmp(s_leases[i].mac, mac, 6) == 0) {
            return ap_ip_be(s_leases[i].last_octet);
        }
    }
    return 0;
}

/* RFC 2131 NAK: tells the client its requested address is no good so it
 * restarts at DISCOVER. Broadcast, no lease options, reuses pkt. */
static void dhcps_nak(struct udp_pcb *pcb, uint8_t *pkt) {
    uint8_t xid[4], flags[2], chaddr[16];
    memcpy(xid, &pkt[4], 4);
    memcpy(flags, &pkt[10], 2);
    memcpy(chaddr, &pkt[28], 16);

    memset(pkt, 0, 300);
    pkt[0] = DHCP_OP_REPLY;
    pkt[1] = 1; /* HTYPE Ethernet */
    pkt[2] = 6; /* HLEN */
    memcpy(&pkt[4], xid, 4);
    memcpy(&pkt[10], flags, 2);
    memcpy(&pkt[28], chaddr, 16);
    pkt[236] = 99; pkt[237] = 130; pkt[238] = 83; pkt[239] = 99;
    int o = 240;
    pkt[o++] = DHCP_OPT_MSG_TYPE; pkt[o++] = 1; pkt[o++] = DHCP_MSG_NAK;
    pkt[o++] = DHCP_OPT_END;

    struct pbuf *out = pbuf_alloc(PBUF_TRANSPORT, (u16_t)o, PBUF_RAM);
    if (out == NULL) return;
    pbuf_take(out, pkt, (u16_t)o);
    ip_addr_t bcast = IPADDR4_INIT(0xFFFFFFFFu);
    if (s_ap_if != NULL) {
        udp_sendto_if(pcb, out, &bcast, DHCPS_CLIENT_PORT, s_ap_if);
    } else {
        udp_sendto(pcb, out, &bcast, DHCPS_CLIENT_PORT);
    }
    pbuf_free(out);
}

static void dhcps_recv(void *arg, struct udp_pcb *pcb, struct pbuf *p,
                       const ip_addr_t *addr, u16_t port)
{
    (void)arg; (void)addr; (void)port;
    static uint8_t pkt[576] DHCPS_PSRAM_BSS;

    if (p == NULL) return;
    if (p->tot_len < 240) {
        pbuf_free(p);
        return;
    }
    u16_t copy_len = p->tot_len < sizeof(pkt) ? p->tot_len : (u16_t)sizeof(pkt);
    pbuf_copy_partial(p, pkt, copy_len, 0);
    pbuf_free(p);

    if (pkt[0] != DHCP_OP_REQUEST) return;
    /* Verify DHCP magic cookie 99.130.83.99 at offset 236. */
    if (pkt[236] != 99 || pkt[237] != 130 || pkt[238] != 83 || pkt[239] != 99) return;

    /* Find option 53 (DHCP Message Type) and option 50 (Requested IP, kept
     * in wire order for the NAK comparison below). */
    uint8_t msg_type = 0;
    uint8_t req_ip[4] = {0, 0, 0, 0};
    u16_t off = 240;
    while (off < copy_len) {
        uint8_t code = pkt[off++];
        if (code == DHCP_OPT_END) break;
        if (code == 0) continue;
        if (off >= copy_len) break;
        uint8_t olen = pkt[off++];
        if (off + olen > copy_len) break;
        if (code == DHCP_OPT_MSG_TYPE && olen >= 1) {
            msg_type = pkt[off];
        } else if (code == DHCP_OPT_REQ_IP && olen == 4) {
            memcpy(req_ip, &pkt[off], 4);
        }
        off = (u16_t)(off + olen);
    }

    uint8_t xid[4], flags[2], chaddr[16];
    memcpy(xid, &pkt[4], 4);
    memcpy(flags, &pkt[10], 2);
    memcpy(chaddr, &pkt[28], 16);

    if (msg_type == DHCP_MSG_RELEASE) {
        llgo_dhcps_release_mac(chaddr);
        return;
    }
    if (msg_type != DHCP_MSG_DISCOVER && msg_type != DHCP_MSG_REQUEST) {
        return;
    }

    /* RFC 2131 4.3.2: a REQUEST asking for an address we would not lease
     * (INIT-REBOOT with a stale or foreign IP - the typical fast reconnect
     * after an SSID change) must be NAKed; answering with a mismatched
     * yiaddr makes the client drop the reply and give up. Compared at the
     * byte level: both sides are already wire order (the option bytes and
     * the lwIP u32 word's in-memory layout). */
    if (msg_type == DHCP_MSG_REQUEST) {
        uint8_t want[4] = {0, 0, 0, 0};
        if (req_ip[0] | req_ip[1] | req_ip[2] | req_ip[3]) {
            memcpy(want, req_ip, 4);
        } else if (pkt[12] | pkt[13] | pkt[14] | pkt[15]) {
            memcpy(want, &pkt[12], 4); /* ciaddr */
        }
        if (want[0] | want[1] | want[2] | want[3]) {
            uint8_t octet = dhcps_alloc_octet(chaddr);
            uint8_t yi_b[4];
            uint32_t yiaddr = ap_ip_be(octet);
            memcpy(yi_b, &yiaddr, 4);
            if (memcmp(want, yi_b, 4) != 0) {
                dhcps_nak(pcb, pkt);
                return;
            }
        }
    }

    uint8_t octet = dhcps_alloc_octet(chaddr);
    uint32_t yiaddr = ap_ip_be(octet);
    uint32_t srv_ip = ap_ip_be(1);

    memset(pkt, 0, 300);
    pkt[0] = DHCP_OP_REPLY;
    pkt[1] = 1; /* HTYPE Ethernet */
    pkt[2] = 6; /* HLEN */
    memcpy(&pkt[4], xid, 4);       /* XID */
    memcpy(&pkt[10], flags, 2);    /* FLAGS */
    memcpy(&pkt[16], &yiaddr, 4);  /* YIADDR */
    memcpy(&pkt[20], &srv_ip, 4);  /* SIADDR */
    memcpy(&pkt[28], chaddr, 16);  /* CHADDR */
    pkt[236] = 99; pkt[237] = 130; pkt[238] = 83; pkt[239] = 99;

    int o = 240;
    /* Option 53: Message Type */
    pkt[o++] = DHCP_OPT_MSG_TYPE; pkt[o++] = 1;
    pkt[o++] = (msg_type == DHCP_MSG_DISCOVER) ? DHCP_MSG_OFFER : DHCP_MSG_ACK;
    /* Option 54: Server Identifier */
    pkt[o++] = DHCP_OPT_SERVER_ID; pkt[o++] = 4;
    memcpy(&pkt[o], &srv_ip, 4); o += 4;
    /* Option 51: IP Address Lease Time */
    pkt[o++] = DHCP_OPT_LEASE_TIME; pkt[o++] = 4;
    pkt[o++] = (uint8_t)(DHCPS_LEASE_SEC >> 24);
    pkt[o++] = (uint8_t)(DHCPS_LEASE_SEC >> 16);
    pkt[o++] = (uint8_t)(DHCPS_LEASE_SEC >> 8);
    pkt[o++] = (uint8_t)(DHCPS_LEASE_SEC & 0xFF);
    /* Option 1: Subnet Mask 255.255.255.0 */
    pkt[o++] = DHCP_OPT_SUBNET; pkt[o++] = 4;
    pkt[o++] = 255; pkt[o++] = 255; pkt[o++] = 255; pkt[o++] = 0;
    /* Option 3: Router 192.168.4.1 */
    pkt[o++] = DHCP_OPT_ROUTER; pkt[o++] = 4;
    memcpy(&pkt[o], &srv_ip, 4); o += 4;
    /* Option 6: DNS 192.168.4.1 */
    pkt[o++] = DHCP_OPT_DNS; pkt[o++] = 4;
    memcpy(&pkt[o], &srv_ip, 4); o += 4;
    /* End */
    pkt[o++] = DHCP_OPT_END;

    struct pbuf *out = pbuf_alloc(PBUF_TRANSPORT, (u16_t)o, PBUF_RAM);
    if (out == NULL) return;
    pbuf_take(out, pkt, (u16_t)o);
    ip_addr_t bcast = IPADDR4_INIT(0xFFFFFFFFu);
    if (s_ap_if != NULL) {
        udp_sendto_if(pcb, out, &bcast, DHCPS_CLIENT_PORT, s_ap_if);
    } else {
        udp_sendto(pcb, out, &bcast, DHCPS_CLIENT_PORT);
    }
    pbuf_free(out);

    if (msg_type == DHCP_MSG_REQUEST) {
        espradio_on_ap_sta_ip_assigned(chaddr, yiaddr);
    }
}

void llgo_dhcps_start(struct netif *ap_netif) {
    s_ap_if = ap_netif;
    memset(s_leases, 0, sizeof(s_leases));
    if (s_pcb != NULL) {
        return;
    }
    s_pcb = udp_new();
    if (s_pcb == NULL) {
        return;
    }
    ip_set_option(s_pcb, SOF_BROADCAST);
    if (ap_netif != NULL) {
        udp_bind_netif(s_pcb, ap_netif);
    }
    if (udp_bind(s_pcb, IP_ADDR_ANY, DHCPS_SERVER_PORT) != ERR_OK) {
        udp_remove(s_pcb);
        s_pcb = NULL;
        return;
    }
    udp_recv(s_pcb, dhcps_recv, NULL);
}

void llgo_dhcps_stop(void) {
    if (s_pcb != NULL) {
        udp_remove(s_pcb);
        s_pcb = NULL;
    }
    s_ap_if = NULL;
    memset(s_leases, 0, sizeof(s_leases));
}
