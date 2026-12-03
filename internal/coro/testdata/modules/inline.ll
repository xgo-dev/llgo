declare void @llgo.park()

define available_externally void @p.F() {
  call void @llgo.park()
  ret void
}
