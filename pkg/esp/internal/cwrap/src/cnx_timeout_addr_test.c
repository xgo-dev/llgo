/* Host coverage harness for radio/_wrap_s31/cnx_timeout_addr.c. The blob
 * callbacks only need link-time definitions on the host. */
#include "../../radio/_wrap_s31/cnx_timeout_addr.c"
#include <assert.h>
#include <stdio.h>

void cnx_assoc_timeout(void) {}
void cnx_auth_timeout(void) {}

int main(void) {
    if (llgo_cnx_assoc_timeout_p != (void *)cnx_assoc_timeout) {
        printf("FAIL assoc pointer\n");
        return 1;
    }
    if (llgo_cnx_auth_timeout_p != (void *)cnx_auth_timeout) {
        printf("FAIL auth pointer\n");
        return 1;
    }
    if (llgo_addr_cnx_assoc_timeout() != (unsigned int)(uintptr_t)cnx_assoc_timeout) {
        printf("FAIL assoc address\n");
        return 1;
    }
    printf("cnx_timeout_addr_test ok\n");
    return 0;
}
