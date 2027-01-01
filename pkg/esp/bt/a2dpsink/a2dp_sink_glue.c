//go:build llgo && baremetal && esp32s31

#if defined(LLGO_TARGET_ESP32S31)
/* A2DP sink glue: decoded PCM from Bluedroid into a static ring that Go
 * drains with Read. The data callback runs on the BTC task and never blocks:
 * it copies what fits and counts the overflow; Go owns the consumer side.
 *
 * Events are published through the shared bt ctrl ring (ctrl_push):
 *   9  connected     Handle = conn_hdl, Addr = peer
 *  10  disconnected  Status = disc_rsn, Handle, Addr
 *  11  audio cfg     Aux = sample rate Hz, Status = channels, Handle, Addr
 *  12  volume        reserved for the sink's AVRCP side
 *  30  prof state    Status = esp_a2d_init_state_t (1 init ok, 0 deinit)
 *  31  audio state   Aux = esp_a2d_audio_state_t (1 started, 0 suspended)
 */
#if defined(ESP_PLATFORM)

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "esp_a2dp_api.h"
#include "esp_a2dp_legacy_api.h"

/* FreeRTOS delay is used only to let an in-flight BTC callback finish while
 * disabling the sink; the callback itself never blocks. */
extern void vTaskDelay(uint32_t ms);

#if !CONFIG_BT_BLUEDROID_ENABLED || !CONFIG_BT_A2DP_ENABLE
#error "llgo a2dpsink glue needs CONFIG_BT_A2DP_ENABLE in the sdkconfig the firmware was baked with"
#endif

extern void ctrl_push(int32_t kind, int32_t status, uint32_t handle,
                      int32_t aux, const uint8_t *addr);
extern volatile int32_t s_ready;

#if defined(__riscv) || defined(__XTENSA__)
#define A2D_SINK_FENCE() __asm__ volatile("fence rw, rw" ::: "memory")
#else
#define A2D_SINK_FENCE() __atomic_thread_fence(__ATOMIC_SEQ_CST)
#endif
#define A2D_SINK_LOAD_ACQ(var) ({ __typeof__(var) _v = *(volatile __typeof__(var) *)&(var); A2D_SINK_FENCE(); _v; })
#define A2D_SINK_STORE_REL(var, val) do { A2D_SINK_FENCE(); *(volatile __typeof__(var) *)&(var) = (val); } while (0)

#define A2D_SINK_GLUE_ABI 1
#define A2D_SINK_RING_SIZE (32 * 1024)

#if defined(__APPLE__)
#define A2D_SINK_RING_ATTR
#else
#define A2D_SINK_RING_ATTR __attribute__((section(".psram_bss.a2dpsink_ring")))
#endif
static uint8_t s_pcm_ring[A2D_SINK_RING_SIZE] A2D_SINK_RING_ATTR;
static volatile uint32_t s_pcm_head;      /* producer: BTC data callback */
static volatile uint32_t s_pcm_tail;      /* consumer: Go Read */
static volatile uint32_t s_received;      /* bytes the stack handed over */
static volatile uint32_t s_delivered;     /* bytes Read copied to Go */
static volatile uint32_t s_dropped;       /* bytes dropped on a full ring */
static volatile int32_t s_sink_on;
static volatile int32_t s_data_cb_registered;
static volatile uint32_t s_ring_gen;
static volatile uint32_t s_cb_active;
static esp_bd_addr_t s_peer_bda;

static int32_t sbc_rate_from_cie(uint8_t samp_freq)
{
    switch (samp_freq) {
    case ESP_A2D_SBC_CIE_SF_16K: return 16000;
    case ESP_A2D_SBC_CIE_SF_32K: return 32000;
    case ESP_A2D_SBC_CIE_SF_44K: return 44100;
    case ESP_A2D_SBC_CIE_SF_48K: return 48000;
    default: return 0;
    }
}

static int32_t sbc_channels_from_cie(uint8_t ch_mode)
{
    if (ch_mode == ESP_A2D_SBC_CIE_CH_MODE_MONO) {
        return 1;
    }
    if (ch_mode & (ESP_A2D_SBC_CIE_CH_MODE_STEREO |
                   ESP_A2D_SBC_CIE_CH_MODE_JOINT_STEREO |
                   ESP_A2D_SBC_CIE_CH_MODE_DUAL_CHANNEL)) {
        return 2;
    }
    return 0;
}

