//go:build llgo && baremetal && esp32s31

#if defined(LLGO_TARGET_ESP32S31)
/* Thin C glue between llgo-compiled Go code and the ESP-IDF Bluedroid A2DP
 * SOURCE profile: the device plays audio OUT to a connected speaker or
 * headset (the sink-side sister lives in pkg/esp/bt's glue history - the
 * roles share the stack but not the data direction).
 *
 * This is the S31 bare-metal sibling-C glue compiled with pkg/esp/bt/a2dpsrc
 * against the same vendored Bluedroid headers and S31 BTDM archives. It publishes its events through the SIBLING glue's ctrl ring:
 * ctrl_push and s_ready are non-static in pkg/esp/bt/bt_glue_bluedroid.c, so one
 * mailbox, one poller and one set of drop counters serve every classic
 * profile - this file must be linked next to that glue, never alone.
 *
 * Data path (the realtime path stays entirely in C, Go never sees audio):
 *
 *   Go goroutine --llgo_a2dpsrc_write--> static PCM ring (SPSC, producer
 *   side)  <--pull-- the stack's media task (btc_a2dp_source runs SBC
 *   encode + AVDTP on its own BTC media task and asks this glue for PCM
 *   through esp_a2d_source_register_data_callback's (buf,len) callback).
 *
 * The pull callback never blocks and never waits: a drained ring is
 * zero-filled (silence) and the stream timing stays steady, a stalled
 * producer therefore never tears the AVDTP stream down - the same
 * lose-audio-not-the-link trade the sink glue makes on a full ring.
 * Underruns are visible in llgo_a2dpsrc_stats' silence counter and as the
 * bytes a Write could not accept.
 *
 * Rules carried over from the sibling glue (see its file comment for the
 * full boundary contract): integer-and-pointer-only signatures across the
 * Go<->C link, no large stack buffers (the ring below is static), events
 * never call back into Go (BTC/media-task callbacks only ctrl_push), and
 * no C->Go trampoline anywhere.
 */

#if defined(ESP_PLATFORM)

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "sdkconfig.h"
#include "esp_a2dp_api.h"
#include "esp_avrc_api.h"

#if !CONFIG_BT_BLUEDROID_ENABLED || !CONFIG_BT_A2DP_ENABLE
#error "llgo a2dpsrc glue needs A2DP: set CONFIG_BT_A2DP_ENABLE (and \
CONFIG_BT_AVRCP_ENABLED) in the sdkconfig the firmware was baked with"
#endif

/* The sibling glue (bt_glue_bluedroid.c, same link) owns the stack
 * lifecycle and the ctrl ring; this glue only ever publishes into the ring
 * and gates its control calls on the same ready flag. */
extern void ctrl_push(int32_t kind, int32_t status, uint32_t handle,
                      int32_t aux, const uint8_t *addr);
extern volatile int32_t s_ready;

/* RV32IMC (no A extension) memory-ordered load/store helpers, same
 * discipline as the sibling glue. */
#define A2DSP_FENCE() __asm__ volatile("fence rw, rw" ::: "memory")
#define A2DSP_LOAD_ACQ(var) ({ __typeof__(var) _v = *(volatile __typeof__(var) *)&(var); A2DSP_FENCE(); _v; })
#define A2DSP_STORE_REL(var, val) do { A2DSP_FENCE(); *(volatile __typeof__(var) *)&(var) = (val); } while (0)

/* Glue contract version: the Go package checks llgo_a2dpsrc_abi before any
 * control call and refuses a mismatch (a2dpsrc.ErrGlueABI). Bump together
 * with a2dpsrc.go's glueABIVersion when a signature or an event kind
 * changes. */
#define LLGO_A2DPSRC_GLUE_ABI 1

/* ---- PCM ring ----
 *
 * SPSC byte ring, SBC-feeding direction: Go pushes (producer, owns the
 * head), the stack's media task pulls (consumer, owns the tail). 32 KiB is
 * ~186 ms of 44.1 kHz stereo S16 - the same depth the sink glue chose for
 * its BTC->pump ring, wide enough to absorb a scheduler burst on the
 * producer side without dropping. */

