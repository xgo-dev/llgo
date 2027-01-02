#include <stdint.h>

void probe_vendor_task(void *arg);

extern void probe_yield_go(void);
extern void probe_sleep_go(uint32_t ns);

static volatile uint32_t *live_canary;

uint32_t probe_canary_ok(void) {
    return (live_canary != 0 && *live_canary == 0x5a17c0deu) ? 1u : 0u;
}

void probe_yield_once(void) {
    probe_yield_go();
}

void probe_sleep_once(uint32_t ns) {
    probe_sleep_go(ns);
}

void *probe_task_entry(void) {
    return (void *)&probe_vendor_task;
}

void probe_vendor_task(void *arg) {
    uint32_t id = (uint32_t)(uintptr_t)arg;
    volatile uint32_t canary = 0x5a17c0deu;
    live_canary = &canary;
    for (uint32_t i = 0; i < 6; i++) {
        probe_yield_go();
        if (canary != 0x5a17c0deu) {
            probe_yield_go();
            return;
        }
    }
    probe_sleep_go(1000000u);
    if (canary == 0x5a17c0deu) {
        probe_yield_go();
    }
    live_canary = 0;
    (void)id;
}
