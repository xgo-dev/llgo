// LITTEST: POST-ABI linux/amd64
package main

import _ "unsafe"

type g struct{ id int }

//go:linkname park llgo.park
func park(gp *g)

var gp g
var result int32
var fast, ready, wait, escapes bool

func mixed(fast, ready, wait, escapes bool) int32 {
	if fast && ready {
		return 3
	}
	if wait {
		park(&gp)
		if escapes {
			panic("escape")
		}
	}
	return 7
}

func worker() { result = mixed(fast, ready, wait, escapes) }
func main()   { go worker() }

// FRONTEND-LABEL: define i32 @main.mixed(
// FRONTEND: ret i32 3
// FRONTEND: call void @llgo.park(
// FRONTEND: ret i32 7

// CHECK-LABEL: define i32 @main.mixed(
// CHECK: [[FAST:%[^ ]+]] = select i1 {{%[^,]+}}, i32 3, i32 7
// CHECK: br i1 {{%[^,]+}}, label %common.ret, label %coro.alloc
// CHECK: [[OUT:%[^ ]+]] = phi i32 {{.*}}[ [[FAST]], %_llgo_0 ], [ [[SLOW:%[^,]+]], {{[^]]+}} ], [ 0, %coro.publish.panic ]
// CHECK-NEXT: ret i32 [[OUT]]
// CHECK: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic$coro"
// CHECK: store ptr @main.mixed.resume
// CHECK: %coro.result = phi i32 [ 0, {{[^]]+}} ], [ 7,
// CHECK: call void @llvm.sideeffect() [ "llgo.coro.result"(i32 %coro.result) ]
// CHECK: [[SLOW]] = load i32, ptr %coro.result.reload.addr
// CHECK: store ptr @panic_marker
// CHECK-LABEL: define internal fastcc void @main.mixed.resume(
// CHECK: phi i32 [ 7,
// CHECK: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic$coro"
// CHECK: call void @llvm.sideeffect() [ "llgo.coro.result"(i32 %coro.result) ]
// CHECK: store ptr @panic_marker

// BODY-LABEL: define i32 @"main.mixed$coro"(
// BODY-NOT: call ptr @llvm.coro.begin(
// BODY: [[HANDLE:%[^ ]+]] = call ptr @llvm.coro.begin(
// BODY-NOT: call ptr @llvm.coro.begin(
// BODY: call void @llvm.coro.end(ptr [[HANDLE]],
// BODY-NOT: call ptr @llvm.coro.begin(
