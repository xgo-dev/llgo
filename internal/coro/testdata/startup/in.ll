declare ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocRoot"(i64)
declare void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr, ptr)

define void @ordinary() {
  ret void
}

define ptr @entry(ptr %data) {
  %args = load { ptr }, ptr %data
  %code = extractvalue { ptr } %args, 0
  %fn = call ptr asm "", "=r,0"(ptr %code)
  call void %fn()
  ret ptr null
}

define void @launch(i1 %cond) {
  %target = select i1 %cond, ptr @ordinary, ptr @ordinary
  %data = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocRoot"(i64 8)
  %slot = getelementptr { ptr }, ptr %data, i32 0, i32 0
  store ptr %target, ptr %slot
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr @entry, ptr %data)
  ret void
}

define ptr @otherAsm(ptr %p) {
  %result = call ptr asm sideeffect "", "=r,0"(ptr %p)
  ret ptr %result
}
