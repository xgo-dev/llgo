/* lwipopts.h - the configuration for the bare-metal S31 lwIP build.
 *
 * NO_SYS=0 (OS mode): lwIP runs around one tcpip thread - a goroutine
 * spawned by sys_thread_new - with the sys_arch primitives (sys_arch.c)
 * mapped onto the wifi OSAL. The gate set is exactly what pkg/esp/net's
 * ABI needs (TCP/UDP sockets + DNS) plus the ethernet/ARP layers the wifi
 * data plane hands us; everything else stays off to keep the SRAM budget
 * predictable (the memory ledger in REPORT.md).
 */
#ifndef LWIP_LLIPOPTS_H
#define LWIP_LLIPOPTS_H

/* ---- platform mode ---- */
#define NO_SYS                          0
#define SYS_LIGHTWEIGHT_PROT            1   /* SYS_ARCH_PROTECT = int-disable crit */
#define MEM_ALIGNMENT                   4
#define LWIP_PLATFORM_BYTESWAP          1   /* see cc.h */

/* ---- the API surface pkg/esp/net drives ---- */
#define LWIP_SOCKET                     1
#define LWIP_NETCONN                    1
#define LWIP_NETIF_API                  1   /* netifapi_netif_add from Go threads */
#define LWIP_NETDB                      1   /* lwip_gethostbyname for Resolve */
#define LWIP_DNS                        1
#define LWIP_COMPAT_SOCKETS             0   /* glue calls lwip_* explicitly */
#define LWIP_SO_REUSE                   1   /* llgo_net_bind_listen sets SO_REUSEADDR */
#define SO_REUSE                        1   /* lwIP 2.2 gates the SO_REUSEADDR case on this too */
#define LWIP_TIMEVAL_PRIVATE            0   /* newlib's timeval, not lwip's */

/* ---- protocol gates (IPv4 only; DHCP belongs to the Go client) ---- */
#define LWIP_IPV4                       1
#define LWIP_IPV6                       0
#define LWIP_ETHERNET                   1
#define LWIP_ARP                        1
#define LWIP_ICMP                       1
#define LWIP_TCP                        1
#define LWIP_UDP                        1
#define LWIP_DHCP                       0   /* osal/dhcp.go owns the lease */
#define LWIP_AUTOIP                     0
#define LWIP_IGMP                       0
#define LWIP_DNS_SECURE                 (LWIP_DNS_SECURE_RAND_XID | LWIP_DNS_SECURE_NO_MULTIPLE_OUTSTANDING)

/* ---- memory pools (malloc-backed - the ledger is REPORT.md) ----
 * Every pool routes through mem_malloc, i.e. newlib malloc -> the llgo
 * __wrap_malloc -> the tinygogc heap. Two reasons: (1) the SRAM window the
 * Go collector shares with the blob's wrapped-malloc allocations grows by
 * the ~27 KiB the static pool arrays would have pinned in .bss - this
 * build died on heap exhaustion with the static pools; (2) allocation
 * stays inside one allocator, so lwIP traffic cannot fragment a second
 * arena. The pbuf burst capacity is now bounded by heap headroom instead
 * of a fixed array; MEM_SIZE/PBUF_POOL_* still cap per-allocation shapes
 * where the options demand them. */
#define MEM_LIBC_MALLOC                 1
#define MEM_SIZE                        (10 * 1024)
#define MEMP_MEM_MALLOC                 1
#define PBUF_POOL_SIZE                  6
#define PBUF_POOL_BUFSIZE               1600
#define MEMP_NUM_TCP_PCB                8
#define MEMP_NUM_TCP_PCB_LISTEN         4
#define MEMP_NUM_TCP_SEG                32
#define MEMP_NUM_NETCONN                12
#define MEMP_NUM_TCPIP_MSG_API          32
#define MEMP_NUM_TCPIP_MSG_INPKT        32
#define MEMP_NUM_SYS_TIMEOUT            16  /* arp + ip4 reass + frag + tcp slow/fast + dns concurrently */

/* ---- TCP sizing (echo of 8 KiB runs in a few window rounds) ---- */
#define TCP_MSS                         1460
#define TCP_WND                         (4 * TCP_MSS)
#define TCP_SND_BUF                     (4 * TCP_MSS)
#define TCP_SND_QUEUELEN                (4 * TCP_SND_BUF / TCP_MSS)
#define MEMP_NUM_TCP_PCB_TIMEWAIT       0   /* dev probe, no TIME_WAIT pool */
#define TCP_MSL                         5000
#define LWIP_TCP_KEEPALIVE              0

/* ---- threading (sizes are advisory: fiber stacks grow on demand; the
 * C-side backing stack doubles the request, see osal backingStack) ---- */
#define TCPIP_MBOX_SIZE                 32
#define TCPIP_THREAD_STACKSIZE          4096
#define TCPIP_THREAD_PRIO               1
#define LWIP_TCPIP_CORE_LOCKING         0   /* messages, not locking */
#define LWIP_TCPIP_CORE_LOCKING_INPUT   0

/* ---- loopback (the G3 fallback peer when the emu cannot host->guest) -- */
#define LWIP_NETIF_LOOPBACK             1
#define LWIP_LOOPIF_MULTICAST           0

/* ---- diagnostics ---- */
#define LWIP_DEBUG                      0   /* LWIP_PLATFORM_ASSERT still fires */
#define LWIP_STATS                      0   /* counters off - SRAM budget; the ledger uses netif counters */
#define LWIP_STATS_DISPLAY              0
#define LWIP_STATS_LARGE                0

#endif /* LWIP_LLIPOPTS_H */
