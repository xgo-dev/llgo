/* Stand-ins for the scheduler primitives the esp32s31 fiber runtime links
 * against; the campaign tree keeps them in the bluedroid glue, which this
 * smoke does not link. The target's C march is rv32imc (no A extension),
 * so the run-queue lock is the interrupt-masked flag spin a single hart
 * needs. ets_printf is the runtime clock's failure-print path, which this
 * smoke never triggers.
 */
#include <stdint.h>

static volatile uint32_t s_fiber_runq_lock;

void llgo_fiber_runq_lock(void)
{
	uint32_t old;
	__asm__ volatile("csrrci %0, mstatus, 8" : "=r"(old) :: "memory");
	while (s_fiber_runq_lock != 0) {
		/* single hart: the holder is always the interrupted context that
		 * will release before returning to this loop's priority */
	}
	s_fiber_runq_lock = 1;
}

void llgo_fiber_runq_unlock(void)
{
	s_fiber_runq_lock = 0;
	__asm__ volatile("csrsi mstatus, 8" ::: "memory");
}

int ets_printf(const char *fmt, ...)
{
	(void)fmt;
	return 0;
}
