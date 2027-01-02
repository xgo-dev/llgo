/*
 * Shared C ABI and mailbox core for the pkg/esp/ble backends.
 *
 * A backend defines BW_ADV_SLOTS, BW_NOTIF_SLOTS, BW_PERIPH_SLOTS,
 * BW_BACKEND_NAME and (when its stack needs serialization) BW_CTRL_LOCK /
 * BW_CTRL_UNLOCK before including this header. Stack-specific callbacks,
 * command submission, UUID conversion and address packing stay in the
 * backend.
 */

#ifndef LLGO_BLE_GLUE_COMMON_H
#define LLGO_BLE_GLUE_COMMON_H

#ifndef BW_ADV_SLOTS
#error "ble_glue_common.h requires BW_ADV_SLOTS"
#endif
#ifndef BW_NOTIF_SLOTS
#error "ble_glue_common.h requires BW_NOTIF_SLOTS"
#endif
#ifndef BW_PERIPH_SLOTS
#error "ble_glue_common.h requires BW_PERIPH_SLOTS"
#endif
#ifndef BW_BACKEND_NAME
#error "ble_glue_common.h requires BW_BACKEND_NAME"
#endif
#ifndef BW_CTRL_LOCK
#define BW_CTRL_LOCK()   do { } while (0)
#define BW_CTRL_UNLOCK() do { } while (0)
#endif

/* ---- mailbox ---- */

enum {
    EV_NONE = 0,
    EV_SYNC = 1,
    EV_RESET = 2,
    EV_SCAN_DONE = 3,
    EV_CONNECT = 4,
    EV_DISCONNECT = 5,
    EV_ADV = 6,
    EV_ERROR = 7,
    EV_DISC_DONE = 8,  /* a service or characteristic discovery finished */
    EV_READ_DONE = 9,  /* a read finished; its value is in s_read_data */
    EV_WRITE_DONE = 10, /* a write finished */
    EV_NOTIFY = 11,    /* one notification or indication */
    EV_MTU = 12,       /* the negotiated ATT MTU changed */
    EV_PERIPH_CONNECT = 13,    /* a central connected to our advertisement */
    EV_PERIPH_DISCONNECT = 14, /* a served connection ended */
    EV_CHAR_WRITE = 15,        /* a peer wrote a characteristic value */
    EV_SUBSCRIBED = 16,        /* a peer wrote a CCCD; status = its value */
    EV_ADV_DONE = 17,          /* a Start/StopAdvertising completed */
    EV_SERVICES_DONE = 18,     /* the local GATT server registration finished */
    EV_OVERFLOW = -1,
};

/* The largest ATT payload one record carries. Mirrored by MaxData in ble.go. */
#define BW_DATA_MAX 128

/* The one record shape that crosses into Go. Field order and widths are an
 * ABI: pkg/esp/ble's Event struct mirrors it byte for byte (asserted below). */
typedef struct {
    int32_t kind;
    uint32_t op_id;
    uint32_t conn_id;
    int32_t status;
    uint8_t addr[6];
    uint8_t addr_type;
    int8_t rssi;
    uint8_t adv_len;
    uint8_t adv[31];
    uint16_t att_handle; /* value handle an EV_NOTIFY came from */
    uint8_t data_len;    /* payload length this record carries */
    uint8_t indication;  /* 1 = indication, 0 = notification */
    uint8_t data[BW_DATA_MAX];
} llgo_ble_event_t;

_Static_assert(sizeof(llgo_ble_event_t) == 188, "llgo_ble_event_t ABI drifted");
_Static_assert(__builtin_offsetof(llgo_ble_event_t, addr) == 16, "addr offset");
_Static_assert(__builtin_offsetof(llgo_ble_event_t, adv) == 25, "adv offset");
_Static_assert(__builtin_offsetof(llgo_ble_event_t, att_handle) == 56, "att_handle offset");
_Static_assert(__builtin_offsetof(llgo_ble_event_t, data_len) == 58, "data_len offset");
_Static_assert(__builtin_offsetof(llgo_ble_event_t, indication) == 59, "indication offset");
_Static_assert(__builtin_offsetof(llgo_ble_event_t, data) == 60, "data offset");

/* Discovery records: the flat shape the Go side mirrors (svcRec/chrRec in
 * ble.go). The UUID travels as a width plus 16 little-endian bytes. */
typedef struct {
    uint8_t uuid_len;
    uint8_t uuid[16];
    uint16_t start_handle;
    uint16_t end_handle;
} llgo_ble_svc_t;

