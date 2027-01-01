#ifndef BENCH_CLOCK_H
#define BENCH_CLOCK_H

#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#if defined(_WIN32)
#include <windows.h>
static inline int64_t bench_now_ns(void) {
    LARGE_INTEGER freq, counter;
    QueryPerformanceFrequency(&freq);
    QueryPerformanceCounter(&counter);
    return (int64_t)((double)counter.QuadPart * 1e9 / (double)freq.QuadPart);
}
#else
#include <time.h>
static inline int64_t bench_now_ns(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (int64_t)ts.tv_sec * 1000000000LL + (int64_t)ts.tv_nsec;
}
#endif

static inline int64_t bench_parse_n(int argc, char **argv, int64_t defval) {
    for (int i = 1; i < argc; i++) {
        if (strncmp(argv[i], "-n=", 3) == 0) {
            return strtoll(argv[i] + 3, NULL, 10);
        }
        if (strcmp(argv[i], "-n") == 0 && i + 1 < argc) {
            return strtoll(argv[i + 1], NULL, 10);
        }
    }
    return defval;
}

#endif
