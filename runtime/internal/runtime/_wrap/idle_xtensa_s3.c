/* Idle wait for the ESP32-S3: park the core in WAITI until the scheduler's
 * earliest sleeper/timer deadline instead of spinning at 240 MHz.
 *
 * Wake source: Xtensa timer 0 (CCOMPARE0 -> CPU interrupt 6, level 1). The
 * comparator counts CCOUNT, the same cycle counter the runtime clock reads,
 * so the deadline needs no conversion. CPU interrupt 6 is level 1, which
 * Xtensa delivers through the user exception vector (EXCCAUSE 4);
 * targets/device/esp/esp32s3.S routes that cause to llgo_s3_level1_vector
 * below.
 *
 * The pending timer line wakes WAITI and is then taken as a level-1
 * interrupt: the handler moves CCOMPARE0 out of reach (which clears the
 * timer interrupt condition), points EPC1 past the WAITI instruction and
 * returns with RFE. Level 1 is an exception-mode level (EXCM_LEVEL is 3), so
 * the return is RFE, which restores PS from EPS1 and clears EXCM; RFI 1
 * returns to the right PC but leaves PS.UM/PS.WOE cleared, so the windowed
 * RETW that follows faults. The line is enabled in INTENABLE only across the
 * park, so the rest of the runtime keeps running with every interrupt
 * masked. If another INTENABLE bit is already set (a firmware that enabled
 * its own interrupt), the helper leaves the scheduler's spin in charge
 * instead of masking that line.
 *
 * Register facts from ESP-IDF v6.1.1 xtensa config (core-isa.h):
 *   XCHAL_TIMER0_INTERRUPT 6 (CCOMPARE0), XCHAL_INT6_LEVEL 1,
 *   XCHAL_EXCM_LEVEL 3 (level 1 uses the user exception vector, 0x340).
 */
#include <stdint.h>

#define S3_IDLE_CPU_INT  6u
#define S3_IDLE_CPU_BIT  (1u << S3_IDLE_CPU_INT)

static inline uint32_t s3_ccount(void)
{
    uint32_t v;
    __asm__ volatile("rsr %0, ccount" : "=r"(v));
    return v;
}

static inline uint32_t s3_intenable(void)
{
    uint32_t v;
    __asm__ volatile("rsr %0, intenable" : "=r"(v));
    return v;
}

static inline void s3_set_intenable(uint32_t v)
{
    __asm__ volatile("wsr %0, intenable" :: "r"(v) : "memory");
    __asm__ volatile("rsync" ::: "memory");
}

/* llgo_s3_idle_sleep parks the core until delta_ticks CCOUNT ticks have
 * elapsed. It returns immediately (no sleep) when delta_ticks is 0, when the
 * deadline would wrap the 32-bit counter, or when an interrupt is already
 * enabled (the scheduler then keeps its spin). */
void llgo_s3_idle_sleep(uint32_t delta_ticks)
{
    if (delta_ticks == 0u) {
        return;
    }
    if (s3_intenable() != 0u) {
        return;
    }
    uint32_t now = s3_ccount();
    uint32_t target = now + delta_ticks;
    if (target <= now) {
        return;
    }
    __asm__ volatile("wsr %0, ccompare0" :: "r"(target) : "memory");
    __asm__ volatile("esync" ::: "memory");
    s3_set_intenable(S3_IDLE_CPU_BIT);
    __asm__ volatile(
        ".global llgo_s3_idle_after_waiti\n"
        "  waiti 0\n"
        "llgo_s3_idle_after_waiti:\n"
        ::: "memory");
    s3_set_intenable(0u);
}

/* Level-1 interrupt handler (user exception vector, EXCCAUSE 4). Runs with
 * the interrupted a0 in EXCSAVE1 and EXCM set; a2 is saved in EXCSAVE2
 * because the handler needs it to move CCOMPARE0 out of reach. The interrupt
 * is taken during the WAITI park, so EPC1 is set to the instruction after
 * WAITI instead of relying on the value the hardware saved. The handler
 * lives in IRAM (the vector section is in IRAM, and the jump from there is
 * range-limited) and loads no literals except the resume address. */
__asm__(
    ".section .iram.llgo_s3_level1_vector,\"ax\",@progbits\n"
    ".align 4\n"
    ".literal_position\n"
    ".Lidle_resume:\n"
    "  .long llgo_s3_idle_after_waiti\n"
    ".global llgo_s3_level1_vector\n"
    ".type llgo_s3_level1_vector,@function\n"
    "llgo_s3_level1_vector:\n"
    "  wsr a2, EXCSAVE2\n"
    "  movi a2, -1\n"
    "  wsr a2, ccompare0\n"
    "  rsync\n"
    "  l32r a2, .Lidle_resume\n"
    "  wsr a2, EPC1\n"
    "  rsync\n"
    "  rsr a2, EXCSAVE2\n"
    "  rsr a0, EXCSAVE1\n"
    "  rfe\n"
    ".size llgo_s3_level1_vector, . - llgo_s3_level1_vector\n");
