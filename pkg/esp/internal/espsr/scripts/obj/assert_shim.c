#include <stdint.h>
/* Bare-metal assert: the IDF libc's __assert_func would drag the panic
 * machinery in; the wake-word path only trips it on a corrupted model. */
void __assert_func(const char *file, int line, const char *func, const char *expr) {
    (void)file; (void)line; (void)func; (void)expr;
    __asm__ volatile ("ebreak");
    for (;;) {}
}
