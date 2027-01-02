//go:build llgo && baremetal && (esp32c3flash || esp32s3)

#if defined(__riscv) || defined(__XTENSA__) || defined(ESPRADIO_HOST_TEST)
/* Pure-C slice of netif.c that runs on the host.
 *
 * The RX ring, the TX retry gate and the MAC/stat accessors carry no
 * hardware dependency beyond the blob TX/RX callbacks and the scheduler
 * pump, which the host coverage harness stubs. netif.c includes this file
 * in place of that section so the target build compiles the same
 * translation unit, while the host coverage harness compiles this file
 * directly.
 */
#include <stdint.h>
#include <stddef.h>
#include <string.h>
#include <stdio.h>

#ifndef ESPRADIO_MEMORY_BARRIER
#define ESPRADIO_MEMORY_BARRIER() ((void)0)
#endif

extern esp_err_t esp_wifi_internal_reg_rxcb(wifi_interface_t ifx, esp_err_t (*fn)(void *, uint16_t, void *));
extern int esp_wifi_internal_tx(wifi_interface_t wifi_if, void *buffer, uint16_t len);
extern void esp_wifi_internal_free_rx_buffer(void *buffer);
extern esp_err_t esp_wifi_get_mac(wifi_interface_t ifx, uint8_t mac[6]);
void espradio_restore_rom_ptrs(void);
void espradio_task_yield_go(void);
void espradio_pump_sched_once(void);


#define ESPRADIO_NETIF_FRAME_MAX   1600

typedef struct {
    uint8_t  data[ESPRADIO_NETIF_FRAME_MAX];
    uint16_t len;
} espradio_rx_frame_t;

/* On ESP32, the RX ring lives in the dedicated DRAM1 region (SRAM1 pool 7/6)
 * to free ~9.6 KB of SRAM2 for the Go GC heap.  The linker script's .rxring
 * section sits before the arena in DRAM1.  On other targets Go allocates the
 * ring and passes it to espradio_netif_rx_ring_init. */
#if CONFIG_IDF_TARGET_ESP32
static espradio_rx_frame_t s_rx_ring_static[6] __attribute__((section(".rxring")));

void *espradio_netif_rx_ring_static(void) { return s_rx_ring_static; }
size_t espradio_netif_rx_ring_static_size(void) { return sizeof(s_rx_ring_static); }
#endif

static espradio_rx_frame_t *s_rx_ring;
static uint32_t            s_rx_ring_size;
static volatile uint32_t   s_rx_head;
static volatile uint32_t   s_rx_tail;
static volatile uint32_t   s_rx_cb_count;
static volatile uint32_t   s_rx_cb_drop;

typedef void (*espradio_rx_hook_t)(const void *buf, uint16_t len);
static espradio_rx_hook_t s_rx_hook;
static espradio_rx_hook_t s_ap_rx_hook;

void espradio_netif_set_rx_hook(espradio_rx_hook_t cb) {
    s_rx_hook = cb;
}

void espradio_netif_set_ap_rx_hook(espradio_rx_hook_t cb) {
    s_ap_rx_hook = cb;
}

static esp_err_t espradio_ap_rxcb(void *buffer, uint16_t len, void *eb) {
    s_rx_cb_count++;
    if (s_ap_rx_hook != NULL && buffer != NULL && len > 0) {
        s_ap_rx_hook(buffer, len);
    }
    esp_wifi_internal_free_rx_buffer(eb);
    return 0;
}

size_t espradio_netif_rx_slot_size(void) { return sizeof(espradio_rx_frame_t); }

/* Must run before the RX callback is registered. */
void espradio_netif_rx_ring_init(void *buf, size_t len) {
    s_rx_ring = (espradio_rx_frame_t *)buf;
    s_rx_ring_size = len / sizeof(espradio_rx_frame_t);
    s_rx_head = 0;
    s_rx_tail = 0;
}

/* Producer side of the RX ring.  When an upper-layer RX hook (such as lwIP)
 * is installed, hand the frame straight to the hook and free eb immediately;
 * otherwise copy into the Go-polled RX ring (used during DHCP). */
