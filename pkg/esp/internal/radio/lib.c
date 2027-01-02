//go:build llgo && baremetal && (esp32c3flash || esp32s3)
#if !defined(ESPRADIO_S31)

#if defined(__riscv) || defined(__XTENSA__) || defined(ESPRADIO_HOST_TEST)
#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <unistd.h>

extern ssize_t _write(int fd, const void *buf, size_t count);

/* Safe bare-metal stdout/printf wrappers: newlib's stdio streams (__sglue)
 * are uninitialized on this baremetal target, so direct printf/puts/putchar
 * from closed-source blobs would fault inside _fwalk. Route them directly to
 * fd 1 (_write in targets/device/esp/esp32c3.c). */

static void raw_emit(const char *s, size_t n) {
    if (n > 0) {
        (void)_write(1, s, n);
    }
}

static size_t fmt_uint(char *dst, uint32_t v, unsigned base, int upper) {
    const char *digs = upper ? "0123456789ABCDEF" : "0123456789abcdef";
    char tmp[16];
    size_t n = 0;
    if (v == 0) {
        tmp[n++] = '0';
    } else {
        while (v != 0) {
            tmp[n++] = digs[v % base];
            v /= base;
        }
    }
    for (size_t i = 0; i < n; i++) {
        dst[i] = tmp[n - 1 - i];
    }
    return n;
}

static size_t fmt_uint64(char *out, uint64_t v, unsigned base, int upper) {
    const char *digits = upper ? "0123456789ABCDEF" : "0123456789abcdef";
    char rev[24];
    size_t n = 0;
    if (v == 0) {
        out[0] = '0';
        return 1;
    }
    while (v != 0 && n < sizeof(rev)) {
        rev[n++] = digits[v % base];
        v /= base;
    }
    for (size_t i = 0; i < n; i++) {
        out[i] = rev[n - 1 - i];
    }
    return n;
}

static int raw_vprintf(const char *fmt, va_list ap) {
    char buf[256];
    size_t pos = 0;
    int total = 0;

#define FLUSH_IF_FULL() do { if (pos >= sizeof(buf) - 32) { raw_emit(buf, pos); pos = 0; } } while (0)
#define EMIT_CH(c) do { FLUSH_IF_FULL(); buf[pos++] = (c); total++; } while (0)

    for (const char *p = fmt; p && *p; p++) {
        if (*p != '%') {
            EMIT_CH(*p);
            continue;
        }
        p++;
        int pad_zero = 0;
        int width = 0;
        if (*p == '-') p++;
        if (*p == '0') { pad_zero = 1; p++; }
        while (*p >= '0' && *p <= '9') {
            width = width * 10 + (*p - '0');
            p++;
        }
        if (*p == '.') {
            p++;
            while (*p >= '0' && *p <= '9') p++;
        }
        int is_ll = 0;
        if (*p == 'l') {
            p++;
            if (*p == 'l') { is_ll = 1; p++; }
        } else if (*p == 'z' || *p == 'h') {
            p++;
            if (*p == 'h') p++;
        }

        char spec = *p;
        if (!spec) break;
        if (spec == '%') {
            EMIT_CH('%');
        } else if (spec == 'c') {
            char c = (char)va_arg(ap, int);
            EMIT_CH(c);
        } else if (spec == 's') {
            const char *s = va_arg(ap, const char *);
            if (!s) s = "(null)";
            while (*s) EMIT_CH(*s++);
        } else if (spec == 'd' || spec == 'i') {
            int64_t v = is_ll ? va_arg(ap, int64_t) : (int64_t)va_arg(ap, int32_t);
            uint64_t uv;
            if (v < 0) { EMIT_CH('-'); uv = (uint64_t)(-(v + 1)) + 1u; }
            else { uv = (uint64_t)v; }
            char tmp[24];
            size_t n = is_ll ? fmt_uint64(tmp, uv, 10, 0) : fmt_uint(tmp, (uint32_t)uv, 10, 0);
            while ((int)n < width) { EMIT_CH(pad_zero ? '0' : ' '); width--; }
            for (size_t i = 0; i < n; i++) EMIT_CH(tmp[i]);
        } else if (spec == 'u' || spec == 'x' || spec == 'X' || spec == 'p') {
            uint64_t v;
            if (spec == 'p') {
                v = (uint64_t)(uintptr_t)va_arg(ap, void *);
                EMIT_CH('0'); EMIT_CH('x');
            } else if (is_ll) {
                v = va_arg(ap, uint64_t);
            } else {
                v = (uint64_t)va_arg(ap, uint32_t);
            }
            unsigned base = (spec == 'u') ? 10u : 16u;
            char tmp[24];
            size_t n = is_ll ? fmt_uint64(tmp, v, base, spec == 'X') : fmt_uint(tmp, (uint32_t)v, base, spec == 'X');
            while ((int)n < width) { EMIT_CH(pad_zero ? '0' : ' '); width--; }
            for (size_t i = 0; i < n; i++) EMIT_CH(tmp[i]);
        } else {
            EMIT_CH('%');
            EMIT_CH(spec);
        }
    }
    if (pos > 0) raw_emit(buf, pos);
#undef FLUSH_IF_FULL
#undef EMIT_CH
    return total;
}

