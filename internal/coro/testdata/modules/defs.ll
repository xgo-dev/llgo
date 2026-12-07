declare void @llgo.park()

define void @p.F() {
  call void @llgo.park()
  ret void
}

define i32 @p.Add(i32 %x) {
  %sum = add i32 %x, 1
  ret i32 %sum
}

define internal void @helper() {
  call void @llgo.park()
  ret void
}

@p.result = global i32 0

define void @p.read() {
  store volatile i32 1, ptr @p.result
  ret void
}

define void @p.read$coro() {
  call void @llgo.park()
  store volatile i32 2, ptr @p.result
  ret void
}

define void @p.pinned() "llgo.nocoro" {
  call void @llgo.park()
  ret void
}

define void @p.apply(ptr %f) {
  call void %f()
  ret void
}
