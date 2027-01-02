//go:build llgo && baremetal && esp32s31

/* Minimal RISC-V CLIC interrupt framework for the S31 WiFi OSAL.
 *
 * The closed-source WiFi stack installs its own interrupts:
 *
 *   ic_set_interrupt_handler()   _set_intr(cpu, 120/122, num=1, prio=1)
 *                                _set_isr(1, wDev_ProcessFiq, NULL)
 *                                _ints_on(0b10)
 *   ic_bb_check_noise_init()     _set_isr(9, bb_intr_handl, NULL)
 *                                _ints_on(0x200)
 *
 * (offsets/source ids verified in the P0 survey, SYMBOLS.md section 5.1).
 * This file provides just enough interrupt machinery for that to work on the
 * llgo baremetal runtime:
 *
 *   - an mtvec (direct mode) trap entry that saves the caller-saved integer
 *     registers, dispatches pending CLIC interrupts to the registered
 *     handler, and chains every exception to the trap handler that was
 *     installed at boot (targets/device/esp/esp32s31.c's chained exit trap,
 *     so Go's EBREAK exits keep working);
 *   - source -> CPU-int routing through the interrupt matrix;
 *   - per-interrupt CLIC enable/priority/trigger programming;
 *   - mintthresh-based interrupt masking for the OSAL critical sections.
 *
 * ISR safety rules for everything reachable from the trap entry:
 *   - integer registers only. Our OSAL C is compiled -march=rv32imc_zicsr,
 *     so it never touches the FPU; the blob's own MAC/BB ISR bodies were
 *     verified FP-free (P0 survey, SYMBOLS.md 6.2), and the ABI keeps
 *     callee-saved registers live across our dispatch. So no FP state needs
 *     saving even though the blob is an ilp32f build.
 *   - no scheduler access, no allocation, no blocking. The only bridge into
 *     the Go world is the ISR staging rings (see osi_osal.c): queue items
 *     staged from ISR context are drained by the task-side queue_recv, which
 *     parks in bounded slices so a pure ISR post still wakes the consumer
 *     within ~1 ms.
 *
 * Register constants below are transcribed from the pinned IDF (ad20ded62a2):
 *   - CLIC per-interrupt control word: soc/clic_reg.h (NLBITS=3, ctrl base
 *     0x10801000, CTL[31:24] / IE[8] / IP[0] / SHV[16] / TRIG[18:17]),
 *   - CLIC global: DR_REG_CLIC_BASE=0x10800000,
 *   - interrupt matrix: DR_REG_INTR0_BASE=0x20585000, route entry
 *     *(base + 4*source) holds the target CPU interrupt in bits [5:0],
 *   - external interrupts sit at CLIC lines 16..47 (CLIC_EXT_INTR_NUM_OFFSET
 *     = 16; the blob's _set_intr numbers are 0-based CPU interrupts),
 *   - CSRs: mtvt=0x307, mintthresh=0x347, mintstatus=0xFB1 (standard CLIC
 *     layout per csr_clic.h INTTHRESH_STANDARD).
 */

#include <stdint.h>
#include <string.h>
#include <stdio.h>
#include <unistd.h>
#include <stddef.h>
#include <stdbool.h>

#define OSAL_CLIC_CTRL_BASE   0x10801000u

/* S31 interrupt routing goes through the ROM's intr_matrix_set (the chip's
 * matrix layout is ROM-private); no local register base is needed. */
extern void intr_matrix_set(int cpu_no, uint32_t model_num, uint32_t intr_num);
extern void esprv_intc_int_set_priority(uint32_t intr_num, uint32_t prio);
extern void esprv_intc_int_set_type(uint32_t intr_num, uint32_t type);
extern void esprv_intc_int_enable(uint32_t mask);
extern void esprv_intc_int_disable(uint32_t mask);
extern void intr_handler_set(uint32_t int_num, void *fn, void *arg);
/* The ROM's common interrupt entry (dispatches the intr_handler_set table).
 * The ROM keeps it at a fixed address; its linker script exports no name,
 * so pin the address (esp32s31.rom ELF symbol _interrupt_handler). */
#define LLGO_ROM_INTERRUPT_HANDLER 0x2f80185cu
/* S31 CLIC mapping (verified against the ROM's intr_matrix_set and
 * esprv_intc_int_enable disassembly): peripheral source src routed to CPU
 * int num lands on CLIC line num+0x10 (matrix word 0x20585000+4*src holds
 * num+0x10), esprv_intc_int_enable(mask) toggles the IE byte of CLIC line
 * n+0x10 for each mask bit n, and the trap's mcause carries the CLIC line
 * number. Handlers are indexed by line-OSAL_INT_OFFSET (the blob's num). */
#define OSAL_INT_OFFSET       16u
#define OSAL_INT_COUNT        32u /* routable CPU interrupt lines */

#define OSAL_REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

/* mintthresh/mintstatus access (standard CLIC CSRs). */
static inline uint32_t osal_rd_mintthresh(void) {
    uint32_t v;
    __asm__ volatile ("csrr %0, 0x347" : "=r"(v));
    return v;
}
static inline void osal_wr_mintthresh(uint32_t v) {
    __asm__ volatile ("csrw 0x347, %0" :: "r"(v));
}
static inline uint32_t osal_rd_mintstatus(void) {
    uint32_t v;
    __asm__ volatile ("csrr %0, 0xfb1" : "=r"(v));
    return v;
}

/* Interrupt level to CLIC threshold value (NLBITS=3: level in bits [7:5],
 * the low 5 bits are constant-1). Matches the ROM's
 * esprv_intc_int_set_threshold exactly (level<<5 | 0x1f); writing anything
 * else in the low bits leaves the line-level comparison inconsistent with
 * the vendor setup (observed as IP-pending lines never trapping). */
static inline uint32_t osal_thresh_byte(uint32_t level) {
    return (level << 5) | 0x1fu;
}

/* Level used by the OSAL critical section (RVHAL_EXCM_LEVEL-1 = 3): blocks
 * everything the WiFi stack can raise (both of its ints sit at priority 1).
 */
#define OSAL_CRIT_THRESH osal_thresh_byte(3)
/* Blocks everything (used inside the trap entry). */
#define OSAL_ALL_THRESH 0xffu

/* ---- handler table ---- */

typedef void (*osal_isr_fn)(void *arg);

typedef struct {
    osal_isr_fn fn;
    void *arg;
} osal_isr_entry_t;

static osal_isr_entry_t s_osal_handlers[OSAL_INT_COUNT];

/* The trap handler that was in mtvec when the OSAL initialized (the device
 * C boot trap, which chains further to the ROM). Exceptions re-enter it with
 * the original register state.
 */
/* Non-static: the naked entry's `la` targets it, and the integrated
 * assembler resolves global symbols more predictably than file-static ones
 * across the LTO boundary. */
uint32_t llgo_osal_prev_mtvec;
static bool s_osal_intr_ready;

/* Interrupt nesting depth: nonzero from trap entry until mret. The OSI
 * _is_from_isr reads this through llgo_osal_is_from_isr_context.
 */
volatile uint32_t llgo_osal_isr_nest;
uint32_t llgo_osal_isr_nest_get(void) { return llgo_osal_isr_nest; }

/* Drop one ISR-nest level on the NULL-call resume path. The naked trap
 * entry increments llgo_osal_isr_nest around every registered handler body
 * (llgo_osal_trap_dispatch); when that body faults on a NULL callback, the
 * resume path mret-straight out of the nested trap and the dispatch C frame
 * never returns - without this the nest stays elevated forever and every
 * IS_ISR() branch in the OSAL takes the zero-timeout path (blob tasks then
 * poll their queues hot and starve the scheduler). */
void llgo_osal_isr_nest_leave(void) {
    if (llgo_osal_isr_nest != 0u) {
        llgo_osal_isr_nest--;
    }
}

