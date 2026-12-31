#include <stdint.h>

#if defined(_MSC_VER)
__declspec(noinline)
#else
__attribute__((noinline))
#endif
int32_t GoPureLeafCallback(int32_t a, int32_t b) {
    uint32_t ua = (uint32_t)a;
    uint32_t ub = (uint32_t)b;
    return (int32_t)((ua * 3u + ub) ^ 0x5a5au);
}
