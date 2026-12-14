; CHECK: functions = 9{{$}}

; CHECK-DAG: {{^}}llgo.park Colored{{$}}
declare void @llgo.park(ptr)

; CHECK-DAG: {{^}}personality Unknown{{$}}
declare i32 @personality(...)

; CHECK-DAG: {{^}}loop Colored{{$}}
define void @loop() {
  br label %wait
wait:
  call void @llgo.park(ptr null)
  br label %wait
}

; CHECK-DAG: {{^}}loopOrExit Colored{{$}}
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

; CHECK-DAG: {{^}}deadBlocks HalfColored{{$}}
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

; CHECK-DAG: {{^}}constantCase Colored{{$}}
define void @constantCase() {
  switch i8 2, label %exit [i8 1, label %exit
                            i8 2, label %wait]
wait:
  call void @llgo.park(ptr null)
  ret void
exit:
  ret void
}

; CHECK-DAG: {{^}}constantDefault Colored{{$}}
define void @constantDefault() {
  switch i8 9, label %exit [i8 1, label %wait]
wait:
  call void @llgo.park(ptr null)
  ret void
exit:
  ret void
}

; CHECK-DAG: {{^}}dispatch Colored{{$}}
define void @dispatch(i32 %key) {
  switch i32 %key, label %exit [i32 1, label %wait]
wait:
  call void @llgo.park(ptr null)
  ret void
exit:
  ret void
}

; CHECK-DAG: {{^}}invoked Colored{{$}}
define void @invoked() personality ptr @personality {
  invoke void @loop() to label %exit unwind label %cleanup
exit:
  ret void
cleanup:
  %ex = landingpad {ptr, i32} cleanup
  resume {ptr, i32} %ex
}
