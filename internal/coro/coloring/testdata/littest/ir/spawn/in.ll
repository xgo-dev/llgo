; CHECK: functions = 6{{$}}

@queued = internal global ptr null

; CHECK-DAG: {{^}}llgo.park Colored{{$}}
define void @llgo.park(ptr %g) {
  ret void
}

; CHECK-DAG: {{^}}child Colored{{$}}
define internal void @child() {
  call void @llgo.park(ptr null)
  ret void
}

; CHECK-DAG: {{^}}entry Colored{{$}}
define internal void @entry(ptr %arg) {
  call void @child()
  ret void
}

; CHECK-DAG: {{^}}github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc Uncolored{{$}}
define void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr %entry, ptr %arg) {
  store ptr %entry, ptr @queued
  ret void
}

; CHECK-DAG: {{^}}spawn Uncolored{{$}}
define void @spawn() {
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr @entry, ptr null)
  ret void
}

; CHECK-DAG: {{^}}direct Colored{{$}}
define void @direct() {
  call void @entry(ptr null)
  ret void
}
