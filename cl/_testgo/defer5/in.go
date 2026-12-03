// LITTEST darwin/arm64 linux/amd64 windows/arm64 windows/amd64
package main

// Bind the four messages so the checks below prove which defer/panic payload
// flows through each lowering path without depending on numbered globals.
// CHECK-DAG: [[DEFER_A:@[0-9]+]] = private unnamed_addr constant [1 x i8] c"A"
// CHECK-DAG: [[DEFER_B:@[0-9]+]] = private unnamed_addr constant [1 x i8] c"B"
// CHECK-DAG: [[PANIC_MAIN:@[0-9]+]] = private unnamed_addr constant [13 x i8] c"panic in main"
// CHECK-DAG: [[PRINT_DEFER1:@[0-9]+]] = private unnamed_addr constant [10 x i8] c"in defer 1"
// CHECK-DAG: [[PANIC_DEFER1:@[0-9]+]] = private unnamed_addr constant [16 x i8] c"panic in defer 1"
// CHECK-DAG: [[PRINT_DEFER2:@[0-9]+]] = private unnamed_addr constant [10 x i8] c"in defer 2"
// CHECK-DAG: [[PANIC_DEFER2:@[0-9]+]] = private unnamed_addr constant [16 x i8] c"panic in defer 2"

// CHECK-LABEL: define void @main.main(){{.*}} {
func main() {
	// The function installs one defer frame and preserves both the previous
	// thread frame and the initial resume block used after longjmp.
	// CHECK: [[DEFER_SLOT:%[0-9]+]] = call ptr @"{{.*}}.ThreadDeferSlot"()
	// CHECK-NEXT: [[OUTER_DEFER:%[0-9]+]] = load ptr, ptr [[DEFER_SLOT]]
	// CHECK-NEXT: [[DEFER_JMPBUF:%[0-9]+]] = alloca i8, i64 {{[0-9]+}}, align 1
	// CHECK-NEXT: [[DEFER_FRAME:%[0-9]+]] = alloca %"{{.*}}Defer", align 8
	// CHECK: [[FRAME_BUF_FIELD:%[0-9]+]] = getelementptr inbounds nuw %"{{.*}}.Defer", ptr [[DEFER_FRAME]], i32 0, i32 0
	// CHECK-NEXT: store ptr [[DEFER_JMPBUF]], ptr [[FRAME_BUF_FIELD]]
	// CHECK: [[FRAME_PREV_FIELD:%[0-9]+]] = getelementptr inbounds nuw %"{{.*}}.Defer", ptr [[DEFER_FRAME]], i32 0, i32 2
	// CHECK-NEXT: store ptr [[OUTER_DEFER]], ptr [[FRAME_PREV_FIELD]]
	// CHECK: [[FRAME_RESUME_FIELD:%[0-9]+]] = getelementptr inbounds nuw %"{{.*}}.Defer", ptr [[DEFER_FRAME]], i32 0, i32 3
	// CHECK-NEXT: store ptr blockaddress(@main.main, %[[OUTER_RESUME:[A-Za-z0-9_]+]]), ptr [[FRAME_RESUME_FIELD]]
	// CHECK-NEXT: store ptr [[DEFER_FRAME]], ptr [[DEFER_SLOT]]
	// CHECK: [[DEFER_STATE_FIELD:%[0-9]+]] = getelementptr inbounds nuw %"{{.*}}.Defer", ptr [[DEFER_FRAME]], i32 0, i32 1
	// CHECK-NEXT: [[DEFER_RESUME_FIELD:%[0-9]+]] = getelementptr inbounds nuw %"{{.*}}.Defer", ptr [[DEFER_FRAME]], i32 0, i32 3
	// CHECK-NEXT: [[DEFER_RETHROW_FIELD:%[0-9]+]] = getelementptr inbounds nuw %"{{.*}}.Defer", ptr [[DEFER_FRAME]], i32 0, i32 4
	// CHECK-NEXT: [[DEFER_HEAD_FIELD:%[0-9]+]] = getelementptr inbounds nuw %"{{.*}}.Defer", ptr [[DEFER_FRAME]], i32 0, i32 5
	// DARWIN-ARM64: [[SETJMP_RESULT:%[0-9]+]] = call i32 @sigsetjmp(ptr [[DEFER_JMPBUF]], i32 0)
	// LINUX-AMD64: [[SETJMP_RESULT:%[0-9]+]] = call i32 @__sigsetjmp(ptr [[DEFER_JMPBUF]], i32 0)
	// WINDOWS-ARM64: [[SETJMP_RESULT:%[0-9]+]] = call i32 @llgo_setjmp(ptr [[DEFER_JMPBUF]])
	// WINDOWS-AMD64: [[SETJMP_RESULT:%[0-9]+]] = call i32 @{{_setjmpex|__intrinsic_setjmpex}}(ptr [[DEFER_JMPBUF]], ptr null)
	// CHECK-NEXT: [[FIRST_ENTRY:%[0-9]+]] = icmp eq i32 [[SETJMP_RESULT]], 0
	// CHECK-NEXT: br i1 [[FIRST_ENTRY]], label %{{.*}}, label %{{.*}}

	// CHECK: call void @"{{.*}}.Rethrow"(ptr [[OUTER_DEFER]])

	// Plain println defers store their payloads in direct per-site stack slots.
	// Subsequent defers in the same block also set deferBits so an intervening
	// panic cannot invoke an unreached defer.
	// CHECK: getelementptr inbounds nuw { %"{{.*}}String" }, ptr [[DEFER_A_SLOT:%[0-9]+]], i32 0, i32 0
	// CHECK-NEXT: store volatile %"{{.*}}.String" { ptr [[DEFER_A]], i64 1 }, ptr %{{[0-9]+}}
	// CHECK: getelementptr inbounds nuw { %"{{.*}}String" }, ptr [[DEFER_B_SLOT:%[0-9]+]], i32 0, i32 0
	// CHECK-NEXT: store volatile %"{{.*}}.String" { ptr [[DEFER_B]], i64 1 }, ptr %{{[0-9]+}}
	// CHECK: call void @"{{.*}}.Panic"(%"{{.*}}.eface" { ptr @_llgo_string, ptr @"_llgo_ifacebox${{.*}}" })

	// The state machine runs B (outermost), then defer 2, then enters a recover
	// frame for defer 1, then runs A (innermost) and restores the previous frame.
	// CHECK: [[LANDING_BLOCK:[A-Za-z0-9_]+]]:
	// CHECK-NEXT: store ptr blockaddress(@main.main, %[[RETHROW_BLOCK:[A-Za-z0-9_]+]]), ptr [[DEFER_RETHROW_FIELD]]
	// CHECK: indirectbr ptr %{{[0-9]+}}, [{{.*}}label %[[OUTER_RESUME]]{{.*}}]
	// CHECK: [[OUTER_RESUME]]:
	// CHECK-NEXT: store ptr blockaddress(@main.main, %[[DEFER2_BLOCK:[A-Za-z0-9_]+]]), ptr [[DEFER_RESUME_FIELD]]
	// CHECK: [[AFTER_RECOVER:[A-Za-z0-9_]+]]:
	// CHECK-NEXT: store ptr blockaddress(@main.main, %[[RETHROW_BLOCK]]), ptr [[DEFER_RESUME_FIELD]]
	// CHECK: [[POP_A_TEXT:%[0-9]+]] = load volatile %"{{.*}}.String", ptr %{{[0-9]+}}
	// CHECK-NOT: FreeDeferNode
	// CHECK-NEXT: call void @"{{.*}}.PrintString"(%"{{.*}}.String" [[POP_A_TEXT]])
	// CHECK: [[DEFER_FRAME_VALUE:%[0-9]+]] = load %"{{.*}}.Defer", ptr [[DEFER_FRAME]]
	// CHECK-NEXT: [[PREVIOUS_DEFER:%[0-9]+]] = extractvalue %"{{.*}}.Defer" [[DEFER_FRAME_VALUE]], 2
	// CHECK-NEXT: store ptr [[PREVIOUS_DEFER]], ptr [[DEFER_SLOT]]
	// CHECK: [[RECOVER_BLOCK:[A-Za-z0-9_]+]]:
	// CHECK-NEXT: store ptr blockaddress(@main.main, %[[AFTER_RECOVER]]), ptr [[DEFER_RESUME_FIELD]]
	// CHECK: [[DEFER2_BLOCK]]:
	// CHECK-NEXT: store ptr blockaddress(@main.main, %[[RECOVER_BLOCK]]), ptr [[DEFER_RESUME_FIELD]]
	// CHECK: [[POP_B_TEXT:%[0-9]+]] = load volatile %"{{.*}}.String", ptr %{{[0-9]+}}
	// CHECK-NOT: FreeDeferNode
	// CHECK-NEXT: call void @"{{.*}}.PrintString"(%"{{.*}}.String" [[POP_B_TEXT]])
	// CHECK: call void @"main.main$2"()
	// CHECK: [[RECOVER_STATE:%[0-9]+]] = call %"{{.*}}.recoverState" @"{{.*}}.StartRecoverFrame"(ptr @"main.main$1")
	// CHECK-NEXT: call void @"main.main$1"()
	// CHECK-NEXT: call void @"{{.*}}.EndRecoverFrame"(%"{{.*}}.recoverState" [[RECOVER_STATE]])
	defer println("A")
	defer func() {
		if e := recover(); e != nil {
			println("in defer 1")
			panic("panic in defer 1")
		}
	}()
	defer func() {
		println("in defer 2")
		panic("panic in defer 2")
	}()
	defer println("B")
	panic("panic in main")
}

