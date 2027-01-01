#include <inttypes.h>
#include <stdint.h>
#include <stdio.h>
#include "bench_clock.h"

#if defined(_MSC_VER)
__declspec(noinline)
#else
__attribute__((noinline))
#endif
static int64_t fib(int n) {
    if (n < 2) {
        return (int64_t)n;
    }
    return fib(n - 1) + fib(n - 2);
}

int main(int argc, char **argv) {
    int n = (int)bench_parse_n(argc, argv, 40);
    volatile int64_t warm = fib(20);
    (void)warm;
    int64_t t0 = bench_now_ns();
    int64_t chk = fib(n);
    int64_t elapsed = bench_now_ns() - t0;
    printf("{\"elapsed_ns\":%" PRId64 ",\"ops\":1,\"checksum\":%" PRId64 "}\n", elapsed, chk);
    return 0;
}
