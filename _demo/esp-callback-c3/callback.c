#include <stdint.h>

extern void probe_middle(void);
extern void probe_wait(void);
extern void probe_c_return(uint32_t level, uint32_t ok);

static volatile uint32_t *outer_live;
static volatile uint32_t *inner_live;

uint32_t probe_canaries(void) {
    return (outer_live && *outer_live == 0x31415926u ? 1u : 0u) |
           (inner_live && *inner_live == 0x27182818u ? 2u : 0u);
}

void probe_outer(void) {
    volatile uint32_t canary = 0x31415926u;
    outer_live = &canary;
    probe_middle();
    probe_c_return(1, canary == 0x31415926u);
    outer_live = 0;
}

void probe_inner(void) {
    volatile uint32_t canary = 0x27182818u;
    inner_live = &canary;
    probe_wait();
    probe_c_return(2, canary == 0x27182818u);
    inner_live = 0;
}