/* BTC task context: decoded PCM is copied into the ring without blocking. */
static void sink_data_cb(const uint8_t *buf, uint32_t len)
{
    if (buf == NULL || len == 0 || !s_sink_on) {
        return;
    }
    uint32_t gen = __atomic_load_n(&s_ring_gen, __ATOMIC_ACQUIRE);
    __atomic_add_fetch(&s_cb_active, 1u, __ATOMIC_ACQ_REL);
    if (!s_sink_on || __atomic_load_n(&s_ring_gen, __ATOMIC_ACQUIRE) != gen) {
        __atomic_sub_fetch(&s_cb_active, 1u, __ATOMIC_ACQ_REL);
        return;
    }
    s_received += len;
    uint32_t head = s_pcm_head;
    uint32_t tail = A2D_SINK_LOAD_ACQ(s_pcm_tail);
    uint32_t free_bytes = (tail > head) ? (tail - head - 1)
                                        : (A2D_SINK_RING_SIZE - head + tail - 1);
    uint32_t n = len;
    if (n > free_bytes) {
        n = free_bytes;
    }
    if (n > 0) {
        uint32_t first = A2D_SINK_RING_SIZE - head;
        if (first > n) {
            first = n;
        }
        memcpy(&s_pcm_ring[head], buf, first);
        if (n > first) {
            memcpy(&s_pcm_ring[0], buf + first, n - first);
        }
        A2D_SINK_STORE_REL(s_pcm_head, (head + n) % A2D_SINK_RING_SIZE);
    }
    if (n < len) {
        s_dropped += (len - n);
    }
    __atomic_sub_fetch(&s_cb_active, 1u, __ATOMIC_ACQ_REL);
}

static void a2d_cb(esp_a2d_cb_event_t event, esp_a2d_cb_param_t *param)
{
    /* Bluedroid offers no way to unregister the profile callback, so gate
     * residual events after a failed enable or during disable. */
    if (!s_sink_on) {
        return;
    }
    switch (event) {
    case ESP_A2D_PROF_STATE_EVT:
        ctrl_push(30, (int32_t)param->a2d_prof_stat.init_state, 0, 0, NULL);
        break;
    case ESP_A2D_CONNECTION_STATE_EVT:
        if (param->conn_stat.state == ESP_A2D_CONNECTION_STATE_CONNECTED) {
            memcpy(s_peer_bda, param->conn_stat.remote_bda, 6);
            ctrl_push(9, 0, (uint32_t)param->conn_stat.conn_hdl, 0,
                      param->conn_stat.remote_bda);
        } else if (param->conn_stat.state ==
                   ESP_A2D_CONNECTION_STATE_DISCONNECTED) {
            ctrl_push(10, (int32_t)param->conn_stat.disc_rsn,
                      (uint32_t)param->conn_stat.conn_hdl, 0,
                      param->conn_stat.remote_bda);
        }
        break;
    case ESP_A2D_AUDIO_CFG_EVT: {
        const esp_a2d_mcc_t *mcc = &param->audio_cfg.mcc;
        int32_t rate = 0, chans = 0;
        if (mcc->type == ESP_A2D_MCT_SBC) {
            const esp_a2d_cie_sbc_t *cie = &mcc->cie.sbc_info;
            rate = sbc_rate_from_cie(cie->samp_freq);
            chans = sbc_channels_from_cie(cie->ch_mode);
        }
        ctrl_push(11, chans, (uint32_t)param->audio_cfg.conn_hdl, rate,
                  param->audio_cfg.remote_bda);
        break;
    }
    case ESP_A2D_AUDIO_STATE_EVT:
        ctrl_push(31, 0, (uint32_t)param->audio_stat.conn_hdl,
                  (int32_t)param->audio_stat.state,
                  param->audio_stat.remote_bda);
        break;
    default:
        break;
    }
}

int32_t llgo_a2dpsink_abi(void)
{
    return A2D_SINK_GLUE_ABI;
}

int32_t llgo_a2dpsink_enable(void)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    if (s_sink_on || __atomic_load_n(&s_cb_active, __ATOMIC_ACQUIRE) != 0) {
        return ESP_ERR_INVALID_STATE;
    }
    esp_err_t err = esp_a2d_register_callback(a2d_cb);
    if (err == ESP_OK) {
        err = esp_a2d_sink_register_data_callback(sink_data_cb);
        if (err == ESP_OK) {
            s_data_cb_registered = 1;
            err = esp_a2d_sink_init();
        }
    }
    if (err != ESP_OK) {
        if (s_data_cb_registered) {
            /* The A2DP callback cannot be unregistered through the public
             * IDF API (NULL is rejected); clear the data callback so a
             * failed init cannot deliver PCM into an uninitialised ring. */
            esp_a2d_sink_register_data_callback(NULL);
            s_data_cb_registered = 0;
        }
        return err;
    }
    __atomic_add_fetch(&s_ring_gen, 1u, __ATOMIC_ACQ_REL);
    s_pcm_head = s_pcm_tail = 0;
    s_received = s_delivered = s_dropped = 0;
    s_sink_on = 1;
    return ESP_OK;
}

