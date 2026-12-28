//go:build cgo && !wasm

package c11

/*
#cgo CFLAGS: -std=c11
#cgo linux LDFLAGS: -lm
#include <errno.h>
#include <math.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

struct nb_infer_point {
	int x;
	int y;
};

extern int NBInferGoCallback(int x);

static inline int nb_infer_add(int a, int b) {
	return a + b;
}

static inline int nb_infer_point_sum(const struct nb_infer_point *p) {
	return nb_infer_add(p->x, p->y);
}

static inline size_t nb_infer_strlen_copy(char *dst, const char *src, size_t n) {
	memcpy(dst, src, n);
	return strlen(dst);
}

static inline double nb_infer_sin_abs(double x) {
	return fabs(sin(x));
}

static inline int nb_infer_errno_check(int x) {
	if (x < 0) {
		errno = EINVAL;
		return -1;
	}
	return x * 2;
}

static inline int nb_infer_loop_sum(int n) {
	int s = 0;
	for (int i = 1; i <= n; i++) {
		s += i;
	}
	return s;
}

static inline int nb_infer_rec_fact(int n) {
	if (n <= 1) return 1;
	return n * nb_infer_rec_fact(n - 1);
}

static inline int nb_infer_call_go(int x) {
	return NBInferGoCallback(x) + 1;
}
*/
import "C"

import "unsafe"

//export NBInferGoCallback
func NBInferGoCallback(x C.int) C.int {
	return x * 3
}

func nbInferAdd(a, b int) int {
	return int(C.nb_infer_add(C.int(a), C.int(b)))
}

func nbInferPointSum(x, y int) int {
	pt := C.struct_nb_infer_point{x: C.int(x), y: C.int(y)}
	return int(C.nb_infer_point_sum(&pt))
}

func nbInferStrlenCopy(s string) (int, string) {
	src := C.CString(s)
	defer C.free(unsafe.Pointer(src))
	buf := make([]byte, len(s)+1)
	n := C.nb_infer_strlen_copy((*C.char)(unsafe.Pointer(&buf[0])), src, C.size_t(len(s)+1))
	return int(n), string(buf[:n])
}

func nbInferSinAbs(x float64) float64 {
	return float64(C.nb_infer_sin_abs(C.double(x)))
}

func nbInferErrnoCheck(x int) (int, error) {
	r, err := C.nb_infer_errno_check(C.int(x))
	return int(r), err
}

func nbInferLoopSum(n int) int {
	return int(C.nb_infer_loop_sum(C.int(n)))
}

func nbInferRecFact(n int) int {
	return int(C.nb_infer_rec_fact(C.int(n)))
}

func nbInferCallGo(x int) int {
	return int(C.nb_infer_call_go(C.int(x)))
}
