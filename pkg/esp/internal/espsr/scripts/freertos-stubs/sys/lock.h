/* Minimal sys/lock.h for the wake-word C sources. dl_fft_table.c uses the
 * IDF _lock_t API to guard a lazy FFT-table cache; the engine is
 * serialized on the core-1 work slot, so the guards compile to no-ops.
 * They must stay MACROS: any real symbol reference would pull
 * libidf_libc's locks.c.obj, whose __retarget_* definitions collide with
 * the same names llgo's newlib already links (both libcs live on this
 * link line). */
#ifndef _ESP_LOCK_SHIM_H
#define _ESP_LOCK_SHIM_H
typedef long _lock_t;
#define _lock_init(l) ((void)(l), *(l) = 0)
#define _lock_init_recursive(l) ((void)(l), *(l) = 0)
#define _lock_close(l) ((void)(l))
#define _lock_close_recursive(l) ((void)(l))
#define _lock_acquire(l) ((void)(l))
#define _lock_acquire_recursive(l) ((void)(l))
#define _lock_try_acquire(l) (1)
#define _lock_try_acquire_recursive(l) (1)
#define _lock_release(l) ((void)(l))
#define _lock_release_recursive(l) ((void)(l))
#if defined(__has_include_next)
#if __has_include_next(<sys/lock.h>)
#include_next <sys/lock.h>
#endif
#endif
#endif
