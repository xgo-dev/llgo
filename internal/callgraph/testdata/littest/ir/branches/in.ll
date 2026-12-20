; CHECK: edges = 8{{$}}

declare void @first()
declare void @second()

; CHECK-DAG: {{^}}branches -> %fn -> first [%fn.1]{{$}}
; CHECK-DAG: {{^}}branches -> %fn -> second [%fn.0]{{$}}
; CHECK-DAG: {{^}}branches -> %fn -> second [%fn.1]{{$}}
; CHECK-DAG: {{^}}branches -> %mixed -> first [%mixed.0]{{$}}
; CHECK-DAG: {{^}}branches -> %same -> first [%same.0]{{$}}
; CHECK-DAG: {{^}}branches -> %same -> first [%same.1]{{$}}
; CHECK-DAG: {{^}}branches -> ?{{$}}
; CHECK-DAG: {{^}}branches -> ? [%mixed.1]{{$}}
define void @branches(i1 %cond, ptr %other) {
entry:
  %same = select i1 %cond, ptr @first, ptr @first
  call void %same()
  %mixed = select i1 %cond, ptr %same, ptr %other
  call void %mixed()
  call void %other(ptr %mixed)
  br label %loop
loop:
  %fn = phi ptr [ @second, %entry ], [ %next, %loop ]
  %next = select i1 %cond, ptr %fn, ptr @first
  call void %fn()
  br i1 %cond, label %loop, label %done
done:
  ret void
}
