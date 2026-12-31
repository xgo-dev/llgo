/* Monotonic clock for the ESP32-S3 fiber runtime.
 *
 * Reads the Xtensa CCOUNT cycle counter, which ticks at the CPU frequency.
 * llgo's S3 startup brings the CPU up to 240 MHz from the 480 MHz BBPLL (see
 * targets/device/esp/esp32s3.c), and the pm package updates the rate on
 * every CPU frequency switch through llgoS3SetTicksPerUs. The Go side
 * re-reads llgoTimeTicksPerUs on every conversion, so the nominal in
 * z_clock_freq_esp32s3.go is only the starting value.
 */
unsigned int llgoS3TicksPerUs = 240;

void llgoS3SetTicksPerUs(unsigned int mhz)
{
    llgoS3TicksPerUs = mhz;
}

unsigned int llgoXtensaCycle(void)
{
    unsigned int v;
    __asm__ volatile("rsr %0, ccount" : "=r"(v));
    return v;
}

unsigned int llgoTimeTicksPerUs(void)
{
    return llgoS3TicksPerUs;
}
