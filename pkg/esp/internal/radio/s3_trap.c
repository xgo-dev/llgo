//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

#include <stdint.h>
#include <stdio.h>
#include "espradio.h"

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

/* RTC slow-RAM exception record (survives resets). Same STORE slot layout as
 * the TinyGo S3 bring-up: STORE0 holds the marker, STORE1 EPC1, STORE2
 * EXCVADDR. */
#define S3_RTC_STORE0_REG  0x60008050u
#define S3_RTC_STORE1_REG  0x60008054u
#define S3_RTC_STORE2_REG  0x60008058u
#define S3_RTC_STORE3_REG  0x6000805Cu
#define S3_EXC_MARKER      0x55570000u
#define S3_ISR_STACK_OVERFLOW_MARKER 0x53544B4Fu /* "STKO" */

static volatile uint32_t s_isr_kicked;
static volatile uint32_t s_hw_wifi_isr_count;

uint32_t espradio_c3_hw_isr_count(void) { return s_hw_wifi_isr_count; }

uint32_t espradio_c3_take_kick(void) {
    uint32_t v = s_isr_kicked;
    if (v) s_isr_kicked = 0;
    return v;
}

void espradio_c3_set_kick(void) {
    s_isr_kicked = 1u;
}

void espradio_c3_check_rtc_exc(void) {
    uint32_t marker = REG32(S3_RTC_STORE0_REG);
    if ((marker & 0xFFFF0000u) == S3_EXC_MARKER) {
        printf("s3: PREV_EXC cause=%lu epc=%08lx vaddr=%08lx\n",
               (unsigned long)(marker & 0xFFFFu),
               (unsigned long)REG32(S3_RTC_STORE1_REG),
               (unsigned long)REG32(S3_RTC_STORE2_REG));
        REG32(S3_RTC_STORE0_REG) = 0;
    }
    if (REG32(S3_RTC_STORE3_REG) == S3_ISR_STACK_OVERFLOW_MARKER) {
        printf("s3: PREV_ISR_STACK_OVERFLOW\n");
        REG32(S3_RTC_STORE3_REG) = 0;
    }
}

/* The exception vector table is installed at boot (VECBASE) and the WiFi
 * ISR runs from the scheduler goroutine, so no trap entry is installed. */
void espradio_c3_enable_wifi_isr(void) {
}

void espradio_c3_enable_global_mie(void) {
}

void espradio_c3_register_irq_handler(uint32_t inum, void (*fn)(void *), void *arg) {
    (void)inum; (void)fn; (void)arg;
}

void espradio_c3_unregister_irq_handler(uint32_t inum) {
    (void)inum;
}

#endif /* __XTENSA__ */
