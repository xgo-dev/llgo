//go:build llgo && !wasm

package syntax

/*
#include <stdint.h>
#ifndef _WIN32
#include <pthread.h>
#endif

typedef struct {
	int x;
} syntax_box_t;

int syntax_box_add_nonblock(syntax_box_t *b, int y) {
	return b->x + y;
}

int syntax_box_add_block(syntax_box_t *b, int y) {
	return b->x + y * 10;
}

int syntax_val_add_nonblock(syntax_box_t b, int y) {
	return b.x * 2 + y;
}

int syntax_call_cdecl_cb(int (*fn)(int), int x) {
	return fn(x) + 100;
}

int32_t syntax_call_cmp_pair(int32_t (*cmp)(const void *, const void *), const void *a, const void *b) {
	return cmp(a, b);
}

#ifndef _WIN32
typedef struct {
	int32_t (*cmp)(const void *, const void *);
	const void *a;
	const void *b;
	int32_t out;
} syntax_pthread_cmp_arg_t;

static void *syntax_pthread_cmp_worker(void *raw) {
	syntax_pthread_cmp_arg_t *arg = (syntax_pthread_cmp_arg_t *)raw;
	arg->out = arg->cmp(arg->a, arg->b);
	return NULL;
}

int32_t syntax_call_cmp_on_pthread(int32_t (*cmp)(const void *, const void *), const void *a, const void *b) {
	syntax_pthread_cmp_arg_t arg = { cmp, a, b, 0 };
	pthread_t tid;
	if (pthread_create(&tid, NULL, syntax_pthread_cmp_worker, &arg) != 0) {
		return -999999;
	}
	pthread_join(tid, NULL);
	return arg.out;
}
#endif

static int syntax_cgo_add(int a, int b) {
	return a + b;
}
*/
import "C"

// CGoAdd exercises a real import "C" static C function call from package syntax.
func CGoAdd(a, b int32) int32 {
	return int32(C.syntax_cgo_add(C.int(a), C.int(b)))
}