/* Trap counters for the stall forensics: total interrupt-trap entries, the
 * most recent mcause, and a small ring of the last 8 causes. Pure counters,
 * no printing (trap-safe). */
volatile uint32_t llgo_osal_trap_count;

extern volatile uint32_t llgo_osal_trap_count;
extern volatile uint32_t llgo_osal_trap_last_cause;
extern volatile uint32_t llgo_osal_yield_from_isr_count;
extern volatile uint32_t llgo_osal_isr_pc[];
extern volatile uint32_t llgo_osal_isr_pc_n;

uint32_t llgo_osal_trap_count_get(void) { return llgo_osal_trap_count; }

/* Per-CPU-line interrupt hit counts, indexed like the num passed to
 * llgo_osal_set_intr(). The total trap count cannot tell "the peripheral
 * never asserts" from "the line fires but its handler is a no-op"; these
 * separate the two (used by the BT interrupt-delivery probes). */
volatile uint32_t llgo_osal_line_hits[OSAL_INT_COUNT];
uint32_t llgo_osal_line_hits_get(uint32_t line) {
    return line < OSAL_INT_COUNT ? llgo_osal_line_hits[line] : 0u;
}
uint32_t llgo_osal_trap_last_get(void) { return llgo_osal_trap_last_cause; }
uint32_t llgo_osal_isr_yield_get(void) { return llgo_osal_yield_from_isr_count; }
uint32_t llgo_osal_isr_pc_last_get(void) { return llgo_osal_isr_pc_n ? llgo_osal_isr_pc[(llgo_osal_isr_pc_n - 1) % 8] : 0; }
volatile uint32_t llgo_osal_trap_last_cause;
volatile uint32_t llgo_osal_trap_ring[8];
volatile uint32_t llgo_osal_trap_ring_idx;

/* Critical-section accounting (plain increments: readable from any context). */
volatile uint32_t llgo_osal_crit_in;
volatile uint32_t llgo_osal_crit_out;

/* mtvec slot table (defined near the intc wrappers, used from intr_init). */
static void osal_mtvec_table_init(void);
static void osal_mtvec_pin(void);
void mtvt2_fill_inplace(void);

/* Yield requests made from ISR context (_task_yield_from_isr). The
 * cooperative runtime has no preemption to act on - the woken task wakes via
 * its bounded park - so this is a counter for observability, mirroring
 * espradio's yield-traffic accounting.
 */
volatile uint32_t llgo_osal_yield_from_isr_count;

/* Last-interrupt PCs: which code the wifi ISR interrupts. The fiber swap
 * window (llgoFiberSwap) is the prime suspect for the resume-to-zero
 * corruption, so the ring makes it visible whether interrupts land inside
 * it right before the fault. */
#define ISR_PC_N 8
volatile uint32_t llgo_osal_isr_pc[ISR_PC_N];
volatile uint32_t llgo_osal_isr_pc_n;
void llgo_osal_isr_note(uint32_t pc) {
    llgo_osal_isr_pc[llgo_osal_isr_pc_n % ISR_PC_N] = pc;
    llgo_osal_isr_pc_n++;
}

int32_t llgo_osal_is_from_isr_context(void) {
    return llgo_osal_isr_nest != 0;
}

/* The C dispatcher: called from the naked entry with all caller-saved
 * integer registers saved on the trap stack. Returns the trap disposition.
 * Never returns into Go code; the handler table holds C functions only.
 */
/* Stack dump for the NULL-call exception path: ra lives at 0(sp) at trap
 * time, caller frames above it. Print every word in the IROM window so the
 * console shows plausible return addresses. */
/* Primary-exception report: printed before chaining to the boot trap so a
 * nested fault inside the chained handler cannot eat the evidence. */
__attribute__((used)) void llgo_osal_exc_report(uintptr_t sp) {
    static const char hex[] = "0123456789abcdef";
    uint32_t mcause, mepc, mtval, mtvec;
    __asm__ volatile("csrr %0, mcause" : "=r"(mcause));
    __asm__ volatile("csrr %0, mepc" : "=r"(mepc));
    __asm__ volatile("csrr %0, mtval" : "=r"(mtval));
    __asm__ volatile("csrr %0, mtvec" : "=r"(mtvec));
    /* The runtime's early writer is the only trap-safe console path (no
     * newlib FILE, no locks): printf-family in trap context would take the
     * stdio retarget lock the interrupted task may already hold. */
    extern void llgo_early_write(const char *s, uint32_t n);
    char b[80];
    int i = 0;
    const char *pfx = "wifi-raw: exc mcause=";
    while (pfx[i]) { b[i] = pfx[i]; i++; }
    for (int f = 0; f < 4; f++) {
        uint32_t v = (f == 0) ? mcause : (f == 1) ? mepc : (f == 2) ? mtval : mtvec;
        b[i++] = ' ';
        for (int d = 7; d >= 0; d--) {
            b[i++] = hex[(v >> (4 * d)) & 0xf];
        }
    }
    b[i++] = '\n';
    llgo_early_write(b, (uint32_t)i);
    /* llgo_early_write fills the USB-Serial/JTAG ep1 FIFO but never sets
     * wr_done (the flush lives in the runtime console path, which trap
     * context cannot take). A sub-64-byte report therefore sits in the
     * FIFO forever and never reaches the host - every fault looked
     * silent. Flush explicitly. */
    *(volatile uint32_t *)0x20391004u = 1u;
    /* Breakpoint (cause 3) is the semihosting exit chain - let it through.
     * Every other fault hangs here: chaining produced a second fault inside
     * the chained handler, which reset the chip and destroyed the evidence. */
    if ((mcause & 0x7fffffffu) != 3u) {
        for (;;) {
        }
    }
}

/* Stack frames handed to llgo_osal_exc_report_full. Three RISC-V entries
 * pass their saved frame here and each saves a different register set at
 * different word slots, so the reporter walks a per-entry table instead of
 * a fixed name list: the fixed list mis-named the 16-word direct trap frame
 * (its first word is ra, not sp0) and read past it into the interrupted
 * stack, printing stack words as s0..t6. Keep these tables in lockstep
 * with the entry asm below. */
#define OSAL_EXC_FRAME_TRAP 0u /* llgo_osal_trap_entry: [ra,a0..a7,t0..t6] */
#define OSAL_EXC_FRAME_PORT 1u /* llgo_osal_isr_port_entry: 0x90 bytes */
#define OSAL_EXC_FRAME_EXC  2u /* llgo_osal_exc_entry: sp0 first, 30 words */

typedef struct {
    const char *name;
    uint8_t word;
} osal_exc_reg_t;

static const osal_exc_reg_t s_exc_regs_trap[] = {
    {"ra", 0}, {"a0", 1}, {"a1", 2}, {"a2", 3}, {"a3", 4}, {"a4", 5},
    {"a5", 6}, {"a6", 7}, {"a7", 8}, {"t0", 9}, {"t1", 10}, {"t2", 11},
    {"t3", 12}, {"t4", 13}, {"t5", 14}, {"t6", 15},
};

/* The port entry saves all of x1-x31: word 0 is padding, the interrupted
 * sp sits at word 2, mepc/mstatus at 0x80/0x84. */
static const osal_exc_reg_t s_exc_regs_port[] = {
    {"ra", 1}, {"sp0", 2}, {"gp", 3}, {"tp", 4},
    {"t0", 5}, {"t1", 6}, {"t2", 7}, {"s0", 8}, {"s1", 9},
    {"a0", 10}, {"a1", 11}, {"a2", 12}, {"a3", 13}, {"a4", 14},
    {"a5", 15}, {"a6", 16}, {"a7", 17},
    {"s2", 18}, {"s3", 19}, {"s4", 20}, {"s5", 21}, {"s6", 22},
    {"s7", 23}, {"s8", 24}, {"s9", 25}, {"s10", 26}, {"s11", 27},
    {"t3", 28}, {"t4", 29}, {"t5", 30}, {"t6", 31},
    {"mepc", 32}, {"mstatus", 33},
};

