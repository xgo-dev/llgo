//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

/* netif_wifi.c - Ethernet netif bridging bare-metal espradio to lwIP 2.2.0
 * with native lwIP DHCP (RFC 2131 lease + T1/T2 renewal + automatic DNS).
 */
#include <stdio.h>
#include <stdint.h>
#include <string.h>

#include "lwip/opt.h"
#include "lwip/netif.h"
#include "lwip/pbuf.h"
#include "lwip/tcpip.h"
#include "lwip/etharp.h"
#include "lwip/netifapi.h"
#include "lwip/dhcp.h"
#include "lwip/dns.h"
#include "lwip/err.h"

typedef void (*espradio_rx_hook_t)(const void *buf, uint16_t len);
extern void espradio_netif_set_rx_hook(espradio_rx_hook_t cb);
extern void espradio_netif_set_ap_rx_hook(espradio_rx_hook_t cb);
extern int espradio_netif_tx(void *buf, uint16_t len);
extern int espradio_netif_ap_tx(void *buf, uint16_t len);
extern void espradio_on_got_ip(uint32_t ip_be);
extern void espradio_on_lost_ip(void);
extern void llgo_dhcps_start(struct netif *ap_netif);
extern void llgo_dhcps_stop(void);

#define TX_FRAME_MAX  1600
#define TX_RING_SLOTS 1

/* Netif state and the traffic counters park in the PSRAM NOLOAD section:
 * lwip state is CPU-only traffic (the WiFi blob's RX path copies into
 * pbufs; no DMA descriptor points into lwip memory). The TX ring stays in
 * SRAM: its slot pointer is handed to esp_wifi_internal_tx, which DMAs
 * from it asynchronously. */
#if defined(__ELF__)
#define LWIP_PSRAM_BSS __attribute__((section(".psram_bss.lwipnetif")))
#else
/* Host coverage builds have no .psram_bss output section. */
#define LWIP_PSRAM_BSS
#endif
static struct netif s_sta_netif LWIP_PSRAM_BSS;
static int s_netif_added LWIP_PSRAM_BSS;
static uint8_t s_mac[6] LWIP_PSRAM_BSS;
static uint32_t s_last_ip LWIP_PSRAM_BSS;
static struct netif s_ap_netif LWIP_PSRAM_BSS;
static int s_ap_netif_added LWIP_PSRAM_BSS;
static uint8_t s_ap_mac[6] LWIP_PSRAM_BSS;
static uint8_t s_tx_ring[TX_RING_SLOTS][TX_FRAME_MAX];
static uint32_t s_tx_next;

static volatile uint32_t s_tx_frames LWIP_PSRAM_BSS;
static volatile uint32_t s_tx_errors LWIP_PSRAM_BSS;
static volatile uint32_t s_rx_frames LWIP_PSRAM_BSS;
static volatile uint32_t s_rx_drop_pool LWIP_PSRAM_BSS;
static volatile uint32_t s_rx_drop_mbox LWIP_PSRAM_BSS;

static void
lwip_rx_hook(const void *buf, uint16_t len)
{
  struct pbuf *p;
  s_rx_frames++;
  if (len == 0 || len > TX_FRAME_MAX) {
    s_rx_drop_pool++;
    return;
  }
  p = pbuf_alloc(PBUF_RAW, (u16_t)len, PBUF_POOL);
  if (p == NULL) {
    s_rx_drop_pool++;
    return;
  }
  if (pbuf_take(p, buf, (u16_t)len) != ERR_OK) {
    s_rx_drop_pool++;
    pbuf_free(p);
    return;
  }
  if (tcpip_input(p, &s_sta_netif) != ERR_OK) {
    s_rx_drop_mbox++;
    pbuf_free(p);
  }
}

