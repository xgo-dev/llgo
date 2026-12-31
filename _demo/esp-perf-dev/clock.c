/* Cycle counter for the bare-metal perf harness.
 *
 * C3: CSR 0x7e2 (CSR_PCCR_MACHINE), the RISC-V performance counter the C3
 * implements; the base cycle CSR traps on this core. S3: Xtensa CCOUNT.
 * The board startup sets the CPU clock (C3 80 MHz, S3 240 MHz) before main.
 */
#if defined(__riscv)
unsigned int benchCycles(void)
{
    unsigned int v;
    __asm__ volatile("csrr %0, 0x7e2" : "=r"(v));
    return v;
}
#else
unsigned int benchCycles(void)
{
    unsigned int v;
    __asm__ volatile("rsr %0, ccount" : "=r"(v));
    return v;
}
#endif
