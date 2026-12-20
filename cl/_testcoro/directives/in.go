// LITTEST linux/amd64
package foo

import _ "unsafe"

//llgo:nocoro
func read(x int32) int32 { return x }

//llgo:coro read
func readCoro(value int32) int32 { return value + 17 }

func write(x int32) int32 { return x }

//llgo:coro write writeCoro
func writeCoro(x int32) int32 { return x + 23 }

//go:linkname write foo.linkedWrite

// Neither implementation has a Go caller.
// CHECK-LABEL: define i32 @foo.read(
// CHECK-SAME: #[[ORDINARY:[0-9]+]]
// CHECK: ret i32
// CHECK-LABEL: define i32 @"foo.read$coro"(
// CHECK: add i32 {{.*}}, 17
// CHECK-LABEL: define i32 @foo.linkedWrite(
// CHECK: ret i32
// CHECK-LABEL: define i32 @"foo.linkedWrite$coro"(
// CHECK: add i32 {{.*}}, 23
// CHECK: attributes #[[ORDINARY]] = { {{.*}}"llgo.nocoro"
