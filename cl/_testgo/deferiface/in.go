// LITTEST
package main

type resetter interface {
	Reset()
}

type item struct {
	value int
}

func (p *item) Reset() {
	println("reset", p.value)
}

func run(v resetter) {
	defer v.Reset()
	println("body")
}

func main() {
	run(&item{42})
}

// CHECK-LABEL: define void @"main.(*item).Reset"(ptr %0){{.*}} {
// CHECK: [[RESET_VALUE_PTR:%.*]] = getelementptr inbounds nuw %main.item, ptr %0, i32 0, i32 0
// CHECK: [[RESET_VALUE:%.*]] = load i64, ptr [[RESET_VALUE_PTR]]
// CHECK: call void @"{{.*}}PrintInt"(i64 [[RESET_VALUE]])

// CHECK-LABEL: define void @main.main(){{.*}} {
// CHECK: [[ITEM:%.*]] = alloca %main.item
// CHECK: [[ITEM_VALUE:%.*]] = getelementptr inbounds nuw %main.item, ptr [[ITEM]], i32 0, i32 0
// CHECK-NEXT: store i64 42, ptr [[ITEM_VALUE]]
// CHECK: [[ITEM_IFACE:%.*]] = insertvalue %"{{.*}}iface" { ptr @"_llgo_itab${{.*}}", ptr undef }, ptr [[ITEM]], 1
// CHECK-NEXT: call void @main.run(%"{{.*}}iface" [[ITEM_IFACE]])

// run resolves Reset once, stores its code+receiver pair in a direct per-site
// stack slot, then invokes exactly that payload from cleanup under a recover frame.
// CHECK-LABEL: define void @main.run(%"{{.*}}iface" %0){{.*}} {
// CHECK: [[CALL_SLOT:%.*]] = alloca { { ptr, ptr } }, align 8
// The Defer frame is hoisted to the entry block next to the per-site payload slot.
// CHECK: [[FRAME:%.*]] = alloca %"{{.*}}Defer", align 8
// CHECK: [[RESET_ITAB:%.*]] = extractvalue %"{{.*}}/runtime/internal/runtime.iface" %0, 0
// CHECK: [[RESET_ITAB_NIL:%.*]] = icmp eq ptr [[RESET_ITAB]], null
// CHECK: br i1 [[RESET_ITAB_NIL]], label %{{[^,]+}}, label %{{[^ ]+}}
// CHECK: call void @"{{.*}}/runtime/internal/runtime.AssertNilDeref"(i1 true)
// CHECK: [[RESET_RECEIVER:%.*]] = extractvalue %"{{.*}}/runtime/internal/runtime.iface" %0, 1
// CHECK-NEXT: [[RESET_SLOT:%.*]] = getelementptr ptr, ptr [[RESET_ITAB]], i64 3
// CHECK-NEXT: [[RESET_METHOD:%.*]] = load ptr, ptr [[RESET_SLOT]]
// CHECK-NEXT: [[RESET_CALL0:%.*]] = insertvalue { ptr, ptr } undef, ptr [[RESET_METHOD]], 0
// CHECK-NEXT: [[RESET_CALL:%.*]] = insertvalue { ptr, ptr } [[RESET_CALL0]], ptr [[RESET_RECEIVER]], 1
// CHECK: [[DEFER_SLOT:%.*]] = call ptr @"{{.*}}ThreadDeferSlot"()
// CHECK-NEXT: [[PREV_DEFER:%.*]] = load ptr, ptr [[DEFER_SLOT]]
// CHECK: store ptr [[PREV_DEFER]], ptr {{%.*}}
// CHECK: store ptr [[FRAME]], ptr [[DEFER_SLOT]]
// CHECK: call void @"{{.*}}Rethrow"(ptr [[PREV_DEFER]])
// CHECK: [[NODE_CALL:%.*]] = getelementptr inbounds nuw { { ptr, ptr } }, ptr [[CALL_SLOT]], i32 0, i32 0
// CHECK-NEXT: store volatile { ptr, ptr } [[RESET_CALL]], ptr [[NODE_CALL]]
// CHECK: call void @"{{.*}}PrintString"(%"{{.*}}String" { ptr @{{[0-9]+}}, i64 4 })
// CHECK: [[DEFERRED_RESET:%.*]] = load volatile { ptr, ptr }, ptr %{{[0-9]+}}
// CHECK-NOT: FreeDeferNode
// CHECK-NEXT: [[DEFERRED_RESET_FN:%.*]] = extractvalue { ptr, ptr } [[DEFERRED_RESET]], 0
// CHECK-NEXT: [[RESET_RECOVER:%.*]] = call %"{{.*}}recoverState" @"{{.*}}StartRecoverFrame"(ptr [[DEFERRED_RESET_FN]])
// CHECK-NEXT: [[DEFERRED_RESET_RECEIVER:%.*]] = extractvalue { ptr, ptr } [[DEFERRED_RESET]], 1
// CHECK-NEXT: [[DEFERRED_RESET_CODE:%.*]] = extractvalue { ptr, ptr } [[DEFERRED_RESET]], 0
// CHECK-NEXT: call void [[DEFERRED_RESET_CODE]](ptr [[DEFERRED_RESET_RECEIVER]])
// CHECK-NEXT: call void @"{{.*}}EndRecoverFrame"(%"{{.*}}recoverState" [[RESET_RECOVER]])
