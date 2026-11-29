#include <stdint.h>
/* Demo-local glue for the UART probe.
 *
 * The lpcore demo needs a demo_glue.c for LP-program accessors and sleep
 * bindings; the UART surface needs no C helpers beyond its package glue
 * (uart_glue.c, synced from pkg/esp by host/make-artifact.sh), and the
 * shared app_main.c scaffold already owns the memory-ledger hook. This file
 * stays in the component's SRCS list only to keep the family pattern - an
 * otherwise empty translation unit.
 */
typedef int llgo_uart_demo_no_extra_glue;

/* The bench-timebase helper the [bench] lines read: the RISC-V cycle CSR,
 * the same tick source the baremetal backends bound their waits with, so
 * the IDF-path and baremetal-path bench numbers are one unit. */
uint32_t llgo_bench_cycles(void)
{
    uint32_t c;
    __asm__ volatile ("csrr %0, cycle" : "=r"(c));
    return c;
}
