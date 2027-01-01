//go:build llgo && baremetal && esp32s31

#if defined(__riscv) && defined(ESPRADIO_S31)
/* Link-time address of the blob's assoc-timeout timer callback.
 * Exposed as a data word so the Go osal timer arm path can compare the
 * callback fn without a C call on the timer path; the address shifts with
 * every link, so it must be resolved by symbol, never hardcoded. */
#include <stdint.h>

extern void cnx_assoc_timeout(void);
extern void cnx_auth_timeout(void);

void *llgo_cnx_assoc_timeout_p = (void *)cnx_assoc_timeout;
void *llgo_cnx_auth_timeout_p = (void *)cnx_auth_timeout;

unsigned int llgo_addr_cnx_assoc_timeout(void) {
    return (unsigned int)(uintptr_t)cnx_assoc_timeout;
}

#endif