static err_t
sta_linkoutput(struct netif *netif, struct pbuf *p)
{
  u16_t total = 0;
  struct pbuf *q;
  uint8_t *slot;
  (void)netif;

  if (p->tot_len > TX_FRAME_MAX) {
    return ERR_IF;
  }
  slot = s_tx_ring[s_tx_next % TX_RING_SLOTS];
  s_tx_next++;
  for (q = p; q != NULL; q = q->next) {
    memcpy(&slot[total], q->payload, q->len);
    total = (u16_t)(total + q->len);
  }
  s_tx_frames++;
  if (espradio_netif_tx(slot, total) != 0) {
    s_tx_errors++;
    return ERR_IF;
  }
  return ERR_OK;
}

static void
sta_status_cb(struct netif *netif)
{
  uint32_t ip = ip4_addr_get_u32(netif_ip4_addr(netif));
  if (ip != 0 && ip != s_last_ip) {
    /* Fallback DNS to gateway if the DHCP server did not supply Option 6. */
    const ip_addr_t *dns0 = dns_getserver(0);
    if (dns0 == NULL || ip_addr_isany(dns0)) {
      ip_addr_t gw;
      ip_addr_copy_from_ip4(gw, *netif_ip4_gw(netif));
      if (!ip_addr_isany(&gw)) {
        dns_setserver(0, &gw);
      }
    }
    s_last_ip = ip;
    espradio_on_got_ip(ip);
  } else if (ip == 0 && s_last_ip != 0) {
    s_last_ip = 0;
    espradio_on_lost_ip();
  }
}

static err_t
sta_if_init(struct netif *netif)
{
  netif->name[0] = 'w';
  netif->name[1] = '0';
  netif->output = etharp_output;
  netif->linkoutput = sta_linkoutput;
  netif->mtu = 1500;
  netif->flags = NETIF_FLAG_BROADCAST | NETIF_FLAG_ETHARP |
                 NETIF_FLAG_ETHERNET;
  netif->hwaddr_len = ETH_HWADDR_LEN;
  memcpy(netif->hwaddr, s_mac, 6);
  netif_set_status_callback(netif, sta_status_cb);
  return ERR_OK;
}

int32_t
llgo_lwip_sta_link_up(const uint8_t *mac)
{
  err_t err;
  if (mac != NULL) {
    memcpy(s_mac, mac, 6);
  }
  if (!s_netif_added) {
    err = netifapi_netif_add(&s_sta_netif, IP4_ADDR_ANY4, IP4_ADDR_ANY4,
                             IP4_ADDR_ANY4, NULL, sta_if_init, tcpip_input);
    if (err != ERR_OK) {
      return (int32_t)err;
    }
    s_netif_added = 1;
  } else {
    memcpy(s_sta_netif.hwaddr, s_mac, 6);
  }
  netifapi_netif_set_default(&s_sta_netif);
  netifapi_netif_set_link_up(&s_sta_netif);
  netifapi_netif_set_up(&s_sta_netif);
  espradio_netif_set_rx_hook(lwip_rx_hook);
  err = netifapi_dhcp_start(&s_sta_netif);
  return (int32_t)err;
}

static void dns_clear_cb(void *arg) {
  (void)arg;
  dns_setserver(0, IP_ADDR_ANY);
}

void
llgo_lwip_sta_link_down(void)
{
  espradio_netif_set_rx_hook(NULL);
  if (s_netif_added) {
    netifapi_dhcp_stop(&s_sta_netif);
    netifapi_netif_set_link_down(&s_sta_netif);
    netifapi_netif_set_addr(&s_sta_netif, IP4_ADDR_ANY4, IP4_ADDR_ANY4, IP4_ADDR_ANY4);
    tcpip_callback(dns_clear_cb, NULL);
  }
  s_last_ip = 0;
}

static void
lwip_ap_rx_hook(const void *buf, uint16_t len)
{
  struct pbuf *p;
  s_rx_frames++;
  if (len == 0 || len > TX_FRAME_MAX) {
    s_rx_drop_pool++;
    return;
  }
  p = pbuf_alloc(PBUF_RAW, (u16_t)len, PBUF_POOL);
  if (p == NULL) {
    s_rx_drop_pool++;
    return;
  }
  if (pbuf_take(p, buf, (u16_t)len) != ERR_OK) {
    s_rx_drop_pool++;
    pbuf_free(p);
    return;
  }
  if (tcpip_input(p, &s_ap_netif) != ERR_OK) {
    s_rx_drop_mbox++;
    pbuf_free(p);
  }
}

