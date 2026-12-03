// LITTEST: POST-ABI linux/amd64
package main

import (
	_ "unsafe"

	"github.com/xgo-dev/llgo/internal/coro/testdata/calls/other"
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
// CHECK: call i32 @main.mixed(i32 7), !llgo.coro.call [[MARK:![0-9]+]]{{$}}
// CHECK-LABEL: define i32 @main.leaf(
// CHECK: call void @"{{.*}}.Panic"({{.*}}), !llgo.coro.call [[DUAL:![0-9]+]]
// CHECK-LABEL: define void @main.main(
// CHECK: [[PLAIN:%[0-9]+]] = call i32 @main.plain(i32 2){{$}}
// CHECK-NEXT: {{%[0-9]+}} = call i32 @main.leaf(i32 [[PLAIN]]){{$}}
// CHECK: call void @main.synchronous(i32 1){{$}}
// CHECK: call void @main.start(i32 1){{$}}
// CHECK-LABEL: define i32 @main.mixed(
// CHECK: [[X:%[0-9]+]] = call i32 @main.plain(i32 {{%[0-9]+}}){{$}}
// CHECK-NEXT: [[V:%[0-9]+]] = call i32 @main.leaf(i32 [[X]]), !llgo.coro.call [[DUAL]]{{$}}
// CHECK-NEXT: [[SUM:%[0-9]+]] = add i32 [[V]], 1
// CHECK-NEXT: ret i32 [[SUM]]

// NewProc starts a new G. Only its entry and descendants participate.
// CHECK-LABEL: define void @main.start(
// CHECK: call void @"{{.*}}.NewProc"(ptr @"[[ENTRY:main\._llgo_routine\$[0-9]+]]", ptr {{%[0-9]+}}){{$}}
// CHECK-LABEL: define void @"main.start$1"(
// CHECK: call i32 @main.entry(), !llgo.coro.call [[MARK]]
// CHECK-LABEL: define void @main.synchronous(
// CHECK: call void @"{{.*}}.Panic"({{.*}}){{$}}

// Both native calls keep their register barriers and closure ABI. Only the
// second startup record contains a statically known, colored function body.
// CHECK-LABEL: define ptr @"main._llgo_routine$1"(
// CHECK: [[DYNAMIC:%[^ ]+]] = call ptr asm "", "=r,0"(ptr {{%[0-9]+}}){{$}}
// CHECK-NEXT: {{%[0-9]+}} = call i32 [[DYNAMIC]](ptr nest {{%[0-9]+}}, i32 {{%[0-9]+}}){{$}}
// CHECK: define ptr @"[[ENTRY]]"(
// CHECK: [[CODE:%[^ ]+]] = call ptr asm "", "=r,0"(ptr {{%[0-9]+}}){{$}}
// CHECK-NEXT: call void [[CODE]](ptr nest {{%[0-9]+}}), !llgo.coro.call [[MARK]]

// CABI supplies the result destination on the call to triple.
// CHECK-LABEL: define void @main.forward(
// CHECK: call void @main.triple(ptr sret({ i64, i64, i64 }) [[DST:%[0-9]+]], i32 {{%[0-9]+}}), !llgo.coro.call [[MARK]]
// CHECK-NEXT: {{%[0-9]+}} = load { i64, i64, i64 }, ptr [[DST]]

// The foreign declaration and the function value have unresolved target colors.
// CHECK-LABEL: define i32 @main.unknown(
// CHECK: [[ARG:%[0-9]+]] = call i32 @external_opaque(i32 {{%[0-9]+}}){{$}}
// CHECK: call i32 %__llgo_funcval_code(ptr nest {{%[0-9]+}}, i32 [[ARG]]){{$}}
// CHECK-DAG: [[MARK]] = !{}
// CHECK-DAG: [[DUAL]] = !{!"dual"}

// The dependency's own body is reached through main's ordinary and go paths.
// DEP-DEFAULT: ModuleID =
// DEP-DEFAULT-NOT: !llgo.coro.call
// DEP-CHECK-LABEL: define i32 @"{{.*}}/other.Leaf"(
// DEP-CHECK: call void @"{{.*}}.Panic"({{.*}}), !llgo.coro.call [[BOTH:![0-9]+]]
// DEP-CHECK: [[BOTH]] = !{!"dual"}
