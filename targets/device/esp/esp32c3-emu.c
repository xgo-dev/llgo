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
