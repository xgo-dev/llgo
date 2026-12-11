// LITTEST
// Scope: common
package main

import "unsafe"

//go:linkname deferData llgo.deferData
func deferData() unsafe.Pointer

//go:linkname allocaCStr llgo.allocaCStr
func allocaCStr(string) *int8

//go:linkname cstr llgo.cstr
func cstr(string) *int8

//go:linkname printf C.printf
func printf(format *int8, __llgo_va_list ...any) int32

// C varargs defers use per-site stack slots and invoke printf under a recover
// frame. Check both the varargs capture and the LIFO cleanup path.
// CHECK: [[HELLO:@[0-9]+]] = private unnamed_addr constant [5 x i8] c"hello"
// CHECK: [[FORMAT:@[0-9]+]] = private unnamed_addr constant [4 x i8] c"%s\0A\00"
// CHECK: [[WORLD:@[0-9]+]] = private unnamed_addr constant [7 x i8] c"world\0A\00"
// CHECK: [[BYE:@[0-9]+]] = private unnamed_addr constant [5 x i8] c"bye\0A\00"
// CHECK-LABEL: define i1 @main.f(%"{{.*}}String" %0){{.*}} {
// CHECK: [[F_LEN:%.*]] = extractvalue %"{{.*}}String" %0, 1
// CHECK-NEXT: [[F_RESULT:%.*]] = icmp sgt i64 [[F_LEN]], 2
// CHECK-NEXT: ret i1 [[F_RESULT]]