static esp_err_t espradio_sta_rxcb(void *buffer, uint16_t len, void *eb) {
    s_rx_cb_count++;
    if (s_rx_hook != NULL) {
        if (buffer != NULL && len > 0) {
            s_rx_hook(buffer, len);
        }
        esp_wifi_internal_free_rx_buffer(eb);
        return 0;
    }
    uint32_t next = s_rx_ring_size ? (s_rx_head + 1) % s_rx_ring_size : 0;
    if (s_rx_ring_size < 2 || next == s_rx_tail) {
        s_rx_cb_drop++;
        esp_wifi_internal_free_rx_buffer(eb);
        return 0;
    }
    uint16_t copy_len = len;
    if (copy_len > ESPRADIO_NETIF_FRAME_MAX) copy_len = ESPRADIO_NETIF_FRAME_MAX;
    memcpy(s_rx_ring[s_rx_head].data, buffer, copy_len);
    s_rx_ring[s_rx_head].len = copy_len;
    /* Frame and length must be visible before the consumer can see the slot. */
    ESPRADIO_MEMORY_BARRIER();
    s_rx_head = next;
    esp_wifi_internal_free_rx_buffer(eb);
    return 0;
}

static wifi_interface_t s_active_if = WIFI_IF_STA;
static volatile int s_sta_connected;
static volatile int s_tx_enabled;

void espradio_netif_set_connected(int connected) {
    s_sta_connected = connected;
}

int espradio_netif_connected(void) {
    return s_sta_connected;
}

void espradio_netif_set_tx_enabled(int enabled) {
    s_tx_enabled = enabled;
}

esp_err_t espradio_netif_start_rx(int ap_mode) {
    s_active_if = ap_mode ? WIFI_IF_AP : WIFI_IF_STA;
    /* Do NOT reset head/tail here.  The rxcb is registered at init
     * (espradio_netif_init_netstack_cb) and may already be filling the ring, in
     * ISR context on the C3; zeroing both indices underneath a live producer
     * either loses queued frames or resurrects stale ones.  Draining the ring is
     * the consumer's job and it is already safe to start mid-stream. */
    return esp_wifi_internal_reg_rxcb(s_active_if, ap_mode ? espradio_ap_rxcb : espradio_sta_rxcb);
}

int espradio_netif_rx_available(void) {
    return s_rx_head != s_rx_tail;
}

/* Frames dropped because they did not fit the caller's buffer. */
static volatile uint32_t s_rx_oversize;

uint32_t espradio_netif_rx_oversize(void) { return s_rx_oversize; }

uint16_t espradio_netif_rx_pop(void *dst, uint16_t dst_len) {
    if (s_rx_head == s_rx_tail) return 0;
    /* Pair with the producer's publish barrier before reading the slot. */
    ESPRADIO_MEMORY_BARRIER();
    uint16_t len = s_rx_ring[s_rx_tail].len;

    /* Drop the whole frame rather than truncating it.  The ring holds up to
     * ESPRADIO_NETIF_FRAME_MAX (1600) while the usual consumer buffer is 1522, so
     * truncation is reachable -- and a short frame is not a smaller version of the
     * original, it is a corrupt one that the upper stack will mis-parse.
     * TestVHCIRingOverflowTruncatesPacket documented this same bug class for the
     * VHCI ring and named this as the fix.  Consuming the slot is deliberate: the
     * frame will never fit, so leaving it would wedge the ring. */
    if (len > dst_len) {
        s_rx_oversize++;
        ESPRADIO_MEMORY_BARRIER();
        s_rx_tail = (s_rx_tail + 1) % s_rx_ring_size;
        return 0;
    }

    memcpy(dst, s_rx_ring[s_rx_tail].data, len);
    ESPRADIO_MEMORY_BARRIER();
    s_rx_tail = (s_rx_tail + 1) % s_rx_ring_size;
    return len;
}

/* TX accounting.  A failed esp_wifi_internal_tx is a lost frame: the caller has
 * already dequeued it from the upper stack's egress buffer, so there is nothing
 * left to retry with.  ESP_ERR_NO_MEM (blob TX buffers exhausted) is counted
 * separately from the rest because it is the recoverable case. */
static volatile uint32_t s_tx_attempts;
static volatile uint32_t s_tx_fail_nomem;
static volatile uint32_t s_tx_fail_other;
static volatile uint32_t s_tx_not_connected;

/* Retry budget for a NO_MEM rejection.  Bounded for the same reason bt_pump_hci
 * is: the signal we wait on is only promised on a transition, so an unbounded
 * wait can hang.  Small, because the caller is on the data path. */
#define ESPRADIO_TX_RETRIES     4
#define ESPRADIO_TX_PUMP_PASSES 4

static volatile uint32_t s_tx_retries;
static volatile uint32_t s_tx_busy_waits;
static volatile int      s_tx_busy;

int espradio_netif_tx_busy(void) {
    return s_tx_busy;
}

