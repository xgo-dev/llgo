// RISC-V 32-bit NS16550A UART stdio and SiFive test finisher support for QEMU virt.
#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <sys/types.h>
#include <time.h>

// QEMU virt machine MMIO addresses (hw/riscv/virt.c).
#define SIFIVE_TEST_BASE  ((volatile uint32_t *)0x00100000u)
#define SIFIVE_TEST_FAIL  0x3333u
#define SIFIVE_TEST_PASS  0x5555u

#define UART0_BASE        0x10000000u
#define UART0_THR         ((volatile uint8_t *)(UART0_BASE + 0u))
#define UART0_RBR         ((volatile uint8_t *)(UART0_BASE + 0u))
#define UART0_LSR         ((volatile uint8_t *)(UART0_BASE + 5u))
#define UART_LSR_DR       0x01u
#define UART_LSR_THRE     0x20u

// QEMU virt CLINT mtime (10 MHz timebase).
#define CLINT_MTIME_LO    ((volatile uint32_t *)0x0200bff8u)
#define CLINT_MTIME_HI    ((volatile uint32_t *)0x0200bffcu)
#define CLINT_FREQ_HZ     10000000ull

// Picolibc only builds newlib/libc/errno/errno.c for ARM targets; provide a
// weak errno storage definition for single-context RISC-V QEMU programs.
__attribute__((weak)) int errno;

static void uart_putc(char c) {
    while ((*UART0_LSR & UART_LSR_THRE) == 0u) {
    }
    *UART0_THR = (uint8_t)c;
}

static void uart_puts(const char *s) {
    while (*s != '\0') {
        uart_putc(*s++);
    }
}

static uint64_t read_mtime(void) {
    uint32_t hi0;
    uint32_t lo;
    uint32_t hi1;
    do {
        hi0 = *CLINT_MTIME_HI;
        lo = *CLINT_MTIME_LO;
        hi1 = *CLINT_MTIME_HI;
    } while (hi0 != hi1);
    return ((uint64_t)hi1 << 32) | (uint64_t)lo;
}

static int put_char(char value, FILE *stream) {
    (void)stream;
    uart_putc(value);
    return 0;
}

static int get_char(FILE *stream) {
    (void)stream;
    if ((*UART0_LSR & UART_LSR_DR) == 0u) {
        return EOF;
    }
    return (int)(*UART0_RBR);
}

ssize_t write(int fd, const void *buf, size_t n) {
    if (fd != 1 && fd != 2) {
        errno = EBADF;
        return -1;
    }
    const char *p = (const char *)buf;
    for (size_t i = 0; i < n; i++) {
        uart_putc(p[i]);
    }
    return (ssize_t)n;
}

ssize_t read(int fd, void *buf, size_t n) {
    if (fd != 0) {
        errno = EBADF;
        return -1;
    }
    if (n == 0) {
        return 0;
    }
    int ch = get_char(NULL);
    if (ch == EOF) {
        return 0;
    }
    *(char *)buf = (char)ch;
    return 1;
}

#ifdef _FDEV_SETUP_RW
static FILE console = FDEV_SETUP_STREAM(put_char, get_char, NULL, _FDEV_SETUP_RW);
FILE *const stdin = &console;
FILE *const stdout = &console;
FILE *const stderr = &console;
#endif

_Noreturn void _exit(int status) {
    if (status == 0) {
        *SIFIVE_TEST_BASE = SIFIVE_TEST_PASS;
    } else {
        uint32_t code = (uint32_t)status & 0xffffu;
        if (code == 0u) {
            code = 1u;
        }
        *SIFIVE_TEST_BASE = (code << 16) | SIFIVE_TEST_FAIL;
    }
    for (;;) {
        __asm__ volatile("wfi");
    }
}

_Noreturn void exit(int status) {
    _exit(status);
}

time_t time(time_t *result) {
    time_t now = (time_t)(read_mtime() / CLINT_FREQ_HZ);
    if (result != NULL) {
        *result = now;
    }
    return now;
}

char *getenv(const char *name) {
    (void)name;
    return NULL;
}

int usleep(unsigned usec) {
    if (usec == 0u) {
        return 0;
    }
    uint64_t ticks = (uint64_t)usec * (CLINT_FREQ_HZ / 1000000ull);
    if (ticks == 0ull) {
        ticks = 1ull;
    }
    uint64_t start = read_mtime();
    while ((read_mtime() - start) < ticks) {
    }
    return 0;
}

// Programs can provide their own RISC-V QEMU trap handler.
__attribute__((weak)) _Noreturn void riscv_qemu_handle_trap(uint32_t mcause, uint32_t mepc, uint32_t mtval) {
    (void)mcause;
    (void)mepc;
    (void)mtval;
    uart_puts("riscv-qemu: unhandled trap\n");
    _exit(1);
}
