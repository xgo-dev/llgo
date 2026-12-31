/* lwipopts.h - bare-metal lwIP 2.2.0 configuration for ESP32-C3/S31 on llgo. */
#ifndef LWIP_LLIPOPTS_H
#define LWIP_LLIPOPTS_H

/* ---- platform mode ---- */
#define NO_SYS                          0
#define SYS_LIGHTWEIGHT_PROT            1
#define MEM_ALIGNMENT                   4
#define LWIP_PLATFORM_BYTESWAP          1

/* ---- API surface ---- */
#define LWIP_SOCKET                     1
#define LWIP_NETCONN                    1
#define LWIP_NETIF_API                  1
#define LWIP_NETIF_STATUS_CALLBACK      1
#define LWIP_NETDB                      1
#define LWIP_DNS                        1
#define LWIP_COMPAT_SOCKETS             0
#define LWIP_SO_REUSE                   1
#define SO_REUSE                        1
#define LWIP_TIMEVAL_PRIVATE            0

/* ---- IPv4 + native DHCP (full RFC 2131 lease renewal + DNS install) ---- */
#define LWIP_IPV4                       1
#define LWIP_IPV6                       0
#define LWIP_ETHERNET                   1
#define LWIP_ARP                        1
#define LWIP_ICMP                       1
#define LWIP_TCP                        1
#define LWIP_UDP                        1
#define LWIP_DHCP                       1
#define LWIP_DHCP_DOES_ACD_CHECK        0
#define LWIP_DHCP_GET_NTP_SRV           0
#define LWIP_AUTOIP                     0
#define LWIP_IGMP                       0
#define LWIP_DNS_SECURE                 (LWIP_DNS_SECURE_RAND_XID | LWIP_DNS_SECURE_NO_MULTIPLE_OUTSTANDING)

/* ---- memory pools (dedicated pools, never the Go GC heap) ---- */
#define MEM_LIBC_MALLOC                 1

/* Route the stack's C-library allocations through the pool in
 * _wrap/psram_heap.c via mem.c's #ifndef seams: the PSRAM carve where the
 * bring-up exists (esp32s31), a static .bss pool elsewhere (esp32c3flash).
 * Either way every block lands outside the GC heap, so pbuf lifetime is
 * pure allocator lifetime. lwip never reallocs under MEM_LIBC_MALLOC
 * (mem_realloc is gone in 2.x), so there is no mem_clib_realloc seam to
 * cover. */
void *lp_malloc(size_t size);
void *lp_calloc(size_t n, size_t size);
void lp_free(void *ptr);
#define mem_clib_malloc  lp_malloc
#define mem_clib_free    lp_free
#define mem_clib_calloc  lp_calloc
#define MEM_SIZE                        (10 * 1024)
#define MEMP_MEM_MALLOC                 1
#define PBUF_POOL_SIZE                  6
#define PBUF_POOL_BUFSIZE               1600
#define MEMP_NUM_TCP_PCB                8
#define MEMP_NUM_TCP_PCB_LISTEN         4
#define MEMP_NUM_TCP_SEG                32
#define MEMP_NUM_NETCONN                12
#define MEMP_NUM_TCPIP_MSG_API          32
/* Input-path backlog bound: each queued INPKT msg holds a full pbuf
 * (PBUF_POOL_BUFSIZE), so the pool is sized against THIS depth, not 32. */
#define MEMP_NUM_TCPIP_MSG_INPKT        8
/* Incoming connection queue of a listening socket. lwIP's default is 0,
 * and sys_mbox_new() turns a zero-length mbox into a one-slot queue, so
 * only a single SYN could be pending: any second connection arriving
 * before accept() runs got its SYN-ACK aborted (RST) in accept_function.
 * Eight slots cost 8 pointers per listener and let a burst of clients
 * (a browser opening parallel connections) connect. */
#define DEFAULT_ACCEPTMBOX_SIZE         8
/* lwIP's cyclic timers (TCP, ARP, DHCP coarse/fine, DNS) pin five slots
 * and the application registers no timeouts, so 8 leaves the same three
 * spare slots the default does. With MEMP_MEM_MALLOC the sys_timeo pool is
 * carved from the lwIP pool at run time, so this bounds the pool peak
 * (8 x 16 bytes) rather than .bss. */
#define MEMP_NUM_SYS_TIMEOUT            8
/* dns_table is static .bss: 4 entries x 276 bytes. Two entries with a
 * 128-byte name limit cover a device that resolves a handful of hosts and
 * shrink the table to 296 bytes (the SRAM-starved esp32c3flash image's GC
 * heap window gets the 808 bytes). lwIP rejects names >= 128 bytes with
 * ERR_ARG (dns.c dns_gethostbyname), so HTTP hosts must stay below the
 * limit; this shared header applies the tradeoff to every lwIP target. */
#define DNS_TABLE_SIZE                  2
#define DNS_MAX_NAME_LENGTH             128

/* ---- TCP sizing ---- */
#define TCP_MSS                         1460
#define TCP_WND                         (4 * TCP_MSS)
#define TCP_SND_BUF                     (4 * TCP_MSS)
#define TCP_SND_QUEUELEN                (4 * TCP_SND_BUF / TCP_MSS)
#define MEMP_NUM_TCP_PCB_TIMEWAIT       0
#define TCP_MSL                         5000
#define LWIP_TCP_KEEPALIVE              0

/* ---- threading ---- */
/* Depth 8: each slot can pin a PBUF_POOL_BUFSIZE pbuf while queued; the
 * app is a low-rate telemetry server, and the overflow path (packet drop,
 * s_rx_drop_mbox) is graceful. */
#define TCPIP_MBOX_SIZE                 8
#define TCPIP_THREAD_STACKSIZE          4096
#define TCPIP_THREAD_PRIO               1
#define LWIP_TCPIP_CORE_LOCKING         0
#define LWIP_TCPIP_CORE_LOCKING_INPUT   0

/* ---- loopback ---- */
#define LWIP_NETIF_LOOPBACK             1
#define LWIP_LOOPIF_MULTICAST           0

/* The SoftAP DHCP server must see DISCOVER/REQUEST broadcasts sourced from
 * 0.0.0.0 (a client before it has an address); ip4_input drops any-zero
 * sources as per RFC 1122 unless the destination port is whitelisted here.
 * Same definition the ESP-IDF lwip component ships for its DHCP server. */
#define LWIP_IP_ACCEPT_UDP_PORT(port)   ((port) == PP_HTONS(LWIP_IANA_PORT_DHCP_SERVER))

/* ---- diagnostics ---- */
#define LWIP_DEBUG                      0
#define LWIP_STATS                      0
#define LWIP_STATS_DISPLAY              0
#define LWIP_STATS_LARGE                0

#endif /* LWIP_LLIPOPTS_H */
