#!/usr/bin/env python3
"""Plant the profile canary tripwire in the bluedroid profile sources.

In-place, idempotent patch of btc_av.c and btc_spp.c (the same pattern as
patch_fixed_queue_xlock.py): every profile's static control block gets a
container with A5-filled guard zones before and after it, a dump helper,
and a 30 s periodic osi alarm that reports any guard-word corruption from
the BTC task. The zones turn silent profile-state loss (an out-of-section
PSRAM sweep, an errant DMA, a future layout regression) into an immediate
console verdict naming the side and the offending word.

Idempotence: each patch pair carries a marker string; an applied pair is
skipped, a missing anchor fails the bake loudly.
"""

import sys

MARKER = "LLGO canary tripwire"

AV_GUARD = """/* [LLGO canary tripwire] guard zones around the static AV control
 * block, checked by a 30 s osi alarm from the BTC task and by
 * llgo_av_canary_dump() at connect time. A zeroed sm_handle with no
 * deinit event once meant the whole block had been swept (the PSRAM
 * heap used to claim the linker-reserved section this block lives in);
 * the zones turn any recurrence into a console verdict naming the side
 * and the offending word. */
static struct {
    volatile uint32_t pre[16];
    btc_av_cb_t cb;
    volatile uint32_t post[16];
} llgo_av_guard;
#define btc_av_cb llgo_av_guard.cb
extern int ets_printf(const char *, ...);

static void llgo_av_canary_fill(void)
{
    int i;
    for (i = 0; i < 16; i++) {
        llgo_av_guard.pre[i] = 0xA5A5A5A5;
        llgo_av_guard.post[i] = 0xA5A5A5A5;
    }
}

static void llgo_av_canary_alarm_cb(void *arg)
{
    int prebad = 0, postbad = 0, i;
    (void)arg;
    for (i = 0; i < 16; i++) {
        if (llgo_av_guard.pre[i] != 0xA5A5A5A5) prebad++;
        if (llgo_av_guard.post[i] != 0xA5A5A5A5) postbad++;
    }
    if (prebad == 0 && postbad == 0) {
        return;
    }
    ets_printf("[CANARY-AV] VIOLATION pre=%d post=%d\\n", prebad, postbad);
    for (i = 0; i < 16; i++) {
        if (llgo_av_guard.pre[i] != 0xA5A5A5A5)
            ets_printf("[CANARY-AV] pre[%d]=0x%08x\\n", i, llgo_av_guard.pre[i]);
        if (llgo_av_guard.post[i] != 0xA5A5A5A5)
            ets_printf("[CANARY-AV] post[%d]=0x%08x\\n", i, llgo_av_guard.post[i]);
    }
}

void llgo_av_canary_dump(void)
{
    int prebad = 0, postbad = 0, i;
    for (i = 0; i < 16; i++) {
        if (llgo_av_guard.pre[i] != 0xA5A5A5A5) prebad++;
        if (llgo_av_guard.post[i] != 0xA5A5A5A5) postbad++;
    }
    ets_printf("[CANARY-AV] sm=%p prebad=%d postbad=%d\\n",
               btc_av_cb.sm_handle, prebad, postbad);
    for (i = 0; i < 16; i++) {
        if (llgo_av_guard.pre[i] != 0xA5A5A5A5)
            ets_printf("[CANARY-AV] pre[%d]=0x%08x\\n", i, llgo_av_guard.pre[i]);
        if (llgo_av_guard.post[i] != 0xA5A5A5A5)
            ets_printf("[CANARY-AV] post[%d]=0x%08x\\n", i, llgo_av_guard.post[i]);
    }
}
#else"""

AV_INIT = """static bt_status_t btc_av_init(int service_id)
{
    llgo_av_canary_fill();
    ets_printf("[CANARY-AV] filled, cb at %p size 0x%x\\n",
               (void *)&llgo_av_guard.cb, (unsigned)sizeof(btc_av_cb_t));
    {
        static osi_alarm_t *llgo_canary_alarm;
        if (llgo_canary_alarm == NULL) {
            llgo_canary_alarm = osi_alarm_new("canaryav",
                                              llgo_av_canary_alarm_cb, NULL, 30000);
        }
        if (llgo_canary_alarm != NULL) {
            osi_alarm_set_periodic(llgo_canary_alarm, 30000);
        }
    }

#if A2D_DYNAMIC_MEMORY == TRUE"""

AV_CONNECT = """static bt_status_t btc_a2d_src_connect(bt_bdaddr_t *remote_bda)
{
    BTC_TRACE_DEBUG("%s\\n", __FUNCTION__);
    llgo_av_canary_dump();
    CHECK_BTAV_INIT();"""