int32_t llgo_a2dpsink_disable(void)
{
    if (!s_sink_on) {
        return ESP_ERR_INVALID_STATE;
    }
    s_sink_on = 0;
    __atomic_add_fetch(&s_ring_gen, 1u, __ATOMIC_ACQ_REL);
    if (s_data_cb_registered) {
        esp_a2d_sink_register_data_callback(NULL);
        s_data_cb_registered = 0;
    }
    /* A BTC callback that already passed the s_sink_on check may still be
     * copying into the ring. Wait for it to leave before resetting the ring
     * and counters so Disable cannot race the producer. */
    int idle = 0;
    for (int i = 0; i < 1000; i++) {
        if (__atomic_load_n(&s_cb_active, __ATOMIC_ACQUIRE) == 0) {
            idle = 1;
            break;
        }
        vTaskDelay(1);
    }
    if (__atomic_load_n(&s_cb_active, __ATOMIC_ACQUIRE) == 0) {
        idle = 1;
    }
    esp_err_t err = esp_a2d_sink_deinit();
    if (idle) {
        s_pcm_head = s_pcm_tail = 0;
        s_received = s_delivered = s_dropped = 0;
    } else if (err == ESP_OK) {
        err = ESP_ERR_TIMEOUT;
    }
    return err;
}

int32_t llgo_a2dpsink_connect(const uint8_t *bda)
{
    if (!s_ready || !s_sink_on || bda == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    return esp_a2d_sink_connect((uint8_t *)bda);
}

int32_t llgo_a2dpsink_disconnect(const uint8_t *bda)
{
    if (!s_ready || !s_sink_on) {
        return ESP_ERR_INVALID_STATE;
    }
    if (bda == NULL) {
        bda = s_peer_bda;
    }
    return esp_a2d_sink_disconnect((uint8_t *)bda);
}

int32_t llgo_a2dpsink_read(uint8_t *buf, int32_t len)
{
    if (buf == NULL || len <= 0) {
        return 0;
    }
    uint32_t head = A2D_SINK_LOAD_ACQ(s_pcm_head);
    uint32_t tail = s_pcm_tail;
    uint32_t avail = (head >= tail) ? (head - tail)
                                    : (A2D_SINK_RING_SIZE - tail + head);
    uint32_t n = (uint32_t)len;
    if (n > avail) {
        n = avail;
    }
    if (n > 0) {
        uint32_t first = A2D_SINK_RING_SIZE - tail;
        if (first > n) {
            first = n;
        }
        memcpy(buf, &s_pcm_ring[tail], first);
        if (n > first) {
            memcpy(buf + first, &s_pcm_ring[0], n - first);
        }
        A2D_SINK_STORE_REL(s_pcm_tail, (tail + n) % A2D_SINK_RING_SIZE);
        s_delivered += n;
    }
    return (int32_t)n;
}

int32_t llgo_a2dpsink_stats(uint32_t *received, uint32_t *delivered,
                            uint32_t *dropped)
{
    if (received) *received = s_received;
    if (delivered) *delivered = s_delivered;
    if (dropped) *dropped = s_dropped;
    return 0;
}

int32_t bt_a2dp_sink_teardown(void)
{
    if (s_sink_on) {
        return llgo_a2dpsink_disable();
    }
    return ESP_OK;
}

#else /* !ESP_PLATFORM */

#include <stdint.h>

#define A2D_SINK_UNSUPPORTED 0x7F00

int32_t llgo_a2dpsink_abi(void) { return 0; }
int32_t llgo_a2dpsink_enable(void) { return A2D_SINK_UNSUPPORTED; }
int32_t llgo_a2dpsink_disable(void) { return A2D_SINK_UNSUPPORTED; }
int32_t llgo_a2dpsink_connect(const uint8_t *bda) { (void)bda; return A2D_SINK_UNSUPPORTED; }
int32_t llgo_a2dpsink_disconnect(const uint8_t *bda) { (void)bda; return A2D_SINK_UNSUPPORTED; }
int32_t llgo_a2dpsink_read(uint8_t *buf, int32_t len) { (void)buf; (void)len; return 0; }
int32_t llgo_a2dpsink_stats(uint32_t *r, uint32_t *d, uint32_t *x) {
    if (r) *r = 0;
    if (d) *d = 0;
    if (x) *x = 0;
    return 0;
}
int32_t bt_a2dp_sink_teardown(void) { return 0; }

#endif

#endif /* LLGO_TARGET_ESP32S31 */
