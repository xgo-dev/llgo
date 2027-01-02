/* sys_arch.h - the sys_arch types for the llgo fiber runtime port.
 *
 * Every lwIP OS object is a small integer handle into the OSAL's Go-owned
 * registry (the same discipline the wifi OSAL uses for the blob's
 * handles): lwIP stores these values in its own C memory, which the Go
 * collector does not scan - Go objects stay alive through their registry
 * entries, and a handle is never a Go pointer. The Go heap never holds a C
 * pointer either (queue items are byte copies), so the boundary is
 * pointer-free in both directions. 0 is the invalid handle.
 */
#ifndef LWIP_HDR_SYS_ARCH_PORT_H
#define LWIP_HDR_SYS_ARCH_PORT_H

#ifndef __DOXYGEN__

#include <stdint.h>

typedef uint32_t sys_sem_t;
typedef uint32_t sys_mbox_t;
typedef uint32_t sys_mutex_t;
typedef uint32_t sys_thread_t;
/* sys_arch_protect's restore token: the previous mintthresh value the
 * int-disable critical section hands back. */
typedef uint32_t sys_prot_t;

#define SYS_SEM_NULL  0u
#define SYS_MBOX_NULL 0u

/* lwIP's default validity checks dereference the object; our handles are
 * integers, so validity is a non-zero test on the stored value. */
#define sys_sem_valid(sem)          (*(sem) != SYS_SEM_NULL)
#define sys_sem_set_invalid(sem)    (*(sem) = SYS_SEM_NULL)
#define sys_mbox_valid(mbox)        (*(mbox) != SYS_MBOX_NULL)
#define sys_mbox_set_invalid(mbox)  (*(mbox) = SYS_MBOX_NULL)

#endif /* __DOXYGEN__ */

#endif /* LWIP_HDR_SYS_ARCH_PORT_H */
