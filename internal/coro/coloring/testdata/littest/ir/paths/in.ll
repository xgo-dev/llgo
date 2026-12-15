; CHECK: functions = 17{{$}}

; CHECK-DAG: {{^}}llgo.park declaration{{$}}
declare void @llgo.park(ptr)

; CHECK-DAG: {{^}}llgo.await declaration{{$}}
declare void @llgo.await(ptr)

; CHECK-DAG: {{^}}llgo.ready declaration{{$}}
declare void @llgo.ready(ptr)

; CHECK-DAG: {{^}}otherpkg.opaque declaration{{$}}
declare void @otherpkg.opaque()

; CHECK-DAG: {{^}}github.com/xgo-dev/llgo/runtime/internal/runtime.Panic declaration{{$}}
declare void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic"({ptr, ptr})

; CHECK-DAG: {{^}}github.com/xgo-dev/llgo/runtime/internal/runtime.PanicIndex declaration{{$}}
declare void @"github.com/xgo-dev/llgo/runtime/internal/runtime.PanicIndex"(i64, i64)

; CHECK-DAG: {{^}}plain entry=before{{$}}
define void @plain() {
  call void @llgo.ready(ptr null)
  ret void
}

; CHECK-DAG: {{^}}sequential entry=after{{$}}
define void @sequential() {
  call void @plain()
  call void @llgo.park(ptr null)
  ret void
}

; CHECK-DAG: {{^}}choice entry=before ordinary=before wait=after exit=mixed{{$}}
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

; CHECK-DAG: {{^}}afterChoice entry=after{{$}}
define void @afterChoice(i1 %fast) {
  call void @choice(i1 %fast)
  call void @llgo.await(ptr null)
  ret void
}

; CHECK-DAG: {{^}}afterPark entry=after{{$}}
define void @afterPark(i1 %fast) {
  call void @llgo.park(ptr null)
  call void @choice(i1 %fast)
  ret void
}

; CHECK-DAG: {{^}}indirect entry=after{{$}}
define void @indirect(ptr %f) {
  call void %f()
  ret void
}

; CHECK-DAG: {{^}}externalOrPlain entry=before opaque=after exit=mixed{{$}}
define void @externalOrPlain(i1 %take) {
  br i1 %take, label %opaque, label %exit
opaque:
  call void @otherpkg.opaque()
  br label %exit
exit:
  ret void
}

; CHECK-DAG: {{^}}opaqueThenPark entry=after{{$}}
define void @opaqueThenPark() {
  call void @otherpkg.opaque()
  call void @llgo.park(ptr null)
  ret void
}

; CHECK-DAG: {{^}}fail entry=after{{$}}
define void @fail() {
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.Panic"({ptr, ptr} zeroinitializer)
  unreachable
}

; CHECK-DAG: {{^}}bounds entry=before panic=after ok=before{{$}}
define void @bounds(i1 %bad) {
  br i1 %bad, label %panic, label %ok
panic:
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.PanicIndex"(i64 3, i64 2)
  unreachable
ok:
  ret void
}

; The supplied instruction predicate can seed a block without a call edge.
; CHECK-DAG: {{^}}configured entry=after{{$}}
define i32 @configured(i32 %x) {
  %test.init = add i32 %x, 1
  ret i32 %test.init
}
