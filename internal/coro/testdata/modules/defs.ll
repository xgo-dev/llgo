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
