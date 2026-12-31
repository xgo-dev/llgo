#!/usr/bin/env python3
"""Copy an ESP-IDF v6.1.1 BT source file with RX-chain probe code removed.

The shared IDF checkout may carry temporary "S31-RX1 probe - NOT for commit"
instrumentation in a handful of transport/OSI files. The blob build must never
compile those probes into a shipped library, and must not edit the shared
checkout to remove them, so it stages sanitized copies instead.

Usage: strip_bt_probes.py <src> <dst>
"""
import os
import sys

REPLACEMENTS = {
    "fixed_queue.c": [
        ("""/* [S31-RX1 probe - NOT for commit] RX chain forensics counters (plain
 * increments, ISR-safe; anomaly-only prints at the consuming sites). */
volatile unsigned llgo_rx_rxd_n;
volatile unsigned llgo_rx_rxh_n;
volatile unsigned llgo_rx_rxe_n;
volatile unsigned llgo_rxef_n;
volatile unsigned llgo_rxph_n;
volatile unsigned llgo_rxwf_n;
volatile unsigned llgo_rxiq_n;
volatile unsigned llgo_rxd2_n;   /* bredr acl tx deliveries (v2) */
volatile unsigned llgo_rxdrv_n;  /* driver BREDRC2H entries (v2) */

""", ""),
        ("""    /* [S31-RX1 probe - NOT for commit] a failed append silently eats the
     * frame (caller ignores the return); count and print. */
    if (status == false) {
        extern volatile unsigned llgo_rxef_n;
        extern int ets_printf(const char *, ...);
        llgo_rxef_n++;
        ets_printf("[RXEF] q=%p n=%u\\n", queue, llgo_rxef_n);
    }

""", ""),
        ("""        extern volatile unsigned llgo_rxph_n;
        extern int ets_printf(const char *, ...);
        llgo_rxph_n++;
        ets_printf("[RXPH] q=%p n=%u\\n", queue, llgo_rxph_n);
""", ""),
    ],
    "thread.c": [
        ("""        /* [S31-RX1 probe - NOT for commit] the work item is lost here -
         * the caller's event stays is_queued=1 with no pending work. */
        extern volatile unsigned llgo_rxwf_n;
        extern int ets_printf(const char *, ...);
        llgo_rxwf_n++;
        ets_printf("[RXWF] th=%p idx=%d q=%u n=%u\\n", thread, queue_idx,
                   (uint32_t)(uintptr_t)thread->work_queues[queue_idx]->queue, llgo_rxwf_n);
""", ""),
        ("""    /* [S31-RX1 probe - NOT for commit] a NULL func leaves is_queued stuck
     * at 1 forever - every later coalesced frame strands. */
    if (event != NULL && event->item.func == NULL) {
        extern int ets_printf(const char *, ...);
        ets_printf("[RXFN] ev=%p\\n", event);
    }
""", ""),
        ("""        /* [S31-RX1 probe - NOT for commit] the lock above fails silently
         * from CPU1 when CPU0 holds it; the increment then races the
         * handler's clear on CPU0. acquire_cnt>1 = coalesce-skip (this
         * caller trusts an already-queued handler to drain it). */
        if (acquire_cnt > 1) {
            extern volatile unsigned llgo_rxiq_n;
            extern int ets_printf(const char *, ...);
            llgo_rxiq_n++;
            ets_printf("[RXIQ] ev=%p n=%u\\n", event, llgo_rxiq_n);
        }
""", ""),
    ],
    "hci_hal_h4.c": [
        ("""    /* [S31-RX1 probe - NOT for commit] host-side entry evidence + enqueue
     * completion, ACL frames only (type byte 2). */
    if (data[0] == 2) {
        extern volatile unsigned llgo_rx_rxd_n;
        extern volatile unsigned llgo_rx_rxh_n;
        extern volatile unsigned llgo_rx_rxe_n;
        extern int ets_printf(const char *, ...);
        llgo_rx_rxh_n++;
        ets_printf("[RXH] n=%u len=%u\\n", llgo_rx_rxh_n, len);
        (void)llgo_rx_rxd_n;
    }
""", ""),
        ("""        {
            fixed_queue_enqueue(hci_hal_env.rx_q, pkt, FIXED_QUEUE_MAX_TIMEOUT);
            extern volatile unsigned llgo_rx_rxe_n;
            llgo_rx_rxe_n++;
            extern int ets_printf(const char *, ...);
            ets_printf("[RXE] n=%u\\n", llgo_rx_rxe_n);
        }
""", """        fixed_queue_enqueue(hci_hal_env.rx_q, pkt, FIXED_QUEUE_MAX_TIMEOUT);
"""),
    ],
    "hci_driver_standard.c": [
        ("""            /* [S31-RX1 v2 probe - NOT for commit] driver-level C2H ACL
             * evidence: sits between the controller's tx callback and
             * notify_host_recv. */
            {
                extern volatile unsigned llgo_rxdrv_n;
                extern int ets_printf(const char *, ...);
                llgo_rxdrv_n++;
                ets_printf("[RXDRV] n=%u len=%u\\n", llgo_rxdrv_n, buf_len - 1);
            }
""", ""),
    ],
    "hci_transport.c": [
        ("""    /* [S31-RX1 v2 probe - NOT for commit] the classic controller delivers
     * ACL frames through this registration, not the generic tx above. */
    {
        extern volatile unsigned llgo_rxd2_n;
        extern int ets_printf(const char *, ...);
        llgo_rxd2_n++;
        ets_printf("[RXD2] n=%u len=%u\\n", llgo_rxd2_n, pkt->length);
    }
""", ""),
        ("""/* [S31-RX1 probe - NOT for commit] controller->host RX chain forensics.
 * Counters defined in common/osi/fixed_queue.c (compiled in the llgo blob
 * AND the IDF reference build); extern here. */
extern volatile unsigned llgo_rx_rxd_n;
extern volatile unsigned llgo_rx_rxh_n;
extern volatile unsigned llgo_rx_rxe_n;
extern volatile unsigned llgo_rxef_n;
extern volatile unsigned llgo_rxph_n;
extern volatile unsigned llgo_rxwf_n;
extern volatile unsigned llgo_rxiq_n;

""", ""),
        ("""    /* [S31-RX1 probe - NOT for commit] every ACL frame the controller
     * hands to the host chain (a few frames per link; events excluded). */
    if (pkt->type == HCI_DRIVER_TYPE_ACL) {
        extern int ets_printf(const char *, ...);
        llgo_rx_rxd_n++;
        ets_printf("[RXD] n=%u len=%u\\n", llgo_rx_rxd_n, pkt->length);
    }

""", ""),
    ],
}

src_path, dst_path = sys.argv[1], sys.argv[2]
name = os.path.basename(src_path)
if name not in REPLACEMENTS:
    raise SystemExit(f"strip_bt_probes: no rule for {name}")
src = open(src_path).read()
for old, new in REPLACEMENTS[name]:
    if old in src:
        src = src.replace(old, new, 1)
if "NOT for commit" in src or "llgo_rx" in src:
    raise SystemExit(f"strip_bt_probes: probe residue left in {name}")
open(dst_path, "w").write(src)
