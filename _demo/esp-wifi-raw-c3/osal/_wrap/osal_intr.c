/* Minimal RISC-V interrupt framework for the C3 WiFi OSAL.
 *
 * The closed-source WiFi stack installs its own interrupts through the OSI
 * table:
 *
 *   ic_set_interrupt_handler()   _set_intr(cpu, source, num, prio)
 *                                _set_isr(num, handler, arg)
 *                                _ints_on(mask)
 *   ic_bb_check_noise_init()     _set_isr(9, bb_intr_handl, NULL)
 *                                _ints_on(0x200)
 *
 * This file provides just enough interrupt machinery for that to work on
 * the llgo baremetal runtime:
 *
 *   - an mtvec entry that saves the caller-saved integer registers,
 *     dispatches pending interrupts to the registered handler, and chains
 *     every exception to the trap handler installed at boot
 *     (targets/device/esp/esp32c3.c's chained exit trap, so Go's EBREAK
 *     exits keep working);
 *   - source -> CPU-int routing through the interrupt matrix (via the ROM's
 *     intr_matrix_set, which this ROM exports);
 *   - per-interrupt priority/level programming (ROM esprv_intc_* helpers,
 *     exported by esp32c3.rom.ld);
 *   - critical-section masking through the memory-mapped
 *     INTERRUPT_CORE0_CPU_INT_THRESH register - the C3 has no mintthresh
 *     CSR (the S31 does; csrw 0x347 traps here as an illegal instruction,
 *     measured).
 *
 * Unlike the S31 ROM, the C3 ROM exports no _interrupt_handler/_global_
 * interrupt dispatch pair, so the dispatch is entirely ours: the OSI
 * _set_isr entries land in a local table that the trap entry walks.
 *
 * ISR safety rules for everything reachable from the trap entry:
 *   - integer registers only. Our OSAL C is compiled -march=rv32imc_zicsr,
 *     so it never touches the FPU; the blob's MAC/BB ISR bodies are
 *     FP-free integer code, and the ABI keeps callee-saved registers live
 *     across our dispatch.
 *   - no scheduler access, no allocation, no blocking. The only bridge into
 *     the Go world is the ISR staging rings (see osi_osal.c): queue items
 *     staged from ISR context are drained by the task-side queue_recv,
 *     which parks in bounded slices.
 *
 * Register constants below are transcribed from the pinned IDF (ad20ded62a2):
 *   - interrupt matrix / core regs: components/soc/esp32c3/register/soc/
 *     interrupt_core0_reg.h - DR_REG_INTERRUPT_BASE=0x600c2000,
 *     CPU_INT_THRESH at +0x194, a 4-bit level field at bit 0 (NLBITS=4);
 *   - the CPU interrupt lines are 1..31 (mcause carries the number the
 *     matrix routed to, no offset);
 *   - the trap entry also works if the core runs mtvec in vectored mode
 *     (base|1): the entry lives behind a 64-slot jump table, so any line's
 *     slot lands in the same dispatcher.
 */

#include <stdint.h>
#include <string.h>
#include <stdio.h>
#include <unistd.h>
#include <stddef.h>
#include <stdbool.h>

/* C3 interrupt-core registers (pinned IDF interrupt_core0_reg.h). */
#define OSAL_INTC_BASE        0x600C2000u
#define OSAL_PRIO_BASE 0x600C2114u
#define OSAL_PRIO_REG(line) (OSAL_PRIO_BASE + 4u * (line))
#define OSAL_THRESH_REG       (OSAL_INTC_BASE + 0x194u)

#define OSAL_REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

/* Routing/attrs go through the ROM intc functions (this ROM exports the
 * same family the S31 one does; esp32c3.rom.ld pins the addresses). */
extern void intr_matrix_set(int cpu_no, uint32_t model_num, uint32_t intr_num);
extern void esprv_intc_int_set_priority(uint32_t intr_num, uint32_t prio);
extern void esprv_intc_int_set_type(uint32_t intr_num, uint32_t type);
extern void esprv_intc_int_enable(uint32_t mask);
extern void esprv_intc_int_disable(uint32_t mask);

/* CPU interrupt lines 1..31; the OSI numbers are the line numbers. */
#define OSAL_INT_OFFSET       1u
#define OSAL_INT_COUNT        31u

/* The C3 threshold register holds the plain 4-bit interrupt level: an
 * interrupt whose level >= threshold is taken. */
