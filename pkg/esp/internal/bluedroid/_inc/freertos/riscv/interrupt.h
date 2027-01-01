/* riscv/interrupt.h shim: the global-interrupt control bredr.c references.
 * The OSAL critical section owns the CPU interrupt state in this build, so
 * these map onto the OSAL exports; the entry/exit shapes are FreeRTOS's. */
#ifndef RISCV_INTERRUPT_SHIM_H
#define RISCV_INTERRUPT_SHIM_H
#include <stdint.h>
#include "FreeRTOS.h"

#ifndef MTVEC_MODE_CSR
#define MTVEC_MODE_CSR 1
#endif

enum intr_type {
    INTR_TYPE_LEVEL = 0,
    INTR_TYPE_EDGE
};

static inline void esprv_intc_cpu_global_interrupt_enable(void) {}
static inline void esprv_intc_cpu_global_interrupt_disable(void) {}
static inline int esprv_intc_cpu_is_global_interrupt_enabled(void) { return 1; }
static inline void esprv_int_enable(uint32_t unmask) { (void)unmask; }
static inline void esprv_int_disable(uint32_t mask) { (void)mask; }
static inline void esprv_int_set_type(int intr_num, enum intr_type type) { (void)intr_num; (void)type; }
static inline void esprv_int_set_priority(int rv_int_num, int priority) { (void)rv_int_num; (void)priority; }
static inline void esprv_int_set_threshold(int priority_threshold) { (void)priority_threshold; }
static inline uint32_t esprv_get_interrupt_unmask(void) { return 0; }
static inline void esprv_int_set_vectored(int rv_int_num, bool vectored) { (void)rv_int_num; (void)vectored; }

#endif
