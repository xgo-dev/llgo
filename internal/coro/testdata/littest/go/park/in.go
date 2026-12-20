// LITTEST: POST-ABI linux/amd64
package main

import _ "unsafe"

type g struct{ id int }

//go:linkname park llgo.park
func park(gp *g)

var resumed int32

func record() { resumed = 2 }

func fail() {
	record()
	panic(nil)
}

func sleeper(gp *g) {
	park(gp)
	resumed = 1
}

func main() {
	var gp g
	go sleeper(&gp)
	go fail()
}

// FRONTEND-LABEL: define void @main.sleeper(
// FRONTEND-SAME: ptr [[GP:%[0-9]+]])
// FRONTEND: call void @llgo.park(ptr [[GP]])
// FRONTEND-NEXT: store i32 1, ptr @main.resumed

// CHECK-LABEL: define void @main.fail(
// CHECK: call void @"{{.*}}.Panic$coro"
// CHECK: store ptr @panic_marker
// CHECK: ret void
// CHECK-LABEL: define void @main.sleeper(
// CHECK: store ptr @main.sleeper.resume,
// CHECK-NOT: call void @llgo.park(
// CHECK: ret void
// CHECK-LABEL: define internal fastcc void @main.sleeper.resume(
// CHECK: store i32 1, ptr @main.resumed
// CHECK: store ptr null,
// CHECK: ret void
