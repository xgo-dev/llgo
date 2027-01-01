/* Host coverage harness for radio/_wrap/lib.c. Replaces _write with a capture
 * buffer and drives the printf formatter across every conversion, flag and
 * width branch, plus puts/putchar and the _sbrk bump allocator. */
#include <stdint.h>
#include <stddef.h>
#include <string.h>

static int entropy_ok;
int espradio_entropy_fill(void *buf, size_t len) {
    if (!entropy_ok) return -1;
    memset(buf, 0x5a, len);
    return 0;
}

#include "../../radio/lib.c"
#include <assert.h>
#include <limits.h>
#include <setjmp.h>
#include <stdio.h>

static char cap[4096];
static size_t cap_len;
static int write_calls;
static jmp_buf abort_jump;
static int expect_abort;

ssize_t _write(int fd, const void *buf, size_t count) {
    (void)fd;
    write_calls++;
    if (cap_len + count <= sizeof cap) {
        memcpy(cap + cap_len, buf, count);
        cap_len += count;
        cap[cap_len] = 0;
    }
    if (expect_abort) longjmp(abort_jump, 1);
    return (ssize_t)count;
}

static int call_vprintf(const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    int r = __wrap_vprintf(fmt, ap);
    va_end(ap);
    return r;
}

static void reset(void) {
    cap_len = 0;
    cap[0] = 0;
    write_calls = 0;
}

static int expect(const char *want) {
    if (cap_len != strlen(want) || memcmp(cap, want, cap_len) != 0) {
        printf("FAIL: got '%s' (%zu) want '%s'\n", cap, cap_len, want);
        return 1;
    }
    return 0;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    /* ---- basic text and %% ---- */
    reset();
    CHECK(__wrap_printf("hello") == 5);
    CHECK(expect("hello") == 0);

    reset();
    CHECK(__wrap_printf("100%% %c %s", 'x', "str") == 10);
    CHECK(expect("100% x str") == 0);

    reset();
    CHECK(__wrap_printf("%s", (const char *)NULL) == 6);
    CHECK(expect("(null)") == 0);

    /* ---- signed integers ---- */
    reset();
    CHECK(__wrap_printf("%d %i", -42, 7) == 5);
    CHECK(expect("-42 7") == 0);

    reset();
    CHECK(__wrap_printf("%d", 0) == 1);
    CHECK(expect("0") == 0);

    reset();
    CHECK(__wrap_printf("%lld", (long long)INT64_MIN) == 20);
    CHECK(expect("-9223372036854775808") == 0);

    reset();
    CHECK(__wrap_printf("%lld", (long long)INT64_MAX) == 19);
    CHECK(expect("9223372036854775807") == 0);

    /* ---- unsigned/hex/pointer ---- */
    reset();
    CHECK(__wrap_printf("%u %x %X", 4294967295u, 0xdeadbeefu, 0xABCDu) == 24);
    CHECK(expect("4294967295 deadbeef ABCD") == 0);

    reset();
    CHECK(__wrap_printf("%llu %llx %llX", 0ULL, 0ULL, 0ULL) == 5);
    CHECK(expect("0 0 0") == 0);

    reset();
    CHECK(__wrap_printf("%llu", 18446744073709551615ULL) == 20);
    CHECK(expect("18446744073709551615") == 0);

    reset();
    CHECK(__wrap_printf("%p", (void *)0x1234) == 6);
    CHECK(expect("0x1234") == 0);

    /* ---- width, zero padding, left alignment, precision, length mods ---- */
    reset();
    CHECK(__wrap_printf("[%5d][%-5d][%05d]", 42, 42, 42) == 21);
    CHECK(expect("[   42][   42][00042]") == 0);

    reset();
    CHECK(__wrap_printf("[%5x][%05X][%5u]", 0xab, 0xab, 7) == 21);
    CHECK(expect("[   ab][000AB][    7]") == 0);

    reset();
    CHECK(__wrap_printf("[%8.3d][%-8d]", 5, -5) == 21);
    CHECK(expect("[       5][-       5]") == 0);

    reset();
    CHECK(__wrap_printf("%zu %hd %hhd %ld", (size_t)9, (short)3, (signed char)-2, 1234567890L) == 17);
    CHECK(expect("9 3 -2 1234567890") == 0);

    /* Trailing % and unknown specifier. */
    reset();
    CHECK(__wrap_printf("abc%") == 3);
    CHECK(expect("abc") == 0);

    reset();
    CHECK(__wrap_printf("[%q]") == 4);
    CHECK(expect("[%q]") == 0);

    /* NULL format yields nothing. */
    reset();
    CHECK(__wrap_printf(NULL) == 0);
    CHECK(cap_len == 0);

    /* ---- vprintf wrapper ---- */
    reset();
    CHECK(call_vprintf("%s=%d", "v", 1) == 3);
    CHECK(expect("v=1") == 0);

    /* ---- long output flushes mid-buffer (buf is 256 bytes) ---- */
    reset();
    char big[400];
    memset(big, 'a', sizeof big);
    big[sizeof big - 1] = 0;
    CHECK(__wrap_printf("%s", big) == 399);
    CHECK(cap_len == 399 && memcmp(cap, big, 399) == 0);
    CHECK(write_calls >= 2);

    /* ---- puts / putchar ---- */
    reset();
    CHECK(__wrap_puts("hi") == 3);
    CHECK(expect("hi\n") == 0);

    reset();
    CHECK(__wrap_puts(NULL) == 7);
    CHECK(expect("(null)\n") == 0);

    reset();
    CHECK(__wrap_putchar('Z') == 'Z');
    CHECK(expect("Z") == 0);

    /* ---- _sbrk bump allocator ---- */
    void *a = __wrap__sbrk(16);
    CHECK(a != (void *)-1);
    CHECK(__wrap__sbrk(0) == (char *)a + 16);
    CHECK(__wrap__sbrk(-1) == (void *)-1);
    CHECK(__wrap__sbrk(1 << 20) == (void *)-1);
    CHECK(__wrap__sbrk_r(NULL, 8) == (char *)a + 16);

    /* The hardware provider succeeds only in an active entropy window;
     * otherwise both nonempty ABI calls halt through the abort path. */
    reset();
    esp_fill_random(NULL, 0);
    CHECK(write_calls == 0);
    entropy_ok = 1;
    uint8_t got[4] = {0};
    esp_fill_random(got, sizeof got);
    CHECK(got[0] == 0x5a && got[3] == 0x5a);
    CHECK(esp_random() == 0x5a5a5a5au);
    expect_abort = 1;
    if (setjmp(abort_jump) == 0) {
        esp_fill_random(NULL, 1);
        CHECK(0);
    }
    CHECK(expect("\n*** ABORT ***\n") == 0);
    entropy_ok = 0;
    reset();
    if (setjmp(abort_jump) == 0) {
        uint8_t byte;
        esp_fill_random(&byte, sizeof byte);
        CHECK(0);
    }
    CHECK(expect("\n*** ABORT ***\n") == 0);
    reset();
    if (setjmp(abort_jump) == 0) {
        (void)esp_random();
        CHECK(0);
    }
    expect_abort = 0;
    CHECK(expect("\n*** ABORT ***\n") == 0);

    printf("lib_test ok\n");
    return 0;
}
