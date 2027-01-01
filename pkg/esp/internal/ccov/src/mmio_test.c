/* Host coverage harness for pkg/esp/internal/mmio/mmio.c.
 *
 * The host build of mmio.c compiles the generic branch: the four volatile
 * 32-bit accessors over ordinary addresses and llgo_mmio_cycles's weak-hook
 * fallback. The Xtensa (rsr ccount) and RISC-V (csrr cycle) branches are
 * preprocessed out on the host and are not measured here.
 *
 * Built twice: as-is (weak llgoRiscv32Cycle unresolved -> cycles return 0)
 * and with -DHAVE_CYCLE (a strong llgoRiscv32Cycle is installed -> cycles
 * return its value). Both branches of the weak check are therefore covered
 * once the two profiles are merged.
 */
#include <assert.h>
#include <stdint.h>

#include "../../mmio/mmio.c"

#ifdef HAVE_CYCLE
static int cycle_calls;

unsigned int llgoRiscv32Cycle(void) {
    cycle_calls++;
    return 4321u;
}
#endif

int main(void) {
    uint32_t word = 0;

    llgo_mmio_write32((uintptr_t)&word, 0x000000F0u);
    assert(llgo_mmio_read32((uintptr_t)&word) == 0x000000F0u);

    llgo_mmio_set32((uintptr_t)&word, 0x0000000Fu);
    assert(word == 0x000000FFu);

    llgo_mmio_clear32((uintptr_t)&word, 0x0000000Fu);
    assert(word == 0x000000F0u);
    assert(llgo_mmio_read32((uintptr_t)&word) == 0x000000F0u);

#ifdef HAVE_CYCLE
    assert(llgo_mmio_cycles() == 4321u);
    assert(cycle_calls == 1);
#else
    assert(llgo_mmio_cycles() == 0u);
#endif
    /* SAR ownership tokens: shared ADC/temp/RF exclude the exclusive
     * entropy window and vice versa. */
    assert(llgo_sar_owner_acquire(0u) == -1);
    assert(llgo_sar_owner_acquire(0x10u) == -1);
    assert(llgo_sar_owner_acquire(3u) == -1);
    assert(llgo_sar_owner_acquire(1u) == 0);
    assert(llgo_sar_owner_acquire(1u) == 0);
    assert(llgo_sar_owner_acquire(2u) == 0);
    assert(llgo_sar_owner_acquire(4u) == 0);
    assert(llgo_sar_owner_acquire(8u) == -1);
    llgo_sar_owner_release(1u);
    llgo_sar_owner_release(1u);
    llgo_sar_owner_release(1u); /* underflow ignored */
    llgo_sar_owner_release(2u);
    llgo_sar_owner_release(4u);
    assert(llgo_sar_owner_acquire(8u) == 0);
    assert(llgo_sar_owner_acquire(1u) == -1);
    assert(llgo_sar_owner_acquire(2u) == -1);
    assert(llgo_sar_owner_acquire(4u) == -1);
    assert(llgo_sar_owner_acquire(8u) == -1);
    llgo_sar_owner_release(8u);
    llgo_sar_owner_release(8u);
    llgo_sar_owner_release(0u);
    llgo_sar_owner_release(0x10u);
    assert(llgo_sar_owner_acquire(1u) == 0);
    llgo_sar_owner_release(1u);
    return 0;
}
