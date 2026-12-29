/* Monotonic clock for the ESP32-S3 fiber runtime.
 *
 * Reads the Xtensa CCOUNT cycle counter, which ticks at the CPU frequency.
 * The ROM boot loader leaves the ESP32-S3 CPU on the 40 MHz XTAL clock and
 * llgo's startup code does not raise it, so the nominal rate in
 * z_clock_freq_esp32s3.go matches the hardware. llgoTimeTicksPerUs returns
 * 0 to tell the Go side to keep that nominal rate.
 */
unsigned int llgoXtensaCycle(void)
{
    unsigned int v;
    __asm__ volatile("rsr %0, ccount" : "=r"(v));
    return v;
}

unsigned int llgoTimeTicksPerUs(void)
{
    return 0;
}
