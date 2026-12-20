; CHECK: edges = 6{{$}}

declare void @park()
declare void @spawn(ptr)
declare i32 @personality(...)

; CHECK-DAG: {{^}}caller -> ?{{$}}
; CHECK-DAG: {{^}}caller -> ?{{$}}
; CHECK-DAG: {{^}}caller -> park{{$}}
; CHECK-DAG: {{^}}caller -> park{{$}}
; CHECK-DAG: {{^}}caller -> spawn{{$}}
define void @caller(ptr %op) personality ptr @personality {
entry:
  call void @spawn(ptr @child)
  call void @park()
  invoke void @park() to label %again unwind label %cleanup

again:
  invoke void %op() to label %branch unwind label %cleanup

branch:
  callbr void asm sideeffect "", "!i"() to label %done [label %alt]

alt:
  br label %done

done:
  ret void

cleanup:
  %ex = landingpad { ptr, i32 } cleanup
  resume { ptr, i32 } %ex
}

; CHECK-DAG: {{^}}child -> child{{$}}
define internal void @child() {
  call void @child()
  ret void
}