/* The exc entry's words 12/13 hold the two scratch registers its asm used
 * to switch onto s_exc_stack, not the interrupted t0..t2. */
static const osal_exc_reg_t s_exc_regs_exc[] = {
    {"sp0", 0}, {"ra", 1}, {"gp", 2}, {"tp", 3},
    {"a0", 4}, {"a1", 5}, {"a2", 6}, {"a3", 7}, {"a4", 8}, {"a5", 9},
    {"a6", 10}, {"a7", 11}, {"scr12", 12}, {"scr13", 13},
    {"s0", 14}, {"s1", 15}, {"s2", 16}, {"s3", 17}, {"s4", 18},
    {"s5", 19}, {"s6", 20}, {"s7", 21}, {"s8", 22}, {"s9", 23},
    {"s10", 24}, {"s11", 25}, {"t3", 26}, {"t4", 27}, {"t5", 28},
    {"t6", 29},
};

static int osal_exc_readable(uint32_t addr, uint32_t len) {
    if (addr >= 0x2f000000u && addr < 0x2f080000u && len <= 0x2f080000u - addr) return 1;
    if (addr >= 0x2f800000u && addr < 0x2f850000u && len <= 0x2f850000u - addr) return 1;
    if (addr >= 0x40000000u && addr < 0x44000000u && len <= 0x44000000u - addr) return 1;
    return 0;
}

__attribute__((used)) void llgo_osal_exc_report_full(uintptr_t sp, uint32_t frame) {
    static const char hex[] = "0123456789abcdef";
    extern void llgo_early_write(const char *s, uint32_t n);
    uint32_t mcause, mepc, mtval, mtvec;
    __asm__ volatile("csrr %0, mcause" : "=r"(mcause));
    __asm__ volatile("csrr %0, mepc" : "=r"(mepc));
    __asm__ volatile("csrr %0, mtval" : "=r"(mtval));
    __asm__ volatile("csrr %0, mtvec" : "=r"(mtvec));
    uintptr_t *f = (uintptr_t *)sp;
    const osal_exc_reg_t *regs = s_exc_regs_trap;
    uint32_t nregs = (uint32_t)(sizeof(s_exc_regs_trap) / sizeof(s_exc_regs_trap[0]));
    if (frame == OSAL_EXC_FRAME_PORT) {
        regs = s_exc_regs_port;
        nregs = (uint32_t)(sizeof(s_exc_regs_port) / sizeof(s_exc_regs_port[0]));
    } else if (frame == OSAL_EXC_FRAME_EXC) {
        regs = s_exc_regs_exc;
        nregs = (uint32_t)(sizeof(s_exc_regs_exc) / sizeof(s_exc_regs_exc[0]));
    }
    char b[64];
    int i = 0;
    const char *p = "EXC mc=";
    while (*p) b[i++] = *p++;
    for (int k = 0; k < 4; k++) {
        uint32_t v = k == 0 ? mcause : k == 1 ? mepc : k == 2 ? mtval : mtvec;
        b[i++] = ' ';
        for (int d = 7; d >= 0; d--) b[i++] = hex[(v >> (4 * d)) & 0xf];
    }
    b[i++] = '\n';
    write(1, b, (size_t)i);
    if (osal_exc_readable(mepc & ~1u, 2) && osal_exc_readable(mepc & ~3u, 4)) {
        uint32_t hw = *(volatile uint16_t *)(mepc & ~1u);
        uint32_t w = *(volatile uint32_t *)(mepc & ~3u);
        i = 0;
        const char *ip = "IN hw=";
        while (*ip) b[i++] = *ip++;
        for (int d = 3; d >= 0; d--) b[i++] = hex[(hw >> (4 * d)) & 0xf];
        ip = " w=";
        while (*ip) b[i++] = *ip++;
        for (int d = 7; d >= 0; d--) b[i++] = hex[(w >> (4 * d)) & 0xf];
        b[i++] = '\n';
        write(1, b, (size_t)i);
    } else {
        write(1, "IN unavailable\n", 15);
    }
    for (uint32_t k = 0; k < nregs; k++) {
        int idx = 0;
        const char *nm = regs[k].name;
        while (*nm) b[idx++] = *nm++;
        b[idx++] = '=';
        uint32_t v = (uint32_t)f[regs[k].word];
        for (int d = 7; d >= 0; d--) b[idx++] = hex[(v >> (4 * d)) & 0xf];
        b[idx++] = ((k & 1u) == 1u) ? '\n' : ' ';
        write(1, b, (size_t)idx);
    }
    if ((nregs & 1u) != 0u) write(1, "\n", 1);
    /* Faulting code window: 64 bytes before and after mepc, so the ROM
     * function that dereferenced the NULL pointer can be disassembled
     * offline (the ROM region is readable, just not symbolized). */
    if (mepc >= 0x40u && osal_exc_readable((mepc & ~3u) - 0x40u, 48u * 4u)) {
        uint32_t win = (mepc & ~3u) - 0x40u;
        for (int k = 0; k < 48; k++) {
            uint32_t addr = win + k * 4u;
            uint32_t v = *(volatile uint32_t *)addr;
            b[0] = 'R'; b[1] = 'M'; b[2] = ' ';
            for (int d = 7; d >= 0; d--) b[3 + (7 - d)] = hex[(addr >> (4 * d)) & 0xf];
            b[11] = ' ';
            for (int d = 7; d >= 0; d--) b[12 + (7 - d)] = hex[(v >> (4 * d)) & 0xf];
            b[20] = '\n';
            write(1, b, 21);
        }
    }
    /* Interrupted-context stack window: the return-address chain lives at
     * sp0; the registers alone can carry a corrupted ra. */
    {
        uintptr_t sp0 = frame == OSAL_EXC_FRAME_PORT ? f[2]
                      : frame == OSAL_EXC_FRAME_EXC ? f[0]
                      : sp + 64u; /* the direct frame's interrupted sp */
        uintptr_t *st = (uintptr_t *)sp0;
        /* The dump reads 96 words; keep the whole window inside SRAM so a
         * fault near the top of the segment cannot cause a nested fault. */
        if (sp0 >= 0x2f000000u &&
            sp0 <= (uintptr_t)0x2f080000u - 96u * sizeof(uintptr_t)) {
            for (int k = 0; k < 96; k += 4) {
                i = 0;
                b[i++] = 'S';
                b[i++] = 'T';
                b[i++] = ' ';
                b[i++] = hex[(k >> 8) & 0xf];
                b[i++] = hex[(k >> 4) & 0xf];
                b[i++] = hex[k & 0xf];
                b[i++] = ':';
                for (int j = 0; j < 4; j++) {
                    uint32_t v = (uint32_t)st[k + j];
                    b[i++] = ' ';
                    for (int d = 7; d >= 0; d--) b[i++] = hex[(v >> (4 * d)) & 0xf];
                }
                b[i++] = '\n';
                write(1, b, (size_t)i);
            }
        }
    }
    /* Fault-time coexist dispatch state: ROM coex_hw_timer_set jumps through
     * coexist_funcs[+0x30] and ROM coex_schm_interval_set through +0x28 (the
     * two indirect-call sites on the scan channel-switch path). The 1 Hz
     * stats dump misses transient NULLs, so read the table here where the
     * machine is frozen. */
    {
        uintptr_t cf = *(volatile uintptr_t *)0x2f07ff9cu;
        uintptr_t schm = *(volatile uintptr_t *)0x2f07ffa0u;
        uintptr_t adapter = *(volatile uintptr_t *)0x2f07ff98u;
        uintptr_t osp = *(volatile uintptr_t *)0x2f07ff44u;
        uintptr_t nf = *(volatile uintptr_t *)0x2f07ff90u;
        i = 0;
        const char *t2 = "COEXF f=";
        while (*t2) b[i++] = *t2++;
        for (int d = 7; d >= 0; d--) b[i++] = hex[(cf >> (4 * d)) & 0xf];
        t2 = " schm=";
        while (*t2) b[i++] = *t2++;
        for (int d = 7; d >= 0; d--) b[i++] = hex[(schm >> (4 * d)) & 0xf];
        t2 = " adp=";
        while (*t2) b[i++] = *t2++;
        for (int d = 7; d >= 0; d--) b[i++] = hex[(adapter >> (4 * d)) & 0xf];
        t2 = " osi=";
        while (*t2) b[i++] = *t2++;
        for (int d = 7; d >= 0; d--) b[i++] = hex[(osp >> (4 * d)) & 0xf];
        if (osp >= 0x2f000000u && osp < 0x2f080000u) {
            t2 = " [4]=";
            while (*t2) b[i++] = *t2++;
            uint32_t v4 = *(volatile uint32_t *)(osp + 0x4);
            for (int d = 7; d >= 0; d--) b[i++] = hex[(v4 >> (4 * d)) & 0xf];
            t2 = " [134]=";
            while (*t2) b[i++] = *t2++;
            uint32_t v13 = *(volatile uint32_t *)(osp + 0x134);
            for (int d = 7; d >= 0; d--) b[i++] = hex[(v13 >> (4 * d)) & 0xf];
        }
        t2 = " n802=";
        while (*t2) b[i++] = *t2++;
        for (int d = 7; d >= 0; d--) b[i++] = hex[(nf >> (4 * d)) & 0xf];
        b[i++] = '\n';
        write(1, b, (size_t)i);
        if (nf >= 0x2f000000u && nf < 0x2f080000u) {
            volatile uint32_t *nw = (volatile uint32_t *)nf;
            for (int k = 0x80; k < 0x150; k += 16) {
                i = 0;
                b[i++] = 'N'; b[i++] = 'F'; b[i++] = ' ';
                b[i++] = hex[(k >> 8) & 0xf]; b[i++] = hex[(k >> 4) & 0xf]; b[i++] = hex[k & 0xf]; b[i++] = ':';
                for (int j = 0; j < 4; j++) {
                    uint32_t v = nw[(k + j * 4) / 4];
                    b[i++] = ' ';
                    for (int d = 7; d >= 0; d--) b[i++] = hex[(v >> (4 * d)) & 0xf];
                }
                b[i++] = '\n';
                write(1, b, (size_t)i);
            }
        }
        if (cf >= 0x2f000000u && cf < 0x2f080000u) {
            volatile uint32_t *w = (volatile uint32_t *)cf;
            for (int k = 0; k < 16; k += 4) {
                i = 0;
                b[i++] = 'C'; b[i++] = 'F'; b[i++] = ' ';
                b[i++] = hex[(k >> 4) & 0xf]; b[i++] = hex[k & 0xf]; b[i++] = ':';
                for (int j = 0; j < 4; j++) {
                    uint32_t v = w[k + j];
                    b[i++] = ' ';
                    for (int d = 7; d >= 0; d--) b[i++] = hex[(v >> (4 * d)) & 0xf];
                }
                b[i++] = '\n';
                write(1, b, (size_t)i);
            }
        }
    }
    /* Last blob callbacks before the fault (the OSI schm ring): a bad
     * timer/alarm body shows up as the newest entry. */
    {
        extern void llgo_osal_schm_ring_get(uint32_t *, uint8_t *, uint32_t *, uint32_t *);
        uint32_t n, a0[32], a1[32];
        uint8_t tag[32];
        llgo_osal_schm_ring_get(&n, tag, a0, a1);
        uint32_t start = n > 10 ? n - 10 : 0;
        for (uint32_t k = start; k < n; k++) {
            uint32_t r = k % 32u;
            i = 0;
            const char *p2 = "SCHM ";
            while (*p2) b[i++] = *p2++;
            b[i++] = hex[(r >> 4) & 0xf]; b[i++] = hex[r & 0xf];
            b[i++] = ' '; b[i++] = 't'; b[i++] = '=';
            b[i++] = hex[(tag[r] >> 4) & 0xf]; b[i++] = hex[tag[r] & 0xf];
            b[i++] = ' '; b[i++] = 'f'; b[i++] = 'n'; b[i++] = '=';
            for (int d = 7; d >= 0; d--) b[i++] = hex[(a0[r] >> (4 * d)) & 0xf];
            b[i++] = ' '; b[i++] = 'a'; b[i++] = 'r'; b[i++] = 'g'; b[i++] = '=';
            for (int d = 7; d >= 0; d--) b[i++] = hex[(a1[r] >> (4 * d)) & 0xf];
            b[i++] = '\n';
            write(1, b, (size_t)i);
        }
    }    /* Interrupted-context stack dump: the register frame mapping is not
     * trustworthy for cause-3 (semihosting exit) traps, but the interrupted
     * stack always holds the real call chain. sp points at the trap frame
     * pushed on the interrupted stack; dump 96 words around it. */
    {
        extern void llgo_early_write(const char *s, uint32_t n);
        char b[32];
        static const char hd[] = "STK sp=";
        uint32_t i = 0;
        for (; hd[i]; i++) b[i] = hd[i];
        for (int d = 7; d >= 0; d--) b[i++] = "0123456789abcdef"[(sp >> (4 * d)) & 0xf];
        b[i++] = '\n';
        write(1, b, i);
        for (int w = -4; w < 92; w++) {
            uint32_t addr = (uint32_t)sp + (uint32_t)(w * 4);
            uint32_t v = *(volatile uint32_t *)addr;
            b[0] = 'W'; b[1] = ' ';
            for (int d = 7; d >= 0; d--) b[2 + (7 - d)] = "0123456789abcdef"[(addr >> (4 * d)) & 0xf];
            b[10] = ' ';
            for (int d = 7; d >= 0; d--) b[11 + (7 - d)] = "0123456789abcdef"[(v >> (4 * d)) & 0xf];
            b[19] = '\n';
            write(1, b, 20);
        }
    }

    for (;;) {
    }
}