typedef struct {
    uint8_t uuid_len;
    uint8_t uuid[16];
    uint8_t properties;
    uint16_t value_handle;
    uint16_t def_handle;
} llgo_ble_chr_t;

_Static_assert(sizeof(llgo_ble_svc_t) == 22, "llgo_ble_svc_t ABI drifted");
_Static_assert(__builtin_offsetof(llgo_ble_svc_t, start_handle) == 18, "svc start offset");
_Static_assert(sizeof(llgo_ble_chr_t) == 22, "llgo_ble_chr_t ABI drifted");
_Static_assert(__builtin_offsetof(llgo_ble_chr_t, properties) == 17, "chr properties offset");
_Static_assert(__builtin_offsetof(llgo_ble_chr_t, value_handle) == 18, "chr value offset");

/* The local GATT server's declaration records, the wire form
 * llgo_ble_gatts_declare passes in (mirrored by gsvcWire/gchrWire in ble.go). */
typedef struct {
    uint8_t uuid_len;
    uint8_t uuid[16];
    uint8_t _pad;
    uint16_t n_chars;
} llgo_ble_gsvc_t;

typedef struct {
    uint8_t uuid_len;
    uint8_t uuid[16];
    uint8_t props;
} llgo_ble_gchr_t;

_Static_assert(sizeof(llgo_ble_gsvc_t) == 20, "llgo_ble_gsvc_t ABI drifted");
_Static_assert(__builtin_offsetof(llgo_ble_gsvc_t, n_chars) == 18, "gsvc n_chars offset");
_Static_assert(sizeof(llgo_ble_gchr_t) == 18, "llgo_ble_gchr_t ABI drifted");
_Static_assert(__builtin_offsetof(llgo_ble_gchr_t, props) == 17, "gchr props offset");

#define BW_CTRL_SLOTS 8
#define BW_ADV_MAX 31
#define BW_GSVC_MAX 4
#define BW_GCHR_MAX 8
#define BW_SVC_MAX 16
#define BW_CHR_MAX 32
#define BW_CONNS 4
#define BW_PCONN_MAX 2

typedef struct {
    int32_t kind;
    uint32_t op_id;
    uint32_t conn_id;
    int32_t status;
    uint8_t addr[6];     /* the peer address an EV_PERIPH_CONNECT carries;
                          * zero for every other kind */
    uint8_t addr_type;
} bw_ctrl_t;

typedef struct {
    uint8_t addr[6];
    uint8_t addr_type;
    int8_t rssi;
    uint8_t len;
    uint8_t data[BW_ADV_MAX];
} bw_adv_t;

typedef struct {
    uint16_t conn_handle;
    uint16_t attr_handle;
    uint8_t indication;
    uint8_t len;
    uint8_t data[BW_DATA_MAX];
} bw_notif_t;

typedef struct {
    int32_t kind;        /* EV_CHAR_WRITE or EV_SUBSCRIBED */
    uint16_t conn_handle;
    uint16_t attr_handle;
    int32_t status;      /* EV_SUBSCRIBED: the raw CCCD value; EV_CHAR_WRITE: 0 */
    uint8_t len;
    uint8_t data[BW_DATA_MAX];
} bw_periph_t;

typedef struct {
    uint8_t uuid_len;
    uint8_t uuid[16];
    uint8_t props;
    uint8_t subs;         /* the CCCD's current value (bit0 notify, bit1 indicate) */
    uint16_t handle;      /* the value attribute handle, 0 until assigned */
    uint16_t cccd_handle; /* 0 = this characteristic has no CCCD */
    uint16_t value_len;
    uint8_t value[BW_DATA_MAX];
} bw_gchr_t;

/* The rings' indexes and overflow bookkeeping. Each index is single-writer
 * except the ctrl ring, whose backend may serialize producers with
 * BW_CTRL_LOCK. Visibility across tasks uses release/acquire stores. */
static bw_ctrl_t s_ctrl[BW_CTRL_SLOTS];
static uint32_t s_ctrl_wr, s_ctrl_rd;
static uint32_t s_ctrl_dropped;
static uint32_t s_ctrl_dropped_seen;

static bw_adv_t s_adv[BW_ADV_SLOTS];
static uint32_t s_adv_wr, s_adv_rd;
static uint32_t s_adv_dropped;
static uint32_t s_adv_dropped_seen;

static bw_notif_t s_notif[BW_NOTIF_SLOTS];
static uint32_t s_notif_wr, s_notif_rd;
static uint32_t s_notif_dropped;
static uint32_t s_notif_dropped_seen;

