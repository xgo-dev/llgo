; CHECK: functions = 16{{$}}

; CHECK-DAG: {{^}}llgo.park Colored{{$}}
declare void @llgo.park(ptr)

; CHECK-DAG: {{^}}llgo.await Colored{{$}}
declare void @llgo.await(ptr)

; CHECK-DAG: {{^}}llgo.ready Uncolored{{$}}
declare void @llgo.ready(ptr)

; CHECK-DAG: {{^}}otherpkg.opaque Unknown{{$}}
declare void @otherpkg.opaque()

; CHECK-DAG: {{^}}github.com/xgo-dev/llgo/runtime/internal/runtime.Panic Colored{{$}}
declare void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic"({ptr, ptr})

; CHECK-DAG: {{^}}github.com/xgo-dev/llgo/runtime/internal/runtime.PanicIndex Colored{{$}}
declare void @"github.com/xgo-dev/llgo/runtime/internal/runtime.PanicIndex"(i64, i64)

; CHECK-DAG: {{^}}plain Uncolored{{$}}
define void @plain() {
  call void @llgo.ready(ptr null)
  ret void
}

; CHECK-DAG: {{^}}sequential HalfColored{{$}}
define void @sequential() {
  call void @plain()
  call void @llgo.park(ptr null)
  ret void
}

; CHECK-DAG: {{^}}choice HalfColored{{$}}
define void @choice(i1 %fast) {
  br i1 %fast, label %ordinary, label %wait
ordinary:
  call void @plain()
  br label %exit
wait:
  call void @llgo.park(ptr null)
  br label %exit
exit:
  ret void
}

; CHECK-DAG: {{^}}afterChoice HalfColored{{$}}
define void @afterChoice(i1 %fast) {
  call void @choice(i1 %fast)
  call void @llgo.await(ptr null)
  ret void
}

; CHECK-DAG: {{^}}afterPark HalfColored{{$}}
define void @afterPark(i1 %fast) {
  call void @llgo.park(ptr null)
  call void @choice(i1 %fast)
  ret void
}

; CHECK-DAG: {{^}}indirect HalfColored{{$}}
define void @indirect(ptr %f) {
  call void %f()
  ret void
}

; CHECK-DAG: {{^}}externalOrPlain HalfColored{{$}}
define void @externalOrPlain(i1 %take) {
  br i1 %take, label %opaque, label %exit
opaque:
  call void @otherpkg.opaque()
  br label %exit
exit:
  ret void
}

; CHECK-DAG: {{^}}opaqueThenPark HalfColored{{$}}
define void @opaqueThenPark() {
  call void @otherpkg.opaque()
  call void @llgo.park(ptr null)
  ret void
}

; CHECK-DAG: {{^}}fail Colored{{$}}
define void @fail() {
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic"({ptr, ptr} zeroinitializer)
  unreachable
}

; CHECK-DAG: {{^}}bounds Colored{{$}}
define void @bounds(i1 %bad) {
  br i1 %bad, label %panic, label %ok
panic:
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.PanicIndex"(i64 3, i64 2)
  unreachable
ok:
  ret void
}
