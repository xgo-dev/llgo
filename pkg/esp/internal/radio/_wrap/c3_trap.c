#include <stdint.h>
#include <stdio.h>
#include "espradio.h"

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

#define C3_INTC_BASE        0x600C2000u
#define C3_INTC_ENABLE_REG  (C3_INTC_BASE + 0x104u)
#define C3_INTC_TYPE_REG    (C3_INTC_BASE + 0x108u)
#define C3_INTC_CLEAR_REG   (C3_INTC_BASE + 0x10Cu)
#define C3_INTC_PRI_REG(n)  (C3_INTC_BASE + 0x114u + (uint32_t)(n) * 4u)
#define C3_INTC_THRESH_REG  (C3_INTC_BASE + 0x194u)

#define C3_WIFI_CPU_INT     1u

/* RTC slow RAM exception record (survives resets). */
#define C3_EXC_RTC_BASE     0x50000810u
#define C3_EXC_RTC_MAGIC    0xEC5A0001u

__attribute__((used)) static uint32_t s_prev_mtvec;
static volatile uint32_t s_trap_installed;
static volatile uint32_t s_isr_kicked;
static volatile uint32_t s_hw_wifi_isr_count;
static volatile uint32_t s_hw_bt_isr_count;
static volatile uint32_t s_hw_other_isr_count;

typedef struct {
    void (*fn)(void *);
    void *arg;
} c3_irq_slot_t;

static c3_irq_slot_t s_c3_irq_slots[32];

uint32_t espradio_c3_hw_isr_count(void) { return s_hw_wifi_isr_count; }
uint32_t espradio_c3_hw_bt_isr_count(void) { return s_hw_bt_isr_count; }
uint32_t espradio_c3_other_isr_count(void) { return s_hw_other_isr_count; }

void espradio_c3_register_irq_handler(uint32_t inum, void (*fn)(void *), void *arg) {
    if (inum == 0u || inum >= 32u) return;
    s_c3_irq_slots[inum].arg = arg;
    __asm__ volatile("fence rw, rw" ::: "memory");
    s_c3_irq_slots[inum].fn = fn;
    __asm__ volatile("fence rw, rw" ::: "memory");
}

void espradio_c3_unregister_irq_handler(uint32_t inum) {
    if (inum == 0u || inum >= 32u) return;
    s_c3_irq_slots[inum].fn = NULL;
    s_c3_irq_slots[inum].arg = NULL;
    __asm__ volatile("fence rw, rw" ::: "memory");
}

uint32_t espradio_c3_take_kick(void) {
    uint32_t v = s_isr_kicked;
    if (v) s_isr_kicked = 0;
    return v;
}

void espradio_c3_set_kick(void) {
    s_isr_kicked = 1u;
}

void espradio_c3_check_rtc_exc(void) {
    volatile uint32_t *rtc = (volatile uint32_t *)C3_EXC_RTC_BASE;
    if (rtc[0] == C3_EXC_RTC_MAGIC) {
        printf("c3: PREV_EXC mcause=%08lx mepc=%08lx mtval=%08lx ra=%08lx sp=%08lx\n",
               (unsigned long)rtc[1], (unsigned long)rtc[2],
               (unsigned long)rtc[3], (unsigned long)rtc[4], (unsigned long)rtc[5]);
        rtc[0] = 0;
    }
}

__attribute__((used, noreturn))
void espradio_c3_exc_fatal(uint32_t mcause, uint32_t mepc, uint32_t mtval, uint32_t ra, uint32_t sp) {
    volatile uint32_t *rtc = (volatile uint32_t *)C3_EXC_RTC_BASE;
    rtc[0] = C3_EXC_RTC_MAGIC;
    rtc[1] = mcause;
    rtc[2] = mepc;
    rtc[3] = mtval;
    rtc[4] = ra;
    rtc[5] = sp;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    printf("\n*** C3 EXCEPTION mcause=%08lx mepc=%08lx mtval=%08lx ra=%08lx sp=%08lx ***\n",
           (unsigned long)mcause, (unsigned long)mepc, (unsigned long)mtval,
           (unsigned long)ra, (unsigned long)sp);
    if (sp >= 0x3FC80000u && sp < 0x3FCE0000u) {
        const volatile uint32_t *stk = (const volatile uint32_t *)(uintptr_t)sp;
        printf("bt:");
        for (int i = 0; i < 256 && (sp + (uint32_t)i * 4u) < 0x3FCDE100u; i++) {
            uint32_t v = stk[i];
            if ((v >= 0x42000000u && v < 0x42200000u) || (v >= 0x40380000u && v < 0x403E0000u)) {
                printf(" +%x=%08lx", i * 4, (unsigned long)v);
            }
        }
        printf("\n");
    }
    for (;;) {
        __asm__ volatile("wfi");
    }
}

