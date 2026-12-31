/* Host coverage harness for bluedroid/_wrap/cpu1.c: the wrapper only asks
 * the core-1 owner to bring the core up and logs a failure. */
#include "../../bluedroid/_wrap/cpu1.c"
#include <stdio.h>

static int ensure_rc;
static int ensure_calls;

int32_t llgo_core1_ensure(void) { ensure_calls++; return ensure_rc; }

int main(void) {
    ensure_rc = 0;
    llgo_bt_start_cpu1();
    if (ensure_calls != 1) return 1;
    ensure_rc = -1;
    llgo_bt_start_cpu1();
    if (ensure_calls != 2) return 2;
    printf("cpu1_test ok\n");
    return 0;
}
