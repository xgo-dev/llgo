/* Single-hart scheduler shim for the esp32s31 baremetal build: the HP-core-1
 * runtime takes the same run-queue spinlock hooks the bluedroid glue provides
 * in apps that link Bluetooth, so a standalone fixture supplies no-op,
 * interrupt-masked versions here. */
#if defined(__riscv)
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
