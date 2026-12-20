// LITTEST: POST-ABI linux/amd64
package main

import "unsafe"

//go:linkname park llgo.park
func park(gp unsafe.Pointer)

var resumed int32

func pause() {
	park(nil)
	resumed = 1
}

func main() {
	go pause()
}

// FRONTEND-LABEL: define void @main.pause(
// FRONTEND: call void @llgo.park(
// CHECK-LABEL: define void @main.pause(
// CHECK: store ptr @main.pause.resume
// CHECK-LABEL: define internal fastcc void @main.pause.resume(
// CHECK: store i32 1, ptr @main.resumed
// CHECK-LABEL: define internal fastcc void @main.pause.destroy(
