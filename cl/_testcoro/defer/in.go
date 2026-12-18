// LITTEST linux/amd64
package foo

func save(int)
func later(int)
func work()
func value() int

func conditional(ok bool) {
	if ok {
		defer work()
	}
}

// CHECK-LABEL: define void @foo.conditional(
// CHECK: [[RUN:__llgo_defer[0-9]+\.run\.0]]:
// CHECK: and i64 {{%[0-9]+}}, 1
// CHECK: br i1 {{%[0-9]+}}, label %[[WORK:__llgo_defer[0-9]+\.run\.0]], label %[[JOIN:__llgo_defer[0-9]+\.run\.0]]
// CHECK: __llgo_defer_unwind.rethrow:
// CHECK: call void @"{{.*}}.Rethrow"(
// CHECK: __llgo_defer_init:
// CHECK: [[SLOT:%[0-9]+]] = call ptr @"{{.*}}.ThreadDeferSlot"()
// CHECK: store ptr null,
// CHECK: [[JMP:%[0-9]+]] = call i32 @"{{.*}}.Sigsetjmp"(
// CHECK-NEXT: [[NORMAL:%[0-9]+]] = icmp eq i32 [[JMP]], 0
// CHECK-NEXT: br i1 [[NORMAL]], label %{{_llgo_[0-9]+}}, label %__llgo_defer_unwind
// CHECK: __llgo_defer_unwind:
// CHECK-NEXT: store ptr null, ptr [[RUND:%[0-9]+]]
// CHECK-NEXT: [[RETH:%[0-9]+]] = load ptr,
// CHECK-NEXT: [[RETH_SEL:%[0-9]+]] = ptrtoint ptr [[RETH]] to i64
// CHECK-NEXT: switch i64 [[RETH_SEL]], label %{{_llgo_[0-9]+}} [
// CHECK-NEXT:   i64 1, label %__llgo_defer_unwind.rethrow
// CHECK-NEXT:   i64 0, label %[[RUN]]
// CHECK-NEXT: ]
// CHECK: __llgo_defer_setup.0:
// CHECK-NEXT: [[BITS:%[0-9]+]] = load i64, ptr [[FLAGS:%[0-9]+]]
// CHECK-NEXT: [[SET:%[0-9]+]] = or i64 [[BITS]], 1
// CHECK-NEXT: store i64 [[SET]], ptr [[FLAGS]]
// CHECK: [[WORK]]:
// CHECK: call void @foo.work()
// CHECK: br label %[[JOIN]]
// CHECK: [[JOIN]]:
// CHECK-NEXT: br label %__llgo_defer_exit
// CHECK: __llgo_defer_exit:
// CHECK: [[PREV:%[0-9]+]] = extractvalue %"{{.*}}.Defer" {{%[0-9]+}}, 2
// CHECK-NEXT: store ptr [[PREV]], ptr [[SLOT]]
// CHECK-NEXT: [[CONT:%[0-9]+]] = load ptr, ptr [[RUND]]
// CHECK-NEXT: [[CONT_SEL:%[0-9]+]] = ptrtoint ptr [[CONT]] to i64
// CHECK-NEXT: switch i64 [[CONT_SEL]],

func loop(n int) {
	for i := 0; i < n; i++ {
		defer save(i)
	}
}

