; CHECK: edges = 4{{$}}

; Adapted from golang.org/x/tools/go/callgraph/static.TestStatic (genericMethodsInput).
define void @"(C).F"() {
  ret void
}

; CHECK-DAG: {{^}}(C).F[T] -> (C).F{{$}}
define void @"(C).F[T]"() {
  call void @"(C).F"()
  ret void
}

define void @"(C).F[string]"() {
  ret void
}

define void @"(C).F[int]"() {
  ret void
}

; CHECK-DAG: {{^}}f -> (C).F[int]{{$}}
; CHECK-DAG: {{^}}f -> (C).F[string]{{$}}
define void @f() {
  call void @"(C).F[string]"()
  call void @"(C).F[int]"()
  ret void
}

; CHECK-DAG: {{^}}g -> (C).F[T]{{$}}
define void @g() {
  call void @"(C).F[T]"()
  ret void
}
