#ifndef LLGO_TRACEBACK_H
#define LLGO_TRACEBACK_H
#include <stdint.h>
#include <stddef.h>

/* Keep this in sync with MaxFrames in stacktrace.go. */
#define LLGO_TRACEBACK_MAX (1u << 16)
/* Match the former creator walk bound. Inline storage costs 32 pointer words
 * per thread and snapshot even for an empty trace, avoiding another allocation. */
#define LLGO_TRACEBACK_CREATOR_MAX 32
typedef struct llgo_traceback_snapshot {
    struct llgo_traceback_snapshot *next;
    uint64_t id, parent;
    uintptr_t *pcs;
    uintptr_t count;
    uint32_t state;
    uintptr_t creator_count, creator_pcs[LLGO_TRACEBACK_CREATOR_MAX];
} llgo_traceback_snapshot;

/* A platform-local unwinder, installed and warmed before user code runs. */
typedef size_t (*llgo_traceback_unwinder)(void *, uintptr_t *, size_t, uintptr_t *);
typedef void (*llgo_traceback_thread_init)(void);
typedef int (*llgo_urgent_gc_handler)(int, void *, void *);
void llgo_traceback_set_unwinder(llgo_traceback_unwinder,
                                llgo_traceback_thread_init);
int llgo_traceback_set_gc_urgent_handler(llgo_urgent_gc_handler);
void *llgo_traceback_register(uint64_t, uint64_t, const uintptr_t *, uintptr_t);
uintptr_t *llgo_traceback_thread_creator(void *, uintptr_t *);
uintptr_t *llgo_traceback_creator(llgo_traceback_snapshot *, uintptr_t *);
void llgo_traceback_attach(void *);
void llgo_traceback_unregister(void *);
void llgo_traceback_detach(void *);
void llgo_traceback_release_thread(void);
int llgo_traceback_allthreads_controlled(void);
void llgo_traceback_state(void *, uint32_t);
llgo_traceback_snapshot *llgo_traceback_capture(uint64_t);
void llgo_traceback_free(llgo_traceback_snapshot *);
uintptr_t *llgo_traceback_fault_buffer(void);
void llgo_traceback_release_fault_buffer(void);

typedef struct llgo_allthreads_call {
    uintptr_t trap, args[6];
    uintptr_t r1, r2, error;
} llgo_allthreads_call;
void llgo_traceback_all_threads_syscall(llgo_allthreads_call *);

llgo_traceback_snapshot *llgo_traceback_next(llgo_traceback_snapshot *);
uintptr_t *llgo_traceback_info(llgo_traceback_snapshot *, uint64_t *,
                               uint64_t *, uintptr_t *, uint32_t *);
#endif