static inline uint32_t osal_rd_mintthresh(void) {
    return OSAL_REG32(OSAL_THRESH_REG) & 0xFu;
}
static inline void osal_wr_mintthresh(uint32_t v) {
    OSAL_REG32(OSAL_THRESH_REG) = v & 0xFu;
}
static inline uint32_t osal_thresh_byte(uint32_t level) {
    return level & 0xFu;
}

/* Level used by the OSAL critical section (RVHAL_EXCM_LEVEL-1 = 3): blocks
 * everything the WiFi stack can raise (its ints sit at level 1). */
#define OSAL_CRIT_THRESH osal_thresh_byte(3)
/* Blocks everything (used inside the trap entry). */
#define OSAL_ALL_THRESH 0xFu

/* ---- handler table ---- */

typedef void (*osal_isr_fn)(void *arg);

typedef struct {
    osal_isr_fn fn;
    void *arg;
} osal_isr_entry_t;

static osal_isr_entry_t s_osal_handlers[OSAL_INT_COUNT + OSAL_INT_OFFSET];

/* The trap handler that was in mtvec when the OSAL initialized (the device
 * C boot trap, which chains further to the ROM). Exceptions re-enter it
 * with the original register state. */
uint32_t llgo_osal_prev_mtvec;
static bool s_osal_intr_ready;

/* Interrupt nesting depth: nonzero from trap entry until mret. The OSI
 * _is_from_isr reads this through llgo_osal_is_from_isr_context. */
volatile uint32_t llgo_osal_isr_nest;

/* Trap counters: total entries, the most recent mcause, and a small ring
 * of the last 8 causes. Pure counters, no printing (trap-safe). */
volatile uint32_t llgo_osal_trap_count;
/* FIQ line-1 dispatches that reached a registered handler fn. */
volatile uint32_t llgo_osal_isr_fn_count;
/* ---- level-storm guard (emu-specific) ----
 *
 * The emulator's C3 wifi model keeps the line-1 request latched at the CPU
 * without honoring the peripheral event-clear writes, and guest time
 * stands still while the level line re-enters - which parks every
 * timer-based wait, so nothing can ever drain the state that would
 * deassert the line. Mask the line at the INTC once no real event is being
 * delivered (the handler staged nothing for OSAL_STORM_K consecutive
 * FIQs); guest time resumes while masked. The OSAL poll loops call
 * llgo_osal_storm_reopen() to re-open the line (after a W1C of both wifi
 * clear registers, so a stale latch starts clean) and pending events get
 * delivered in those windows. On real hardware the blob's handler clears
 * real events and the line deasserts by itself, so the guard never trips;
 * it exists for the emulator's model quirk. */
volatile uint32_t llgo_osal_storm_masks;
static uint32_t s_storm_skip;
static uint32_t s_storm_last_put;
#define OSAL_STORM_K 5000u

#define OSAL_INT_EN_REG 0x600C2104u /* CPU_INT_EN, bit n = line n */
#define OSAL_MAC_INT_CLR 0x60033C40u
#define OSAL_PWR_INT_CLR 0x60035120u

static void osal_storm_mask(void) {
    OSAL_REG32(OSAL_INT_EN_REG) &= ~0x2u; /* line 1 */
    llgo_osal_storm_masks++;
}

void llgo_osal_storm_reopen(void) {
    if (llgo_osal_storm_masks == 0) {
        return;
    }
    /* W4: do NOT blanket-clear the MAC event register before reopening.
     * The reopen window is the only time the wifi ISR gets to run (the
     * emulator latches line 1 at the CPU while masked), and the ISR is the
     * sole consumer of the MAC interrupt causes. A full W1C here erased
     * single-shot causes that the ISR had not seen yet - the TX-done bit
     * (0x80) after the first frame, which left the LMAC tx queue busy
     * forever and blocked every later TX (auth frames never left the chip,
     * W4 stalled). The ISR clears whatever it processes itself, so it must
     * see the pending causes first. The PWR W1C stays: that stale latch
     * has no ISR-side consumer. */
    *(volatile uint32_t *)OSAL_PWR_INT_CLR = 0xFFFFFFFFu;
    OSAL_REG32(OSAL_INT_EN_REG) |= 0x2u;
}
/* CSR window sampled once per 1024 traps: distinguishes a standard
 * software/timer interrupt injection (mip bits set) from a custom INTC
 * line request (mip clear while the CPU keeps taking line 1). */
