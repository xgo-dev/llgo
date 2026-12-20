// LITTEST: POST-ABI linux/amd64
package main

import _ "unsafe"

type g struct{ id int }

//go:linkname park llgo.park
func park(gp *g)

var gp g
var calls, result int32
var first, again, escapes bool

//go:noinline
func tick() int32 {
	calls++
	return calls
}

func mixed(first, again, escapes bool) int32 {
	if first {
		park(&gp)
	}
	v := tick()
	if again {
		park(&gp)
		if escapes {
			panic("escape")
		}
		return v + 7
	}
	return v
}

func worker() { result = mixed(first, again, escapes) }
func main()   { go worker() }

// FRONTEND-LABEL: define i32 @main.mixed(
// FRONTEND: call void @llgo.park(
// FRONTEND: call i32 @main.tick()
// FRONTEND: call void @llgo.park(

// Skipping both parks returns tick's result directly from the ramp.
// CHECK-LABEL: define i32 @main.mixed(
// CHECK: br i1 %0, label %coro.alloc, label %[[PLAIN:[^ ]+]]
// CHECK: [[PLAIN]]:
// CHECK-NEXT: [[V:%[0-9]+]] = call i32 @main.tick()
// CHECK-NEXT: br i1 %1, label %coro.alloc, label %common.ret
// CHECK: %common.ret.op = phi i32 [ %coro.out, %AfterCoroEnd ], [ [[V]], %[[PLAIN]] ]
// CHECK-NEXT: ret i32 %common.ret.op
// CHECK: store ptr @main.mixed.resume
// CHECK-LABEL: define internal fastcc i32 @main.mixed.resume(
// CHECK: switch i2 %index
// CHECK: call i32 @main.tick()
// CHECK: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic$coro"
// CHECK: add i32 {{%[^,]+}}, 7
// CHECK: %coro.result = phi i32
// CHECK: store ptr @panic_marker
// CHECK: ret i32 %coro.out
