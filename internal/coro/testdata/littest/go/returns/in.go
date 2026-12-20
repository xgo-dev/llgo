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

// CHECK: [[TLS:@"[^"]+.coroHandoff"]] = external thread_local global i64
// CHECK-LABEL: define i32 @main.mixed(
// CHECK: [[FAST:%[^ ]+]] = select i1 {{%[^,]+}}, i32 3, i32 7
// CHECK: br i1 {{%[^,]+}}, label %common.ret, label %coro.alloc
// CHECK: [[OUT:%[^ ]+]] = phi i32 [ %coro.out, %AfterCoroEnd ], [ [[FAST]], %_llgo_0 ]
// CHECK-NEXT: ret i32 [[OUT]]
// CHECK: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic$coro"
// CHECK: store ptr @main.mixed.resume
// CHECK: %coro.result = phi i32 [ 0, {{[^]]+}} ], [ 7,
// CHECK: [[SLOW:%[^ ]+]] = load i32, ptr %coro.result.reload.addr
// CHECK: store ptr @panic_marker
// CHECK: %coro.out = phi i32 [ [[SLOW]], {{[^]]+}} ], [ 0, %coro.publish.panic ], [ 0, %coro.alloc ]
// CHECK-NEXT: %coro.handoff.word = ptrtoint ptr %coro.handoff to i64
// CHECK-NEXT: store i64 %coro.handoff.word, ptr [[TLS]]
// CHECK-LABEL: define void @main.worker(
// CHECK: store i64 0, ptr [[TLS]]
// CHECK-NEXT: [[EAGER:%[^ ]+]] = call i32 @main.mixed(
// CHECK-NEXT: %await.child.word = load i64, ptr [[TLS]]
// CHECK: store i64 0, ptr [[TLS]]
// CHECK: [[LATE:%[^ ]+]] = call fastcc i32 %await.resume.fn(
// CHECK: %await.result = phi i32 [ [[LATE]], %await.done ], [ [[EAGER]], %coro.park ]
// CHECK-NEXT: store i32 %await.result, ptr @main.result
// CHECK-LABEL: define internal fastcc i32 @main.mixed.resume(
// CHECK: phi i32 [ 7,
// CHECK: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic$coro"
// CHECK: store ptr @panic_marker
// CHECK: %coro.out = phi i32
// CHECK-NOT: llgo.coro.result
// CHECK: ret i32 %coro.out

// BODY-LABEL: define i32 @"main.mixed$coro"(
// BODY-NOT: call ptr @llvm.coro.begin(
// BODY: [[HANDLE:%[^ ]+]] = call ptr @llvm.coro.begin(
// BODY-NOT: call ptr @llvm.coro.begin(
// BODY: call void @llvm.coro.end(ptr [[HANDLE]],
// BODY-NOT: call ptr @llvm.coro.begin(
