//go:build llgo && !wasm && !windows

package callbackleaf

/*
#include <stdint.h>

typedef uint64_t (*cb_u64_fn)(uint64_t);
typedef int32_t (*cb_ptr_fn)(int32_t *);

static cb_u64_fn g_reentry_inner_cb = 0;

void cb_leaf_set_inner(cb_u64_fn fn) {
	g_reentry_inner_cb = fn;
}

uint64_t cb_leaf_step(uint64_t x) {
	return (x ^ 0x9e3779b97f4a7c15ULL) + 17ULL;
}

uint64_t cb_leaf_run_loop(cb_u64_fn cb, uint64_t seed, int iters) {
	uint64_t acc = seed;
	for (int i = 0; i < iters; i++) {
		acc = cb(acc);
	}
	return acc;
}

uint64_t cb_leaf_reenter_inner(uint64_t x) {
	if (g_reentry_inner_cb) {
		return g_reentry_inner_cb(x + 1ULL);
	}
	return cb_leaf_step(x);
}

int32_t cb_leaf_touch_ptr(int32_t *p) {
	return (*p) * 3 + 5;
}

int32_t cb_leaf_run_ptr(cb_ptr_fn cb, int32_t *p) {
	return cb(p);
}
*/
import "C"

import "unsafe"

// Force cgo symbol emission for the helper C functions above.
var _ = unsafe.Pointer(C.cb_leaf_step)
