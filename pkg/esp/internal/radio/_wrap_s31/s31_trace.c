/* WiFi start-window trace gate. The OSI call-order tracer was retired
 * together with its trace table; the start wrapper still brackets the blob
 * hand-off with gate on/off and an index counter. */
#include <stdint.h>

static int trace_gate;
static int trace_ix;
void s31_trace_gate_set(int on) { trace_gate = on; }
int s31_trace_ix_get(void) { return trace_ix; }

/* [S31-RX probe] regi2c analog-block sweep at SCAN_DONE: the same eleven
 * blocks (ids/bits from artifacts/s31-rf/jtag_ana.py) read through the
 * I2C master control registers, so the output diffs word-for-word against
 * artifacts/s31-rf/idf-ana-full.txt. The RF analog domain is the one
 * surface never yet compared in WiFi form. Native C: the readback must
 * spin volatile so the busy-wait is not optimized away. Follows the IDF
 * regi2c_impl protocol exactly: LPCON clk_i2c_mst_en set, CONF1 enable
 * write, busy-wait idle, issue, busy-wait done, sample DATA. */
extern int ets_printf(const char *, ...);

#define ANA_CTRL(n)   (*(volatile uint32_t *)(0x2010f800u + (n) * 4u))
#define ANA_CONF1     (*(volatile uint32_t *)0x2010f81cu)
#define ANA_CONF2     (*(volatile uint32_t *)0x2010f820u)
#define RTC_BUSY      (1u << 25)
#define RTC_DATA_OFST 16

void s31_ana_dump(void) {
    static const struct { const char *name; unsigned sid; unsigned bit; } blk[] = {
        {"bb", 0x67, 0}, {"txrf", 0x6b, 1}, {"sdm", 0x63, 2}, {"rfpll", 0x62, 3},
        {"bias", 0x6a, 4}, {"bbpll", 0x66, 5}, {"ulp", 0x61, 6}, {"perif", 0x69, 9},
        {"cpll", 0x0a, 11}, {"mpll", 0x0b, 12}, {"digreg", 0x6d, 13},
    };
    /* IDF keeps LPCON.clk_conf.clk_i2c_mst_en asserted for the whole
     * access (regi2c_ctrl_ll_master_enable_clock) - LPCON+0x14 bit2. */
    volatile uint32_t *lpclk = (volatile uint32_t *)0x2010f014u;
    *lpclk |= (1u << 2);
    ets_printf("[ana] lpcon_clk_conf=%08x\n", *lpclk);
    for (unsigned b = 0; b < sizeof(blk) / sizeof(blk[0]); b++) {
        unsigned mask = 1u << blk[b].bit;
        /* enable_block(): sel 0 when the CONF2 sel bit is set, else 1. */
        unsigned n = (ANA_CONF2 & (mask << 4)) ? 0u : 1u;
        ANA_CONF1 = ~((mask << 2) & 0xffffffu);
        ets_printf("[ana] %s:", blk[b].name);
        for (unsigned addr = 0; addr < 16; addr++) {
            uint32_t guard = 0;
            while ((ANA_CTRL(n) & RTC_BUSY) && ++guard < 100000u) {
            }
            ANA_CTRL(n) = blk[b].sid | (addr << 8);
            guard = 0;
            while ((ANA_CTRL(n) & RTC_BUSY) && ++guard < 100000u) {
            }
            ets_printf(" %02x", (unsigned)((ANA_CTRL(n) >> RTC_DATA_OFST) & 0xffu));
        }
        ets_printf("\n");
    }
}

/* [S31-RX probe] descriptor-ring domain dump at SCAN_DONE: every
 * _malloc_internal result (the ROM derives RX descriptor buffers from
 * these), plus a sweep of the first 1 KiB of the MAC window for any
 * word carrying a PSRAM address - whether the blob ever hands a
 * 0x50xxxxxx pointer to the MAC hardware. */
void s31_miring_dump(void) {
    extern volatile uint32_t llgo_osal_mi_ring_n;
    extern volatile uint32_t llgo_osal_mi_ring[64][3];
    extern volatile uint32_t llgo_osal_alloc_ring_n;
    extern volatile uint32_t llgo_osal_alloc_ring[64][3];
    unsigned n = llgo_osal_mi_ring_n;
    if (n > 64) n = 64;
    ets_printf("[mir] n=%u\n", n);
    for (unsigned i = 0; i < n; i++) {
        ets_printf("[mir] %u ra=%08x size=%u ret=%08x\n",
            i, llgo_osal_mi_ring[i][0], llgo_osal_mi_ring[i][1], llgo_osal_mi_ring[i][2]);
    }
    volatile uint32_t *mac = (volatile uint32_t *)0x20104000u;
    ets_printf("[mac50] scan:");
    unsigned found = 0;
    for (unsigned off = 0; off < 0x400u; off += 4) {
        uint32_t v = mac[off / 4u];
        if ((v & 0xff000000u) == 0x50000000u) {
            ets_printf(" +%03x=%08x", off, v);
            found++;
        }
    }
    ets_printf(" found=%u\n", found);
    /* also: where did the alloc-ring's biggest buffers land (RX pools) */
    unsigned m = llgo_osal_alloc_ring_n;
    if (m > 64) m = 64;
    for (unsigned i = 0; i < m; i++) {
        if (llgo_osal_alloc_ring[i][1] >= 1024u) {
            ets_printf("[big] %u size=%u ptr=%08x\n",
                i, llgo_osal_alloc_ring[i][1], llgo_osal_alloc_ring[i][2]);
        }
    }
}
