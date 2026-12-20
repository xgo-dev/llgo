; CHECK: functions = 9{{$}}

; CHECK-DAG: {{^}}llgo.park declaration{{$}}
declare void @llgo.park(ptr)

; CHECK-DAG: {{^}}personality declaration{{$}}
declare i32 @personality(...)

; CHECK-DAG: {{^}}loop entry=before wait=after{{$}}
define void @loop() {
  br label %wait
wait:
  call void @llgo.park(ptr null)
  br label %wait
}

; CHECK-DAG: {{^}}loopOrExit entry=before head=mixed body=after exit=mixed{{$}}
define void @loopOrExit(ptr %p) {
  br label %head
head:
  %again = load volatile i1, ptr %p
  br i1 %again, label %body, label %exit
body:
  call void @llgo.park(ptr null)
  br label %head
exit:
  ret void
}

; CHECK-DAG: {{^}}deadBlocks entry=before opaque=after orphan=unreachable ret=before{{$}}
define void @deadBlocks(ptr %fn) {
  br i1 false, label %opaque, label %ret
opaque:
  call void %fn()
  ret void
orphan:
  call void @llgo.park(ptr null)
  ret void
ret:
  ret void
}

; CHECK-DAG: {{^}}constantCase entry=before wait=after exit=before{{$}}
define void @constantCase() {
  switch i8 2, label %exit [i8 1, label %exit
                            i8 2, label %wait]
wait:
  call void @llgo.park(ptr null)
  ret void
exit:
  ret void
}

; CHECK-DAG: {{^}}constantDefault entry=before wait=after exit=before{{$}}
define void @constantDefault() {
  switch i8 9, label %exit [i8 1, label %wait]
wait:
  call void @llgo.park(ptr null)
  ret void
exit:
  ret void
}

; CHECK-DAG: {{^}}dispatch entry=before wait=after exit=before{{$}}
define void @dispatch(i32 %key) {
  switch i32 %key, label %exit [i32 1, label %wait]
wait:
  call void @llgo.park(ptr null)
  ret void
exit:
  ret void
}

; CHECK-DAG: {{^}}invoked entry=after exit=after cleanup=after{{$}}
define void @invoked() personality ptr @personality {
  invoke void @loop() to label %exit unwind label %cleanup
exit:
  ret void
cleanup:
  %ex = landingpad {ptr, i32} cleanup
  resume {ptr, i32} %ex
}
