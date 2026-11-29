/* netif_wifi.c - the ethernet netif bridging the S31 blob's data plane to
 * lwIP's tcpip thread.
 *
 * RX: esp_wifi_internal_reg_rxcb(0, cb) - the registration libnet80211
 * feeds (it fills both the pp callback table and the ROM sta_rxcb slot).
 * The callback runs on the pp task, which the wifi OSAL runs as a
 * goroutine - NOT interrupt context (probe G0 asserts this on the first
 * frame: is-from-interrupt flag and ISR nesting depth both zero). So the
 * callback may touch lwIP: allocate a pool pbuf, copy the frame, and hand
 * it to tcpip_input (a non-blocking mbox trypost into the tcpip thread).
 * Frames the blob passes are full Ethernet II frames (the driver already
 * translated 802.11 -> Ethernet II; the wifi demo's DHCP parser proves
 * the shape), so PBUF_RAW + tcpip_input's ethernet_input decode is right.
 *
 * The blob's RX buffer goes back to the pp pool right after the pbuf
 * copy (esp_wifi_internal_free_rx_buffer, libpp export - the wifi demo
 * believed this symbol absent and never freed, which capped sustained RX
 * at the pp's static pool depth ~10 frames; the G2 gate's round-trip
 * stall was exactly that pool running dry).
 *
 * TX: netif->linkoutput runs in tcpip-thread context. The frame is
 * flattened into a pool slot (the ROM esp_wifi_internal_tx consumes a
 * contiguous frame pointer and copies it asynchronously - the wifi demo's
 * gdb-probed contract) that stays alive until the STA tx callback hands
 * the buffer back, then the slot is released. 16 slots: a 4-slot pool
 * starves under a full window of 8 KiB echo traffic.
 *
 * netif setup runs through netifapi (the tcpip thread), from Go. ARP/DNS
 * helpers run inside tcpip_callback functions for the same reason.
 */
#include <stdio.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "lwip/opt.h"
#include "lwip/netif.h"
#include "lwip/pbuf.h"
#include "lwip/tcpip.h"
#include "lwip/etharp.h"
#include "lwip/netifapi.h"
#include "lwip/dns.h"
#include "lwip/err.h"

/* blob data-plane exports (ROM + libnet80211), same shapes wifi_api.c uses */
#define ROM_ESP_WIFI_INTERNAL_TX 0x2f800c44u
typedef int (*wifi_internal_tx_t)(int ifx, void *buf, uint16_t len);
typedef int32_t (*wifi_rx_cb_t)(void *buf, uint32_t len, void *eb);
extern int esp_wifi_internal_reg_rxcb(int ifx, wifi_rx_cb_t fn);
extern int ppRegisterTxCallback(void *fn, int type, int flag);
extern void esp_wifi_internal_free_rx_buffer(void *buffer);
extern int64_t llgo_osal_esp_timer_get_time(void);
extern void llgo_osal_gosched(void);
extern int32_t llgo_osal_is_from_isr_context(void);
extern volatile uint32_t llgo_osal_isr_nest;
extern uint32_t llgo_osal_task_get_current_task(void);

static struct netif s_sta_netif;
static ip4_addr_t s_gw_ip4;

/* ---- G0: the RX callback context probe ----
 * Recorded on the first data frame, printed by llgo_lwip_rx_ctx_dump()
 * (called before the netif is used). The gate: isr flag 0, nest 0, and a
 * task identity that matches the pp task the OSAL spawned (its creation
 * line names it earlier in the log). */
static volatile uint32_t s_ctx_seen;
static volatile uint32_t s_ctx_isr;
static volatile uint32_t s_ctx_nest;
static volatile uint32_t s_ctx_task;

/* ---- RX accounting ---- */
static volatile uint32_t s_rx_frames;
static volatile uint32_t s_rx_drop_pool;
static volatile uint32_t s_rx_drop_take;
static volatile uint32_t s_rx_drop_mbox;

