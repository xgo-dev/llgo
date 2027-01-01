#include <inttypes.h>
#include <stdint.h>
#include <stdio.h>
#include "bench_clock.h"

extern int64_t c_ffi_step(int64_t x);

#if defined(_MSC_VER)
__declspec(noinline)
#else
__attribute__((noinline))
#endif
static int64_t run_ffi(int64_t n) {
    int64_t acc = 42;
    for (int64_t i = 0; i < n; i++) {
        acc = c_ffi_step(acc);
    }
    return acc;
}

int main(int argc, char **argv) {
    int64_t n = bench_parse_n(argc, argv, 5000000);
    volatile int64_t warm = run_ffi(1000);
    (void)warm;
    int64_t t0 = bench_now_ns();
    int64_t chk = run_ffi(n);
    int64_t elapsed = bench_now_ns() - t0;
    printf("{\"elapsed_ns\":%" PRId64 ",\"ops\":%" PRId64 ",\"checksum\":%" PRId64 "}\n", elapsed, n, chk);
    return 0;
}