// CHECK-LABEL: define void @main.main(){{.*}} {
// CHECK: [[BYE_SLOT:%[0-9]+]] = alloca { ptr }, align 8
// CHECK-NEXT: [[WORLD_SLOT:%[0-9]+]] = alloca { ptr }, align 8
// CHECK-NEXT: [[FORMAT_SLOT:%[0-9]+]] = alloca { ptr, ptr }, align 8
// CHECK: [[GO_DEFER_DATA:%.*]] = call ptr @"{{.*}}GetThreadDefer"()
// CHECK: [[COND:%.*]] = call i1 @main.f(%"{{.*}}String" { ptr [[HELLO]], i64 5 })
// CHECK: [[DEFER_SLOT:%.*]] = call ptr @"{{.*}}ThreadDeferSlot"()
// CHECK-NEXT: [[PREV_DEFER:%.*]] = load ptr, ptr [[DEFER_SLOT]]
// CHECK: [[FRAME:%.*]] = alloca %"{{.*}}Defer", align 8
// CHECK: store ptr [[PREV_DEFER]], ptr {{%.*}}
// CHECK: store ptr [[FRAME]], ptr [[DEFER_SLOT]]
// CHECK: [[FLAGS:%.*]] = getelementptr inbounds nuw %"{{.*}}Defer", ptr [[FRAME]], i32 0, i32 1
// CHECK: [[HEAD:%.*]] = getelementptr inbounds nuw %"{{.*}}Defer", ptr [[FRAME]], i32 0, i32 5
// True branch: copy the Go string to stable C storage and keep format+argument.
// CHECK: [[CSTR_BUF:%.*]] = alloca i8, i64 6
// CHECK-NEXT: [[CSTR:%.*]] = call ptr @"{{.*}}CStrCopy"(ptr [[CSTR_BUF]], %"{{.*}}String" { ptr [[HELLO]], i64 5 })
// CHECK: [[FORMAT_FLAGS0:%.*]] = load i64, ptr [[FLAGS]]
// CHECK-NEXT: [[FORMAT_FLAGS:%.*]] = or i64 [[FORMAT_FLAGS0]], 1
// CHECK-NEXT: store i64 [[FORMAT_FLAGS]], ptr [[FLAGS]]
// CHECK: [[FORMAT_SAVE:%[0-9]+]] = getelementptr inbounds nuw { ptr, ptr }, ptr [[FORMAT_SLOT]], i32 0, i32 0
// CHECK-NEXT: store volatile ptr [[FORMAT]], ptr [[FORMAT_SAVE]]
// CHECK-NEXT: [[CSTR_SAVE:%[0-9]+]] = getelementptr inbounds nuw { ptr, ptr }, ptr [[FORMAT_SLOT]], i32 0, i32 1
// CHECK-NEXT: store volatile ptr [[CSTR]], ptr [[CSTR_SAVE]]
// Common path: bye is registered after either branch.
// CHECK: [[BYE_FLAGS0:%.*]] = load i64, ptr [[FLAGS]]
// CHECK-NEXT: [[BYE_FLAGS:%.*]] = or i64 [[BYE_FLAGS0]], 4
// CHECK-NEXT: store i64 [[BYE_FLAGS]], ptr [[FLAGS]]
// CHECK: [[BYE_SAVE:%[0-9]+]] = getelementptr inbounds nuw { ptr }, ptr [[BYE_SLOT]], i32 0, i32 0
// CHECK-NEXT: store volatile ptr [[BYE]], ptr [[BYE_SAVE]]
// False branch: world has its own activation bit and stack slot.
// CHECK: [[WORLD_FLAGS0:%.*]] = load i64, ptr [[FLAGS]]
// CHECK-NEXT: [[WORLD_FLAGS:%.*]] = or i64 [[WORLD_FLAGS0]], 2
// CHECK-NEXT: store i64 [[WORLD_FLAGS]], ptr [[FLAGS]]
// CHECK: [[WORLD_SAVE:%[0-9]+]] = getelementptr inbounds nuw { ptr }, ptr [[WORLD_SLOT]], i32 0, i32 0
// CHECK-NEXT: store volatile ptr [[WORLD]], ptr [[WORLD_SAVE]]
// CHECK: br i1 [[COND]], label %{{.*}}, label %{{.*}}
// Cleanup masks appear in block layout order. The calls run in LIFO order.
// CHECK: [[BYE_MASK:%.*]] = and i64 {{%.*}}, 4
// CHECK: [[FORMAT_MASK:%.*]] = and i64 {{%.*}}, 1
// CHECK: [[WORLD_MASK:%.*]] = and i64 {{%.*}}, 2
// CHECK: [[BYE_ARG:%[0-9]+]] = getelementptr inbounds nuw { ptr }, ptr [[BYE_SLOT]], i32 0, i32 0
// CHECK-NEXT: [[BYE_CALL_FORMAT:%.*]] = load volatile ptr, ptr [[BYE_ARG]]
// CHECK-NEXT: [[BYE_RECOVER:%.*]] = call %"{{.*}}recoverState" @"{{.*}}StartRecoverFrame"(ptr @printf)
// CHECK-NEXT: call i32 (ptr, ...) @printf(ptr [[BYE_CALL_FORMAT]])
// CHECK-NEXT: call void @"{{.*}}EndRecoverFrame"(%"{{.*}}recoverState" [[BYE_RECOVER]])
// CHECK-NOT: FreeDeferNode
// CHECK: [[WORLD_ARG:%[0-9]+]] = getelementptr inbounds nuw { ptr }, ptr [[WORLD_SLOT]], i32 0, i32 0
// CHECK-NEXT: [[WORLD_CALL_FORMAT:%.*]] = load volatile ptr, ptr [[WORLD_ARG]]
// CHECK-NEXT: [[WORLD_RECOVER:%.*]] = call %"{{.*}}recoverState" @"{{.*}}StartRecoverFrame"(ptr @printf)
// CHECK-NEXT: call i32 (ptr, ...) @printf(ptr [[WORLD_CALL_FORMAT]])
// CHECK-NEXT: call void @"{{.*}}EndRecoverFrame"(%"{{.*}}recoverState" [[WORLD_RECOVER]])
// CHECK-NOT: FreeDeferNode
// CHECK: [[FORMAT_ARG:%[0-9]+]] = getelementptr inbounds nuw { ptr, ptr }, ptr [[FORMAT_SLOT]], i32 0, i32 0
// CHECK-NEXT: [[CALL_FORMAT:%.*]] = load volatile ptr, ptr [[FORMAT_ARG]]
// CHECK-NEXT: [[CSTR_ARG:%[0-9]+]] = getelementptr inbounds nuw { ptr, ptr }, ptr [[FORMAT_SLOT]], i32 0, i32 1
// CHECK-NEXT: [[CALL_CSTR:%.*]] = load volatile ptr, ptr [[CSTR_ARG]]
// CHECK-NEXT: [[FORMAT_RECOVER:%.*]] = call %"{{.*}}recoverState" @"{{.*}}StartRecoverFrame"(ptr @printf)
// CHECK-NEXT: call i32 (ptr, ...) @printf(ptr [[CALL_FORMAT]], ptr [[CALL_CSTR]])
// CHECK-NEXT: call void @"{{.*}}EndRecoverFrame"(%"{{.*}}recoverState" [[FORMAT_RECOVER]])

func f(s string) bool {
	return len(s) > 2
}

func main() {
	deferData()
	if s := "hello"; f(s) {
		defer printf(cstr("%s\n"), allocaCStr(s))
	} else {
		defer printf(cstr("world\n"))
	}
	defer printf(cstr("bye\n"))
}
