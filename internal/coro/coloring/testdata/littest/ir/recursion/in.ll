; CHECK: functions = 7{{$}}

; CHECK-DAG: {{^}}llgo.park Colored{{$}}
declare void @llgo.park(ptr)

; CHECK-DAG: {{^}}A Colored{{$}}
define void @A(i32 %n) {
  %zero = icmp eq i32 %n, 0
  br i1 %zero, label %exit, label %recur
recur:
  %sub = sub i32 %n, 1
  call void @B(i32 %sub)
  br label %exit
exit:
  ret void
}

; CHECK-DAG: {{^}}B Colored{{$}}
define void @B(i32 %n) {
  call void @llgo.park(ptr null)
  call void @A(i32 %n)
  ret void
}

; CHECK-DAG: {{^}}self Colored{{$}}
define void @self(i32 %n) {
  %zero = icmp eq i32 %n, 0
  br i1 %zero, label %exit, label %again
again:
  %sub = sub i32 %n, 1
  call void @self(i32 %sub)
  call void @llgo.park(ptr null)
  br label %exit
exit:
  ret void
}

; CHECK-DAG: {{^}}plainA Uncolored{{$}}
define void @plainA(i1 %stop) {
  br i1 %stop, label %exit, label %again
again:
  call void @plainB()
  br label %exit
exit:
  ret void
}

; CHECK-DAG: {{^}}plainB Uncolored{{$}}
define void @plainB() {
  call void @plainA(i1 true)
  ret void
}

; CHECK-DAG: {{^}}root HalfColored{{$}}
define void @root(i32 %n) {
  call void @plainB()
  call void @A(i32 %n)
  ret void
}
