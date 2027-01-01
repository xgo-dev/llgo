#include <inttypes.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include "bench_clock.h"

#if defined(_MSC_VER)
__declspec(noinline)
#else
__attribute__((noinline))
#endif
static size_t bsearch_idx(const int64_t *xs, size_t n, int64_t target) {
    size_t i = 0, j = n;
    while (i < j) {
        size_t h = (i + j) >> 1;
        if (xs[h] < target) {
            i = h + 1;
        } else {
            j = h;
        }
    }
    return i;
}

#if defined(_MSC_VER)
__declspec(noinline)
#else
__attribute__((noinline))
#endif
static int64_t run_lookups(const int64_t *xs, size_t len, int64_t n) {
    uint64_t state = 0x123456789abcdef0ULL;
    int64_t acc = 0;
    for (int64_t k = 0; k < n; k++) {
        state = state * 6364136223846793005ULL + 1442695040888963407ULL;
        int64_t target = (int64_t)((state >> 33) % 3000000ULL);
        acc += (int64_t)bsearch_idx(xs, len, target);
    }
    return acc;
}

int main(int argc, char **argv) {
    int64_t lookups = bench_parse_n(argc, argv, 5000000);
    const size_t array_size = 1000000;
    int64_t *xs = (int64_t *)malloc(array_size * sizeof(int64_t));
    if (!xs) {
        return 1;
    }
    for (size_t i = 0; i < array_size; i++) {
        xs[i] = (int64_t)i * 3 + 1;
    }
    volatile int64_t warm = run_lookups(xs, array_size, 1000);
    (void)warm;
    int64_t t0 = bench_now_ns();
    int64_t chk = run_lookups(xs, array_size, lookups);
    int64_t elapsed = bench_now_ns() - t0;
    printf("{\"elapsed_ns\":%" PRId64 ",\"ops\":%" PRId64 ",\"checksum\":%" PRId64 "}\n", elapsed, lookups, chk);
    free(xs);
    return 0;
}
