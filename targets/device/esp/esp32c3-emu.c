// Emulator console hooks for the SRAM-resident ESP32-C3 target (esp32c3-emu).
//
// QEMU's esp32c3 machine wires UART0 to the host stdio (-serial mon:stdio);
// its USB-Serial/JTAG model has no host draining the TX FIFO. The flash board
// files (esp32c3.c) define the same hooks strongly through USB-Serial/JTAG,
// so this file is only pulled in by the emulator target (esp32c3-emu), which
// does not link any board C file. The definition must be strong: the Go
// runtime's weak no-op hook is linked first and would otherwise win.
//
// newlib's _write is the UART0 path (libgloss board_uart_write_char), which
// is exactly what the emulator's serial backend reads.
#include <stdint.h>
#include <unistd.h>

// newlib's libgloss _write (weak, UART0 via board_uart_write_char).
extern ssize_t _write(int fd, const void *buf, size_t n);

int32_t llgo_baremetal_write(uintptr_t fd, const void *p, int32_t n) {
    if (p == 0 || n <= 0) {
        return 0;
    }
    return (int32_t)_write((int)fd, p, (size_t)n);
}

// The emulator models SYSTIMER, but reading the cycle CSR traps. Snapshot
// both words of unit 0 so nanotime does not wrap after about 268 seconds.
static int emu_systimer_ns(int64_t *ns) {
    volatile uint32_t *conf = (volatile uint32_t *)0x60023000u;
    volatile uint32_t *op = (volatile uint32_t *)0x60023004u;
    volatile uint32_t *hi = (volatile uint32_t *)0x60023040u;
    volatile uint32_t *lo = (volatile uint32_t *)0x60023044u;
    *conf |= (1u << 0) | (1u << 30); // CLK_FO | UNIT0_WORK_EN
    *op = 1u << 30; // TIMER_UNIT_UPDATE
    for (unsigned int guard = 0; guard < (1u << 16); guard++) {
        if (*op & (1u << 29)) { // VALUE_VALID
            uint64_t ticks = ((uint64_t)(*hi & 0xfffffu) << 32) | *lo;
            // The emulated counter is 16 MHz: 62.5 ns per tick.
            *ns = (int64_t)((ticks * 125u) / 2u);
            return 1;
        }
    }
    return 0;
}

int64_t llgo_baremetal_nanotime(void) {
    static int64_t last;
    emu_systimer_ns(&last);
    return last;
}

void llgo_baremetal_sleep_ns(int64_t ns) {
    int64_t start, now;
    if (ns <= 0 || !emu_systimer_ns(&start)) {
        return;
    }
    // Without a timer interrupt, wait by polling the counter. A failed
    // snapshot returns control to the runtime instead of hanging here.
    while (emu_systimer_ns(&now) && now - start < ns) {
    }
}
