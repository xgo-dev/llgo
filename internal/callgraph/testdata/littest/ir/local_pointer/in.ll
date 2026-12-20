; CHECK: edges = 20{{$}}

declare void @first()
declare void @second()
declare void @clobber(ptr)

; CHECK-DAG: {{^}}local -> %again -> second{{$}}
; CHECK-DAG: {{^}}local -> %fn -> first{{$}}
define void @local() {
  %slot = alloca ptr
  store ptr @first, ptr %slot
  %fn = load ptr, ptr %slot
  store ptr @second, ptr %slot
  call void %fn()
  %again = load ptr, ptr %slot
  call void %again()
  ret void
}

; CHECK-DAG: {{^}}escaped -> ?{{$}}
; CHECK-DAG: {{^}}escaped -> clobber{{$}}
define void @escaped() {
  %slot = alloca ptr
  store ptr @first, ptr %slot
  call void @clobber(ptr %slot)
  %fn = load ptr, ptr %slot
  call void %fn()
  ret void
}

; CHECK-DAG: {{^}}branch -> ?{{$}}
define void @branch(i1 %cond) {
entry:
  %slot = alloca ptr
  store ptr @first, ptr %slot
  br i1 %cond, label %replace, label %call
replace:
  store ptr @second, ptr %slot
  br label %call
call:
  %fn = load ptr, ptr %slot
  call void %fn()
  ret void
}

; CHECK-DAG: {{^}}same -> %fn -> first{{$}}
define void @same(i1 %cond) {
entry:
  %slot = alloca ptr
  br i1 %cond, label %left, label %right
left:
  store ptr @first, ptr %slot
  br label %merge
right:
  store ptr @first, ptr %slot
  br label %merge
merge:
  %fn = load ptr, ptr %slot
  call void %fn()
  ret void
}

; CHECK-DAG: {{^}}unknown_path -> ?{{$}}
define void @unknown_path(i1 %cond, ptr %external) {
entry:
  %slot = alloca ptr
  store ptr @first, ptr %slot
  br i1 %cond, label %replace, label %call
replace:
  store ptr %external, ptr %slot
  br label %call
call:
  %fn = load ptr, ptr %slot
  call void %fn()
  ret void
}

; CHECK-DAG: {{^}}loop -> %next -> first [%next.0]{{$}}
; CHECK-DAG: {{^}}loop -> %next -> first [%next.1]{{$}}
define void @loop(i1 %again) {
entry:
  %slot = alloca ptr
  store ptr @first, ptr %slot
  br label %body
body:
  %fn = load ptr, ptr %slot
  %next = select i1 %again, ptr @first, ptr %fn
  store ptr %next, ptr %slot
  br i1 %again, label %body, label %done
done:
  call void %next()
  ret void
}

; CHECK-DAG: {{^}}ssa_merge -> %fn -> first [%fn.0]{{$}}
; CHECK-DAG: {{^}}ssa_merge -> %fn -> first [%fn.1]{{$}}
; CHECK-DAG: {{^}}ssa_merge -> %maybe -> first [%maybe.0]{{$}}
; CHECK-DAG: {{^}}ssa_merge -> ? [%maybe.1]{{$}}
; CHECK-DAG: {{^}}ssa_merge -> clobber{{$}}
define void @ssa_merge(i1 %cond, ptr %other) {
entry:
  br i1 %cond, label %left, label %merge
left:
  br label %merge
merge:
  %fn = phi ptr [ @first, %entry ], [ @first, %left ]
  %maybe = select i1 %cond, ptr %fn, ptr %other
  call void @clobber(ptr %fn)
  call void %fn()
  call void %maybe()
  ret void
}

; CHECK-DAG: {{^}}uninitialized_path -> ?{{$}}
define void @uninitialized_path(i1 %cond) {
entry:
  %slot = alloca ptr
  br i1 %cond, label %write, label %join
write:
  store ptr @first, ptr %slot
  br label %join
join:
  %fn = load ptr, ptr %slot
  call void %fn()
  ret void
}

; CHECK-DAG: {{^}}loop_conflict -> ?{{$}}
define void @loop_conflict(i1 %again) {
entry:
  %slot = alloca ptr
  store ptr @first, ptr %slot
  br label %body
body:
  %fn = load ptr, ptr %slot
  call void %fn()
  store ptr @second, ptr %slot
  br i1 %again, label %body, label %done
done:
  ret void
}

; CHECK-DAG: {{^}}copies -> %fn -> first{{$}}
define void @copies() {
  %src = alloca ptr
  %dst = alloca ptr
  store ptr @first, ptr %src
  %copy = load ptr, ptr %src
  store ptr %copy, ptr %dst
  store ptr @second, ptr %src
  %fn = load ptr, ptr %dst
  call void %fn()
  ret void
}

; CHECK-DAG: {{^}}operand_uses -> %maybe -> first [%maybe.0]{{$}}
; CHECK-DAG: {{^}}operand_uses -> ?{{$}}
; CHECK-DAG: {{^}}operand_uses -> ? [%maybe.1]{{$}}
define void @operand_uses(i1 %cond, ptr %external) {
  %known = select i1 %cond, ptr @first, ptr @first
  call void %external(ptr %known)
  %maybe = select i1 %cond, ptr %known, ptr null
  call void %maybe()
  ret void
}
