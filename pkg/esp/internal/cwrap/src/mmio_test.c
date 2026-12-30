/* Host coverage harness for internal/mmio/_wrap/mmio.c. Uses an ordinary
 * static word as the "register" and a fixed runtime clock. */
#include "../../mmio/_wrap/mmio.c"
#include <assert.h>
#include <stdio.h>

static uint32_t reg;
static unsigned int cycles;
static int cycle_calls;

unsigned int llgoRiscv32Cycle(void) {
    cycle_calls++;
    return cycles;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    uintptr_t addr = (uintptr_t)&reg;
    reg = 0x12345678u;
    CHECK(llgo_mmio_read32(addr) == 0x12345678u);
    llgo_mmio_write32(addr, 0x0000000fu);
    CHECK(reg == 0x0000000fu);
    llgo_mmio_set32(addr, 0xf0u);
    CHECK(reg == 0x000000ffu);
    llgo_mmio_clear32(addr, 0x0fu);
    CHECK(reg == 0x000000f0u);

    cycles = 777u;
    CHECK(llgo_mmio_cycles() == 777u);
    CHECK(cycle_calls == 1);
    printf("mmio_test ok\n");
    return 0;
}
