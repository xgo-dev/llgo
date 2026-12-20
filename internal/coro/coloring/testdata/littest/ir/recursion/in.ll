; CHECK: functions = 7{{$}}

; CHECK-DAG: {{^}}llgo.park declaration{{$}}
declare void @llgo.park(ptr)

; CHECK-DAG: {{^}}A entry=before recur=after exit=mixed{{$}}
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

; CHECK-DAG: {{^}}B entry=after{{$}}
define void @B(i32 %n) {
  call void @llgo.park(ptr null)
  call void @A(i32 %n)
  ret void
}

; CHECK-DAG: {{^}}self entry=before again=after exit=mixed{{$}}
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

; CHECK-DAG: {{^}}plainA entry=before again=before exit=before{{$}}
define void @plainA(i1 %stop) {
  br i1 %stop, label %exit, label %again
again:
  call void @plainB()
  br label %exit
exit:
  ret void
}

; CHECK-DAG: {{^}}plainB entry=before{{$}}
define void @plainB() {
  call void @plainA(i1 true)
  ret void
}

; CHECK-DAG: {{^}}root entry=after{{$}}
define void @root(i32 %n) {
  call void @plainB()
  call void @A(i32 %n)
  ret void
}