__attribute__((used)) void llgo_osal_nullcall_report(uintptr_t sp) {
    char b[80];
    uintptr_t *regs = (uintptr_t *)sp;
    int n = snprintf(b, sizeof b, "wifi-raw: NULL-call trap; stack=%x ra=%x a0=%x a5=%x\n",
                     (unsigned)sp, (unsigned)regs[0], (unsigned)regs[1], (unsigned)regs[6]);
    write(1, b, (size_t)n);
    /* The dispatch is osi_thread_run's `a1=item.fn; a0=item.param` call: a1
     * (saved at regs[0]... no - a1 sits in the frame) is NULL by definition;
     * a0 = the item's param pointer. Dump the param's first 8 words - for a
     * message item that names the type and the context. */
    {
        uintptr_t param = regs[1];
        if (param >= 0x2f000000u && param < 0x2f080000u) {
            for (int w = 0; w < 8; w++) {
                uintptr_t v = ((uintptr_t *)param)[w];
                n = snprintf(b, sizeof b, "wifi-raw:  param[%d]=%x\n", w, (unsigned)v);
                write(1, b, (size_t)n);
            }
        }
    }
    for (int i = 0; i < 64; i++) {
        uintptr_t v = ((uintptr_t *)sp)[i];
        if (((v >= 0x40000000u && v < 0x40200000u) || (v >= 0x2f800000u && v < 0x2f900000u)) && (v & 1) == 0) {
            n = snprintf(b, sizeof b, "wifi-raw:  sp[%d]=%x\n", i, (unsigned)v);
            write(1, b, (size_t)n);
        }
    }
    /* The blob dispatches through RAM pointer slots (coexist_funcs at
     * 0x2f07ff9c, coex_env_ptr at 0x2f07ffa8); print them at fault time -
     * their values late in a reboot cycle are not what the faulting boot
     * saw. */
    {
        uintptr_t *cf = (uintptr_t *)0x2f07ff9cu;
        uintptr_t *ce = (uintptr_t *)0x2f07ffa8u;
        uintptr_t *schm = (uintptr_t *)0x2f07ffa0u;
        uintptr_t *f_b0 = (uintptr_t *)0x2f07ffb0u;
        n = snprintf(b, sizeof b,
                     "wifi-raw: cf[0]=%x schm=%x env=%x ffb0=%x,%x,%x "
                     "isp=%x\n",
                     (unsigned)cf[0], (unsigned)*schm, (unsigned)*ce,
                     (unsigned)f_b0[0], (unsigned)f_b0[1], (unsigned)f_b0[2],
                     (unsigned)(sp + 0x40));
        write(1, b, (size_t)n);
    }
}

