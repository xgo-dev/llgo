#include <stdint.h>

extern int32_t GoPureLeafCallback(int32_t a, int32_t b);

int32_t c_run_callback_loop(int64_t n) {
    int32_t acc = 7;
    for (int64_t i = 0; i < n; i++) {
        acc = GoPureLeafCallback(acc, (int32_t)i);
    }
    return acc;
}