static bw_periph_t s_periph[BW_PERIPH_SLOTS];
static uint32_t s_periph_wr, s_periph_rd;
static uint32_t s_periph_dropped;
static uint32_t s_periph_dropped_seen;

/* Shared lifecycle and result state. */
static volatile int s_inited, s_synced;
static uint32_t s_adv_op;

static llgo_ble_svc_t s_svcs[BW_SVC_MAX];
static int32_t s_svc_n;
static uint32_t s_svc_conn;

static llgo_ble_chr_t s_chrs[BW_CHR_MAX];
static int32_t s_chr_n;
static uint32_t s_chr_conn;

static uint8_t s_read_data[BW_DATA_MAX];
static uint16_t s_read_len;

static bw_gchr_t s_gchrs[BW_GCHR_MAX];
static int32_t s_gchr_n;

#if defined(__riscv)
#define BW_MEM_BARRIER() __asm__ volatile("fence rw, rw" ::: "memory")
#else
#define BW_MEM_BARRIER() __asm__ volatile("memw" ::: "memory")
#endif

static inline void bw_publish_u32(uint32_t *p, uint32_t val) {
    BW_MEM_BARRIER();
    *(volatile uint32_t *)p = val;
}
static inline uint32_t bw_acquire_u32(const uint32_t *p) {
    uint32_t v = *(const volatile uint32_t *)p;
    BW_MEM_BARRIER();
    return v;
}
#define BW_PUBLISH(v, val) bw_publish_u32(&(v), (val))
#define BW_ACQUIRE(v)      bw_acquire_u32(&(v))

static void bw_ctrl_push_addr(int32_t kind, uint32_t op_id, uint32_t conn_id, int32_t status,
                              const uint8_t *addr, uint8_t addr_type)
{
    BW_CTRL_LOCK();
    uint32_t w = s_ctrl_wr;                      /* producer-owned */
    if ((uint32_t)(w - BW_ACQUIRE(s_ctrl_rd)) >= BW_CTRL_SLOTS) {
        *(volatile uint32_t *)&s_ctrl_dropped = s_ctrl_dropped + 1;
        BW_CTRL_UNLOCK();
        return;
    }
    s_ctrl[w & (BW_CTRL_SLOTS - 1)] = (bw_ctrl_t){ kind, op_id, conn_id, status,
                                                   {0, 0, 0, 0, 0, 0}, 0 };
    if (addr != NULL) {
        memcpy(s_ctrl[w & (BW_CTRL_SLOTS - 1)].addr, addr, 6);
        s_ctrl[w & (BW_CTRL_SLOTS - 1)].addr_type = addr_type;
    }
    BW_PUBLISH(s_ctrl_wr, w + 1);                /* release: the slot is now visible */
    BW_CTRL_UNLOCK();
}

static void bw_ctrl_push(int32_t kind, uint32_t op_id, uint32_t conn_id, int32_t status)
{
    bw_ctrl_push_addr(kind, op_id, conn_id, status, NULL, 0);
}

static void bw_adv_push(const uint8_t *addr, uint8_t addr_type, int8_t rssi,
                        const uint8_t *data, uint8_t len)
{
    uint32_t w = s_adv_wr;                       /* producer-owned */
    if ((uint32_t)(w - BW_ACQUIRE(s_adv_rd)) >= BW_ADV_SLOTS) {
        *(volatile uint32_t *)&s_adv_dropped = s_adv_dropped + 1;
        return;
    }
    if (len > BW_ADV_MAX) {
        len = BW_ADV_MAX;
    }
    bw_adv_t *slot = &s_adv[w & (BW_ADV_SLOTS - 1)];
    memcpy(slot->addr, addr, 6);
    slot->addr_type = addr_type;
    slot->rssi = rssi;
    slot->len = len;
    memcpy(slot->data, data, len);
    BW_PUBLISH(s_adv_wr, w + 1);                 /* release: the slot is now visible */
}

