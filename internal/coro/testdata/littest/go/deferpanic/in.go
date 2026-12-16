// LITTEST: POST-ABI linux/amd64
package main

import _ "unsafe"

type g struct{ id int }

//go:linkname park llgo.park
func park(gp *g)

var gp g
var result int32
var registered, early bool

func cleanup(out *int32) {
	park(&gp)
	if recover() != nil {
		*out = 7
	}
}

func local() (n int32) {
	defer cleanup(&n)
	panic("local")
}

func leaf() { panic("leaf") }

func lazy(register, early bool) {
	if register {
		defer cleanup(&result)
	} else if early {
		return
	}
	panic("shared")
}

func main() {
	go local()
	go leaf()
	go lazy(registered, early)
}

// FRONTEND-LABEL: define void @main.lazy(
// FRONTEND: br i1 %0, label %[[REGISTER:[^, ]+]], label %[[SKIP:[^, ]+]]
// FRONTEND: [[SKIP]]:
// FRONTEND: br i1 %1,
// FRONTEND: __llgo_defer_init:
// FRONTEND: [[SLOT:%[0-9]+]] = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.ThreadDeferSlot"()
// FRONTEND: [[FRAME:%[0-9]+]] = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocU"(i64 48)
// FRONTEND: store ptr [[FRAME]], ptr [[SLOT]]
// FRONTEND: __llgo_defer_setup.0:

// Both paths reach the same panic. Only the registration path contributes a frame.
// CHECK-LABEL: define void @main.lazy(
// CHECK: br i1 %0, label %[[REGISTER:[^, ]+]], label %[[BYPASS:[^ ]+]]
// CHECK: [[MINE:%[^ ]+]] = phi ptr [ %defer.frame, %__llgo_defer_init ], [ [[BYPASS_OWNER:%[^,]+]], %coro.alloc ]
// CHECK: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic$coro"
// CHECK-NEXT: %defer.slot = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.ThreadDeferSlot"()
// CHECK-NEXT: %defer.head = load ptr, ptr %defer.slot
// CHECK-NEXT: %defer.registered = icmp ne ptr [[MINE]], null
// CHECK-NEXT: %defer.owns = icmp eq ptr %defer.head, [[MINE]]
// CHECK-NEXT: %defer.active = and i1 %defer.registered, %defer.owns
// CHECK-NEXT: br i1 %defer.active, label %__llgo_defer_unwind, label %coro.final
// CHECK: [[BYPASS]]:
// CHECK-NEXT: br i1 %1, label %common.ret, label %[[UNREGISTERED:[^ ]+]]
// CHECK: common.ret:
// CHECK-NEXT: ret void
// CHECK: [[REGISTER]]:
// CHECK: [[SLOT:%[^ ]+]] = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.ThreadDeferSlot"()
// CHECK: [[FRAME:%[^ ]+]] = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocU"(i64 48)
// CHECK: __llgo_defer_init:
// CHECK: store ptr blockaddress(@main.lazy,
// CHECK-NEXT: store ptr [[FRAME_IN:%[^,]+]], ptr [[SLOT_IN:%[^,]+]],
// CHECK: %defer.frame = load ptr, ptr [[SLOT_IN]],
// CHECK: call void @main.cleanup(
// CHECK: coro.alloc:
// CHECK: [[BYPASS_OWNER]] = phi ptr [ null, %[[UNREGISTERED]] ], [ undef, %[[REGISTER]] ]
// CHECK: [[FRAME_IN]] = phi ptr [ undef, %[[UNREGISTERED]] ], [ [[FRAME]], %[[REGISTER]] ]
// CHECK: [[SLOT_IN]] = phi ptr [ undef, %[[UNREGISTERED]] ], [ [[SLOT]], %[[REGISTER]] ]
// CHECK: store ptr @main.lazy.resume
// CHECK: coro.publish.panic:
// CHECK-NEXT: store ptr @panic_marker