__attribute__((used)) void llgo_osal_trap_dispatch(uint32_t mcause) {
    if ((int32_t)mcause >= 0) {
        /* Exception: chain to the boot trap handler (preserves the EBREAK
         * exit path). The naked entry jumps there instead of returning. */
        return;
    }
    uint32_t line = mcause & 0x7fffffffu;
    llgo_osal_trap_count++;
    llgo_osal_trap_last_cause = mcause;
    llgo_osal_trap_ring[llgo_osal_trap_ring_idx & 7u] = mcause;
    llgo_osal_trap_ring_idx++;
    if (line >= OSAL_INT_OFFSET && line - OSAL_INT_OFFSET < OSAL_INT_COUNT) {
        osal_isr_entry_t e = s_osal_handlers[line - OSAL_INT_OFFSET];
        if (e.fn != 0) {
            llgo_osal_isr_nest++; /* _is_from_isr true for the handler body */
            e.fn(e.arg);
            llgo_osal_isr_nest--;
        } else {
            /* Spurious or unhandled: leave the handler unset state visible
             * in a register-visible way instead of hanging silently. */
            llgo_osal_yield_from_isr_count += 0x10000;
        }
    }
}

/* Naked trap entry: mtvec (direct mode) lands here.
 *
 * Frame: ra + a0-a7 + t0-t6 (16 words, 64 bytes) above the interrupted sp;
 * everything else is callee-saved by contract. Exceptions jump through to
 * llgo_osal_prev_mtvec with registers restored; interrupts dispatch in C and
 * mret back.
 */
__attribute__((naked, aligned(64), section(".iram1.osal_isr"))) void llgo_osal_trap_entry(void) {
    __asm__ volatile(
        ".option push\n"
        ".option norvc\n"          /* direct-mode entry stays uncompressed */
        "addi sp, sp, -64\n"
        "sw ra, 0(sp)\n"
        "sw a0, 4(sp)\n"
        "sw a1, 8(sp)\n"
        "sw a2, 12(sp)\n"
        "sw a3, 16(sp)\n"
        "sw a4, 20(sp)\n"
        "sw a5, 24(sp)\n"
        "sw a6, 28(sp)\n"
        "sw a7, 32(sp)\n"
        "sw t0, 36(sp)\n"
        "sw t1, 40(sp)\n"
        "sw t2, 44(sp)\n"
        "sw t3, 48(sp)\n"
        "sw t4, 52(sp)\n"
        "sw t5, 56(sp)\n"
        "sw t6, 60(sp)\n"
        "csrr a0, mcause\n"
        /* mcause bit31 set (negative) = interrupt: falls through to the
         * dispatch; bit31 clear (>= 0) = exception: chains to the boot trap
         * at label 2. */
        "bgez a0, 3f\n"
        "call llgo_osal_trap_dispatch\n"
        /* interrupt path: full restore, mret */
        "lw ra, 0(sp)\n"
        "lw a0, 4(sp)\n"
        "lw a1, 8(sp)\n"
        "lw a2, 12(sp)\n"
        "lw a3, 16(sp)\n"
        "lw a4, 20(sp)\n"
        "lw a5, 24(sp)\n"
        "lw a6, 28(sp)\n"
        "lw a7, 32(sp)\n"
        "lw t0, 36(sp)\n"
        "lw t1, 40(sp)\n"
        "lw t2, 44(sp)\n"
        "lw t3, 48(sp)\n"
        "lw t4, 52(sp)\n"
        "lw t5, 56(sp)\n"
        "lw t6, 60(sp)\n"
        "addi sp, sp, 64\n"
        "mret\n"
        /* exception path: chain to the boot trap with registers restored.
         * The chain target rides in t0, loaded after every other restore
         * (the boot trap never resumes the interrupted frame, so the
         * original t0 does not need to survive). */
        /* NULL-call: jump to address 0 (unregistered callback). Print the
         * return-address candidates off the current stack and hang instead
         * of chaining: the boot trap would double-fault into the ROM lockup
         * loop and the caller chain would be lost. a5 still holds mcause
         * here (bit31 clear = exception), mepc being 0 means the faulting
         * PC itself is the NULL target. */
        "3: csrr a5, mepc\n"
        "   bnez a5, 2f\n"
        "   mv a0, sp\n"
        "   call llgo_osal_nullcall_report\n"
        "   call llgo_osal_isr_nest_leave\n"
        /* Resume at the interrupted ra: the NULL call is skipped and the
         * caller continues past it with a0=0 (a status callback reporting
         * failure is harmless; hanging takes the whole radio down). The
         * frame at 0(sp) is the interrupted context - the NULL target never
         * executed a prologue, so sp still belongs to the caller. */
        "   lw t0, 0(sp)\n"
        "   csrw mepc, t0\n"
        "   li a0, 0\n"
        "   lw ra, 0(sp)\n"
        "   lw a1, 8(sp)\n"
        "   lw a2, 12(sp)\n"
        "   lw a3, 16(sp)\n"
        "   lw a4, 20(sp)\n"
        "   lw a5, 24(sp)\n"
        "   lw a6, 28(sp)\n"
        "   lw a7, 32(sp)\n"
        "   lw t0, 36(sp)\n"
        "   lw t1, 40(sp)\n"
        "   lw t2, 44(sp)\n"
        "   lw t3, 48(sp)\n"
        "   lw t4, 52(sp)\n"
        "   lw t5, 56(sp)\n"
        "   lw t6, 60(sp)\n"
        "   addi sp, sp, 64\n"
        "   mret\n"
        "1: j 1b\n"
        "2: mv a0, sp\n"
        "   li a1, 0\n" /* OSAL_EXC_FRAME_TRAP */
        "   call llgo_osal_exc_report_full\n"
        "   la t0, llgo_osal_prev_mtvec\n"
        "lw t0, 0(t0)\n"
        "lw ra, 0(sp)\n"
        "lw a0, 4(sp)\n"
        "lw a1, 8(sp)\n"
        "lw a2, 12(sp)\n"
        "lw a3, 16(sp)\n"
        "lw a4, 20(sp)\n"
        "lw a5, 24(sp)\n"
        "lw a6, 28(sp)\n"
        "lw a7, 32(sp)\n"
        "lw t1, 40(sp)\n"
        "lw t2, 44(sp)\n"
        "lw t3, 48(sp)\n"
        "lw t4, 52(sp)\n"
        "lw t5, 56(sp)\n"
        "lw t6, 60(sp)\n"
        "addi sp, sp, 64\n"
        "jr t0\n"
        ".option pop\n"
    );
}

/* OSAL initialization: install our trap and enable global interrupts.
 * Called once before any WiFi init (Go side), after which the CLIC, matrix
 * and handler table drive the blob's interrupt setup.
 */
/* 64B-aligned: the CLIC mtvt base is WARL-truncated on real hardware
 * (emu tolerates any value), matching the IDF freertos port mtvt table. */
static uint32_t s_osal_mtvt_table[OSAL_INT_COUNT + OSAL_INT_OFFSET]
    __attribute__((aligned(64)));