// CHECK-LABEL: define void @"main.main$1"(){{.*}} {
// CHECK: [[RECOVER_TOKEN:%[0-9]+]] = alloca i8
// CHECK-NEXT: call void @"{{.*}}.BindRecoverFrame"(ptr @"main.main$1", ptr [[RECOVER_TOKEN]])
// CHECK-NEXT: [[RECOVERED:%[0-9]+]] = call %"{{.*}}.eface" @"{{.*}}.Recover"(ptr [[RECOVER_TOKEN]])
// CHECK-NEXT: [[RECOVER_TYPE:%[0-9]+]] = extractvalue %"{{.*}}.eface" [[RECOVERED]], 0
// CHECK-NEXT: [[RECOVER_NONEMPTY:%[0-9]+]] = icmp ne ptr [[RECOVER_TYPE]], null
// CHECK-NEXT: br i1 [[RECOVER_NONEMPTY]], label %{{.*}}, label %{{.*}}
// CHECK: call void @"{{.*}}.PrintString"(%"{{.*}}.String" { ptr [[PRINT_DEFER1]], i64 10 })
// CHECK: call void @"{{.*}}.Panic"(%"{{.*}}.eface" { ptr @_llgo_string, ptr @"_llgo_ifacebox${{.*}}" })
// CHECK-LABEL: define void @"main.main$2"(){{.*}} {
// CHECK: call void @"{{.*}}.PrintString"(%"{{.*}}.String" { ptr [[PRINT_DEFER2]], i64 10 })
// CHECK: call void @"{{.*}}.Panic"(%"{{.*}}.eface" { ptr @_llgo_string, ptr @"_llgo_ifacebox${{.*}}" })
