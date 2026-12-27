//go:build llgo && !wasm

package syntax

/*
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

static int syntax_cgo_add(int a, int b) {
	return a + b;
}
*/
import "C"

// CGoAdd exercises a real import "C" static C function call from package syntax.
func CGoAdd(a, b int32) int32 {
	return int32(C.syntax_cgo_add(C.int(a), C.int(b)))
}
