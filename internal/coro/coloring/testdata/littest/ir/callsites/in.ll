; CHECK: functions = 5{{$}}

; CHECK-DAG: {{^}}llgo.park declaration{{$}}
declare void @llgo.park(ptr)

; CHECK-DAG: {{^}}plain entry=before{{$}}
define void @plain() {
  ret void
}

; left -> right -> left. Only right has a local seed.
; CHECK-DAG: {{^}}left entry=after{{$}}
define void @left() {
  call void @right(i1 true)
  ret void
}

; The recursive edge makes join=after even though wait was already after.
; CHECK-DAG: {{^}}right entry=before wait=after recurse=after join=after{{$}}
define void @right(i1 %stop) {
  br i1 %stop, label %wait, label %recurse
wait:
  call void @llgo.park(ptr null)
  br label %join
recurse:
  call void @left()
  br label %join
join:
  ret void
}

; Each indirect call gets the evidence for its own set of targets.
; CHECK-DAG: {{^}}choose entry=before known=after unknown=after{{$}}
define void @choose(i1 %cond, ptr %fn) {
  %ordinary = select i1 %cond, ptr @plain, ptr @plain
  call void %ordinary()
  br i1 %cond, label %known, label %unknown
known:
  %either = select i1 %cond, ptr @left, ptr @plain
  call void %either()
  ret void
unknown:
  %partial = select i1 %cond, ptr @plain, ptr %fn
  call void %partial()
  ret void
}
