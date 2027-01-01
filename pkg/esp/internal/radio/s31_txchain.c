//go:build llgo && baremetal && esp32s31

#if defined(__riscv) && defined(ESPRADIO_S31)
/* ---- tx-chain census: count the pp TX-path entries ----
 *
 * The auth frame arms the state machine but never reaches
 * lmacSetTxFrame (tbl[58] thunk stayed at zero across 12+ auth
 * windows). This hook set counts the pp TX chain entries so the death
 * point narrows: ppProcessTxQ (the queue service), ppMapTxQueue
 * (frame -> descriptor mapping), ppSelectTxFormat, ppTxPkt (submit)
 * and the lmac family trampolines. Cumulative counters print per
 * direct-connect attempt; the delta across an attempt is the verdict.
 */
#define TXCHAIN_MAX 8
extern int ets_printf(const char *fmt, ...);

static volatile uint32_t s_chain_cnt[TXCHAIN_MAX];
static volatile uint32_t s_chain_ret[TXCHAIN_MAX];
static uint32_t s_chain_orig[TXCHAIN_MAX];
static volatile uint32_t s_chain_installed;

#define CHAIN_THUNK(n)                                                  \
    static uint32_t chain_thunk##n(uint32_t a, uint32_t b, uint32_t c,  \
                                   uint32_t d, uint32_t e, uint32_t f,  \
                                   uint32_t g, uint32_t h) {            \
        s_chain_cnt[n]++;                                               \
        uint32_t r = ((uint32_t (*)(uint32_t, uint32_t, uint32_t,       \
                                   uint32_t, uint32_t, uint32_t,        \
                                   uint32_t, uint32_t))s_chain_orig[n]) \
            (a, b, c, d, e, f, g, h);                                   \
        s_chain_ret[n] = r;                                             \
        return r;                                                       \
    }
CHAIN_THUNK(0)
CHAIN_THUNK(1)
CHAIN_THUNK(2)
CHAIN_THUNK(3)
CHAIN_THUNK(4)
CHAIN_THUNK(5)
CHAIN_THUNK(6)
CHAIN_THUNK(7)

static const uint32_t s_chain_targets[TXCHAIN_MAX] = {
    0x2f800f8cu, /* ppProcessTxQ */
    0x2f800f80u, /* ppMapTxQueue */
    0x2f801014u, /* ppSelectTxFormat */
    0x2f800fc4u, /* ppTxPkt */
    0x2f800de8u, /* __call_lmacSetTxFrame */
    0x2f800df0u, /* __call_lmacTxFrame */
    0x2f800f60u, /* ppCalTxAMPDULength */
    0x2f800f9cu, /* ppResortTxAMPDU */
};

int32_t llgo_txchain_hook(void) {
    uint32_t tbl = *(volatile uint32_t *)(uintptr_t)0x2f07ff48u;
    if (tbl < 0x2f000000u || tbl >= 0x2f080000u) return -1;
    if (s_chain_installed) return 0;
    static const void *thunks[TXCHAIN_MAX] = {
        (const void *)chain_thunk0, (const void *)chain_thunk1,
        (const void *)chain_thunk2, (const void *)chain_thunk3,
        (const void *)chain_thunk4, (const void *)chain_thunk5,
        (const void *)chain_thunk6, (const void *)chain_thunk7,
    };
    int32_t found = 0;
    for (uint32_t n = 0; n < TXCHAIN_MAX; n++) {
        for (uint32_t i = 0; i < 400u; i++) {
            volatile uint32_t *cell =
                (volatile uint32_t *)(uintptr_t)(tbl + i * 4u);
            if (*cell == s_chain_targets[n]) {
                s_chain_orig[n] = *cell;
                *cell = (uint32_t)(uintptr_t)thunks[n];
                ets_printf("[txch] tbl[%u]=%08x -> thunk%u\n",
                           (unsigned)i, (unsigned)s_chain_orig[n], (unsigned)n);
                found++;
                break;
            }
        }
    }
    if (found) s_chain_installed = 1;
    else ets_printf("[txch] no targets found\n");
    return found;
}

