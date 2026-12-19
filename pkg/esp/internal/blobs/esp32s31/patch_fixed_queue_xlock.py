#!/usr/bin/env python3
"""Patch fixed_queue.c for cross-hart list mutation safety.

The enqueue/dequeue list mutation runs on both harts (CPU1 controller-side
enqueues, CPU0 host-side dequeues), but the recursive mutex guarding it
cannot be taken reliably from CPU1 (the shim's mirror has a bounded wait,
and every osi caller ignores the lock result), so a contended critical
section ran unlocked cross-hart: a lost list node left its dequeue credit
behind and the next dequeue asserted in list_front on an empty list.

This patch moves the mutation onto a hardware amoswap spinlock and issues
the dequeue credit under the same lock, making a credit without a visible
list node impossible by construction. Idempotent: exits when the marker is
already present.
"""
import sys

p = sys.argv[1]
src = open(p).read()
if "fq_xlock_lock" in src:
    print("fixed_queue.c cross-hart patch already applied")
    sys.exit(0)

prim = '''#include "osi/fixed_queue.h"

/* [S31-RX1] cross-hart list mutation lock: the fixed_queue list is mutated
 * from both harts (CPU1 enqueues, CPU0 dequeues); the recursive-mutex
 * mirror cannot guarantee the critical section from CPU1, so the mutation
 * and its credit issue take a hardware amoswap spinlock instead. */
typedef struct { volatile uint32_t v; } fq_xlock_t;

static inline uint32_t fq_hartid(void) {
    uint32_t h;
    __asm__ volatile("csrr %0, mhartid" : "=r"(h) :: "memory");
    return h;
}

static inline void fq_xlock_lock(fq_xlock_t *l) {
    uint32_t old, h = fq_hartid();
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(old) :: "memory");
    for (;;) {
        __asm__ volatile("amoswap.w.aq %0, %1, (%2)"
                         : "=r"(old) : "r"(h), "r"(&l->v) : "memory");
        if (old == 0u) {
            break;
        }
    }
}

static inline void fq_xlock_unlock(fq_xlock_t *l) {
    __asm__ volatile("amoswap.w.rl zero, zero, (%0)" :: "r"(&l->v) : "memory");
    __asm__ volatile("csrsi mstatus, 8" ::: "memory");
}
'''

old = '#include "osi/fixed_queue.h"'
assert src.count(old) == 1, "include anchor"
src = src.replace(old, prim, 1)

old = """    osi_mutex_t lock;
    size_t capacity;"""
assert src.count(old) == 1, "struct anchor"
src = src.replace(old, """    osi_mutex_t lock;
    fq_xlock_t xlock;
    size_t capacity;""", 1)

old = """    osi_mutex_new(&ret->lock);"""
assert src.count(old) == 1, "new anchor"
src = src.replace(old, """    osi_mutex_new(&ret->lock);
    ret->xlock.v = 0u;""", 1)

old = """    osi_mutex_lock(&queue->lock, OSI_MUTEX_MAX_TIMEOUT);
    status = list_append(queue->list, data); //Check whether enqueued success
    osi_mutex_unlock(&queue->lock);"""
assert src.count(old) == 1, "enqueue anchor"
src = src.replace(old, """    fq_xlock_lock(&queue->xlock);
    status = list_append(queue->list, data); //Check whether enqueued success
    if (status == true) {
        osi_sem_give(&queue->dequeue_sem);
    }
    fq_xlock_unlock(&queue->xlock);""", 1)

old = """    if(status == true )
        osi_sem_give(&queue->dequeue_sem);"""
assert src.count(old) == 1, "enqueue give anchor"
src = src.replace(old, "", 1)

old = """    osi_mutex_lock(&queue->lock, OSI_MUTEX_MAX_TIMEOUT);
    ret = list_front(queue->list);
    list_remove(queue->list, ret);
    osi_mutex_unlock(&queue->lock);"""
assert src.count(old) == 1, "dequeue anchor"
src = src.replace(old, """    fq_xlock_lock(&queue->xlock);
    if (list_is_empty(queue->list)) {
        fq_xlock_unlock(&queue->xlock);
        osi_sem_give(&queue->enqueue_sem);
        return NULL;
    }
    ret = list_front(queue->list);
    list_remove(queue->list, ret);
    fq_xlock_unlock(&queue->xlock);""", 1)

open(p, "w").write(src)
print("fixed_queue.c cross-hart patch applied")