// CHECK-LABEL: define void @foo.loop(
// CHECK: __llgo_defer_unwind.rethrow:
// CHECK: call void @"{{.*}}.Rethrow"(
// CHECK: __llgo_defer_init:
// CHECK: call i32 @"{{.*}}.Sigsetjmp"(
// CHECK: __llgo_defer_unwind:
// CHECK: switch i64
// CHECK: __llgo_defer_setup.0:
// CHECK-NEXT: [[OLD:%[0-9]+]] = load ptr, ptr [[HEAD:%[0-9]+]]
// CHECK-NEXT: [[NODE:%[0-9]+]] = call ptr @"{{.*}}.AllocU"(i64 24)
// CHECK: store ptr [[OLD]],
// CHECK: store i64 0,
// CHECK: store i64 {{%[0-9]+}},
// CHECK-NEXT: store ptr [[NODE]], ptr [[HEAD]]
// CHECK: br i1 {{%[0-9]+}}, label %[[POP:__llgo_defer[0-9]+\.run\.0]], label %__llgo_defer{{[0-9]+}}.run.0
// CHECK: [[POP]]:
// CHECK-NEXT: [[ITEM:%[0-9]+]] = load ptr, ptr [[HEAD]]
// CHECK-NEXT: [[DATA:%[0-9]+]] = load { ptr, i64, i64 }, ptr [[ITEM]]
// CHECK-NEXT: [[NEXT:%[0-9]+]] = extractvalue { ptr, i64, i64 } [[DATA]], 0
// CHECK-NEXT: store ptr [[NEXT]], ptr [[HEAD]]
// CHECK-NEXT: [[ARG:%[0-9]+]] = extractvalue { ptr, i64, i64 } [[DATA]], 2
// CHECK-NEXT: call void @"{{.*}}.FreeDeferNode"(ptr [[ITEM]])
// CHECK: call void @foo.save(i64 [[ARG]])
// CHECK: __llgo_defer_exit:
// CHECK: switch i64

func seq(yield func(int) bool) { yield(1) }
func ranged() {
	for v := range seq {
		defer save(v)
	}
}

// The yield pushes onto the enclosing function's list. Only the owner drains it.
// SITES-LABEL: define void @foo.ranged(
// SITES-NOT: __llgo_defer_setup.0:
// SITES-LABEL: define i1 @"foo.ranged$1"(
// CHECK-LABEL: define void @foo.ranged(
// CHECK: __llgo_defer_unwind.rethrow:
// CHECK: call void @"{{.*}}.Rethrow"(
// CHECK: __llgo_defer_unwind:
// CHECK: switch i64
// CHECK: __llgo_defer_init:
// CHECK: call i32 @"{{.*}}.Sigsetjmp"(
// CHECK: br i1 {{%[0-9]+}}, label %[[RANGE_POP:__llgo_defer[0-9]+\.run\.0]], label %__llgo_defer{{[0-9]+}}.run.0
// CHECK: [[RANGE_POP]]:
// CHECK: call void @"{{.*}}.FreeDeferNode"(
// CHECK: call void @foo.save(i64
// CHECK: __llgo_defer_exit:
// CHECK: switch i64
// CHECK-LABEL: define i1 @"foo.ranged$1"(
// CHECK: __llgo_defer_setup.0:
// CHECK-NEXT: [[PREVIOUS:%[0-9]+]] = load ptr, ptr [[OWNER_HEAD:%[0-9]+]]
// CHECK-NEXT: [[PUSH:%[0-9]+]] = call ptr @"{{.*}}.AllocU"(i64 24)
// CHECK: store ptr [[PREVIOUS]],
// CHECK: store i64 0,
// CHECK: store i64 %1,
// CHECK-NEXT: store ptr [[PUSH]], ptr [[OWNER_HEAD]]

func separated(n int) {
	for i := 0; i < n; i++ {
		defer save(i)
	}
	defer work()
	for j := 0; j < n; j++ {
		defer later(j)
	}
}

