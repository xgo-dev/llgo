; CHECK: functions = 6{{$}}

@queued = internal global ptr null

; CHECK-DAG: {{^}}llgo.park entry=before{{$}}
define void @llgo.park(ptr %g) {
  ret void
}

; CHECK-DAG: {{^}}child entry=after{{$}}
define internal void @child() {
  call void @llgo.park(ptr null)
  ret void
}

; CHECK-DAG: {{^}}entry entry=after{{$}}
define internal void @entry(ptr %arg) {
  call void @child()
  ret void
}

; CHECK-DAG: {{^}}github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc entry=before{{$}}
define void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr %entry, ptr %arg) {
  store ptr %entry, ptr @queued
  ret void
}

; CHECK-DAG: {{^}}spawn entry=before{{$}}
define void @spawn() {
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr @entry, ptr null)
  ret void
}

; CHECK-DAG: {{^}}direct entry=after{{$}}
define void @direct() {
  call void @entry(ptr null)
  ret void
}
