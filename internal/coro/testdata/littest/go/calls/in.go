// LITTEST: POST-ABI linux/amd64
package main

import (
	_ "unsafe"

	"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/calls/other"
)

//go:linkname opaque external_opaque
func opaque(x int32) int32

func plain(x int32) int32 { return x + 1 }

func leaf(x int32) int32 {
	if x < 0 {
		panic(nil)
	}
	return x
}

func mixed(x int32) int32 {
	return leaf(plain(x)) + 1
}

func entry() int32 { return other.Leaf(mixed(7)) }

func unknown(f func(int32) int32, x int32) int32 {
	return f(opaque(x))
}

func triple(x int32) (int64, int64, int64) {
	return int64(leaf(x)), 2, 3
}

func forward(x int32) (int64, int64, int64) { return triple(x) }

func dynamic(f func(int32) int32) {
	go f(1)
}

func start(n int32) {
	go func() {
		a, b, c := forward(n)
		println(a, b, c, entry(), unknown(plain, 2))
	}()
}

func synchronous(x int32) {
	if x < 0 {
		panic(nil)
	}
}

func main() {
	other.Leaf(1)
	leaf(plain(2))
	synchronous(1)
	dynamic(plain)
	start(1)
}

// DEFAULT: ModuleID =
// DEFAULT-NOT: !llgo.coro.call

// A known mixed callee retains its direct edge and constant argument.
// CHECK-LABEL: define i32 @main.entry()
// CHECK: call i32 @main.mixed(i32 7){{$}}
// CHECK-LABEL: define i32 @main.leaf(
// CHECK: call void @"{{.*}}.Panic"({{.*}}){{$}}
// CHECK-LABEL: define void @main.main(
// CHECK: [[PLAIN:%[0-9]+]] = call i32 @main.plain(i32 2){{$}}
// CHECK-NEXT: {{%[0-9]+}} = call i32 @main.leaf(i32 [[PLAIN]]){{$}}
// CHECK: call void @main.synchronous(i32 1){{$}}
// CHECK: call void @main.start(i32 1){{$}}
// CHECK-LABEL: define i32 @main.mixed(
// CHECK: [[X:%[0-9]+]] = call i32 @main.plain(i32 {{%[0-9]+}}){{$}}
// CHECK: [[V:%[0-9]+]] = call i32 @"main.leaf$coro"(i32 [[X]])
// CHECK-NEXT: %await.child.word = load i64, ptr @"{{.*}}.coroHandoff"
// CHECK: [[RESUMED:%[0-9]+]] = call fastcc i32 %await.resume.fn(
// CHECK: %await.result = phi i32 [ [[RESUMED]], %await.done ], [ [[V]], %coro.park ]
// CHECK-NEXT: [[SUM:%[0-9]+]] = add i32 %await.result, 1
// CHECK: %coro.result = phi i32 [ [[SUM]],
// CHECK: ret i32 %coro.out

// NewProc starts a new G. Only its entry and descendants participate.
// CHECK-LABEL: define void @main.start(
// CHECK: [[RECORD:%[^ ]+]] = call ptr @"{{.*}}.AllocRoot"(
// CHECK: call void @"{{.*}}.NewProc"(ptr {{(nonnull )?}}@"[[ENTRY:main\._llgo_routine\$[0-9]+]]", ptr {{(nonnull )?}}[[RECORD]]){{$}}
// CHECK-LABEL: define void @"main.start$1"(
// CHECK: call i32 @main.entry(){{$}}
// CHECK-LABEL: define void @main.synchronous(
// CHECK: call void @"{{.*}}.Panic"({{.*}}){{$}}

// Both native calls keep their register barriers and closure ABI. Only the
// second startup record contains a statically known, colored function body.
// CHECK-LABEL: define ptr @"main._llgo_routine$1"(
// CHECK: [[DYNAMIC:%[^ ]+]] = call ptr asm "", "=r,0"(ptr {{%[^ )]+}}){{( #[0-9]+)?$}}
// CHECK: {{%[0-9]+}} = call i32 [[DYNAMIC]](ptr nest {{%[0-9]+}}, i32 {{%[0-9]+}}){{$}}
// CHECK: define ptr @"[[ENTRY]]"(
// CHECK: [[CODE:%[^ ]+]] = call ptr asm "", "=r,0"(ptr {{%[^ )]+}}){{( #[0-9]+)?$}}
// CHECK: call void [[CODE]](ptr nest {{%[^ )]+}}){{$}}

// forward(x) → triple(slot, x): copy all three fields from slot into forward's destination.
// CHECK-LABEL: define void @main.forward(
// CHECK-SAME: ptr sret({ i64, i64, i64 }) [[OUT:%[^,]+]], i32 [[N:%[^)]+]])
// CHECK: [[SLOT:%[^ ]+]] = getelementptr inbounds %main.forward.Frame, ptr {{%[^,]+}}, i32 0, i32 2
// CHECK: store ptr [[OUT]], ptr
// CHECK: call void @main.triple(ptr sret({ i64, i64, i64 }) [[SLOT]], i32 [[N]])
// CHECK: call fastcc void {{%[^(]+}}(ptr %await.child{{[0-9]+}})
// CHECK: [[DST:%[^ ]+]] = load ptr, ptr %.reload.addr,
// CHECK: [[VALUES:%[^ ]+]] = load { i64, i64, i64 }, ptr [[SLOT]],
// CHECK: [[A:%[^ ]+]] = extractvalue { i64, i64, i64 } [[VALUES]], 0
// CHECK: [[B:%[^ ]+]] = extractvalue { i64, i64, i64 } [[VALUES]], 1
// CHECK: [[C:%[^ ]+]] = extractvalue { i64, i64, i64 } [[VALUES]], 2
// CHECK: [[A1:%[^ ]+]] = insertvalue { i64, i64, i64 } undef, i64 [[A]], 0
// CHECK: [[B1:%[^ ]+]] = insertvalue { i64, i64, i64 } [[A1]], i64 [[B]], 1
// CHECK: [[C1:%[^ ]+]] = insertvalue { i64, i64, i64 } [[B1]], i64 [[C]], 2
// CHECK: store { i64, i64, i64 } [[C1]], ptr [[DST]],
// CHECK: ret void

// The foreign declaration and the function value have unresolved target colors.
// CHECK-LABEL: define i32 @main.unknown(
// CHECK: [[ARG:%[0-9]+]] = call i32 @external_opaque(i32 {{%[0-9]+}}){{$}}
// CHECK: call i32 %__llgo_funcval_code(ptr nest {{%[0-9]+}}, i32 [[ARG]]){{$}}

// The dependency's own body is reached through main's ordinary and go paths.
// DEP-DEFAULT: ModuleID =
// DEP-DEFAULT-NOT: !llgo.coro.call
// DEP-CHECK-LABEL: define i32 @"{{.*}}/other.Leaf"(
// DEP-CHECK: call void @"{{.*}}.Panic"({{.*}}){{$}}
