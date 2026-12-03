// LITTEST
// Scope: common
package main

// CHECK: [[HELLO:@[0-9]+]] = private unnamed_addr constant [5 x i8] c"hello"
// CHECK: [[BYE:@[0-9]+]] = private unnamed_addr constant [3 x i8] c"bye"
// CHECK: [[WORLD:@[0-9]+]] = private unnamed_addr constant [5 x i8] c"world"
// CHECK: [[HI:@[0-9]+]] = private unnamed_addr constant [2 x i8] c"hi"
// CHECK-LABEL: define i1 @main.f(%"{{.*}}String" %0){{.*}} {
// CHECK: [[F_LEN:%.*]] = extractvalue %"{{.*}}String" %0, 1
// CHECK-NEXT: [[F_RESULT:%.*]] = icmp sgt i64 [[F_LEN]], 2
// CHECK-NEXT: ret i1 [[F_RESULT]]

// CHECK-LABEL: define void @main.main(){{.*}} {
// CHECK: [[WORLD_SLOT:%.*]] = alloca { %"{{.*}}String" }, align 8
// CHECK-NEXT: [[BYE_SLOT:%.*]] = alloca { %"{{.*}}String" }, align 8
// CHECK-NEXT: [[HELLO_SLOT:%.*]] = alloca { %"{{.*}}String" }, align 8
// CHECK: [[DEFER_SLOT:%.*]] = call ptr @"{{.*}}ThreadDeferSlot"()
// CHECK-NEXT: [[PREV_DEFER:%.*]] = load ptr, ptr [[DEFER_SLOT]]
// CHECK: [[FRAME:%.*]] = alloca %"{{.*}}Defer", align 8
// CHECK: store ptr [[PREV_DEFER]], ptr {{%.*}}
// CHECK: store ptr [[FRAME]], ptr [[DEFER_SLOT]]
// CHECK: [[FLAGS:%.*]] = getelementptr inbounds nuw %"{{.*}}Defer", ptr [[FRAME]], i32 0, i32 1
// True branch: capture s, then bye, in direct stack slots with distinct flag bits.
// CHECK: [[HELLO_FLAGS0:%.*]] = load i64, ptr [[FLAGS]]
// CHECK-NEXT: [[HELLO_FLAGS:%.*]] = or i64 [[HELLO_FLAGS0]], 1
// CHECK-NEXT: store i64 [[HELLO_FLAGS]], ptr [[FLAGS]]
// CHECK: getelementptr inbounds nuw { %"{{.*}}String" }, ptr [[HELLO_SLOT]], i32 0, i32 0
// CHECK-NEXT: store volatile %"{{.*}}String" { ptr [[HELLO]], i64 5 }, ptr {{%.*}}
// CHECK: [[BYE_FLAGS0:%.*]] = load i64, ptr [[FLAGS]]
// CHECK-NEXT: [[BYE_FLAGS:%.*]] = or i64 [[BYE_FLAGS0]], 2
// CHECK-NEXT: store i64 [[BYE_FLAGS]], ptr [[FLAGS]]
// CHECK: getelementptr inbounds nuw { %"{{.*}}String" }, ptr [[BYE_SLOT]], i32 0, i32 0
// CHECK-NEXT: store volatile %"{{.*}}String" { ptr [[BYE]], i64 3 }, ptr {{%.*}}
// False branch: capture world and mark its own cleanup bit.
// CHECK: [[WORLD_FLAGS0:%.*]] = load i64, ptr [[FLAGS]]
// CHECK-NEXT: [[WORLD_FLAGS:%.*]] = or i64 [[WORLD_FLAGS0]], 4
// CHECK-NEXT: store i64 [[WORLD_FLAGS]], ptr [[FLAGS]]
// CHECK: getelementptr inbounds nuw { %"{{.*}}String" }, ptr [[WORLD_SLOT]], i32 0, i32 0
// CHECK-NEXT: store volatile %"{{.*}}String" { ptr [[WORLD]], i64 5 }, ptr {{%.*}}
// CHECK: [[COND:%.*]] = call i1 @main.f(%"{{.*}}String" { ptr [[HELLO]], i64 5 })
// CHECK-NEXT: br i1 [[COND]], label %{{.*}}, label %{{.*}}
// The shared cleanup tests bits in reverse registration order (4, 2, 1), then runs the outer closure.
// CHECK: [[WORLD_MASK:%.*]] = and i64 {{%.*}}, 4
// CHECK: call void @"main.main$1"()
// CHECK: [[HELLO_MASK:%.*]] = and i64 {{%.*}}, 1
// CHECK: [[BYE_MASK:%.*]] = and i64 {{%.*}}, 2
// CHECK: [[WORLD_TEXT:%.*]] = load volatile %"{{.*}}String", ptr {{%.*}}
// CHECK-NOT: FreeDeferNode
// CHECK-NEXT: call void @"{{.*}}PrintString"(%"{{.*}}String" [[WORLD_TEXT]])
// CHECK: [[BYE_TEXT:%.*]] = load volatile %"{{.*}}String", ptr {{%.*}}
// CHECK-NOT: FreeDeferNode
// CHECK-NEXT: call void @"{{.*}}PrintString"(%"{{.*}}String" [[BYE_TEXT]])
// CHECK: [[HELLO_TEXT:%.*]] = load volatile %"{{.*}}String", ptr {{%.*}}
// CHECK-NOT: FreeDeferNode
// CHECK-NEXT: call void @"{{.*}}PrintString"(%"{{.*}}String" [[HELLO_TEXT]])
// CHECK-LABEL: define void @"main.main$1"(){{.*}} {
// CHECK: call void @"{{.*}}/runtime/internal/runtime.PrintString"(%"{{.*}}String" { ptr [[HI]], i64 2 })
// CHECK-NEXT: call void @"{{.*}}/runtime/internal/runtime.PrintByte"(i8 10)
// CHECK-NEXT: ret void