static void bw_periph_push(int32_t kind, uint16_t conn_handle, uint16_t attr_handle,
                           int32_t status, const uint8_t *value, uint16_t value_len)
{
    uint32_t w = s_periph_wr;                    /* producer-owned */
    if ((uint32_t)(w - BW_ACQUIRE(s_periph_rd)) >= BW_PERIPH_SLOTS) {
        *(volatile uint32_t *)&s_periph_dropped = s_periph_dropped + 1;
        return;
    }
    if (value_len > BW_DATA_MAX) {
        *(volatile uint32_t *)&s_periph_dropped = s_periph_dropped + 1;
        return;
    }
    bw_periph_t *slot = &s_periph[w & (BW_PERIPH_SLOTS - 1)];
    slot->kind = kind;
    slot->conn_handle = conn_handle;
    slot->attr_handle = attr_handle;
    slot->status = status;
    slot->len = (uint8_t)value_len;
    if (value_len > 0 && value != NULL) {
        memcpy(slot->data, value, value_len);
    }
    BW_PUBLISH(s_periph_wr, w + 1);              /* release: the slot is now visible */
}

/* Backend helpers used by the shared mailbox and wrappers. */
/* Stores a stack UUID in the record form: width plus little-endian bytes.
 * width is 2 (16-bit), 4 (32-bit) or 16 (128-bit). */
static const uint8_t bw_base_tail_le[12] = {
    0xFB, 0x34, 0x9B, 0x5F, 0x80, 0x00, 0x00, 0x80, 0x00, 0x10, 0x00, 0x00,
};

static void bw_uuid_store_parts(uint8_t *dst, uint8_t *len_out, uint8_t width,
                                uint32_t value32, const uint8_t *value128)
{
    memset(dst, 0, 16);
    switch (width) {
    case 2:
        dst[0] = (uint8_t)(value32 & 0xFF);
        dst[1] = (uint8_t)(value32 >> 8);
        *len_out = 2;
        break;
    case 4:
        memcpy(dst, bw_base_tail_le, sizeof bw_base_tail_le);
        dst[12] = (uint8_t)(value32 & 0xFF);
        dst[13] = (uint8_t)((value32 >> 8) & 0xFF);
        dst[14] = (uint8_t)((value32 >> 16) & 0xFF);
        dst[15] = (uint8_t)((value32 >> 24) & 0xFF);
        *len_out = 16;
        break;
    case 16:
        memcpy(dst, value128, 16);
        *len_out = 16;
        break;
    default:
        *len_out = 0;
        break;
    }
}

static uint32_t bw_conn_id_of(uint16_t raw);
static uint32_t bw_pconn_id_of(uint16_t raw);
static int bw_backend_own_addr(uint8_t addr[6]);

#ifndef BW_POLL_ON_CTRL
#define BW_POLL_ON_CTRL(c) do { (void)(c); } while (0)
#endif

int32_t llgo_ble_ready(void)
{
    return s_synced ? 1 : 0;
}

int32_t llgo_ble_print_version(void)
{
    uint8_t addr[6];
    int have = 0;
    if (s_synced) {
        have = bw_backend_own_addr(addr);
    }
    if (have) {
        printf("[c] ble glue: free heap %u, own address %02x:%02x:%02x:%02x:%02x:%02x\n",
               (unsigned)esp_get_free_heap_size(),
               addr[5], addr[4], addr[3], addr[2], addr[1], addr[0]);
    } else {
        printf("[c] ble glue: free heap %u, no own address (not synced)\n",
               (unsigned)esp_get_free_heap_size());
    }
    return ESP_OK;
}

uint32_t llgo_ble_now_ms(void)
{
    return (uint32_t)(esp_timer_get_time() / 1000);
}

