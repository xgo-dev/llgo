; CHECK: edges = 12{{$}}

target datalayout = "e-p:64:64:64:32"
%pair = type { i8, [2 x ptr] }

declare void @first()
declare void @second()

; CHECK-DAG: {{^}}fields -> %fn -> first [%choice.0]{{$}}
; CHECK-DAG: {{^}}fields -> %fn -> second [%choice.1]{{$}}
; CHECK-DAG: {{^}}fields -> %intact -> second{{$}}
; CHECK-DAG: {{^}}fields -> %replaced -> first{{$}}
; CHECK-DAG: {{^}}fields -> ?{{$}}
define void @fields(i1 %cond) {
  %s = alloca %pair
  %left = getelementptr %pair, ptr %s, i32 0, i32 1, i32 0
  %right = getelementptr %pair, ptr %s, i32 0, i32 1, i32 1
  %choice = select i1 %cond, ptr @first, ptr @second
  store ptr %choice, ptr %left
  store ptr @second, ptr %right
  %sameLeft = getelementptr i8, ptr %s, i64 8
  %fn = load ptr, ptr %sameLeft
  call void %fn()
  %alias = getelementptr i8, ptr %sameLeft, i64 4294967297
  store i8 0, ptr %alias
  %damaged = load ptr, ptr %left
  call void %damaged()
  %intact = load ptr, ptr %right
  call void %intact()
  store ptr @first, ptr %left
  %replaced = load ptr, ptr %sameLeft
  call void %replaced()
  ret void
}

; CHECK-DAG: {{^}}memory_join -> ?{{$}}
define void @memory_join(i1 %cond) {
entry:
  %s = alloca %pair
  %field = getelementptr %pair, ptr %s, i32 0, i32 1, i32 1
  store ptr @first, ptr %field
  br i1 %cond, label %set, label %end
set:
  store ptr @second, ptr %field
  br label %end
end:
  %fn = load ptr, ptr %field
  call void %fn()
  ret void
}

define internal void @set(ptr %s, ptr %val) {
  %p = getelementptr %pair, ptr %s, i32 0, i32 1, i32 1
  store ptr %val, ptr %p
  ret void
}

; CHECK-DAG: {{^}}run -> %f -> second{{$}}
define internal void @run(ptr %field) {
  %f = load ptr, ptr %field
  call void %f()
  ret void
}

; CHECK-DAG: {{^}}pass_field -> %f -> second{{$}}
; CHECK-DAG: {{^}}pass_field -> run{{$}}
; CHECK-DAG: {{^}}pass_field -> set{{$}}
define void @pass_field() {
  %s = alloca %pair
  %right = getelementptr %pair, ptr %s, i32 0, i32 1, i32 1
  call void @set(ptr %s, ptr @second)
  %f = load ptr, ptr %right
  call void %f()
  call void @run(ptr %right)
  ret void
}

; CHECK-DAG: {{^}}parameter -> %known -> first{{$}}
; CHECK-DAG: {{^}}parameter -> ?{{$}}
define void @parameter(ptr %s, ptr %other) {
  %field = getelementptr %pair, ptr %s, i32 0, i32 1, i32 0
  store ptr @first, ptr %field
  %known = load ptr, ptr %field
  store ptr @second, ptr %other
  %unknown = load ptr, ptr %field
  call void %known()
  call void %unknown()
  ret void
}