int32_t
llgo_lwip_wifi_rx_cb(void *buf, uint32_t len, void *eb)
{
  struct pbuf *p;
  if (s_ctx_seen == 0) {
    s_ctx_isr = (uint32_t)llgo_osal_is_from_isr_context();
    s_ctx_nest = llgo_osal_isr_nest;
    s_ctx_task = llgo_osal_task_get_current_task();
    s_ctx_seen = 1;
  }
  s_rx_frames++;
  if (buf == NULL || len == 0 || len > 1600) {
    s_rx_drop_pool++;
    if (eb != NULL) {
      esp_wifi_internal_free_rx_buffer(eb);
    }
    return 0;
  }
  p = pbuf_alloc(PBUF_RAW, (u16_t)len, PBUF_POOL);
  if (p == NULL) {
    s_rx_drop_pool++;
    /* pool exhausted: drop (lwIP's own RX-drop behavior) - but the blob's
     * RX buffer goes back, or the pp's static pool drains after ~10
     * frames and the data plane dies (the G2 gate's deterministic stall) */
    if (eb != NULL) {
      esp_wifi_internal_free_rx_buffer(eb);
    }
    return 0;
  }
  if (pbuf_take(p, buf, (u16_t)len) != ERR_OK) {
    s_rx_drop_take++;
    pbuf_free(p);
    if (eb != NULL) {
      esp_wifi_internal_free_rx_buffer(eb);
    }
    return 0;
  }
  /* the frame is copied; hand the L2 buffer (eb - the esf_buf handle, NOT
   * the payload pointer) back to the pp pool, exactly like IDF's
   * wlanif_input does after its L2-to-L3 copy. Freeing the payload
   * pointer instead crashed the pp with a store fault. */
  if (eb != NULL) {
    esp_wifi_internal_free_rx_buffer(eb);
  }
  if (tcpip_input(p, &s_sta_netif) != ERR_OK) {
    /* mbox full (or netif down): tcpip_input did not consume p */
    s_rx_drop_mbox++;
    pbuf_free(p);
  }
  return 0;
}

void
llgo_lwip_rx_ctx_dump(void)
{
  printf("net-raw: G0 rx ctx seen=%d isr=%d nest=%d task=0x%x frames=%d drops pool=%d take=%d mbox=%d\n",
         (int)s_ctx_seen, (int)s_ctx_isr, (int)s_ctx_nest,
         (int)s_ctx_task, (int)s_rx_frames, (int)s_rx_drop_pool,
         (int)s_rx_drop_take, (int)s_rx_drop_mbox);
}

int32_t
llgo_lwip_rx_ok(void)
{
  return (s_ctx_seen == 1 && s_ctx_isr == 0 && s_ctx_nest == 0) ? 1 : 0;
}

/* ---- TX ring (allocated once, wraparound reuse, never freed) ----
 *
 * The S31 blob's STA tx callback never fires in this pipeline (the wifi
 * demo measured hits=0 too), so there is no completion signal to hang slot
 * release on. The ROM tx consumes the frame synchronously (the golden
 * firmware frees the lwIP pbuf right after esp_wifi_internal_tx returns),
 * but the ring keeps the last TX_RING_SLOTS frames alive anyway and only
 * reuses the oldest: a reuse that raced an undrained cache-queue entry
 * would corrupt one segment's payload, and at lwIP's send pacing no entry
 * survives 16 successors. 16 slots x 1600 bytes live in the Go heap (one
 * wrapped malloc at netif bring-up), keeping the .bss budget flat. */
#define TX_RING_SLOTS 16
#define TX_FRAME_MAX 1600
static uint8_t (*s_tx_ring)[TX_FRAME_MAX];
static uint32_t s_tx_next;
static volatile uint32_t s_tx_frames;
static volatile uint32_t s_tx_errors;

int32_t
llgo_lwip_wifi_tx_cb(void *buf, uint32_t len, void *ctx, int32_t status)
{
  /* The blob never invokes this in the S31 pipeline; the body stays for
   * the registration contract. */
  (void)buf;
  (void)len;
  (void)ctx;
  (void)status;
  return 0;
}

