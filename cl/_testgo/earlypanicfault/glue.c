// Deliberate crash glue for ./_testgo/earlypanicfault: a load from a
// permanently unmapped address raises a load access fault (mcause 5) the
// moment llgo_trigger_fault runs. 0xE0000004 sits outside every window of
// both esp32c3 and esp32s31, so neither chip nor emulator can alias it. A
// load is used instead of a store because the esp32c3 emulator silently
// accepts stores to unmapped addresses (they corrupt aliased RAM instead of
// faulting), while loads always fault.
void llgo_trigger_fault(void) {
    *(volatile int *)0xE0000004;
}

#if defined(__riscv)
/* Single-hart scheduler shim for the esp32s31 baremetal build (see the
 * earlypanicgs fixture); apps that link Bluetooth get the real
 * cross-core spinlock from the bluedroid glue. */
#include <stdint.h>

static volatile uint32_t s_fiber_runq_lock;

void llgo_fiber_runq_lock(void)
{
	uint32_t old;
	__asm__ volatile("csrrci %0, mstatus, 8" : "=r"(old) :: "memory");
	while (s_fiber_runq_lock != 0) {
	}
	s_fiber_runq_lock = 1;
}

void llgo_fiber_runq_unlock(void)
{
	s_fiber_runq_lock = 0;
	__asm__ volatile("csrsi mstatus, 8" ::: "memory");
}
#endif /* defined(__riscv) */
