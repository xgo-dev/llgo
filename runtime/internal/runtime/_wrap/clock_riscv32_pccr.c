/* Monotonic clock source for the RISC-V cores that implement no base cycle
 * CSR (ESP32-C3 and the rest of the IDF SOC_CPU_HAS_CSR_PC family: C2, C6,
 * H2). These cores count cycles in a custom performance-counter CSR instead:
 * IDF reads CSR 0x7e2 (`CSR_PCCR_MACHINE`, riscv/rv_utils.h) and every base
 * `csrr cycle` is an illegal instruction - measured on an ESP32-C3 board
 * (Guru Meditation, mtval carried the csrrs encoding 0xc0002573) and in
 * esp-emu, whose esp32c3 model implements the PCCR but not the base CSR.
 *
 * csrr 0x7e2 returns the low 32 bits of the core's cycle counter; RV32 can
 * observe only one half at a time, so all wrap handling lives on the Go side
 * (clock_fiber_baremetal.go). The symbol is weak: a target whose device file
 * owns a different counter overrides it (the esp32c3-flash target reads the
 * SYSTIMER unit 0 counter, which is what esp-emu models for that boot path).
 */
__attribute__((weak)) unsigned int llgoRiscv32Cycle(void)
{
    unsigned int cycles;
    __asm__ volatile ("csrr %0, 0x7e2" : "=r"(cycles));
    return cycles;
}
