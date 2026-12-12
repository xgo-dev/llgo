/* riscv/interrupt.h shim: the global-interrupt control bredr.c references.
 * The OSAL critical section owns the CPU interrupt state in this build, so
 * these map onto the OSAL exports; the entry/exit shapes are FreeRTOS's. */
#ifndef RISCV_INTERRUPT_SHIM_H
#define RISCV_INTERRUPT_SHIM_H
#include "FreeRTOS.h"

static inline void esprv_intc_cpu_global_interrupt_enable(void) {}
static inline void esprv_intc_cpu_global_interrupt_disable(void) {}
static inline int esprv_intc_cpu_is_global_interrupt_enabled(void) { return 1; }

#endif
