/* Host coverage harness for lwip/_wrap/wrap.c: verifies tcpip_init is
 * forwarded with NULL arguments. */
#include "../../../lwip/_wrap/wrap.c"
#include <stdio.h>

static int tcpip_init_calls;
static void *seen_initdone, *seen_arg;

void tcpip_init(void (*initdone)(void *), void *arg) {
    tcpip_init_calls++;
    seen_initdone = (void *)initdone;
    seen_arg = arg;
}

int main(void) {
    llgo_lwip_tcpip_init();
    if (tcpip_init_calls != 1 || seen_initdone != NULL || seen_arg != NULL) {
        printf("FAIL wrap_test\n");
        return 1;
    }
    printf("lwip_wrap_test ok\n");
    return 0;
}
