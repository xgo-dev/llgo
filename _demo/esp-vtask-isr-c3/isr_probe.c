#include <stdint.h>

extern void probe_enable_producer(void);
extern void probe_check_isr(uint32_t *ok);
extern void probe_check_after(uint32_t *ok);
extern void espradio_enter_hw_isr(void);
extern void espradio_exit_hw_isr(void);
extern void espradio_task_yield_go(void);

static volatile uint32_t isr_ok;
static volatile uint32_t after_ok;

uint32_t probe_result(void) {
    return (isr_ok ? 1u : 0u) | (after_ok ? 2u : 0u);
}

static void probe_vendor_task(void *arg) {
    (void)arg;
    probe_enable_producer();
    espradio_enter_hw_isr();
    espradio_task_yield_go();
    espradio_exit_hw_isr();
    probe_check_isr((uint32_t *)&isr_ok);
    espradio_task_yield_go();
    probe_check_after((uint32_t *)&after_ok);
}

void *probe_task_entry(void) {
    return (void *)&probe_vendor_task;
}