/* Flatten one pbuf chain into the ring and hand it to the ROM tx. */
static err_t
sta_linkoutput(struct netif *netif, struct pbuf *p)
{
  wifi_internal_tx_t tx = (wifi_internal_tx_t)(uintptr_t)ROM_ESP_WIFI_INTERNAL_TX;
  uint8_t *slot;
  u16_t total = 0;
  struct pbuf *q;
  (void)netif;

  if (s_tx_ring == NULL || p->tot_len > TX_FRAME_MAX) {
    return ERR_IF;
  }
  slot = s_tx_ring[s_tx_next % TX_RING_SLOTS];
  s_tx_next++;
  for (q = p; q != NULL; q = q->next) {
    memcpy(&slot[total], q->payload, q->len);
    total = (u16_t)(total + q->len);
  }
  s_tx_frames++;
  /* OOM/stall hunt: hexdump data segments 1 and 4 (TCP payloads carrying
   * the ping-pong pattern) to compare framing byte-for-byte. */
  if (s_tx_frames <= 24 && total > 100) {
    int i;
    printf("net-raw: txseg %d len=%d:", (int)s_tx_frames, (int)total);
    for (i = 0; i < 48; i++) {
      printf(" %02x", slot[i]);
    }
    printf("\n");
  }
  if (tx(0 /* WIFI_IF_STA */, slot, total) != 0) {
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
  return ERR_OK;
}

/* netifapi_netif_add path: hwaddr is filled by sta_if_init from the MAC
 * stashed by llgo_lwip_netif_up (netifapi runs init inside the tcpip
 * thread, where the core is safe). */
static uint8_t s_mac[6];
static uint32_t s_ip_be, s_mask_be, s_gw_be;

/* ---- tcpip-thread context helpers ---- */

/* ARP probe (G1): send an ARP request for the gateway, re-arm on the
 * lwIP timer until the table answers, then report. Runs entirely in the
 * tcpip thread - etharp_query/etharp_find_addr are core functions. */
static volatile int32_t s_arp_state; /* 0=probing 1=resolved */
static volatile uint32_t s_arp_tries;

static void
arp_check(void *arg)
{
  struct eth_addr *eth_ret;
  const ip4_addr_t *ip4_ret;
  (void)arg;
  s8_t idx = etharp_find_addr(&s_sta_netif, &s_gw_ip4, &eth_ret, &ip4_ret);
  if (idx >= 0) {
    s_arp_state = 1;
    printf("net-raw: G1 gw=0x%x mac=%02x:%02x:%02x:%02x:%02x:%02x tries=%d\n",
           (int)s_gw_be,
           eth_ret->addr[0], eth_ret->addr[1], eth_ret->addr[2],
           eth_ret->addr[3], eth_ret->addr[4], eth_ret->addr[5],
           (int)s_arp_tries);
    return;
  }
  if (etharp_query(&s_sta_netif, &s_gw_ip4, NULL) == ERR_OK) {
    s_arp_tries++;
  }
  sys_timeout(200, arp_check, NULL);
}

static void
arp_start(void *arg)
{
  (void)arg;
  s_arp_state = 0;
  s_arp_tries = 0;
  arp_check(NULL);
}

/* DNS server install (core function, tcpip thread). */
static void
dns_install(void *arg)
{
  ip_addr_t gw;
  (void)arg;
  ip_addr_copy_from_ip4(gw, s_gw_ip4);
  dns_setserver(0, &gw);
}

int32_t
llgo_lwip_netif_up(uint32_t ip_be, uint32_t mask_be, uint32_t gw_be,
                   uint32_t mac_ptr)
{
  ip4_addr_t ip, mask, gw;
  const uint8_t *mac = (const uint8_t *)(uintptr_t)mac_ptr;
  err_t err;

  if (mac != NULL) {
    memcpy(s_mac, mac, 6);
  }
  s_ip_be = ip_be;
  s_mask_be = mask_be;
  s_gw_be = gw_be;
  ip4_addr_set_u32(&ip, ip_be);
  ip4_addr_set_u32(&mask, mask_be);
  ip4_addr_set_u32(&gw, gw_be);
  ip4_addr_copy(s_gw_ip4, gw);

  err = netifapi_netif_add(&s_sta_netif, &ip, &mask, &gw, NULL,
                           sta_if_init, tcpip_input);
  if (err != ERR_OK) {
    return (int32_t)err;
  }
  memcpy(s_sta_netif.hwaddr, s_mac, 6);
  netifapi_netif_set_link_up(&s_sta_netif);
  netifapi_netif_set_up(&s_sta_netif);
  /* the RX hook and the tx-callback registration are blob calls, safe from
   * any task context; both must be in before the first data frame */
  if (s_tx_ring == NULL) {
    s_tx_ring = (uint8_t (*)[TX_FRAME_MAX])malloc((size_t)TX_RING_SLOTS * TX_FRAME_MAX);
  }
  if (s_tx_ring == NULL) {
    return ERR_MEM;
  }
  esp_wifi_internal_reg_rxcb(0 /* WIFI_IF_STA */, llgo_lwip_wifi_rx_cb);
  ppRegisterTxCallback((void *)llgo_lwip_wifi_tx_cb, 0, 1);
  tcpip_callback(dns_install, NULL);
  return ERR_OK;
}

void
llgo_lwip_arp_probe_start(void)
{
  tcpip_callback(arp_start, NULL);
}

int32_t
llgo_lwip_arp_state(void)
{
  return s_arp_state;
}

int32_t
llgo_lwip_netif_stats(char *out, int32_t cap)
{
  /* one compact line for the gate log; the full stats_display goes to the
   * end-of-run dump */
  int n = snprintf(out, (size_t)cap,
                   "tx=%d ring=%d err=%d rx=%d drop=%d/%d/%d",
                   (int)s_tx_frames, (int)(s_tx_next % TX_RING_SLOTS),
                   (int)s_tx_errors, (int)s_rx_frames,
                   (int)s_rx_drop_pool, (int)s_rx_drop_take,
                   (int)s_rx_drop_mbox);
  return (int32_t)n;
}