/* Vectored-entry port wrapper (the FreeRTOS CLIC-port equivalent).
 *
 * The ROM's _interrupt_handler/_interrupt_exit pair assumes the mtvt entry
 * is a FreeRTOS-shaped wrapper that (a) has saved the full register file in
 * a 0x90-byte frame on the interrupted stack, (b) stored the interrupted sp
 * at frame+0x8 (the ROM exit does `lw sp, 0x8(sp)`), and (c) hands back
 * control by having the registered ISR's plain `ret` land in a known exit
 * path (the ROM table dispatch does `jr fn` without setting ra). Filling
 * mtvt[] with the ROM handler directly - the previous shape - left frame
 * +0x8 holding task-stack garbage, and the exit swapped sp to that garbage;
 * the interrupted code then resumed on a corrupted stack, which is exactly
 * the intermittent s3=0x28 crash inside scan_parse_beacon's frame chain.
 *
 * This wrapper is self-contained: it saves x1-x31 plus mepc/mstatus,
 * dispatches through the ROM's intr_handler_set table (same shape the blob
 * registered against), and restores everything before mret. It runs on the
 * interrupted goroutine's stack (Go fiber stacks are 16 KiB or larger; the
 * FreeRTOS separate ISR stack is a memory-footprint optimization we skip).
 */
void llgo_osal_clic_dispatch(uint32_t raw_mcause);

__attribute__((naked, aligned(64), section(".iram1.osal_isr"))) void llgo_osal_isr_port_entry(void) {
    __asm__ volatile(
        ".option push\n"
        ".option norvc\n"
        "addi sp, sp, -0x90\n"
        "sw ra, 0x4(sp)\n"
        "sw t0, 0x14(sp)\n"
        "sw t1, 0x18(sp)\n"
        "sw t2, 0x1c(sp)\n"
        "sw s0, 0x20(sp)\n"
        "sw s1, 0x24(sp)\n"
        "sw a0, 0x28(sp)\n"
        "sw a1, 0x2c(sp)\n"
        "sw a2, 0x30(sp)\n"
        "sw a3, 0x34(sp)\n"
        "sw a4, 0x38(sp)\n"
        "sw a5, 0x3c(sp)\n"
        "sw a6, 0x40(sp)\n"
        "sw a7, 0x44(sp)\n"
        "sw s2, 0x48(sp)\n"
        "sw s3, 0x4c(sp)\n"
        "sw s4, 0x50(sp)\n"
        "sw s5, 0x54(sp)\n"
        "sw s6, 0x58(sp)\n"
        "sw s7, 0x5c(sp)\n"
        "sw s8, 0x60(sp)\n"
        "sw s9, 0x64(sp)\n"
        "sw s10, 0x68(sp)\n"
        "sw s11, 0x6c(sp)\n"
        "sw t3, 0x70(sp)\n"
        "sw t4, 0x74(sp)\n"
        "sw t5, 0x78(sp)\n"
        "sw t6, 0x7c(sp)\n"
        "sw gp, 0xc(sp)\n"
        "sw tp, 0x10(sp)\n"
        /* interrupted sp = frame base + 0x90 (kept in the ROM layout slot). */
        "addi t0, sp, 0x90\n"
        "sw t0, 0x8(sp)\n"
        /* mepc/mstatus ride the free slots 0x80/0x84. */
        "csrr t0, mepc\n"
        "sw t0, 0x80(sp)\n"
        "csrr t0, mstatus\n"
        "sw t0, 0x84(sp)\n"
        /* Dispatch with a0 = the raw CLIC line number. The ROM dispatch body
         * subtracts its own 16-line offset; we only strip the mcause
         * interrupt bit and any extended cause bits. */
        "csrr a0, mepc\n"
        "call llgo_osal_isr_note\n"
        "csrr a0, mcause\n"
        /* Synchronous exception reaching the vectored entry: the emu's CLIC
         * mode-3 model vectors exceptions through mtvt[0] as well, so the
         * ISR entry receives them with mcause bit31 clear. Route them to
         * the exception reporter instead of treating the cause as a line
         * number (an exception dispatched as line 1 with the ROM handler
         * table produced exactly the mid-instruction jumps we chased). */
        "bltz a0, 5f\n"
        "   mv a0, sp\n"
        "   li a1, 1\n" /* OSAL_EXC_FRAME_PORT */
        "   call llgo_osal_exc_report_full\n"
        "   csrr a0, mcause\n" /* report clobbers a0; restore the cause for dispatch */
        "5:\n"
        /* Dispatch directly through s_rom_slots[] in C — avoids relying on a
         * hardcoded ROM _global_interrupt_handler address that varies across
         * silicon revisions and emulator builds. */
        "call llgo_osal_clic_dispatch\n"
        /* Restore in reverse. mstatus/mepc first while sp is still ours. */
        "lw t0, 0x84(sp)\n"
        "csrw mstatus, t0\n"
        "lw t0, 0x80(sp)\n"
        "csrw mepc, t0\n"
        "lw ra, 0x4(sp)\n"
        "lw t0, 0x14(sp)\n"
        "lw t1, 0x18(sp)\n"
        "lw t2, 0x1c(sp)\n"
        "lw s0, 0x20(sp)\n"
        "lw s1, 0x24(sp)\n"
        "lw a0, 0x28(sp)\n"
        "lw a1, 0x2c(sp)\n"
        "lw a2, 0x30(sp)\n"
        "lw a3, 0x34(sp)\n"
        "lw a4, 0x38(sp)\n"
        "lw a5, 0x3c(sp)\n"
        "lw a6, 0x40(sp)\n"
        "lw a7, 0x44(sp)\n"
        "lw s2, 0x48(sp)\n"
        "lw s3, 0x4c(sp)\n"
        "lw s4, 0x50(sp)\n"
        "lw s5, 0x54(sp)\n"
        "lw s6, 0x58(sp)\n"
        "lw s7, 0x5c(sp)\n"
        "lw s8, 0x60(sp)\n"
        "lw s9, 0x64(sp)\n"
        "lw s10, 0x68(sp)\n"
        "lw s11, 0x6c(sp)\n"
        "lw t3, 0x70(sp)\n"
        "lw t4, 0x74(sp)\n"
        "lw t5, 0x78(sp)\n"
        "lw t6, 0x7c(sp)\n"
        "lw gp, 0xc(sp)\n"
        "lw tp, 0x10(sp)\n"
        "lw sp, 0x8(sp)\n"
        "mret\n"
        ".option pop\n");
}

/* The ROM's dispatch body is not exported through the rom ld fragments;
 * pin it like LLGO_ROM_INTERRUPT_HANDLER. */
#define LLGO_ROM_GLOBAL_HANDLER 0x2f80193eu

void llgo_osal_exc_entry(void);

void llgo_osal_intr_init(void) {
    /* CLIC vectored interrupt setup:
     * All peripheral lines run with SHV=1, so the CPU fetches the handler
     * address from mtvt[line] -> llgo_osal_isr_port_entry (.iram1.osal_isr),
     * which saves the register file and dispatches through s_rom_slots[].
     * Keep the boot mtvec base for synchronous exceptions, and ensure CLIC
     * mode (bits[1:0] = 3) so hardware CLIC vectoring through mtvt is active. */
    s_osal_intr_ready = true;
    for (uint32_t i = 0; i < OSAL_INT_COUNT + OSAL_INT_OFFSET; i++) {
        s_osal_mtvt_table[i] = (uint32_t)(uintptr_t)llgo_osal_isr_port_entry;
    }
    /* CLIC delivers synchronous exceptions through mtvt[0]. */
    s_osal_mtvt_table[0] = (uint32_t)(uintptr_t)llgo_osal_exc_entry;
    __asm__ volatile ("csrw 0x307, %0" :: "r"(&s_osal_mtvt_table[0]));
    uint32_t prev_mtvec;
    __asm__ volatile ("csrr %0, mtvec" : "=r"(prev_mtvec));
    llgo_osal_prev_mtvec = prev_mtvec & ~3u;
    /* Install 64B-aligned IRAM trap entry in CLIC mode (bits[1:0]=3) so both
     * SHV vectored IRQs (via mtvt) and synchronous exceptions work cleanly. */
    __asm__ volatile ("csrw mtvec, %0" :: "r"(((uintptr_t)&llgo_osal_trap_entry & ~3u) | 3u));
    osal_wr_mintthresh(osal_thresh_byte(0)); /* admit all levels */
    __asm__ volatile ("csrs mstatus, %0" :: "r"(1u << 3)); /* MIE */
}