/* Hand one frame to the blob, and do not give up on the first NO_MEM.
 *
 * Modelled on espradio_vhci_write, which had to learn the same four things:
 *
 *   - A rejection is not final.  NO_MEM means the blob's TX buffers are all in
 *     flight; it releases one when it finishes a frame, and it only does that if
 *     it gets to run.  The caller cannot retry for us -- by the time it sees the
 *     error the frame has already been dequeued from the upper stack's egress
 *     buffer and is gone -- so the retry has to happen here.
 *
 *   - Pump, do not merely yield.  Reaching the blob's TX completion path takes a
 *     scheduler pass, which is what espradio_pump_sched_once does.
 *
 *   - Wait on evidence the blob ran, not on a capacity query.  s_tx_done_cb_count
 *     is bumped by the blob's TX-done callback, which fires when it releases a
 *     buffer.  Note this is NOT an acknowledgement of our frame: measured, it
 *     fires about three times more often than our own TX calls, because the blob
 *     transmits management frames we never handed it.  "A buffer was freed" is
 *     exactly the signal a NO_MEM retry needs, though, so that is fine -- what it
 *     must not be used for is confirming delivery.
 *
 *   - Serialise writers.  The pump yields, so without a gate a second sender
 *     could enter and interleave with this one. */
static int espradio_netif_tx_ifx(wifi_interface_t ifx, void *buf, uint16_t len) {
    if (!s_tx_enabled) {
        return ESP_ERR_WIFI_NOT_STARTED;
    }

    if (ifx == WIFI_IF_STA && !s_sta_connected) {
        s_tx_not_connected++;
        return ESP_ERR_WIFI_NOT_CONNECT;
    }

    while (s_tx_busy) {
        s_tx_busy_waits++;
        if (!s_tx_enabled) {
            return ESP_ERR_WIFI_NOT_STARTED;
        }
        espradio_task_yield_go();
    }

    if (!s_tx_enabled) {
        return ESP_ERR_WIFI_NOT_STARTED;
    }

    s_tx_busy = 1;

    espradio_restore_rom_ptrs();
    s_tx_attempts++;

    int ret = esp_wifi_internal_tx(ifx, buf, len);
    for (int i = 0; ret == ESP_ERR_NO_MEM && i < ESPRADIO_TX_RETRIES; i++) {
        uint32_t seen = s_tx_done_cb_count;
        s_tx_retries++;

        for (int p = 0; p < ESPRADIO_TX_PUMP_PASSES; p++) {
            espradio_pump_sched_once();
            if (s_tx_done_cb_count != seen) break;
        }

        espradio_restore_rom_ptrs();
        ret = esp_wifi_internal_tx(ifx, buf, len);
    }

    if (ret != ESP_OK) {
        if (ret == ESP_ERR_NO_MEM) {
            s_tx_fail_nomem++;
        } else {
            s_tx_fail_other++;
        }
    }

    s_tx_busy = 0;
    return ret;
}

int espradio_netif_tx(void *buf, uint16_t len) {
    return espradio_netif_tx_ifx(WIFI_IF_STA, buf, len);
}

int espradio_netif_ap_tx(void *buf, uint16_t len) {
    return espradio_netif_tx_ifx(WIFI_IF_AP, buf, len);
}

void espradio_netif_tx_stats(uint32_t *attempts, uint32_t *fail_nomem,
                             uint32_t *fail_other, uint32_t *not_connected,
                             uint32_t *tx_done, uint32_t *retries,
                             uint32_t *busy_waits) {
    if (attempts)      *attempts      = s_tx_attempts;
    if (fail_nomem)    *fail_nomem    = s_tx_fail_nomem;
    if (fail_other)    *fail_other    = s_tx_fail_other;
    if (not_connected) *not_connected = s_tx_not_connected;
    if (tx_done)       *tx_done       = s_tx_done_cb_count;
    if (retries)       *retries       = s_tx_retries;
    if (busy_waits)    *busy_waits    = s_tx_busy_waits;
}

esp_err_t espradio_netif_get_mac(uint8_t mac[6]) {
    return esp_wifi_get_mac(WIFI_IF_STA, mac);
}

esp_err_t espradio_netif_get_ap_mac(uint8_t mac[6]) {
    return esp_wifi_get_mac(WIFI_IF_AP, mac);
}

uint32_t espradio_netif_rx_cb_count(void) { return s_rx_cb_count; }
uint32_t espradio_netif_rx_cb_drop(void)  { return s_rx_cb_drop; }

#endif