func f(s string) bool {
	return len(s) > 2
}

func main() {
	defer func() {
		println("hi")
	}()
	if s := "hello"; f(s) {
		defer println(s)
	} else {
		defer println("world")
		return
	}
	defer println("bye")
}

// zLoopJoin preserves the former nextblock regression: an empty range before
// and after registration must still initialize its defer bitmask and run cleanup
// (without needing sigsetjmp because the body is panic-free).
// CHECK-LABEL: define void @main.zLoopJoin(){{.*}} {
// CHECK: [[LOOP_STR_SLOT:%[0-9]+]] = alloca { %"{{.*}}String" }, align 8
// CHECK-NEXT: [[LOOP_FLAGS:%[0-9]+]] = alloca i64, align 8
// CHECK-NEXT: store i64 0, ptr [[LOOP_FLAGS]], align 8
// CHECK-NOT: ThreadDeferSlot
// CHECK: [[FIRST_INDEX:%[0-9]+]] = phi i64
// CHECK: [[OLD_LOOP_FLAGS:%[0-9]+]] = load i64, ptr [[LOOP_FLAGS]]
// CHECK-NEXT: [[NEW_LOOP_FLAGS:%[0-9]+]] = or i64 [[OLD_LOOP_FLAGS]], 1
// CHECK-NEXT: store i64 [[NEW_LOOP_FLAGS]], ptr [[LOOP_FLAGS]]
// CHECK: [[SECOND_INDEX:%[0-9]+]] = phi i64
// CHECK: [[ACTIVE_LOOP_BIT:%[0-9]+]] = and i64 {{%[0-9]+}}, 1
// CHECK-NOT: FreeDeferNode
// CHECK: call void @"{{.*}}PrintString"(%"{{.*}}String" %{{[0-9]+}})
func zLoopJoin() {
	values := []int{}
	for range values {
	}
	defer println("loop-join")
	for range values {
	}
}