/* Re-assert the OSAL exception vector. The blob's init path calls
 * esp_disable_hp_wdt, a ROM helper that re-points mtvec at the ROM's
 * vectored table (observed: mtvec=0x40023c03 after esp_wifi_init); that
 * handler has no working exception protocol on this firmware, so faults
 * after the blob init must come back through llgo_osal_trap_entry. Call
 * this once the blob init is done. */
void llgo_osal_mtvec_reinstall(void) {
    osal_mtvec_table_init(); /* slot contents are build-stable; re-arm cheap */
    osal_mtvec_pin();
    /* The ROM helpers (esp_disable_hp_wdt family) re-point the CLIC
     * vector base at the ROM's own mtvt table - whose per-source slots
     * are all zero on this firmware. SHV=1 lines then vector to
     * address 0. Re-seat OUR populated table: this was BT-only before,
     * so the whole wifi run lived on the ROM's dead table. */
    /* 0x306 is NOT the vector table on this INTM (writing it faults);
     * the live table is mtvt2 (0x307). Re-seat by filling the ROM's
     * table in place - the base moves, so write through the current
     * base instead of re-pointing the CSR. */
    mtvt2_fill_inplace();
}

/* ---- the OSI interrupt entries ---- */

/* _set_intr(cpu_no, intr_source, intr_num, intr_prio): route a peripheral
 * source to a CPU interrupt line and program its CLIC attributes.
 * Level-triggered (the blob's ints are level), priority 1 for both WiFi
 * lines (IDF adapter uses LEVEL type + the passed prio).
 */
void llgo_osal_set_intr(int32_t cpu_no, uint32_t intr_source, uint32_t intr_num, int32_t intr_prio) {
    (void)cpu_no; /* single-hart scheduler; the matrix write targets core 0 */
    printf("osal: set_intr src=%u num=%u prio=%d\n", (unsigned)intr_source, (unsigned)intr_num, (int)intr_prio);
    if (intr_num >= OSAL_INT_COUNT) {
        return;
    }
    /* route + attrs through the ROM intc functions (the vendor semantics:
     * matrix word = num+0x10, CLIC line = num+0x10, priority in the top
     * byte as level<<5|0x1f, type LEVEL as the vendor's set_type variant
     * leaves it). */
    intr_matrix_set(0, intr_source, intr_num);
    esprv_intc_int_set_priority(intr_num, intr_prio & 7u);
    esprv_intc_int_set_type(intr_num, 1u /* INTR_TYPE_LEVEL */);
    /* the vendor firmware runs its lines vectored (CLICINTCTL bit16 = SHV,
     * verified in its idle-state dump); mirror it, else the pending line
     * waits on a direct-mode mtvec that never services interrupts. */
    uint32_t ctrl = OSAL_REG32(OSAL_CLIC_CTRL_BASE + 4u * (intr_num + OSAL_INT_OFFSET));
    ctrl |= (1u << 16);
    OSAL_REG32(OSAL_CLIC_CTRL_BASE + 4u * (intr_num + OSAL_INT_OFFSET)) = ctrl;
    s_osal_handlers[intr_num].fn = 0;
    s_osal_handlers[intr_num].arg = 0;
}

/* _clear_intr: the S31 IDF adapter is an empty function (the matrix keeps
 * its routing; the source deasserts when the peripheral is quiet). Kept as
 * a real (no-op) entry so a stray call stays harmless.
 */
void llgo_osal_clear_intr(uint32_t intr_source, uint32_t intr_num) {
    (void)intr_source;
    (void)intr_num;
}

/* _set_isr(n, f, arg): register the handler for CPU interrupt n. */
/* ROM-frame dispatch: _global_interrupt_handler calls fn(arg) straight from
 * the intr_handler_set table, outside any OSAL bookkeeping. The thunk keeps
 * the OSAL is-from-isr contract (the blob's ISR bodies branch on it). */
typedef struct {
    osal_isr_fn fn;
    void *arg;
} osal_isr_slot_t;
static osal_isr_slot_t s_rom_slots[OSAL_INT_COUNT];

static void osal_rom_isr_thunk(void *p) {
    osal_isr_slot_t *slot = (osal_isr_slot_t *)p;
    llgo_osal_trap_count++;
    llgo_osal_isr_nest++;
    slot->fn(slot->arg);
    llgo_osal_isr_nest--;
}

__attribute__((section(".iram1.osal_isr")))
void llgo_osal_clic_dispatch(uint32_t raw_mcause) {
    uint32_t cause = raw_mcause & 0x7ffu;
    if (cause >= OSAL_INT_OFFSET) {
        uint32_t line = cause - OSAL_INT_OFFSET;
        if (line < OSAL_INT_COUNT) {
            llgo_osal_line_hits[line]++;
            osal_isr_fn fn = s_rom_slots[line].fn;
            void *arg = s_rom_slots[line].arg;
            if (fn != 0) {
                llgo_osal_trap_count++;
                llgo_osal_isr_nest++;
                fn(arg);
                llgo_osal_isr_nest--;
                return;
            }
        }
    }
    /* Unhandled CLIC line: mask its IE bit to prevent an infinite level-IRQ storm. */
    OSAL_REG32(OSAL_CLIC_CTRL_BASE + 4u * cause) &= ~(1u << 8);
}

void llgo_osal_isr_slots_dump(void) {
    for (uint32_t i = 0; i < OSAL_INT_COUNT; i++) {
        if (s_rom_slots[i].fn != 0) {
            printf("[isr] slot %u fn=%p arg=%p\n", (unsigned)i,
                   (void *)s_rom_slots[i].fn, s_rom_slots[i].arg);
        }
    }
}

void llgo_osal_set_isr(int32_t n, void *f, void *arg) {
    if (n < 0 || (uint32_t)n >= OSAL_INT_COUNT) {
        return;
    }
    s_rom_slots[n].fn = (osal_isr_fn)f;
    s_rom_slots[n].arg = arg;
    intr_handler_set((uint32_t)n, (void *)osal_rom_isr_thunk, &s_rom_slots[n]);
    s_osal_handlers[n].fn = 0;
    s_osal_handlers[n].arg = 0;
}

/* _ints_on/_ints_off(mask): CLIC per-line IE bits, mask indexed by CPU int
 * number (the blob passes 0b10 for int#1 and 0x200 for int#9).
 */
/* The ROM intc helpers (esprv_intc_*) re-point mtvec at their own vectored
 * base on the side (observed: mtvec=...|3 after start-time ints_on). The
 * OSAL exception entry must stay installed, so re-assert it after every
 * ROM intc call. No prev save: llgo_osal_prev_mtvec keeps the boot trap
 * for the semihosting exit chain. */
/* mtvec lands here in vectored mode: the core WARL-truncates the base to
 * 64-byte alignment and forces the mode bits (reads come back as base|3),
 * so a naked entry address cannot be installed directly - the truncated
 * base pointed into the middle of an instruction and every exception
 * became an illegal-instruction loop. Instead install a slot table: one
 * 4-byte "j llgo_osal_trap_entry" per slot, every slot identical, so any
 * base/line the core picks lands in the shared entry. */
__attribute__((aligned(256))) static uint32_t s_mtvec_slots[64];

static uint32_t osal_j_encoding(intptr_t off) {
    uint32_t imm = (uint32_t)off;
    return (uint32_t)0x0000006fu          /* jal x0 */
         | ((imm & 0x1000u) << 19)        /* imm[20] -> bit31 */
         | ((imm & 0x07e0u) << 20)        /* imm[10:5] -> bits30:25 */
         | ((imm & 0x001eu) << 7)         /* imm[4:1] -> bits11:8 */
         | ((imm & 0x0800u) >> 4);        /* imm[11] -> bit7 */
}

