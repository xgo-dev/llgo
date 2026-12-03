declare void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr, ptr)
declare void @p.F()
declare i32 @p.Add(i32)
declare void @helper()

define void @q.Start() {
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr @q.worker, ptr null)
  ret void
}

define internal ptr @q.worker(ptr %arg) {
  call void @p.F()
  %x = call i32 @p.Add(i32 2)
  call void @helper()
  ret ptr null
}
