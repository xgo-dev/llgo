/* netif_wifi.c - Ethernet netif bridging the C3 espradio data plane to lwIP.
 *
 * RX: installs an RX hook into radio/_wrap/netif.c (espradio_netif_set_rx_hook).
 *     Because MIE is masked and schedOnce drives the WiFi ISR in cooperative
 *     fiber context, the RX hook always runs in goroutine context and may
 *     safely allocate a pbuf and call tcpip_input().
 * TX: sta_linkoutput flattens the pbuf chain into a static 1600-byte frame
 *     buffer and hands it to espradio_netif_tx(), which restores ROM pointers
 *     and handles NO_MEM retries synchronously (copy semantics).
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
#include "lwip/dns.h"
#include "lwip/err.h"

typedef void (*espradio_rx_hook_t)(const void *buf, uint16_t len);
extern void espradio_netif_set_rx_hook(espradio_rx_hook_t cb);
extern int espradio_netif_tx(void *buf, uint16_t len);

#define TX_FRAME_MAX  1600
#define TX_RING_SLOTS 8

static struct netif s_sta_netif;
static int s_netif_added;
static uint8_t s_mac[6];
static ip4_addr_t s_dns_ip4;
static uint8_t s_tx_ring[TX_RING_SLOTS][TX_FRAME_MAX];
static uint32_t s_tx_next;

static volatile uint32_t s_tx_frames;
static volatile uint32_t s_tx_errors;
static volatile uint32_t s_rx_frames;
static volatile uint32_t s_rx_drop_pool;
static volatile uint32_t s_rx_drop_mbox;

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

static err_t
sta_if_init(struct netif *netif)
{
  netif->name[0] = 'w';
  netif->name[1] = '0';
  netif->output = etharp_output;
  netif->linkoutput = sta_linkoutput;
  netif->mtu = 1500;
  netif->flags = NETIF_FLAG_BROADCAST | NETIF_FLAG_ETHARP |
                 NETIF_FLAG_ETHERNET | NETIF_FLAG_LINK_UP | NETIF_FLAG_UP;
  netif->hwaddr_len = ETH_HWADDR_LEN;
  memcpy(netif->hwaddr, s_mac, 6);
  return ERR_OK;
}

static void
dns_install_cb(void *arg)
{
  ip_addr_t dns;
  (void)arg;
  ip_addr_copy_from_ip4(dns, s_dns_ip4);
  dns_setserver(0, &dns);
}

int32_t
llgo_lwip_netif_up(uint32_t ip_be, uint32_t mask_be, uint32_t gw_be,
                   uint32_t dns_be, const uint8_t *mac)
{
  ip4_addr_t ip, mask, gw;
  err_t err;

  if (mac != NULL) {
    memcpy(s_mac, mac, 6);
  }
  ip4_addr_set_u32(&ip, ip_be);
  ip4_addr_set_u32(&mask, mask_be);
  ip4_addr_set_u32(&gw, gw_be);
  ip4_addr_set_u32(&s_dns_ip4, dns_be != 0 ? dns_be : gw_be);

  if (!s_netif_added) {
    err = netifapi_netif_add(&s_sta_netif, &ip, &mask, &gw, NULL,
                             sta_if_init, tcpip_input);
    if (err != ERR_OK) {
      return (int32_t)err;
    }
    s_netif_added = 1;
  } else {
    memcpy(s_sta_netif.hwaddr, s_mac, 6);
    netifapi_netif_set_addr(&s_sta_netif, &ip, &mask, &gw);
  }

  netifapi_netif_set_default(&s_sta_netif);
  netifapi_netif_set_link_up(&s_sta_netif);
  netifapi_netif_set_up(&s_sta_netif);
  espradio_netif_set_rx_hook(lwip_rx_hook);
  tcpip_callback(dns_install_cb, NULL);
  return ERR_OK;
}

void
llgo_lwip_netif_down(void)
{
  espradio_netif_set_rx_hook(NULL);
  if (s_netif_added) {
    netifapi_netif_set_link_down(&s_sta_netif);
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