#define A2DSP_PCM_RING_SIZE (32 * 1024)

/* The ring rides the PSRAM chip: a .psram_bss NOLOAD section the f-flash
 * layout reserves at the top of the 16 MiB external memory (see
 * targets/esp32s31-f-flash.memory.ld). SRAM is the blob's budget and audio
 * buffering is exactly the passenger that should sit in external RAM. The
 * chip comes up at bt.Init (psram bring-up runs inside the bluedroid
 * boot), the first touch happens at Enable, and Enable resets head/tail
 * and the counters - so the NOLOAD garbage-start is never observed. All
 * accessors run in CPU0 fiber context (the Go producer and the stack's
 * media task, which the OSAL hosts as a goroutine), i.e. one cache
 * domain. */
static uint8_t s_pcm_ring[A2DSP_PCM_RING_SIZE]
    __attribute__((section(".psram_bss.a2dpsrc_ring")));
static volatile uint32_t s_pcm_head; /* producer side: Go write calls only */
static volatile uint32_t s_pcm_tail; /* consumer side: media task only */

/* Flow telemetry. Each counter has exactly one writer: requested/got/silence
 * belong to the media task (the pull callback), push_drop belongs to Go.
 * Readers only ever load (32-bit loads are atomic on the target). */
static volatile uint32_t s_pull_requested; /* bytes the stack asked for */
static volatile uint32_t s_pull_delivered; /* bytes served from the ring */
static volatile uint32_t s_pull_silence;   /* bytes zero-filled (underrun) */
static volatile uint32_t s_push_drop;      /* bytes a full ring rejected */

/* Profile state. s_src_on guards every straggler callback that can still
 * fire while a disable/deinit is only POSTed to the BTC queue (the sink
 * glue's disable-race shape, mirrored here). s_conn is the live A2DP
 * connection handle, written by the BTC task, read by Go (volume). */
static volatile int32_t s_src_on;
static volatile esp_a2d_conn_hdl_t s_conn;
static volatile int32_t s_conn_valid;
static uint8_t s_vol_tl; /* AVRCP transaction label, 4-bit field */
/* The stack's public control surface is single-connection (the v6.1.1
 * source APIs address the peer by Bluetooth address, not handle), so the
 * address is captured at CONNECTED and reused by disconnect. */
static esp_bd_addr_t s_peer_bda;

/* The sink's SBC bitpool range from the latest caps report. A preferred
 * config outside the peer's reported range is rejected outright by
 * bta_av_co (the open-time intersection picks e.g. 2-53 for BlueZ sinks),
 * so the pref request is clamped into it. 0/0 = no caps seen yet. */
static volatile uint8_t s_snk_min_bp;
static volatile uint8_t s_snk_max_bp;

/* Copy out of the ring: up to two spans across the wrap point. Media-task
 * context (never blocks, never waits). */
static int32_t pcm_pull(uint8_t *dst, int32_t want)
{
    uint32_t head = A2DSP_LOAD_ACQ(s_pcm_head);
    uint32_t tail = s_pcm_tail;
    uint32_t avail = (head >= tail) ? (head - tail)
                                    : (A2DSP_PCM_RING_SIZE - tail + head);
    uint32_t n = (uint32_t)want;
    if (n > avail) {
        n = avail;
    }
    if (n > 0) {
        uint32_t first = A2DSP_PCM_RING_SIZE - tail;
        if (first > n) {
            first = n;
        }
        memcpy(dst, &s_pcm_ring[tail], first);
        if (n > first) {
            memcpy(dst + first, &s_pcm_ring[0], n - first);
        }
        /* RELEASE: pairs with the producer's acquire read of the head, so
         * the space this declares free cannot become visible before the
         * copy that consumed it is done. */
        A2DSP_STORE_REL(s_pcm_tail, (tail + n) % A2DSP_PCM_RING_SIZE);
    }
    return (int32_t)n;
}