// The two drain loops each contain a save case (site 0) and a later case (site 2).
// Their physical block numbers differ. The middle work call has one block (site 1).
// SITES-LABEL: define void @foo.separated(
// SITES-COUNT-5: call void @foo.{{(save|work|later)}}(
// SITES-NOT: call void @foo.{{(save|work|later)}}(
// SITES: {{^[}]}}
// CHECK-LABEL: define void @foo.separated(
// CHECK: __llgo_defer_unwind.rethrow:
// CHECK: call void @"{{.*}}.Rethrow"(
// CHECK: __llgo_defer_init:
// CHECK: call i32 @"{{.*}}.Sigsetjmp"(
// CHECK: __llgo_defer_unwind:
// CHECK: switch i64
// CHECK: __llgo_defer_setup.0:
// CHECK: store i64 0,
// CHECK: __llgo_defer_setup.1:
// CHECK: or i64 {{%[0-9]+}}, 1
// CHECK: __llgo_defer_setup.2:
// CHECK: store i64 2,
// CHECK: br i1 {{%[0-9]+}}, label %[[MIDDLE:__llgo_defer[0-9]+\.run\.1]], label %__llgo_defer{{[0-9]+}}.run.1
// CHECK: br i1 {{%[0-9]+}}, label %[[SAVE1:__llgo_defer[0-9]+\.run\.0]], label %__llgo_defer{{[0-9]+}}.run.0
// CHECK: br i1 {{%[0-9]+}}, label %[[LATER1:__llgo_defer[0-9]+\.run\.2]], label %__llgo_defer{{[0-9]+}}.run.2
// CHECK: [[SAVE1]]:
// CHECK-NOT: {{^[^ ;].*:}}
// CHECK: call void @foo.save(i64
// CHECK: [[LATER1]]:
// CHECK-NOT: {{^[^ ;].*:}}
// CHECK: call void @foo.later(i64
// CHECK: [[MIDDLE]]:
// CHECK-NOT: {{^[^ ;].*:}}
// CHECK: call void @foo.work()
// CHECK: br i1 {{%[0-9]+}}, label %[[SAVE2:__llgo_defer[0-9]+\.run\.0]], label %__llgo_defer{{[0-9]+}}.run.0
// CHECK: br i1 {{%[0-9]+}}, label %[[LATER2:__llgo_defer[0-9]+\.run\.2]], label %__llgo_defer{{[0-9]+}}.run.2
// CHECK: [[SAVE2]]:
// CHECK-NOT: {{^[^ ;].*:}}
// CHECK: call void @foo.save(i64
// CHECK: [[LATER2]]:
// CHECK-NOT: {{^[^ ;].*:}}
// CHECK: call void @foo.later(i64
// CHECK: __llgo_defer_exit:
// CHECK: switch i64

func withEarlyReturn(skip bool) (int, int) {
	if skip {
		return 1, 2
	}
	defer save(value())
	work()
	return 3, 4
}

// CHECK-LABEL: define {{.*}} @foo.withEarlyReturn(
// CHECK: _llgo_0:
// CHECK: br i1 %0, label %[[FAST:_llgo_[0-9]+]], label %[[SLOW:_llgo_[0-9]+]]
// CHECK: [[FAST]]:
// CHECK: ret { i64, i64 }
// CHECK: [[SLOW]]:
// CHECK-NEXT: [[VALUE:%[0-9]+]] = call i64 @foo.value()
// CHECK-NEXT: br label %__llgo_defer_init
// CHECK: __llgo_defer_unwind.rethrow:
// CHECK: call void @"{{.*}}.Rethrow"(
// CHECK: __llgo_defer_unwind:
// CHECK: switch i64
// CHECK: __llgo_defer_init:
// CHECK: call i32 @"{{.*}}.Sigsetjmp"(
// CHECK: __llgo_defer_setup.0:
// CHECK: store i64 [[VALUE]],
// CHECK: br label %[[BODY:_llgo_[0-9]+]]
// CHECK: [[BODY]]:
// CHECK-NEXT: call void @foo.work()
// CHECK: br i1 {{%[0-9]+}}, label %[[SAVE:__llgo_defer[0-9]+\.run\.0]], label %__llgo_defer{{[0-9]+}}.run.0
// CHECK: [[SAVE]]:
// CHECK: call void @foo.save(i64
// CHECK: __llgo_defer_exit:
// CHECK: switch i64
// SITES-LABEL: define {{.*}} @foo.withEarlyReturn(
// SITES: __llgo_defer_setup.0:
// SITES-NOT: call {{.*}} @foo.{{(value|work)}}(
// SITES: br label