volatile uint32_t llgo_osal_trap_last_cause;
volatile uint32_t llgo_osal_trap_ring[8];
volatile uint32_t llgo_osal_trap_ring_idx;

/* Critical-section accounting. */
volatile uint32_t llgo_osal_crit_in;
volatile uint32_t llgo_osal_crit_out;

/* Yield requests made from ISR context (_task_yield_from_isr). Counted for
 * observability on the cooperative runtime. */
volatile uint32_t llgo_osal_yield_from_isr_count;

/* Last-interrupt PCs: which code the wifi ISR interrupts. */
#define ISR_PC_N 8
volatile uint32_t llgo_osal_isr_pc[ISR_PC_N];
volatile uint32_t llgo_osal_isr_pc_n;
void llgo_osal_isr_note(uint32_t pc) {
    llgo_osal_isr_pc[llgo_osal_isr_pc_n % ISR_PC_N] = pc;
    llgo_osal_isr_pc_n++;
}

bool llgo_osal_is_from_isr_context(void) {
    return llgo_osal_isr_nest != 0;
}

/* Stack dump for fault diagnosis: prints mcause/mepc/mtval/mtvec then a
 * stack window, through the trap-safe early writer. */
__attribute__((used)) void llgo_osal_exc_report(uintptr_t sp) {
    static const char hex[] = "0123456789abcdef";
    uint32_t mcause, mepc, mtval, mtvec;
    __asm__ volatile("csrr %0, mcause" : "=r"(mcause));
    __asm__ volatile("csrr %0, mepc" : "=r"(mepc));
    __asm__ volatile("csrr %0, mtval" : "=r"(mtval));
    __asm__ volatile("csrr %0, mtvec" : "=r"(mtvec));
    extern void llgo_early_write(const char *s, uint32_t n);
    char b[80];
    int i = 0;
    const char *pfx = "wifi-raw-c3: exc mcause=";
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
     * context cannot take). Flush explicitly: C3 USJ ep1_conf at +0x4,
     * wr_done = bit 0. */
    *(volatile uint32_t *)0x60043004u = 1u;
    /* Breakpoint (cause 3) is the semihosting exit chain - let it through.
     * Every other fault parks here: chaining produced a second fault inside
     * the chained handler, which reset the chip and destroyed the evidence. */
    if ((mcause & 0x7fffffffu) != 3u) {
        for (;;) {
        }
    }
}

__attribute__((used)) void llgo_osal_trap_dispatch(uint32_t mcause) {
    if ((int32_t)mcause >= 0) {
        /* Exception: the naked entry chains to the boot trap instead. */
        return;
    }
    uint32_t line = mcause & 0x7fffffffu;
    llgo_osal_trap_count++;
    if (line == OSAL_INT_OFFSET) {
        /* FIQ line-1 dispatch counter (storm forensics: traps vs real
         * handler work vs staged posts). */
        extern volatile uint32_t llgo_osal_isr_put_count;
        llgo_osal_isr_fn_count++;
        s_storm_skip++;
        if (llgo_osal_isr_put_count != s_storm_last_put) {
            s_storm_last_put = llgo_osal_isr_put_count;
            s_storm_skip = 0;
        }
        if (s_storm_skip > OSAL_STORM_K) {
            osal_storm_mask();
            s_storm_skip = 0;
        }
    }
    llgo_osal_trap_last_cause = mcause;
    llgo_osal_trap_ring[llgo_osal_trap_ring_idx & 7u] = mcause;
    llgo_osal_trap_ring_idx++;
    if (line >= OSAL_INT_OFFSET && line - OSAL_INT_OFFSET < OSAL_INT_COUNT) {
        osal_isr_entry_t e = s_osal_handlers[line - OSAL_INT_OFFSET];
        if (e.fn != 0) {
            /* Vendor-parity priority ladder (measured on the pinned-IDF
             * control build's _tee_interrupt_handler): raise CPU_INT_THRESH
             * above this line's priority, re-enable global interrupts, run
             * the handler, then restore. The wifi blob is written for that
             * regime - its critical sections expect interrupts to come back
             * on inside the FIQ frame - and the emulator latches a level
             * line at the CPU (mip bit stays set) until the threshold is
             * raised past it, which is what stops the storm. */
            uint32_t old_thresh = OSAL_REG32(OSAL_THRESH_REG);
            uint32_t prio = OSAL_REG32(OSAL_PRIO_REG(line));
            OSAL_REG32(OSAL_THRESH_REG) = prio + 1u;
            __asm__ volatile ("csrrs zero, mstatus, %0" :: "r"(0x8u));
            llgo_osal_isr_nest++; /* _is_from_isr true for the handler body */
            e.fn(e.arg);
            llgo_osal_isr_nest--;
            __asm__ volatile ("csrrc zero, mstatus, %0" :: "r"(0x8u));
            OSAL_REG32(OSAL_THRESH_REG) = old_thresh;
        } else {
            /* Spurious or unhandled: make the state register-visible. */
            llgo_osal_yield_from_isr_count += 0x10000;
        }
    }
}