int32_t llgo_ble_poll(llgo_ble_event_t *out)
{
    if (out == NULL) {
        return 0;
    }
    memset(out, 0, sizeof *out);

    /* The overflow report is edge-triggered on the consumer's own snapshots, so
     * the producers never clear their counters (and no RMW is needed anywhere). */
    uint32_t ctrl_d = BW_ACQUIRE(s_ctrl_dropped);
    uint32_t adv_d = BW_ACQUIRE(s_adv_dropped);
    uint32_t notif_d = BW_ACQUIRE(s_notif_dropped);
    uint32_t periph_d = BW_ACQUIRE(s_periph_dropped);
    if (ctrl_d != s_ctrl_dropped_seen || adv_d != s_adv_dropped_seen ||
        notif_d != s_notif_dropped_seen || periph_d != s_periph_dropped_seen) {
        out->kind = EV_OVERFLOW;
        out->status = (int32_t)((ctrl_d - s_ctrl_dropped_seen) +
                                (adv_d - s_adv_dropped_seen) +
                                (notif_d - s_notif_dropped_seen) +
                                (periph_d - s_periph_dropped_seen));
        s_ctrl_dropped_seen = ctrl_d;
        s_adv_dropped_seen = adv_d;
        s_notif_dropped_seen = notif_d;
        s_periph_dropped_seen = periph_d;
        return 1;
    }

    uint32_t r = s_ctrl_rd;                      /* consumer-owned */
    if (BW_ACQUIRE(s_ctrl_wr) != r) {
        bw_ctrl_t c = s_ctrl[r & (BW_CTRL_SLOTS - 1)];
        BW_PUBLISH(s_ctrl_rd, r + 1);            /* release: the slot is free again */
        out->kind = c.kind;
        out->op_id = c.op_id;
        out->conn_id = c.conn_id;
        out->status = c.status;
        BW_POLL_ON_CTRL(c);
        if (c.kind == EV_PERIPH_CONNECT) {
            memcpy(out->addr, c.addr, 6);
            out->addr_type = c.addr_type;
        }
        if (c.kind == EV_READ_DONE && c.status == 0) {
            uint16_t len = s_read_len;
            if (len > BW_DATA_MAX) {
                len = BW_DATA_MAX;
            }
            memcpy(out->data, s_read_data, len);
            out->data_len = (uint8_t)len;
        }
        return 1;
    }

    if (BW_ACQUIRE(s_periph_wr) != s_periph_rd) {
        const bw_periph_t *p = &s_periph[s_periph_rd & (BW_PERIPH_SLOTS - 1)];
        out->kind = p->kind;
        out->conn_id = bw_pconn_id_of(p->conn_handle);
        out->att_handle = p->attr_handle;
        out->status = p->status;
        out->data_len = p->len;
        memcpy(out->data, p->data, p->len);
        BW_PUBLISH(s_periph_rd, s_periph_rd + 1); /* release: the slot is free again */
        return 1;
    }

    if (BW_ACQUIRE(s_notif_wr) != s_notif_rd) {
        const bw_notif_t *n = &s_notif[s_notif_rd & (BW_NOTIF_SLOTS - 1)];
        out->kind = EV_NOTIFY;
        out->conn_id = bw_conn_id_of(n->conn_handle);
        out->att_handle = n->attr_handle;
        out->indication = n->indication;
        out->data_len = n->len;
        memcpy(out->data, n->data, n->len);
        BW_PUBLISH(s_notif_rd, s_notif_rd + 1);  /* release: the slot is free again */
        return 1;
    }

    r = s_adv_rd;                                /* consumer-owned */
    if (BW_ACQUIRE(s_adv_wr) != r) {
        bw_adv_t a = s_adv[r & (BW_ADV_SLOTS - 1)];
        BW_PUBLISH(s_adv_rd, r + 1);             /* release: the slot is free again */
        out->kind = EV_ADV;
        memcpy(out->addr, a.addr, 6);
        out->addr_type = a.addr_type;
        out->rssi = a.rssi;
        out->adv_len = a.len;
        memcpy(out->adv, a.data, a.len);
        return 1;
    }

    return 0;
}

int32_t llgo_ble_svc_count(uint32_t conn_id)
{
    return (conn_id != 0 && conn_id == s_svc_conn) ? s_svc_n : 0;
}

int32_t llgo_ble_svc_at(uint32_t conn_id, int32_t idx, llgo_ble_svc_t *out)
{
    if (out == NULL || conn_id == 0 || conn_id != s_svc_conn || idx < 0 || idx >= s_svc_n) {
        return 0;
    }
    *out = s_svcs[idx];
    return 1;
}

int32_t llgo_ble_chr_count(uint32_t conn_id)
{
    return (conn_id != 0 && conn_id == s_chr_conn) ? s_chr_n : 0;
}

int32_t llgo_ble_chr_at(uint32_t conn_id, int32_t idx, llgo_ble_chr_t *out)
{
    if (out == NULL || conn_id == 0 || conn_id != s_chr_conn || idx < 0 || idx >= s_chr_n) {
        return 0;
    }
    *out = s_chrs[idx];
    return 1;
}

int32_t llgo_ble_gatts_attr(int32_t idx, uint16_t *out)
{
    if (out == NULL || idx < 0 || idx >= s_gchr_n) {
        return 0;
    }
    *out = s_gchrs[idx].handle;
    return 1;
}

int32_t llgo_ble_backend_name(uint8_t *buf, int32_t n)
{
    static const char name[] = BW_BACKEND_NAME;
    int32_t i = 0;
    if (n <= 0) {
        return 0;
    }
    for (; name[i] != 0 && i < n - 1; i++) {
        buf[i] = (uint8_t)name[i];
    }
    return i;
}

#endif /* LLGO_BLE_GLUE_COMMON_H */