/* The stack's data callback: the SBC encode path asks for the next chunk of
 * PCM. Fill completely, zero-filling what the ring cannot serve - returning
 * short would just make the stack pad silence itself (ASYNC feeding mode)
 * while the residue bookkeeping drops sync, so an explicit full fill with
 * our own silence counter is strictly more informative. Media-task
 * context. */
static int32_t a2d_data_cb(uint8_t *buf, int32_t len)
{
    if (buf == NULL || len <= 0) {
        return 0;
    }
    s_pull_requested += (uint32_t)len;
    if (!s_src_on) {
        /* Straggler pull behind a deinit POST: silence, nothing else. */
        memset(buf, 0, (size_t)len);
        s_pull_silence += (uint32_t)len;
        return len;
    }
    int32_t got = pcm_pull(buf, len);
    s_pull_delivered += (uint32_t)got;
    if (got < len) {
        memset(buf + got, 0, (size_t)(len - got));
        s_pull_silence += (uint32_t)(len - got);
    }
    return len;
}

/* ---- Bluedroid callbacks (BTC task context) ----
 *
 * ctrl-ring kinds this glue publishes (the sibling glue owns 1..14; this
 * profile continues after them - documented alongside a2dpsrc.go's Event
 * kinds, which share the bt package's Event struct):
 *   15 prof state      Status = esp_a2d_init_state_t (0 deinit, 1 init ok)
 *   16 connected       Handle = conn_hdl, Addr = peer
 *   17 disconnected    Status = disc_rsn (0 normal, 1 abnormal), Handle, Addr
 *   18 media ctrl ack  Aux = command (1 check-rdy 2 start 3 suspend),
 *                      Status = ack (0 success, 1 failure, 2 busy)
 *   19 sink caps       Handle = conn_hdl, Aux = sample rate in Hz,
 *                      Status = min_bp | max_bp<<8 | channels<<16
 *   20 set-config ack  Handle = conn_hdl, Status = set_status
 *   21 volume          Handle = conn_hdl, Aux = 0..127 (CT rsp or the
 *                      peer's VOLUME_CHANGE notification)
 *   22 avrc ct conn    Handle = conn_hdl, Aux = 1 connected / 0 down, Addr
 */
