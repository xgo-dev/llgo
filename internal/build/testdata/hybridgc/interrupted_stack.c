#include "hybridgc.c"

int main(void) {
    const uintptr_t low = 4096u;
    assert(interrupted_stack_scan_low(low, low) == low);
#if defined(__x86_64__) || (defined(__APPLE__) && defined(__aarch64__))
    assert(interrupted_stack_scan_low(low + 64u, low) == low);
    assert(interrupted_stack_scan_low(low + 128u, low) == low);
    assert(interrupted_stack_scan_low(low + 1024u, low) == low + 896u);
#else
    assert(interrupted_stack_scan_low(low + 64u, low) == low + 64u);
    assert(interrupted_stack_scan_low(low + 1024u, low) == low + 1024u);
#endif
    return 0;
}