void llgo_txchain_report(void) {
    for (uint32_t n = 0; n < TXCHAIN_MAX; n++) {
        ets_printf("[txch] %u cnt=%u ret=%08x\n", (unsigned)n,
                   (unsigned)s_chain_cnt[n], (unsigned)s_chain_ret[n]);
    }
}

/* ---- flash-side auth submission wrappers (link-time --wrap) ----
 *
 * The STA mgmt submission is flash code the runtime cannot patch:
 * new_state(3) -> ieee80211_send_mgmt -> auth_construct ->
 * getmgtframe -> ic_tx_pkt. Counting each stage separates "the state
 * machine never dispatched the send" from "the frame allocation
 * failed" from "the frame was submitted and the pp world ate it". */
static volatile uint32_t s_mgmt_cnt;
static volatile uint32_t s_mgmt_type;
static volatile uint32_t s_mgtf_cnt;
static volatile uint32_t s_mgtf_null;
static volatile uint32_t s_txpkt_cnt;
static volatile uint32_t s_authc_cnt;
static volatile uint32_t s_authc_ret;

extern uint32_t __real_ieee80211_getmgtframe(uint32_t, uint32_t, uint32_t);
uint32_t __wrap_ieee80211_getmgtframe(uint32_t a, uint32_t b, uint32_t c) {
    s_mgtf_cnt++;
    uint32_t r = __real_ieee80211_getmgtframe(a, b, c);
    if (!r) s_mgtf_null++;
    return r;
}

extern uint32_t __real_ieee80211_send_mgmt(uint32_t, uint32_t, uint32_t,
                                           uint32_t, uint32_t, uint32_t,
                                           uint32_t, uint32_t);
uint32_t __wrap_ieee80211_send_mgmt(uint32_t a, uint32_t b, uint32_t c,
                                    uint32_t d, uint32_t e, uint32_t f,
                                    uint32_t g, uint32_t h) {
    s_mgmt_cnt++;
    s_mgmt_type = b;
    return __real_ieee80211_send_mgmt(a, b, c, d, e, f, g, h);
}

extern uint32_t __real_ic_tx_pkt(uint32_t, uint32_t, uint32_t, uint32_t,
                                 uint32_t, uint32_t, uint32_t, uint32_t);
uint32_t __wrap_ic_tx_pkt(uint32_t a, uint32_t b, uint32_t c, uint32_t d,
                          uint32_t e, uint32_t f, uint32_t g, uint32_t h) {
    s_txpkt_cnt++;
    return __real_ic_tx_pkt(a, b, c, d, e, f, g, h);
}

extern uint32_t __real_ieee80211_auth_construct(uint32_t, uint32_t, uint32_t,
                                                uint32_t, uint32_t, uint32_t,
                                                uint32_t, uint32_t);
uint32_t __wrap_ieee80211_auth_construct(uint32_t a, uint32_t b, uint32_t c,
                                         uint32_t d, uint32_t e, uint32_t f,
                                         uint32_t g, uint32_t h) {
    s_authc_cnt++;
    uint32_t r = __real_ieee80211_auth_construct(a, b, c, d, e, f, g, h);
    s_authc_ret = r;
    return r;
}

void llgo_authpath_report(void) {
    ets_printf("[authp] mgmt=%u(type=%u) authc=%u(ret=%08x) mgtf=%u(null=%u) txpkt=%u\n",
               (unsigned)s_mgmt_cnt, (unsigned)s_mgmt_type,
               (unsigned)s_authc_cnt, (unsigned)s_authc_ret,
               (unsigned)s_mgtf_cnt, (unsigned)s_mgtf_null,
               (unsigned)s_txpkt_cnt);
}

#endif
