; CHECK: edges = 7{{$}}

; Adapted from golang.org/x/tools/go/callgraph/static.TestStatic (input).
@unknown = external global i1
@itab.C.f = internal constant ptr @"(C).f"

declare void @"(C).f"(i32)
declare void @h()

; CHECK-DAG: {{^}}(*C).f -> (C).f{{$}}
define void @"(*C).f"(ptr %receiver) {
  %c = load i32, ptr %receiver
  call void @"(C).f"(i32 %c)
  ret void
}

; CHECK-DAG: {{^}}f -> %p -> f$1 [%p.1]{{$}}
; CHECK-DAG: {{^}}f -> %p -> h [%p.0]{{$}}
; CHECK-DAG: {{^}}f -> (C).f{{$}}
; CHECK-DAG: {{^}}f -> f$1{{$}}
; CHECK-DAG: {{^}}f -> g{{$}}
define void @f() {
  call void @g()
  call void @"f$1"()
  %cond = load i1, ptr @unknown
  %p = select i1 %cond, ptr @h, ptr @"f$1"
  call void %p()
  call void @"(C).f"(i32 0)
  ret void
}

define internal void @"f$1"() {
  ret void
}

; CHECK-DAG: {{^}}g -> ?{{$}}
define void @g() {
  %method = load ptr, ptr @itab.C.f
  call void %method(i32 0)
  ret void
}

define void @main() {
  ret void
}
