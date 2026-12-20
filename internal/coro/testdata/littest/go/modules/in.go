// LITTEST: POST-ABI linux/amd64
package main

import "github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep"

var callback func()
var value int32

func worker() {
	dep.F()
	value = dep.Add(2)
	dep.Read()
	dep.Pinned()
	dep.Apply(callback)
}

func main() {
	dep.F()
	value = dep.Add(1)
	go worker()
}

// MAIN-LABEL: define void @main.main(
// MAIN: call void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.F"()
// MAIN-NEXT: {{%[0-9]+}} = call i32 @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Add"(i32 1)
// MAIN: .NewProc"
// MAIN-LABEL: define void @main.worker(
// MAIN: call void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.F$coro"()
// MAIN-NEXT: %await.child.word = load i64, ptr @"{{.*}}.coroHandoff"
// MAIN: {{%[0-9]+}} = call i32 @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Add"(i32 2)
// MAIN: call void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Read$coro"()
// MAIN-NEXT: %await.child.word{{[0-9]+}} = load i64, ptr @"{{.*}}.coroHandoff"
// MAIN: call void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Pinned"()
// MAIN: call void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Apply"(
// MAIN-LABEL: define available_externally void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.F"(
// MAIN: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.coroBlockOn"(
// MAIN-LABEL: define available_externally void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.F$coro"(
// MAIN: store ptr @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.F$coro.resume"

// DEP-LABEL: define i32 @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Add"(
// DEP: add i32 %0, 1
// DEP-LABEL: define void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.F"(
// DEP: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.coroBlockOn"(
// DEP-LABEL: define void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Pinned"(
// DEP: call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.coroBlockOn"(
// DEP-LABEL: define void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Read"(
// DEP: store i32 1, ptr @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Result"
// DEP-LABEL: define void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Read$coro"(
// DEP: store ptr @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Read$coro.resume"
// DEP-LABEL: define void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Apply"(
// DEP: call void %__llgo_funcval_code(ptr nest
// DEP-LABEL: define void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.F$coro"(
// DEP: store ptr @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.F$coro.resume"
// DEP-LABEL: define internal fastcc void @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Read$coro.resume"(
// DEP: store i32 2, ptr @"github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep.Result"
