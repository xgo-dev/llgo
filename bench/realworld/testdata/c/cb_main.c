#include <inttypes.h>
#include <stdint.h>
#include <stdio.h>
#include "bench_clock.h"

extern int32_t c_run_callback_loop(int64_t n);

int main(int argc, char **argv) {
    int64_t n = bench_parse_n(argc, argv, 2000000);
    volatile int32_t warm = c_run_callback_loop(1000);
    (void)warm;
    int64_t t0 = bench_now_ns();
    int64_t chk = (int64_t)c_run_callback_loop(n);
    int64_t elapsed = bench_now_ns() - t0;
    printf("{\"elapsed_ns\":%" PRId64 ",\"ops\":%" PRId64 ",\"checksum\":%" PRId64 "}\n", elapsed, n, chk);
    return 0;
}
