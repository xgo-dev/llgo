declare void @p.F()
declare i32 @p.Add(i32)

define void @main.main() {
  call void @p.F()
  %x = call i32 @p.Add(i32 1)
  ret void
}