__attribute__((used))
void espradio_c3_irq_dispatch(uint32_t inum) {
    if (inum == C3_WIFI_CPU_INT) {
        s_hw_wifi_isr_count++;
        espradio_enter_hw_isr();
        espradio_call_wifi_isr();
        espradio_exit_hw_isr();
        s_isr_kicked = 1u;
        return;
    }
    if (inum > 0u && inum < 32u && s_c3_irq_slots[inum].fn != NULL) {
        s_hw_bt_isr_count++;
        espradio_enter_hw_isr();
        s_c3_irq_slots[inum].fn(s_c3_irq_slots[inum].arg);
        espradio_exit_hw_isr();
        s_isr_kicked = 1u;
        return;
    }
    s_hw_other_isr_count++;
    /* Mask any unexpected line so an unserviced level line cannot storm. */
    if (inum > 0u && inum < 32u) {
        REG32(C3_INTC_ENABLE_REG) &= ~(1u << inum);
    }
}

/* Naked trap entry:
 * - Interrupts (mcause < 0): raise INTC_THRESH to 15 (no nested FIQ), save
 *   all caller-saved integer registers, dispatch in C, restore old threshold,
 *   mret. Zero Go runtime calls in ISR context.
 * - Breakpoint (mcause == 3): restore registers and chain to s_prev_mtvec
 *   (preserves semihosting exit trap in esp32c3.c).
 * - Other synchronous exceptions: save snapshot to RTC RAM, print, and halt.
 */
__attribute__((naked, aligned(4), section(".iram1.c3_trap")))
void espradio_c3_trap_entry(void) {
    __asm__ volatile(
        "addi sp, sp, -80\n"
        "sw ra,   0(sp)\n"
        "sw t0,   4(sp)\n"
        "sw t1,   8(sp)\n"
        "sw t2,  12(sp)\n"
        "sw t3,  16(sp)\n"
        "sw t4,  20(sp)\n"
        "sw t5,  24(sp)\n"
        "sw t6,  28(sp)\n"
        "sw a0,  32(sp)\n"
        "sw a1,  36(sp)\n"
        "sw a2,  40(sp)\n"
        "sw a3,  44(sp)\n"
        "sw a4,  48(sp)\n"
        "sw a5,  52(sp)\n"
        "sw a6,  56(sp)\n"
        "sw a7,  60(sp)\n"

        "csrr a0, mcause\n"
        "bgez a0, 1f\n"

        /* Asynchronous interrupt: mask nesting via INTC_THRESH = 15. */
        "li t0, 0x600C2194\n"
        "lw t1, 0(t0)\n"
        "sw t1, 64(sp)\n"
        "li t2, 15\n"
        "sw t2, 0(t0)\n"
        "fence iorw, iorw\n"

        /* Clear MSB of mcause to get CPU interrupt number 1..31. */
        "slli a0, a0, 1\n"
        "srli a0, a0, 1\n"
        "call espradio_c3_irq_dispatch\n"

        /* Restore pre-trap INTC_THRESH. */
        "fence iorw, iorw\n"
        "li t0, 0x600C2194\n"
        "lw t1, 64(sp)\n"
        "sw t1, 0(t0)\n"
        "fence iorw, iorw\n"

        "lw ra,   0(sp)\n"
        "lw t0,   4(sp)\n"
        "lw t1,   8(sp)\n"
        "lw t2,  12(sp)\n"
        "lw t3,  16(sp)\n"
        "lw t4,  20(sp)\n"
        "lw t5,  24(sp)\n"
        "lw t6,  28(sp)\n"
        "lw a0,  32(sp)\n"
        "lw a1,  36(sp)\n"
        "lw a2,  40(sp)\n"
        "lw a3,  44(sp)\n"
        "lw a4,  48(sp)\n"
        "lw a5,  52(sp)\n"
        "lw a6,  56(sp)\n"
        "lw a7,  60(sp)\n"
        "addi sp, sp, 80\n"
        "mret\n"

        /* Synchronous exception. */
        "1:\n"
        "li t0, 3\n"
        "bne a0, t0, 2f\n"
        /* Breakpoint: chain to previous mtvec (semihosting exit handler). */
        "la t0, s_prev_mtvec\n"
        "lw t0, 0(t0)\n"
        "sw t0, 68(sp)\n"
        "lw ra,   0(sp)\n"
        "lw t1,   8(sp)\n"
        "lw t2,  12(sp)\n"
        "lw t3,  16(sp)\n"
        "lw t4,  20(sp)\n"
        "lw t5,  24(sp)\n"
        "lw t6,  28(sp)\n"
        "lw a0,  32(sp)\n"
        "lw a1,  36(sp)\n"
        "lw a2,  40(sp)\n"
        "lw a3,  44(sp)\n"
        "lw a4,  48(sp)\n"
        "lw a5,  52(sp)\n"
        "lw a6,  56(sp)\n"
        "lw a7,  60(sp)\n"
        "lw t0,  68(sp)\n"
        "addi sp, sp, 80\n"
        "jr t0\n"

        /* Fatal exception: capture registers and report. */
        "2:\n"
        "csrr a1, mepc\n"
        "csrr a2, mtval\n"
        "lw a3, 0(sp)\n"
        "addi a4, sp, 80\n"
        "li t0, 0x600C2194\n"
        "li t1, 15\n"
        "sw t1, 0(t0)\n"
        "call espradio_c3_exc_fatal\n"
    );
}

