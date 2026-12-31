#include <stdint.h>

#if defined(_MSC_VER)
__declspec(noinline)
#else
__attribute__((noinline))
#endif
int64_t c_ffi_step(int64_t x) {
    return (x * 1103515245LL + 12345LL) & 0x7fffffffLL;
}