int __wrap_printf(const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    int r = raw_vprintf(fmt, ap);
    va_end(ap);
    return r;
}

int __wrap_vprintf(const char *fmt, va_list ap) {
    return raw_vprintf(fmt, ap);
}

int __wrap_puts(const char *s) {
    if (!s) s = "(null)";
    size_t n = 0;
    while (s[n]) n++;
    raw_emit(s, n);
    raw_emit("\n", 1);
    return (int)n + 1;
}

int __wrap_putchar(int c) {
    char ch = (char)c;
    raw_emit(&ch, 1);
    return c;
}

#if defined(__XTENSA__)
#define ESPRADIO_HALT_LOOP() __asm__ volatile("waiti 0")
#elif defined(__riscv)
#define ESPRADIO_HALT_LOOP() __asm__ volatile("wfi")
#else
#define ESPRADIO_HALT_LOOP() __builtin_trap()
#endif

_Noreturn void __wrap_abort(void) {
    const char msg[] = "\n*** ABORT ***\n";
    raw_emit(msg, sizeof(msg) - 1);
    for (;;) { ESPRADIO_HALT_LOOP(); }
}

/* The supplicant uses these for authentication. Neither ABI has an
 * error return, so a nonempty request must not return without entropy.
 * The hardware provider is linked on the C3 flash target; the weak reference
 * keeps the host harness and other targets fail-closed. */
extern int espradio_entropy_fill(void *buf, size_t len) __attribute__((weak));

void esp_fill_random(void *buf, size_t len) {
    if (len == 0) {
        return;
    }
    if (buf == NULL || espradio_entropy_fill == NULL || espradio_entropy_fill(buf, len) != 0) {
        __wrap_abort();
    }
}

uint32_t esp_random(void) {
    uint32_t v = 0;
    if (espradio_entropy_fill == NULL || espradio_entropy_fill(&v, sizeof(v)) != 0) {
        __wrap_abort();
    }
    return v;
}

void __wrap__exit(int code) {
    __wrap_printf("\n*** EXIT %d ***\n", code);
    for (;;) { ESPRADIO_HALT_LOOP(); }
}

#if defined(__XTENSA__)
/* S3 keeps __wrap_exit beside crt1-boards.S at the end of .text; the plain
 * .text.* wildcard would otherwise pull it back to lib.c's input-file order
 * and Xtensa call8 can only reach +-512 KiB. RISC-V targets keep the normal
 * section so their image layout does not gain an orphan segment. */
__attribute__((section(".wrap_exit")))
#endif
void __wrap_exit(int code) {
    __wrap__exit(code);
}

/* __assert_func is provided by newlib. */

/* newlib stdio (clite opens stdin and stdout streams, with stdout explicitly
 * unbuffered) still allocates its FILE structs through _sbrk, so keep a small
 * dedicated pool.
 * The C3 flash profile is the SRAM-starved one: each FILE struct is ~100
 * bytes, and 512 bytes hold the two console handles plus the other few
 * streams the image opens; the rest of the SRAM goes to the GC heap window.
 * The Xtensa targets keep the 4 KiB pool. */
#if defined(__riscv)
static uint8_t s_sbrk_pool[512] __attribute__((aligned(16)));
#else
static uint8_t s_sbrk_pool[4096] __attribute__((aligned(16)));
#endif
static size_t s_sbrk_off;
void *__wrap__sbrk(ptrdiff_t incr) {
    if (incr < 0 || s_sbrk_off + (size_t)incr > sizeof(s_sbrk_pool)) {
        return (void *)-1;
    }
    void *p = &s_sbrk_pool[s_sbrk_off];
    s_sbrk_off += (size_t)incr;
    return p;
}
void *__wrap__sbrk_r(void *reent, ptrdiff_t incr) {
    (void)reent;
    return __wrap__sbrk(incr);
}

#endif

#endif