/* Naked trap entry: mtvec lands here (direct mode, or any vectored slot -
 * see the jump table below).
 *
 * Frame: ra + a0-a7 + t0-t6 (16 words, 64 bytes) above the interrupted sp;
 * everything else is callee-saved by contract. Exceptions jump through to
 * llgo_osal_prev_mtvec with registers restored; interrupts dispatch in C
 * and mret back.
 */
__attribute__((naked, aligned(64))) void llgo_osal_trap_entry(void) {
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
         * The chain target rides in t0, loaded after every other restore. */
        "3: csrr a5, mepc\n"
        "   bnez a5, 2f\n"
        "   mv a0, sp\n"
        "   call llgo_osal_nullcall_report\n"
        "1: j 1b\n"
        "2: mv a0, sp\n"
        "   call llgo_osal_exc_report\n"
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

/* NULL-call diagnosis: the blob dispatched through an unregistered pointer
 * slot. Print the return-address candidates off the current stack, then the
 * ROM-slot values that late-boot dumps cannot show. */
__attribute__((used)) void llgo_osal_nullcall_report(uintptr_t sp) {
    char b[80];
    int n = snprintf(b, sizeof b, "wifi-raw-c3: NULL-call trap; stack=%x\n",
                     (unsigned)sp);
    write(1, b, (size_t)n);
    for (int i = 0; i < 64; i++) {
        uintptr_t v = ((uintptr_t *)sp)[i];
        if (v >= 0x42000000u && v < 0x42090000u && (v & 1) == 0) {
            n = snprintf(b, sizeof b, "wifi-raw-c3:  sp[%d]=%x\n", i, (unsigned)v);
            write(1, b, (size_t)n);
        }
    }
}

/* CPU_INT_THRESH: the vendor firmware runs it at 1 (measured on the
 * pinned-IDF control build mid-flow); our baremetal boot leaves it at 0,
 * and with the threshold open the wifi line storms - sync once here, at
 * IntrInit, before any wifi interrupt can matter. Rewriting the matrix or
 * the threshold while the stack is live makes the emu re-evaluate the line
 * mid-flow, which reads as a spurious FIQ with nothing to ack. */
static void osal_intr_set_thresh(void) {
    OSAL_REG32(OSAL_THRESH_REG) = 1u;
}

/* mtvec slot table: one "j llgo_osal_trap_entry" per slot, in .bss. The
 * emu's core forces mtvec into vectored mode (reads come back base|1), so
 * line N enters at table+4*N - every slot holds the same jump into the
 * shared naked entry, so any base truncation still lands on a valid slot.
 * The table is written at runtime (pure RAM, no flash-store fault) and
 * INSTALLED AT ITS INSTRUCTION-BUS ALIAS: the C3 maps the SRAM data window
 * at 0x3fc80000 and the same physical blocks at 0x40380000 (+0x00700000);
 * mtvec fetches through the instruction bus, and the data-window address
 * faults as an instruction access (mcause=1 loop, measured). The jal from
 * the aliased slot into the flash text window reaches (the whole image is
 * well within the +/-1 MiB jal span of the slot table's alias). */
__attribute__((aligned(256))) static uint32_t s_mtvec_slots[64];

/* A 12-byte trampoline in the SRAM the slots can reach: the slots' jal is
 * PC-relative and the table executes at its instruction-bus alias, so a
 * direct jal into the flash window is off by the alias delta and out of
 * the +-1 MiB jal span (measured: the CPU spun on slot 0, trap_count 0).
 * The trampoline loads the absolute entry address and jalr's - valid from
 * either bus view. Encoded at init into a .bss buffer:
 *   lui  t1, %hi(entry); addi t1, t1, %lo(entry); jalr x0, 0(t1)
 */
static uint32_t s_isr_tramp[4];

/* Standard J-type immediate split: inst[31]=imm[20], inst[30:21]=imm[10:1],
 * inst[20]=imm[11], inst[19:12]=imm[19:12]. */
static uint32_t osal_j_encoding(intptr_t off) {
    uint32_t imm = (uint32_t)off;
    return (uint32_t)0x0000006fu          /* jal x0, rd=0 */
         | ((imm >> 20) & 0x1u) << 31
         | ((imm >> 1) & 0x3ffu) << 21
         | ((imm >> 11) & 0x1u) << 20
         | ((imm >> 12) & 0xffu) << 12;
}

/* Data window -> instruction window alias for the C3 SRAM. */
#define OSAL_RAM_IRAM_DELTA 0x00700000u

static void osal_mtvec_table_init(void) {
    extern void llgo_osal_trap_entry(void);
    uintptr_t entry = (uintptr_t)&llgo_osal_trap_entry;
    /* lui t1, hi20(entry) - the addi below carries the low 12 bits with
       its sign, so round %hi up when %lo >= 0x800. */
    uint32_t lo = entry & 0xFFFu;
    uint32_t hi = (entry >> 12) + ((lo >= 0x800u) ? 1u : 0u);
    s_isr_tramp[0] = ((hi & 0xFFFFFu) << 12) | (6u << 7) | 0x37u;      /* lui  t1 */
    s_isr_tramp[1] = (lo & 0x800u ? (lo | 0xFFFFF000u) : lo) << 20
                     | (6u << 15) | (6u << 7) | 0x13u;                  /* addi t1, t1, lo */
    s_isr_tramp[2] = (6u << 15) | 0x67u;                                /* jalr x0, 0(t1) */
    s_isr_tramp[3] = 0;
    for (int i = 0; i < 64; i++) {
        s_mtvec_slots[i] = osal_j_encoding((intptr_t)&s_isr_tramp[0] -
                                           (intptr_t)&s_mtvec_slots[i]);
    }
}

void llgo_osal_mtvec_reinstall(void) {
    osal_mtvec_table_init(); /* slot contents are build-stable; re-arm cheap */
    __asm__ volatile ("csrw mtvec, %0" :: "r"((uintptr_t)&s_mtvec_slots[0] + OSAL_RAM_IRAM_DELTA));
}

/* Debug hooks kept for the wifi_api probes (exc selftest, scan-start pin). */
void llgo_osal_mtvec_pin_pub(void);
void llgo_osal_mtvec_pin_pub(void) {
    llgo_osal_mtvec_reinstall();
}



/* OSAL initialization: install our trap and enable global interrupts.
 * Called once before any WiFi init (Go side), after which the matrix and
 * handler table drive the blob's interrupt setup. */
void llgo_osal_intr_init(void) {
    osal_intr_set_thresh();
    s_osal_intr_ready = true;
    /* Save the device boot trap BEFORE replacing mtvec: every exception the
     * OSAL entry sees chains to it (the EBREAK exit path lives there). */
    uint32_t prev_mtvec;
    __asm__ volatile ("csrr %0, mtvec" : "=r"(prev_mtvec));
    llgo_osal_prev_mtvec = prev_mtvec & ~3u;
    llgo_osal_mtvec_reinstall();
    osal_wr_mintthresh(osal_thresh_byte(0)); /* admit all levels */
    uint32_t mstatus;
    __asm__ volatile ("csrr %0, mstatus" : "=r"(mstatus));
    __asm__ volatile ("csrs mstatus, %0" :: "r"(1u << 3)); /* MIE */
}

/* ---- the OSI interrupt entries ---- */

/* _set_intr(cpu_no, intr_source, intr_num, intr_prio): route a peripheral
 * source to a CPU interrupt line and program its attributes. Level
 * triggered (the blob's ints are level), priority 1 for both WiFi lines
 * (IDF adapter uses LEVEL type + the passed prio). The C3's CPU lines are
 * 1..31 and mcause carries the line number directly - no S31-style +0x10
 * matrix offset. */
void llgo_osal_set_intr(int32_t cpu_no, uint32_t intr_source, uint32_t intr_num, int32_t intr_prio) {
    (void)cpu_no; /* single-hart scheduler; the matrix write targets core 0 */
    if (intr_num < OSAL_INT_OFFSET || intr_num >= OSAL_INT_OFFSET + OSAL_INT_COUNT) {
        return;
    }
    {
        char b[64];
        int n = snprintf(b, sizeof b, "wifi-raw: set_intr src=%u line=%u prio=%d\n",
                         (unsigned)intr_source, (unsigned)intr_num, (int)intr_prio);
        write(1, b, (size_t)n);
    }
    intr_matrix_set(0, intr_source, intr_num);
    esprv_intc_int_set_priority(intr_num, intr_prio & 7u);
    esprv_intc_int_set_type(intr_num, 1u /* INTR_TYPE_LEVEL */);
    s_osal_handlers[intr_num - OSAL_INT_OFFSET].fn = 0;
    s_osal_handlers[intr_num - OSAL_INT_OFFSET].arg = 0;
}

/* _set_isr(n, f, arg): register the handler for CPU interrupt n. Dispatch
 * is ours (the C3 ROM exports no handler table), so the naked entry's
 * dispatcher calls fn(arg) with the OSAL is-from-isr contract held. */
void llgo_osal_set_isr(int32_t n, void *f, void *arg) {
    if (n < OSAL_INT_OFFSET || n >= OSAL_INT_OFFSET + OSAL_INT_COUNT) {
        return;
    }
    s_osal_handlers[n - OSAL_INT_OFFSET].fn = (osal_isr_fn)f;
    s_osal_handlers[n - OSAL_INT_OFFSET].arg = arg;
}

/* Vendor INTC ground truth, read on the pinned-IDF control build at the
 * same point of the gate flow (gdb, map base 0x600C2000 - the first dump
 * pass read the +0x110 EIP_STATUS window by mistake and briefly unmapped
 * the MAC here): WIFI_MAC(0) and WIFI_PWR(2) both route to CPU line 1,
 * every other source stays unmapped, CPU_INT_THRESH sits at 1 and line 1
 * runs at priority 1. The baremetal boot leaves a zero threshold behind
 * (INTC line 1 then fires with no working priority gate and storms ~2.4M
 * traps per run), so sync the matrix to the vendor shape before the first
 * command that depends on it. */
void llgo_osal_intc_vendor_sync(void) {
    static const uint8_t vendor_lines[9] = {
        1 /* WIFI_MAC -> line 1 */, 0, 1 /* WIFI_PWR -> line 1 */,
        0, 0, 0, 0, 0, 0,
    };
    for (uint32_t src = 0; src < 9; src++) {
        intr_matrix_set(0, src, vendor_lines[src]);
    }
    esprv_intc_int_set_priority(1, 1);
    esprv_intc_int_set_type(1, 1u /* INTR_TYPE_LEVEL */);
    OSAL_REG32(OSAL_THRESH_REG) = 1u; /* CPU_INT_THRESH, vendor value */
}

/* _clear_intr: the C3 IDF adapter is an empty function (the matrix keeps
 * its routing; the source deasserts when the peripheral is quiet). Kept as
 * a real (no-op) entry so a stray call stays harmless. */
void llgo_osal_clear_intr(uint32_t intr_source, uint32_t intr_num) {
    (void)intr_source;
    (void)intr_num;
}

void llgo_osal_ints_on(uint32_t mask) {
    esprv_intc_int_enable(mask);
}

void llgo_osal_ints_off(uint32_t mask) {
    esprv_intc_int_disable(mask);
}

/* _wifi_int_disable/_wifi_int_restore: the critical section pair. Single
 * hart: mask via the memory-mapped CPU_INT_THRESH register instead of a
 * spinlock. Returns the previous threshold as the restore token. Task-
 * context entries also bump the Go-side yield-suppression counter so a
 * blocking call inside the region fails loudly instead of deadlocking
 * (espradio's yieldSuppressed rule). */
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
 * threshold masking above. The blob stores the handle in its ROM slot
 * (g_intr_lock_mux) and pairs disable/restore with it; a non-null cookie is
 * all it needs. */
void *llgo_osal_spin_lock_create(void) {
    return (void *)(uintptr_t)0x51a1;
}

void llgo_osal_spin_lock_delete(void *lock) {
    (void)lock;
}

/* _task_yield_from_isr: request a context switch from ISR context. Nothing
 * to switch on a cooperative runtime (the consumer wakes through its
 * bounded park); counted for observability. */
void llgo_osal_task_yield_from_isr(void) {
    llgo_osal_yield_from_isr_count++;
}
