/* Minimal sys/lock.h for the wake-word C sources: dl_fft_table.c uses the
 * IDF _lock_t API (lazy-initialized OSAL mutexes at the final link). The
 * toolchain and llgo newlibs spell the type _LOCK_T and know nothing of
 * these names, and IDF's own header expects IDF-newlib internals - so the
 * bare-metal build carries just the surface the NN code touches. */
#ifndef _ESP_LOCK_SHIM_H
#define _ESP_LOCK_SHIM_H
typedef long _lock_t;
void _lock_init(_lock_t *plock);
void _lock_init_recursive(_lock_t *plock);
void _lock_close(_lock_t *plock);
void _lock_close_recursive(_lock_t *plock);
void _lock_acquire(_lock_t *plock);
void _lock_acquire_recursive(_lock_t *plock);
int _lock_try_acquire(_lock_t *plock);
int _lock_try_acquire_recursive(_lock_t *plock);
void _lock_release(_lock_t *plock);
void _lock_release_recursive(_lock_t *plock);
#endif
