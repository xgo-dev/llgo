; CHECK: functions = 3{{$}}
; CHECK-DAG: {{^}}llgo.park declaration{{$}}
declare void @llgo.park()

; A and H reach P with different histories. B consumes both; P can bypass B.
; CHECK-DAG: {{^}}mixed entry=before A=after H=before P=mixed B=after K=mixed orphan=unreachable{{$}}
define void @mixed(i1 %first, i1 %again) {
entry:
  br i1 %first, label %A, label %H
A:
  call void @llgo.park()
  br label %P
H:
  br label %P
P:
  br i1 %again, label %B, label %K
B:
  call void @llgo.park()
  br label %K
K:
  ret void
orphan:
  call void @llgo.park()
  br label %K
}

; Publishing &n before the park matters for placement in this body.
; CHECK-DAG: {{^}}publish entry=before loop=after exit=after{{$}}
define void @publish(ptr %slot, i1 %again) {
entry:
  %n = alloca i32
  br label %loop
loop:
  store ptr %n, ptr %slot
  call void @llgo.park()
  br i1 %again, label %loop, label %exit
exit:
  ret void
}
