//go:build llgo && !wasm

package gchandoff

/*
#cgo !windows CFLAGS: -funwind-tables
#cgo !windows LDFLAGS: -pthread

#include <stdint.h>
#if defined(_WIN32)
#include <windows.h>
#else
#include <pthread.h>
#endif

uint64_t gchandoff_current_tid(void) {
#if defined(_WIN32)
	return (uint64_t)GetCurrentThreadId();
#else
	return (uint64_t)(uintptr_t)pthread_self();
#endif
}

typedef uint64_t (*gchandoff_foreign_entry_fn)(uint64_t seq, uint64_t ctid);
typedef uint64_t (*gchandoff_nested_cb_fn)(uint64_t seq);
typedef void *(*gchandoff_ret_ptr_cb_fn)(uint64_t seq);

typedef struct {
	gchandoff_foreign_entry_fn entry;
	uint64_t seq;
	uint64_t res;
	uint64_t tid;
} gchandoff_thread_arg_t;

#if defined(_WIN32)
static DWORD WINAPI gchandoff_thread_main(void *raw) {
	gchandoff_thread_arg_t *arg = (gchandoff_thread_arg_t *)raw;
	arg->tid = gchandoff_current_tid();
	arg->res = arg->entry(arg->seq, arg->tid);
	return 0;
}
#else
static void *gchandoff_thread_main(void *raw) {
	gchandoff_thread_arg_t *arg = (gchandoff_thread_arg_t *)raw;
	arg->tid = gchandoff_current_tid();
	arg->res = arg->entry(arg->seq, arg->tid);
	return NULL;
}
#endif

int32_t gchandoff_run_on_foreign_thread(
	gchandoff_foreign_entry_fn entry,
	uint64_t seq,
	uint64_t *out_res,
	uint64_t *out_tid
) {
	gchandoff_thread_arg_t arg = { entry, seq, 0, 0 };
#if defined(_WIN32)
	HANDLE h = CreateThread(NULL, 0, gchandoff_thread_main, &arg, 0, NULL);
	if (!h) {
		return -1;
	}
	WaitForSingleObject(h, INFINITE);
	CloseHandle(h);
#else
	pthread_t tid;
	if (pthread_create(&tid, NULL, gchandoff_thread_main, &arg) != 0) {
		return -1;
	}
	if (pthread_join(tid, NULL) != 0) {
		return -2;
	}
#endif
	if (out_res) {
		*out_res = arg.res;
	}
	if (out_tid) {
		*out_tid = arg.tid;
	}
	return 0;
}

uint64_t gchandoff_reenter_nested(gchandoff_nested_cb_fn cb, uint64_t seq) {
	return cb(seq);
}

void *gchandoff_call_returning_ptr(gchandoff_ret_ptr_cb_fn cb, uint64_t seq) {
	return cb(seq);
}

uint64_t gchandoff_call_panicking_cb(gchandoff_nested_cb_fn cb, uint64_t seq) {
	return cb(seq) + 1;
}
*/
import "C"

// CurrentCThreadID returns the calling OS thread identifier via C.
func CurrentCThreadID() uint64 {
	return uint64(C.gchandoff_current_tid())
}
