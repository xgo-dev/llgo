//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

/* Volatile 32-bit register access for the pkg/esp baremetal backends.
 *
 * Go has no volatile: a load or store written in Go is fair game for LLVM to
 * merge (two reads of a status register become one) or to drop (a store made
 * dead by a later store to the same address). Every access here is spelled
 * `*(volatile uint32_t *)`, so each call is one bus access, in program order,
 * and nothing around it can be folded through it.
 *
 * The tick source the drivers bound their waits with is the runtime's own
 * llgoRiscv32Cycle, resolved weakly at link time (see llgo_mmio_cycles). A
 * chip whose cycle counter stays frozen reports a constant value, so callers
 * pair this deadline with an iteration cap.
 */

#include <stdint.h>

uint32_t llgo_mmio_read32(uintptr_t addr)
{
    return *(volatile uint32_t *)addr;
}

void llgo_mmio_write32(uintptr_t addr, uint32_t value)
{
    *(volatile uint32_t *)addr = value;
}

void llgo_mmio_set32(uintptr_t addr, uint32_t mask)
{
    *(volatile uint32_t *)addr |= mask;
}

void llgo_mmio_clear32(uintptr_t addr, uint32_t mask)
{
    *(volatile uint32_t *)addr &= ~mask;
}

/* The runtime already owns the chip-correct tick source: on RISC-V the weak
 * llgoRiscv32Cycle resolves to the base cycle CSR on cores that have one, to
 * the ESP32-C3 family's performance-counter CSR, or to whatever counter a
 * device file or the application supplies; on Xtensa the weak
 * llgoXtensaCycle reads CCOUNT. Calling it here instead of duplicating the
 * register read is what keeps one override authoritative for both the runtime
 * clock and every driver wait budget. */
#if defined(__XTENSA__)
extern unsigned int llgoXtensaCycle(void) __attribute__((weak));

unsigned int llgo_mmio_cycles(void)
{
    if (llgoXtensaCycle != 0) {
        return llgoXtensaCycle();
    }
    /* A link with no runtime clock (a driver package under a bare driver
     * test harness): CCOUNT is the only reading available. */
    unsigned int cycles;
    __asm__ volatile ("rsr %0, ccount" : "=r"(cycles));
    return cycles;
}
#elif defined(__riscv)
extern unsigned int llgoRiscv32Cycle(void) __attribute__((weak));

unsigned int llgo_mmio_cycles(void)
{
    if (llgoRiscv32Cycle != 0) {
        return llgoRiscv32Cycle();
    }
    /* A link with no runtime clock (a driver package under a bare driver
     * test harness): the base CSR is the only reading available. */
    unsigned int cycles;
    __asm__ volatile ("csrr %0, cycle" : "=r"(cycles));
    return cycles;
}
#else
/* Host builds have no cycle CSR; only the runtime clock (if any) exists. */
extern unsigned int llgoRiscv32Cycle(void) __attribute__((weak));

unsigned int llgo_mmio_cycles(void)
{
    return llgoRiscv32Cycle ? llgoRiscv32Cycle() : 0;
}
#endif

/* SAR (APB_SARADC / temperature sensor) ownership accounting shared by the
 * C3 ADC, temperature and radio entropy paths. One peripheral block backs the
 * ADC units, the temperature sensor and the bootloader-style entropy window.
 * The entropy window needs the block exclusively; ADC/temp/RF users may share
 * it with each other, but never while an entropy window is open. The counters
 * are touched only from task context and the core has one hart. */
#define LLGO_SAR_ADC     (1u << 0)
#define LLGO_SAR_TSENS   (1u << 1)
#define LLGO_SAR_RF      (1u << 2)
#define LLGO_SAR_ENTROPY (1u << 3)

static volatile uint32_t llgo_sar_adc_refs;
static volatile uint32_t llgo_sar_tsens_refs;
static volatile uint32_t llgo_sar_rf_refs;
static volatile uint32_t llgo_sar_entropy_refs;

int llgo_sar_owner_acquire(uint32_t owner)
{
    if (owner == LLGO_SAR_ENTROPY) {
        if (llgo_sar_entropy_refs != 0u || llgo_sar_adc_refs != 0u ||
            llgo_sar_tsens_refs != 0u || llgo_sar_rf_refs != 0u) {
            return -1;
        }
        llgo_sar_entropy_refs = 1u;
        return 0;
    }
    if (llgo_sar_entropy_refs != 0u) {
        return -1;
    }
    switch (owner) {
    case LLGO_SAR_ADC:
        llgo_sar_adc_refs++;
        return 0;
    case LLGO_SAR_TSENS:
        llgo_sar_tsens_refs++;
        return 0;
    case LLGO_SAR_RF:
        llgo_sar_rf_refs++;
        return 0;
    default:
        return -1;
    }
}

void llgo_sar_owner_release(uint32_t owner)
{
    switch (owner) {
    case LLGO_SAR_ADC:
        if (llgo_sar_adc_refs != 0u) llgo_sar_adc_refs--;
        break;
    case LLGO_SAR_TSENS:
        if (llgo_sar_tsens_refs != 0u) llgo_sar_tsens_refs--;
        break;
    case LLGO_SAR_RF:
        if (llgo_sar_rf_refs != 0u) llgo_sar_rf_refs--;
        break;
    case LLGO_SAR_ENTROPY:
        llgo_sar_entropy_refs = 0u;
        break;
    default:
        break;
    }
}