// CHECK-LABEL: define void @main.leaf(
// CHECK: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic$coro"
// CHECK-NOT: ThreadDeferSlot
// CHECK: store ptr @panic_marker
// CHECK-LABEL: define i32 @main.local(
// CHECK: store ptr @main.local.resume
// CHECK: [[NODE:%[^ ]+]] = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocU"(i64 24)
// CHECK: [[ARG:%[^ ]+]] = getelementptr inbounds nuw { ptr, i64, ptr }, ptr [[NODE]], i32 0, i32 2
// CHECK-NEXT: store ptr [[RESULT:%[^,]+]], ptr [[ARG]]
// CHECK: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic$coro"
// CHECK: br i1 %defer.active, label %__llgo_defer_unwind, label %coro.final
// Recovery reads the named result that was passed to cleanup.
// CHECK: [[RECOVERED:%[^ ]+]] = load volatile i32, ptr [[RESULT]],
// CHECK: %panic.escapes = and i1 %panic.active, %panic.different
// CHECK: call void @main.cleanup(
// CHECK: %coro.result = phi i32 [ [[RECOVERED]],
// CHECK: call void @llvm.sideeffect() [ "llgo.coro.result"(i32 %coro.result) ]
// CHECK: ret i32 %coro.out
// CHECK-LABEL: define internal fastcc void @main.cleanup.resume(
// CHECK: .Recover"
// CHECK: store i32 7, ptr

// LOCAL-LABEL: define i32 @main.local(
// LOCAL: [[RECOVER:_llgo_[0-9]+]]: {{.*}}preds = %__llgo_defer_unwind.rethrow
// LOCAL: [[RESULT:%[^ ]+]] = load volatile i32
// LOCAL-NEXT: ret i32 [[RESULT]]
// LOCAL: __llgo_defer_unwind.rethrow:
// LOCAL: %panic.top = load ptr, ptr %g.panic.addr
// LOCAL-NEXT: %panic.eligible = load ptr, ptr %g.recoverPanic.addr
// LOCAL-NEXT: %panic.active = icmp ne ptr %panic.top, null
// LOCAL-NEXT: %panic.different = icmp ne ptr %panic.top, %panic.eligible
// LOCAL-NEXT: %panic.escapes = and i1 %panic.active, %panic.different
// LOCAL-NEXT: br i1 %panic.escapes, label %panic.out, label %[[RECOVER]]
// LOCAL: __llgo_defer_init:
// LOCAL: [[SLOT:%[^ ]+]] = call ptr @"{{.*}}.ThreadDeferSlot"()
// LOCAL-NEXT: [[PREV:%[^ ]+]] = load ptr, ptr [[SLOT]]
// LOCAL: [[FRAME:%[^ ]+]] = call ptr @"{{.*}}.AllocU"
// LOCAL: store ptr null,
// LOCAL: store ptr [[PREV]],
// LOCAL: store ptr [[FRAME]], ptr [[SLOT]]
// LOCAL: %defer.frame = load ptr, ptr [[SLOT]]
// LOCAL-NOT: setjmp
// LOCAL: call void @"{{.*}}.Panic$coro"(
// LOCAL-NEXT: br label %panic.check
// LOCAL: call void @main.cleanup(
// LOCAL: panic.check:
// LOCAL: %defer.registered = icmp ne ptr %defer.frame, null
// LOCAL-NEXT: %defer.owns = icmp eq ptr %defer.head, %defer.frame
// LOCAL-NEXT: %defer.active = and i1 %defer.registered, %defer.owns
// LOCAL-NEXT: br i1 %defer.active, label %__llgo_defer_unwind, label %panic.out
// LEAF-LABEL: define void @main.leaf(
// LEAF: call void @"{{.*}}.Panic$coro"(
// LEAF-NEXT: br label %panic.out
// LAZY-LABEL: define void @main.lazy(
// LAZY: [[OWNER:%[^ ]+]] = phi ptr [ null, {{%[^ ]+}} ], [ %defer.frame,
// LAZY-NEXT: call void @"{{.*}}.Panic$coro"(
// LAZY-NEXT: br label %panic.check
// LAZY: %defer.frame = load ptr
// LAZY: call void @main.cleanup(
// LAZY: panic.check:
// LAZY: [[MINE:%[^ ]+]] = phi ptr [ [[OWNER]],
// LAZY: %defer.slot = call ptr @"{{.*}}.ThreadDeferSlot"()
// LAZY-NEXT: %defer.head = load ptr
// LAZY-NEXT: %defer.registered = icmp ne ptr [[MINE]], null
// LAZY-NEXT: %defer.owns = icmp eq ptr %defer.head, [[MINE]]
// LAZY-NEXT: %defer.active = and i1 %defer.registered, %defer.owns
// LAZY-NEXT: br i1 %defer.active, label %__llgo_defer_unwind, label %panic.out