SPP_GUARD = """/* [LLGO canary tripwire] see btc_av.c's llgo_av_guard: guard zones
 * around the SPP parameter block, alarm-checked every 30 s. */
static struct {
    volatile uint32_t pre[16];
    spp_local_param_t param;
    volatile uint32_t post[16];
} llgo_spp_guard;
#define spp_local_param llgo_spp_guard.param
extern int ets_printf(const char *, ...);

static void llgo_spp_canary_fill(void)
{
    int i;
    for (i = 0; i < 16; i++) {
        llgo_spp_guard.pre[i] = 0xA5A5A5A5;
        llgo_spp_guard.post[i] = 0xA5A5A5A5;
    }
}

static void llgo_spp_canary_alarm_cb(void *arg)
{
    int prebad = 0, postbad = 0, i;
    (void)arg;
    for (i = 0; i < 16; i++) {
        if (llgo_spp_guard.pre[i] != 0xA5A5A5A5) prebad++;
        if (llgo_spp_guard.post[i] != 0xA5A5A5A5) postbad++;
    }
    if (prebad == 0 && postbad == 0) {
        return;
    }
    ets_printf("[CANARY-SPP] VIOLATION pre=%d post=%d\\n", prebad, postbad);
    for (i = 0; i < 16; i++) {
        if (llgo_spp_guard.pre[i] != 0xA5A5A5A5)
            ets_printf("[CANARY-SPP] pre[%d]=0x%08x\\n", i, llgo_spp_guard.pre[i]);
        if (llgo_spp_guard.post[i] != 0xA5A5A5A5)
            ets_printf("[CANARY-SPP] post[%d]=0x%08x\\n", i, llgo_spp_guard.post[i]);
    }
}

void llgo_spp_canary_dump(void)
{
    int prebad = 0, postbad = 0, i;
    for (i = 0; i < 16; i++) {
        if (llgo_spp_guard.pre[i] != 0xA5A5A5A5) prebad++;
        if (llgo_spp_guard.post[i] != 0xA5A5A5A5) postbad++;
    }
    ets_printf("[CANARY-SPP] mutex=%p prebad=%d postbad=%d\\n",
               llgo_spp_guard.param.spp_slot_mutex, prebad, postbad);
    for (i = 0; i < 16; i++) {
        if (llgo_spp_guard.pre[i] != 0xA5A5A5A5)
            ets_printf("[CANARY-SPP] pre[%d]=0x%08x\\n", i, llgo_spp_guard.pre[i]);
        if (llgo_spp_guard.post[i] != 0xA5A5A5A5)
            ets_printf("[CANARY-SPP] post[%d]=0x%08x\\n", i, llgo_spp_guard.post[i]);
    }
}"""

SPP_INIT = """static void btc_spp_init(btc_spp_args_t *arg)
{
    llgo_spp_canary_fill();
    {
        static osi_alarm_t *llgo_spp_canary_alarm;
        if (llgo_spp_canary_alarm == NULL) {
            llgo_spp_canary_alarm = osi_alarm_new("canaryspp",
                                                  llgo_spp_canary_alarm_cb, NULL, 30000);
        }
        if (llgo_spp_canary_alarm != NULL) {
            osi_alarm_set_periodic(llgo_spp_canary_alarm, 30000);
        }
    }
    esp_spp_status_t ret = ESP_SPP_SUCCESS;
    do {"""

SPP_CONNECT = """        if (!is_spp_init()) {
            llgo_spp_canary_dump();
            BTC_TRACE_ERROR("%s SPP have not been init\\n", __func__);"""


def patch(path, pairs):
    src = open(path).read()
    for marker, anchor, replacement in pairs:
        if MARKER in src and marker in src:
            continue  # this pair already applied
        if src.count(anchor) != 1:
            sys.exit(f"error: {path}: anchor not unique/found: {anchor[:60]!r}")
        src = src.replace(anchor, replacement, 1)
    open(path, "w").write(src)


def main():
    av = sys.argv[1]
    spp = sys.argv[2]

    av_pairs = [
        ("llgo_av_guard", """#if A2D_DYNAMIC_MEMORY == FALSE
static btc_av_cb_t btc_av_cb = {0};
#else""", """#if A2D_DYNAMIC_MEMORY == FALSE
""" + AV_GUARD),
        ("llgo_canary_alarm", """static bt_status_t btc_av_init(int service_id)
{

#if A2D_DYNAMIC_MEMORY == TRUE""", AV_INIT),
        ("llgo_av_canary_dump();", """static bt_status_t btc_a2d_src_connect(bt_bdaddr_t *remote_bda)
{
    BTC_TRACE_DEBUG("%s\\n", __FUNCTION__);
    CHECK_BTAV_INIT();""", AV_CONNECT),
    ]
    spp_pairs = [
        ("llgo_spp_guard", """static spp_local_param_t spp_local_param;""", SPP_GUARD),
        ("llgo_spp_canary_alarm", """static void btc_spp_init(btc_spp_args_t *arg)
{
    esp_spp_status_t ret = ESP_SPP_SUCCESS;
    do {""", SPP_INIT),
        ("llgo_spp_canary_dump();", """static void btc_spp_connect(btc_spp_args_t *arg)
{
    esp_spp_status_t ret = ESP_SPP_SUCCESS;
    do {
        if (!is_spp_init()) {
            BTC_TRACE_ERROR("%s SPP have not been init\\n", __func__);""", """static void btc_spp_connect(btc_spp_args_t *arg)
{
    esp_spp_status_t ret = ESP_SPP_SUCCESS;
    do {
        if (!is_spp_init()) {
            llgo_spp_canary_dump();
            BTC_TRACE_ERROR("%s SPP have not been init\\n", __func__);"""),
    ]
    patch(av, av_pairs)
    patch(spp, spp_pairs)
    print("canary tripwire applied to", av, "and", spp)


if __name__ == "__main__":
    main()