static void osal_mtvec_table_init(void) {
    extern void llgo_osal_trap_entry(void);
    for (int i = 0; i < 64; i++) {
        s_mtvec_slots[i] = osal_j_encoding((intptr_t)&llgo_osal_trap_entry -
                                           (intptr_t)&s_mtvec_slots[i]);
    }
}


static void osal_mtvec_pin(void) {
    /* No-op: copying code into a .bss buffer without L1 D/I-cache sync faults
     * on real ESP32-S31 silicon. Keep mtvt + CLIC mode configured by
     * llgo_osal_intr_init() untouched. */
}

/* Mask of every CLIC line that has a registered OSAL handler - the GC
 * world hook masks exactly these during mark/sweep so an ISR running Go
 * queue/sem code cannot interleave with the collector's state writes. */
uint32_t llgo_osal_registered_isr_mask(void) {
    uint32_t mask = 0;
    for (uint32_t line = 0; line < OSAL_INT_COUNT; line++) {
        if (s_rom_slots[line].fn != 0 || s_osal_handlers[line].fn != 0) {
            mask |= (1u << line);
        }
    }
    return mask;
}

void llgo_osal_ints_on(uint32_t mask) {
    esprv_intc_int_enable(mask);
}

void llgo_osal_ints_off(uint32_t mask) {
    esprv_intc_int_disable(mask);
}

/* _wifi_int_disable/_wifi_int_restore: the critical section pair. Single
 * hart: mask via mintthresh instead of a spinlock (RIOT's freertos layer
 * does the same). Returns the previous threshold as the restore token.
 * Task-context entries also bump the Go-side yield-suppression counter so a
 * blocking call inside the region fails loudly instead of deadlocking
 * (espradio's yieldSuppressed rule).
 */
uint32_t llgo_osal_wifi_int_disable(void *wifi_int_mux) {
    (void)wifi_int_mux;
    llgo_osal_crit_in++;
    uint32_t prev = osal_rd_mintthresh();
    osal_wr_mintthresh(OSAL_CRIT_THRESH);
    if (llgo_osal_isr_nest == 0) {
        extern void llgo_osal_crit_enter(void);
        llgo_osal_crit_enter();
    }
    return prev;
}

void llgo_osal_wifi_int_restore(void *wifi_int_mux, uint32_t prev) {
    (void)wifi_int_mux;
    llgo_osal_crit_out++;
    if (llgo_osal_isr_nest == 0) {
        extern void llgo_osal_crit_exit(void);
        llgo_osal_crit_exit();
    }
    osal_wr_mintthresh(prev);
}

/* _spin_lock_create/delete: single hart - the lock is implicit in the
 * mintthresh masking above. The blob stores the handle in its ROM slot
 * (g_intr_lock_mux) and pairs disable/restore with it; a non-null cookie is
 * all it needs.
 */
void *llgo_osal_spin_lock_create(void) {
    /* non-null cookie; the blob only stores and pairs it */
    return (void *)(uintptr_t)0x51a1;
}

void llgo_osal_spin_lock_delete(void *lock) {
    (void)lock;
}

/* _task_yield_from_isr: request a context switch from ISR context. Nothing
 * to switch on a cooperative runtime (the consumer wakes through its bounded
 * park); counted for observability.
 */
void llgo_osal_task_yield_from_isr(void) {
    llgo_osal_yield_from_isr_count++;
}

/* ---- exception-only entry (full register report) ---------------------
 * The emu WARL-truncates mtvec's base to 64 bytes and forces the mode
 * bits; a C-declared naked function was not actually 64-aligned, so the
 * truncated base landed mid-instruction and exceptions never reached our
 * reporter. This entry is defined in assembly with .balign 64 so the
 * latched base is exact, and it switches to a dedicated stack before
 * storing anything (the interrupted sp can itself be the corrupted value
 * that caused the fault). It reports every register and hangs; interrupts
 * keep using the mtvt table and are unaffected.
 */
uint8_t s_exc_stack[1024] __attribute__((aligned(16)));

/* Position-independent-copy-safe exception entry: absolute addressing
 * only, so init can memcpy these bytes into a 64-byte-aligned RAM buffer
 * (the core truncates mtvec's base to 64 and the linker cannot give the
 * flash section such a VMA under the image's VMA==file-offset rule). */
__asm__(
".section .text.osal_exc_entry,\"ax\",@progbits\n"
".balign 4\n"
".global llgo_osal_exc_entry\n"
".global s_exc_entry_end\n"
"llgo_osal_exc_entry:\n"
"    mv   t0, sp\n"
"    lui  t1, %hi(s_exc_stack)\n"
"    addi t1, t1, %lo(s_exc_stack)\n"
"    li   t2, 960\n"
"    add  sp, t1, t2\n"
"    sw   t0, 0(sp)\n"
"    sw   ra, 4(sp)\n"
"    sw   gp, 8(sp)\n"
"    sw   tp, 12(sp)\n"
"    sw   a0, 16(sp)\n"
"    sw   a1, 20(sp)\n"
"    sw   a2, 24(sp)\n"
"    sw   a3, 28(sp)\n"
"    sw   a4, 32(sp)\n"
"    sw   a5, 36(sp)\n"
"    sw   a6, 40(sp)\n"
"    sw   a7, 44(sp)\n"
"    sw   t1, 48(sp)\n"
"    sw   t2, 52(sp)\n"
"    sw   s0, 56(sp)\n"
"    sw   s1, 60(sp)\n"
"    sw   s2, 64(sp)\n"
"    sw   s3, 68(sp)\n"
"    sw   s4, 72(sp)\n"
"    sw   s5, 76(sp)\n"
"    sw   s6, 80(sp)\n"
"    sw   s7, 84(sp)\n"
"    sw   s8, 88(sp)\n"
"    sw   s9, 92(sp)\n"
"    sw   s10, 96(sp)\n"
"    sw   s11, 100(sp)\n"
"    sw   t3, 104(sp)\n"
"    sw   t4, 108(sp)\n"
"    sw   t5, 112(sp)\n"
"    sw   t6, 116(sp)\n"
"    mv   a0, sp\n"
"    li   a1, 2\n" /* OSAL_EXC_FRAME_EXC */
"    lui  t1, %hi(llgo_osal_exc_report_full)\n"
"    addi t1, t1, %lo(llgo_osal_exc_report_full)\n"
"    jalr ra, 0(t1)\n"
"1:  j 1b\n"
"s_exc_entry_end:\n"
);

extern int ets_printf(const char *fmt, ...);

/* The ROM re-points mtvt2 (0x307, the live vector base on this INTM)
 * at its own table on init/scan; writes of OUR base back to the CSR
 * do not stick. The table itself is plain RAM - so chase the base and
 * populate the ROM's slots with our port entry instead. */
void mtvt2_fill_inplace(void) {
    uint32_t base;
    __asm__ volatile("csrr %0, 0x307" : "=r"(base));
    if (base == (uint32_t)(uintptr_t)&s_osal_mtvt_table[0]) {
        /* the vector base still points at our own 48-entry table, whose
         * slots all carry the port entry already; the source-numbered
         * slots below live past its end and would smash s_osal_handlers /
         * s_rom_slots */
        return;
    }
    if ((base & 3u) != 0 || base < 0x2f000000u || base > 0x2fa00000u) {
        return; /* not a RAM table - leave it alone */
    }
    extern void llgo_osal_isr_port_entry(void);
    uint32_t pe = (uint32_t)(uintptr_t)llgo_osal_isr_port_entry;
    for (uint32_t s = 116u; s <= 125u; s++) {
        *(volatile uint32_t *)(uintptr_t)(base + 4u * s) = pe;
    }
}