/* 256-byte aligned vectored trap table at the start of .wifiiram (0x403B8000,
 * guaranteeing strict 256-byte mtvec alignment and zero flash-cache latency). */
__attribute__((naked, aligned(256), section(".c3_vectors")))
static void espradio_c3_vector_table(void) {
    __asm__ volatile(
        ".option push\n"
        ".option norvc\n"
        ".rept 32\n"
        "j espradio_c3_trap_entry\n"
        ".endr\n"
        ".option pop\n"
    );
}

/* Install our trap vector once (idempotent so WiFi and BLE can initialize in any order). */
void espradio_c3_ensure_trap_vector(void) {
    if (s_trap_installed) {
        return;
    }
    uint32_t prev;
    __asm__ volatile("csrr %0, mtvec" : "=r"(prev));
    s_prev_mtvec = prev & ~3u;
    uintptr_t vec = ((uintptr_t)espradio_c3_vector_table) | 1u;
    __asm__ volatile("csrw mtvec, %0" : : "r"(vec));
    REG32(C3_INTC_THRESH_REG) = 1u;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    s_trap_installed = 1u;
}

/* Enable global RISC-V machine interrupts (mstatus.MIE) for real-time BLE RF ISRs. */
void espradio_c3_enable_global_mie(void) {
    espradio_c3_ensure_trap_vector();
    __asm__ volatile("csrsi mstatus, 8" ::: "memory");
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}

/* Install our trap vector and enable CPU interrupt 1 (edge initially, raised to
 * priority 6 > threshold 1; espradio_wifi_int_to_level() switches to level after
 * esp_wifi_init_internal() registers the blob ISR). */
void espradio_c3_enable_wifi_isr(void) {
    /* Mask WiFi line while installing vector. */
    REG32(C3_INTC_ENABLE_REG) &= ~(1u << C3_WIFI_CPU_INT);
    REG32(C3_INTC_CLEAR_REG)  |=  (1u << C3_WIFI_CPU_INT);
    REG32(C3_INTC_CLEAR_REG)  &= ~(1u << C3_WIFI_CPU_INT);
    REG32(C3_INTC_TYPE_REG)   |=  (1u << C3_WIFI_CPU_INT); /* edge until wifi_init done */
    REG32(C3_INTC_PRI_REG(C3_WIFI_CPU_INT)) = 6u;

    espradio_c3_ensure_trap_vector();
    REG32(C3_INTC_ENABLE_REG) |= (1u << C3_WIFI_CPU_INT);
    /* Keep global MIE masked unless BLE has enabled real-time RF interrupts. */
    if (!s_hw_bt_isr_count && s_c3_irq_slots[28].fn == NULL && s_c3_irq_slots[30].fn == NULL) {
        __asm__ volatile("csrci mstatus, 8" ::: "memory");
    }
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}

void espradio_c3_dump_intc(void) {
    extern volatile unsigned int llgo_sys_calls, llgo_sys_fails, llgo_sys_last;
    uint32_t ms, mv;
    __asm__ volatile("csrr %0, mstatus" : "=r"(ms));
    __asm__ volatile("csrr %0, mtvec" : "=r"(mv));
    printf("intc: mstatus=%08lx mtvec=%08lx en=%08lx type=%08lx eip=%08lx pri1=%lu thresh=%lu map0=%lu map2=%lu\n",
           (unsigned long)ms, (unsigned long)mv,
           (unsigned long)REG32(C3_INTC_ENABLE_REG),
           (unsigned long)REG32(C3_INTC_TYPE_REG),
           (unsigned long)REG32(C3_INTC_BASE + 0x110u),
           (unsigned long)REG32(C3_INTC_PRI_REG(1)),
           (unsigned long)REG32(C3_INTC_THRESH_REG),
           (unsigned long)REG32(C3_INTC_BASE + 0u),
           (unsigned long)REG32(C3_INTC_BASE + 8u));
    printf("mac:  c34=%08lx c3c=%08lx slots=%08lx inst=%08lx rom_miss=%08lx sys=%u/%u/%08x\n",
           (unsigned long)REG32(0x60033C34u),
           (unsigned long)REG32(0x60033C3Cu),
           (unsigned long)espradio_wifi_isr_slots(),
           (unsigned long)espradio_wifi_isr_installed(),
           (unsigned long)espradio_rom_ptrs_missing(),
           llgo_sys_calls, llgo_sys_fails, llgo_sys_last);
}