static int32_t sbc_rate_from_cie(uint8_t samp_freq)
{
    switch (samp_freq) {
    case ESP_A2D_SBC_CIE_SF_16K:
        return 16000;
    case ESP_A2D_SBC_CIE_SF_32K:
        return 32000;
    case ESP_A2D_SBC_CIE_SF_44K:
        return 44100;
    case ESP_A2D_SBC_CIE_SF_48K:
        return 48000;
    default:
        return 0;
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

static void a2d_cb(esp_a2d_cb_event_t event, esp_a2d_cb_param_t *param)
{
    switch (event) {
    case ESP_A2D_PROF_STATE_EVT:
        ctrl_push(15, (int32_t)param->a2d_prof_stat.init_state, 0, 0, NULL);
        break;
    case ESP_A2D_CONNECTION_STATE_EVT:
        if (param->conn_stat.state == ESP_A2D_CONNECTION_STATE_CONNECTED) {
            s_conn = param->conn_stat.conn_hdl;
            memcpy(s_peer_bda, param->conn_stat.remote_bda, 6);
            s_conn_valid = 1;
            ctrl_push(16, 0, (uint32_t)param->conn_stat.conn_hdl, 0,
                      param->conn_stat.remote_bda);
        } else if (param->conn_stat.state ==
                   ESP_A2D_CONNECTION_STATE_DISCONNECTED) {
            s_conn_valid = 0;
            ctrl_push(17, (int32_t)param->conn_stat.disc_rsn,
                      (uint32_t)param->conn_stat.conn_hdl, 0,
                      param->conn_stat.remote_bda);
        }
        break;
    case ESP_A2D_MEDIA_CTRL_ACK_EVT:
        ctrl_push(18, (int32_t)param->media_ctrl_stat.status,
                  (uint32_t)param->media_ctrl_stat.conn_hdl,
                  (int32_t)param->media_ctrl_stat.cmd, NULL);
        break;
    case ESP_A2D_REPORT_SNK_CODEC_CAPS_EVT: {
        /* Only an SBC caps report is an SBC CIE; anything else publishes
         * rate=0/ch=0 so a consumer can never misread a foreign union. */
        const esp_a2d_mcc_t *mcc = &param->a2d_report_snk_codec_caps_stat.mcc;
        int32_t rate = 0, chans = 0;
        int32_t min_bp = 0, max_bp = 0;
        if (mcc->type == ESP_A2D_MCT_SBC) {
            const esp_a2d_cie_sbc_t *cie = &mcc->cie.sbc_info;
            rate = sbc_rate_from_cie(cie->samp_freq);
            chans = sbc_channels_from_cie(cie->ch_mode);
            min_bp = cie->min_bitpool;
            max_bp = cie->max_bitpool;
            if (min_bp > 0 && max_bp >= min_bp) {
                s_snk_min_bp = (uint8_t)min_bp;
                s_snk_max_bp = (uint8_t)max_bp;
            }
        }
        /* The caps report carries no peer address - publish NULL. */
        ctrl_push(19, min_bp | (max_bp << 8) | (chans << 16),
                  (uint32_t)param->a2d_report_snk_codec_caps_stat.conn_hdl,
                  rate, NULL);
        break;
    }
    case ESP_A2D_SRC_SET_PREF_MCC_EVT:
        ctrl_push(20, (int32_t)param->a2d_set_pref_mcc_stat.set_status,
                  (uint32_t)param->a2d_set_pref_mcc_stat.conn_hdl, 0, NULL);
        break;
    default:
        break;
    }
}

static void avrc_ct_cb(esp_avrc_ct_cb_event_t event,
                       esp_avrc_ct_cb_param_t *param)
{
    switch (event) {
    case ESP_AVRC_CT_CONNECTION_STATE_EVT:
        ctrl_push(22, 0, (uint32_t)param->conn_stat.conn_hdl,
                  param->conn_stat.connected ? 1 : 0,
                  param->conn_stat.remote_bda);
        break;
    case ESP_AVRC_CT_SET_ABSOLUTE_VOLUME_RSP_EVT:
        /* Our SetVolume round trip: the value the peer confirmed. */
        ctrl_push(21, 0, (uint32_t)param->set_volume_rsp.conn_hdl,
                  (int32_t)param->set_volume_rsp.volume, NULL);
        break;
    case ESP_AVRC_CT_CHANGE_NOTIFY_EVT:
        if (param->change_ntf.event_id == ESP_AVRC_RN_VOLUME_CHANGE) {
            /* The peer moved its own volume; report it through the same
             * kind as the rsp so a UI needs one subscription. */
            ctrl_push(21, 0, 0,
                      (int32_t)param->change_ntf.event_parameter.volume, NULL);
        }
        break;
    default:
        break;
    }
}

/* ---- lifecycle ---- */

int32_t llgo_a2dpsrc_abi(void)
{
    return LLGO_A2DPSRC_GLUE_ABI;
}

/* Bring the source profile up: callback registration + profile init (the
 * stack confirms asynchronously through kind 15; Go waits for it). No task,
 * no channel, no hardware here - the audio path is the ring above and the
 * stack's own media task. */
int32_t llgo_a2dpsrc_enable(void)
{
    if (!s_ready) {
        return ESP_ERR_INVALID_STATE;
    }
    if (s_src_on) {
        return ESP_ERR_INVALID_STATE;
    }
    esp_err_t err = esp_a2d_register_callback(a2d_cb);
    if (err == ESP_OK) {
        err = esp_a2d_source_register_data_callback(a2d_data_cb);
    }
    if (err == ESP_OK) {
        err = esp_avrc_ct_register_callback(avrc_ct_cb);
    }
    if (err == ESP_OK) {
        err = esp_a2d_source_init();
    }
    if (err == ESP_OK) {
        err = esp_avrc_ct_init();
    }
    if (err != ESP_OK) {
        return err;
    }
    s_conn_valid = 0;
    s_vol_tl = 0;
    s_pcm_head = s_pcm_tail = 0;
    s_pull_requested = s_pull_delivered = s_pull_silence = 0;
    s_push_drop = 0;
    s_src_on = 1; /* last: closes the straggler-callback window */
    return ESP_OK;
}

/* Tear the profile down. The deinit POST lands on the BTC queue; a media
 * straggler still holding the pull callback is caught by the s_src_on
 * guard (silence) and the ring reset below cannot UAF anything (the ring
 * is static). Counters reset with the same lost-increment caveat the
 * sibling glue documents for its own reset. */
int32_t llgo_a2dpsrc_disable(void)
{
    if (!s_src_on) {
        return ESP_ERR_INVALID_STATE;
    }
    s_src_on = 0; /* first: any straggler now only produces silence */
    esp_err_t err = esp_a2d_source_deinit();
    esp_avrc_ct_deinit();
    s_conn_valid = 0;
    s_pcm_head = s_pcm_tail = 0;
    s_pull_requested = s_pull_delivered = s_pull_silence = 0;
    s_push_drop = 0;
    return err;
}

/* Strong override of the sibling glue's weak default: bt.Deinit tears the
 * source down with the stack, before the host goes away. */
int32_t bt_a2dp_teardown(void)
{
    if (!s_src_on) {
        return ESP_OK;
    }
    return llgo_a2dpsrc_disable();
}

/* ---- control plane (called from Go; one-shot esp_* calls) ---- */

int32_t llgo_a2dpsrc_connect(const uint8_t *bda)
{
    if (!s_ready || !s_src_on) {
        return ESP_ERR_INVALID_STATE;
    }
    esp_bd_addr_t peer;
    memcpy(peer, bda, 6);
    return esp_a2d_source_connect(peer);
}

int32_t llgo_a2dpsrc_disconnect(uint32_t conn_hdl)
{
    if (!s_ready || !s_src_on) {
        return ESP_ERR_INVALID_STATE;
    }
    (void)conn_hdl;
    /* v6.1.1 form: the source disconnect addresses the peer by Bluetooth
     * address; the single live connection is the one s_peer_bda captured. */
    return esp_a2d_source_disconnect(s_peer_bda);
}

/* Media control: 1 = CHECK_SRC_RDY, 2 = START, 3 = SUSPEND (the
 * esp_a2d_media_ctrl_t values; Go spells them as its own constants). The
 * ack arrives as kind 18. */
int32_t llgo_a2dpsrc_media_ctrl(uint32_t conn_hdl, int32_t ctrl)
{
    if (!s_ready || !s_src_on) {
        return ESP_ERR_INVALID_STATE;
    }
    (void)conn_hdl;
    /* v6.1.1 form: media control addresses the single AV stream, no
     * connection handle parameter. */
    return esp_a2d_media_ctrl((esp_a2d_media_ctrl_t)ctrl);
}

/* Preferred codec configuration. The glue builds the SBC CIE record (bit
 * fields and IDF enums Go cannot spell) from the four arguments the API
 * exposes: sample rate in Hz, stereo flag, and the bitpool range the sink
 * caps reported. Block length 16, 8 subbands and loudness allocation are
 * the universal sink defaults; the stack intersects the whole CIE with the
 * peer's caps and reports the verdict through kind 20. */
int32_t llgo_a2dpsrc_set_pref_mcc(uint32_t conn_hdl, int32_t rate,
                                  int32_t stereo, int32_t min_bp,
                                  int32_t max_bp)
{
    if (!s_ready || !s_src_on) {
        return ESP_ERR_INVALID_STATE;
    }
    esp_a2d_mcc_t mcc;
    memset(&mcc, 0, sizeof(mcc));
    mcc.type = ESP_A2D_MCT_SBC;
    switch (rate) {
    case 16000:
        mcc.cie.sbc_info.samp_freq = ESP_A2D_SBC_CIE_SF_16K;
        break;
    case 32000:
        mcc.cie.sbc_info.samp_freq = ESP_A2D_SBC_CIE_SF_32K;
        break;
    case 48000:
        mcc.cie.sbc_info.samp_freq = ESP_A2D_SBC_CIE_SF_48K;
        break;
    case 44100:
    default:
        mcc.cie.sbc_info.samp_freq = ESP_A2D_SBC_CIE_SF_44K;
        break;
    }
    mcc.cie.sbc_info.ch_mode = stereo
        ? ESP_A2D_SBC_CIE_CH_MODE_JOINT_STEREO
        : ESP_A2D_SBC_CIE_CH_MODE_MONO;
    mcc.cie.sbc_info.block_len = ESP_A2D_SBC_CIE_BLOCK_LEN_16;
    mcc.cie.sbc_info.num_subbands = ESP_A2D_SBC_CIE_NUM_SUBBANDS_8;
    mcc.cie.sbc_info.alloc_mthd = ESP_A2D_SBC_CIE_ALLOC_MTHD_LOUDNESS;
    /* The peer's caps rule: bta_av_co rejects a pref config whose bitpool
     * range escapes the reported sink caps (SBC mandatory range 2-53 is the
     * fallback before any caps report arrived). */
    if (s_snk_min_bp > 0 && s_snk_max_bp >= s_snk_min_bp) {
        min_bp = s_snk_min_bp;
        max_bp = s_snk_max_bp;
    } else {
        if (min_bp < 2) {
            min_bp = 2;
        }
        if (max_bp > 53) {
            max_bp = 53;
        }
    }
    if (min_bp > max_bp) {
        min_bp = max_bp;
    }
    mcc.cie.sbc_info.min_bitpool = (uint8_t)min_bp;
    mcc.cie.sbc_info.max_bitpool = (uint8_t)max_bp;
    return esp_a2d_source_set_pref_mcc((esp_a2d_conn_hdl_t)conn_hdl, &mcc);
}

/* Push one PCM chunk (S16 LE, interleaved) into the ring. Go context,
 * never blocks: a full ring drops the whole chunk and counts it (a partial
 * chunk would corrupt the sample stream), the return value reports what
 * was accepted so the producer can pace itself. */
int32_t llgo_a2dpsrc_write(const uint8_t *pcm, int32_t len)
{
    if (pcm == NULL || len <= 0) {
        return 0;
    }
    if (!s_src_on) {
        return 0;
    }
    uint32_t tail = A2DSP_LOAD_ACQ(s_pcm_tail);
    uint32_t head = s_pcm_head;
    uint32_t free_bytes = (tail > head) ? (tail - head - 1)
                          : (A2DSP_PCM_RING_SIZE - head + tail - 1);
    if ((uint32_t)len > free_bytes) {
        s_push_drop += (uint32_t)len;
        return 0;
    }
    uint32_t first = A2DSP_PCM_RING_SIZE - head;
    if (first > (uint32_t)len) {
        first = (uint32_t)len;
    }
    memcpy(&s_pcm_ring[head], pcm, first);
    if ((uint32_t)len > first) {
        memcpy(&s_pcm_ring[0], pcm + first, (uint32_t)len - first);
    }
    A2DSP_STORE_REL(s_pcm_head, (head + (uint32_t)len) % A2DSP_PCM_RING_SIZE);
    return len;
}

int32_t llgo_a2dpsrc_stats(uint32_t *requested, uint32_t *delivered,
                           uint32_t *silence, uint32_t *push_drop)
{
    *requested = A2DSP_LOAD_ACQ(s_pull_requested);
    *delivered = A2DSP_LOAD_ACQ(s_pull_delivered);
    *silence = A2DSP_LOAD_ACQ(s_pull_silence);
    *push_drop = A2DSP_LOAD_ACQ(s_push_drop);
    return ESP_OK;
}

/* Live OSAL arena usage, for the run telemetry: the profile's media-task
 * and AVDTP allocations land in the blob arena, and the session's peak is
 * the evidence the SRAM sizing decisions ride on. Reads the OSAL's own
 * counter (single-writer, arena side). */
extern void llgo_osal_arena_stats(uint32_t *used, uint32_t *total);
int32_t llgo_a2dpsrc_arena_stats(uint32_t *used, uint32_t *total)
{
    llgo_osal_arena_stats(used, total);
    return ESP_OK;
}

/* Absolute volume to the connected sink's AVRCP controller. Fire and
 * forget: the peer's answer arrives as kind 21. Reports INVALID_STATE
 * while no A2DP connection is up (the AVRCP channel rides it). */
int32_t llgo_a2dpsrc_volume_set(int32_t volume)
{
    if (!s_src_on || !s_conn_valid) {
        return ESP_ERR_INVALID_STATE;
    }
    if (volume < 0) {
        volume = 0;
    }
    if (volume > 127) {
        volume = 127;
    }
    uint8_t tl = s_vol_tl;
    s_vol_tl = (s_vol_tl + 1) & 0x0F;
    (void)s_conn;
    /* v6.1.1 form: one AVRCP CT connection, addressed by the stack. */
    return esp_avrc_ct_send_set_absolute_volume_cmd(tl, (uint8_t)volume);
}

#else /* !ESP_PLATFORM */

/* Hosted builds: the symbols exist so a stray link stays happy, and every
 * control call reports the family's unsupported tag - the same value the
 * Go host stubs carry. */
#define LLGO_A2DPSRC_UNSUPPORTED 0x7F00

int32_t llgo_a2dpsrc_abi(void) { return 0; }
int32_t llgo_a2dpsrc_enable(void) { return LLGO_A2DPSRC_UNSUPPORTED; }
int32_t llgo_a2dpsrc_disable(void) { return LLGO_A2DPSRC_UNSUPPORTED; }
int32_t bt_a2dp_teardown(void) { return ESP_OK; }
int32_t llgo_a2dpsrc_connect(const uint8_t *bda)
{
    (void)bda;
    return LLGO_A2DPSRC_UNSUPPORTED;
}
int32_t llgo_a2dpsrc_disconnect(uint32_t conn_hdl)
{
    (void)conn_hdl;
    return LLGO_A2DPSRC_UNSUPPORTED;
}
int32_t llgo_a2dpsrc_media_ctrl(uint32_t conn_hdl, int32_t ctrl)
{
    (void)conn_hdl; (void)ctrl;
    return LLGO_A2DPSRC_UNSUPPORTED;
}
int32_t llgo_a2dpsrc_set_pref_mcc(uint32_t conn_hdl, int32_t rate,
                                  int32_t stereo, int32_t min_bp, int32_t max_bp)
{
    (void)conn_hdl; (void)rate; (void)stereo; (void)min_bp; (void)max_bp;
    return LLGO_A2DPSRC_UNSUPPORTED;
}
int32_t llgo_a2dpsrc_write(const uint8_t *pcm, int32_t len)
{
    (void)pcm; (void)len;
    return 0;
}
int32_t llgo_a2dpsrc_stats(uint32_t *requested, uint32_t *delivered,
                           uint32_t *silence, uint32_t *push_drop)
{
    (void)requested; (void)delivered; (void)silence; (void)push_drop;
    return 0;
}
int32_t llgo_a2dpsrc_volume_set(int32_t volume)
{
    (void)volume;
    return LLGO_A2DPSRC_UNSUPPORTED;
}

#endif /* ESP_PLATFORM */

#endif /* LLGO_TARGET_ESP32S31 */
