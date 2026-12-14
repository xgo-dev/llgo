; CHECK: edges = 9{{$}}

; Adapted from golang.org/x/tools/go/callgraph/static.TestStatic (genericsInput).
define void @"(A).F"() {
  ret void
}

define void @"(B).F"() {
  ret void
}

; CHECK-DAG: {{^}}(*A).F -> (A).F{{$}}
define void @"(*A).F"(ptr %receiver) {
  call void @"(A).F"()
  ret void
}

; CHECK-DAG: {{^}}(*B).F -> (B).F{{$}}
define void @"(*B).F"(ptr %receiver) {
  call void @"(B).F"()
  ret void
}

define void @Bar() {
  ret void
}

; CHECK-DAG: {{^}}f -> ?{{$}}
; CHECK-DAG: {{^}}f -> instantiated[x.io/p.A]{{$}}
; CHECK-DAG: {{^}}f -> instantiated[x.io/p.B]{{$}}
define void @f(ptr %h) {
  call void %h()
  call void @"instantiated[x.io/p.A]"()
  call void @"instantiated[x.io/p.B]"()
  ret void
}

; CHECK-DAG: {{^}}instantiated[x.io/p.A] -> (A).F{{$}}
define void @"instantiated[x.io/p.A]"() {
  call void @"(A).F"()
  ret void
}

; CHECK-DAG: {{^}}instantiated[x.io/p.B] -> (B).F{{$}}
define void @"instantiated[x.io/p.B]"() {
  call void @"(B).F"()
  ret void
}

; CHECK-DAG: {{^}}j -> k[T]{{$}}
define void @j() {
  call void @"k[T]"()
  ret void
}

; CHECK-DAG: {{^}}k[T] -> k{{$}}
define void @"k[T]"() {
  call void @k()
  ret void
}

define void @k() {
  ret void
}
