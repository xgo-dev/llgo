/* C shims for the allocator hooks installed by llgo_gc_set_alloc_hooks.
 *
 * __wrap_malloc and friends live in Go (gc_link.go), but the hooks are C
 * function pointers. On Xtensa the Go register ABI differs from the windowed
 * C ABI, so a Go func-value indirect call passes the arguments in the wrong
 * registers; the call has to happen in C where both sides use the C ABI.
 */

#include <stddef.h>
#include <stdint.h>

typedef void *(*gc_malloc_fn)(size_t);
typedef void *(*gc_calloc_fn)(size_t, size_t);
typedef void *(*gc_realloc_fn)(void *, size_t);
typedef void (*gc_free_fn)(void *);

void *llgo_gc_hook_malloc(void *fn, size_t size) {
    return ((gc_malloc_fn)fn)(size);
}

void *llgo_gc_hook_calloc(void *fn, size_t nmemb, size_t size) {
    return ((gc_calloc_fn)fn)(nmemb, size);
}

void *llgo_gc_hook_realloc(void *fn, void *ptr, size_t size) {
    return ((gc_realloc_fn)fn)(ptr, size);
}

void llgo_gc_hook_free(void *fn, void *ptr) {
    ((gc_free_fn)fn)(ptr);
}
