; CHECK: edges = 20{{$}}

declare void @work()
declare void @other()
declare void @register(ptr)

; CHECK-DAG: {{^}}sink -> %f -> other{{$}}
; CHECK-DAG: {{^}}sink -> %f -> work{{$}}
define internal void @sink(ptr %f) {
  call void %f()
  ret void
}

; CHECK-DAG: {{^}}relay -> relay{{$}}
; CHECK-DAG: {{^}}relay -> sink{{$}}
define internal void @relay(i1 %again, ptr %f) {
  call void @sink(ptr %f)
  br i1 %again, label %repeat, label %done
repeat:
  call void @relay(i1 false, ptr %f)
  br label %done
done:
  ret void
}

; CHECK-DAG: {{^}}visible -> %f -> work{{$}}
; CHECK-DAG: {{^}}visible -> ?{{$}}
define void @visible(ptr %f) {
  call void %f()
  ret void
}

; CHECK-DAG: {{^}}escaped -> %f -> work{{$}}
; CHECK-DAG: {{^}}escaped -> ?{{$}}
define internal void @escaped(ptr %f) {
  call void %f()
  ret void
}

; CHECK-DAG: {{^}}selected -> %f -> work [%choice.0]{{$}}
; CHECK-DAG: {{^}}selected -> %f -> work [%choice.1]{{$}}
define private void @selected(ptr %f) {
  call void %f()
  ret void
}

; CHECK-DAG: {{^}}nullable -> %f -> work{{$}}
; CHECK-DAG: {{^}}nullable -> ?{{$}}
define internal void @nullable(ptr %f) {
  call void %f()
  ret void
}

; CHECK-DAG: {{^}}one -> escaped{{$}}
; CHECK-DAG: {{^}}one -> nullable{{$}}
; CHECK-DAG: {{^}}one -> nullable{{$}}
; CHECK-DAG: {{^}}one -> register{{$}}
; CHECK-DAG: {{^}}one -> relay{{$}}
; CHECK-DAG: {{^}}one -> selected{{$}}
; CHECK-DAG: {{^}}one -> visible{{$}}
define void @one(i1 %cond) {
  call void @relay(i1 true, ptr @work)
  call void @visible(ptr @work)
  call void @register(ptr @escaped)
  call void @escaped(ptr @work)
  %choice = select i1 %cond, ptr @work, ptr @work
  call void @selected(ptr %choice)
  call void @nullable(ptr @work)
  call void @nullable(ptr null)
  ret void
}

; CHECK-DAG: {{^}}two -> relay{{$}}
define void @two() {
  call void @relay(i1 false, ptr @other)
  ret void
}
