//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

/* wrap.c - tiny C entries the Go bridge calls; the bodies are one-liners so
 * the Go side does not need to know lwIP's headers. */
#include <stdint.h>
#include <stdio.h>

void tcpip_init(void (*initdone)(void *), void *arg);
void llgo_lwip_tcpip_init(void) {
    tcpip_init(NULL, NULL);
}

/* stats_display comes with LWIP_STATS=1; this build keeps the counters off
 * (SRAM budget) and the ledger reads netif_wifi.c's own counters instead. */
