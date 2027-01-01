//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

#include <stdint.h>
#include <stdio.h>
#include "espradio.h"
#include "soc/interrupts.h"

/* Interrupt wiring for the ESP32-S3 WiFi blob.
 *
 * The S3 blob ISR is invoked from the cooperative scheduler goroutine
 * (espradio_call_wifi_isr), not from a hardware trap: the baremetal port
 * keeps the WiFi CPU interrupt disabled and polls the blob's ISR table, so
 * the functions the OSI adapter calls only record the routing the blob asks
 * for and never touch INTENABLE. */

extern void espradio_mark_wifi_isr_slot(int32_t n);

void espradio_prewire_wifi_interrupts(void) {
}

void espradio_set_intr(int32_t cpu_no, uint32_t intr_source, uint32_t intr_num, int32_t intr_prio) {
    (void)intr_prio;
    intr_matrix_set((uint32_t)cpu_no, intr_source, intr_num);
    espradio_mark_wifi_isr_slot((int32_t)intr_num);
}

void espradio_clear_intr(uint32_t intr_source, uint32_t intr_num) {
    (void)intr_source;
    (void)intr_num;
}

void espradio_ints_on(uint32_t mask) {
    (void)mask;
}

void espradio_ints_off(uint32_t mask) {
    (void)mask;
}

void espradio_wifi_int_to_level(void) {
}

void espradio_wifi_int_raise_priority(void) {
}

void espradio_snapshot_intenable(void) {
}

void espradio_wifi_unmask(void) {
}

void espradio_lower_intlevel(void) {
}

#endif /* __XTENSA__ */