static err_t
ap_linkoutput(struct netif *netif, struct pbuf *p)
{
  u16_t total = 0;
  struct pbuf *q;
  uint8_t *slot;
  (void)netif;

  if (p->tot_len > TX_FRAME_MAX) {
    return ERR_IF;
  }
  slot = s_tx_ring[s_tx_next % TX_RING_SLOTS];
  s_tx_next++;
  for (q = p; q != NULL; q = q->next) {
    memcpy(&slot[total], q->payload, q->len);
    total = (u16_t)(total + q->len);
  }
  s_tx_frames++;
  if (espradio_netif_ap_tx(slot, total) != 0) {
    s_tx_errors++;
    return ERR_IF;
  }
  return ERR_OK;
}

static err_t
ap_if_init(struct netif *netif)
{
  netif->name[0] = 'a';
  netif->name[1] = 'p';
  netif->output = etharp_output;
  netif->linkoutput = ap_linkoutput;
  netif->mtu = 1500;
  netif->flags = NETIF_FLAG_BROADCAST | NETIF_FLAG_ETHARP |
                 NETIF_FLAG_ETHERNET;
  netif->hwaddr_len = ETH_HWADDR_LEN;
  memcpy(netif->hwaddr, s_ap_mac, 6);
  return ERR_OK;
}

static void dhcps_start_cb(void *arg) { llgo_dhcps_start((struct netif *)arg); }
static void dhcps_stop_cb(void *arg)  { (void)arg; llgo_dhcps_stop(); }

int32_t
llgo_lwip_ap_link_up(const uint8_t *mac)
{
  err_t err;
  ip4_addr_t ip, mask, gw;
  IP4_ADDR(&ip, 192, 168, 4, 1);
  IP4_ADDR(&mask, 255, 255, 255, 0);
  IP4_ADDR(&gw, 192, 168, 4, 1);

  if (mac != NULL) {
    memcpy(s_ap_mac, mac, 6);
  }
  if (!s_ap_netif_added) {
    err = netifapi_netif_add(&s_ap_netif, &ip, &mask, &gw, NULL, ap_if_init, tcpip_input);
    if (err != ERR_OK) {
      return (int32_t)err;
    }
    s_ap_netif_added = 1;
  } else {
    memcpy(s_ap_netif.hwaddr, s_ap_mac, 6);
    netifapi_netif_set_addr(&s_ap_netif, &ip, &mask, &gw);
  }
  if (!s_netif_added) {
    netifapi_netif_set_default(&s_ap_netif);
  }
  netifapi_netif_set_link_up(&s_ap_netif);
  netifapi_netif_set_up(&s_ap_netif);
  espradio_netif_set_ap_rx_hook(lwip_ap_rx_hook);
  tcpip_callback(dhcps_start_cb, &s_ap_netif);
  return 0;
}

void
llgo_lwip_ap_link_down(void)
{
  espradio_netif_set_ap_rx_hook(NULL);
  tcpip_callback(dhcps_stop_cb, NULL);
  if (s_ap_netif_added) {
    netifapi_netif_set_link_down(&s_ap_netif);
    netifapi_netif_set_down(&s_ap_netif);
  }
}

int32_t
llgo_lwip_netif_stats(char *out, int32_t cap)
{
  int n = snprintf(out, (size_t)cap,
                   "tx=%lu err=%lu rx=%lu drop=%lu/%lu",
                   (unsigned long)s_tx_frames, (unsigned long)s_tx_errors,
                   (unsigned long)s_rx_frames,
                   (unsigned long)s_rx_drop_pool, (unsigned long)s_rx_drop_mbox);
  return (int32_t)n;
}
