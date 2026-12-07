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

define void @sleeper(ptr %gp) {
  ret void
}

define ptr @optimized(ptr %data) {
  %code = load ptr, ptr %data
  %argp = getelementptr i8, ptr %data, i64 8
  %gp = load ptr, ptr %argp
  call void %code(ptr %gp)
  ret ptr null
}

define ptr @overlap(ptr %data) {
  %code = load ptr, ptr %data
  call void %code(ptr null)
  ret ptr null
}

define void @startOptimized(ptr %gp) {
  %data = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocRoot"(i64 16)
  store ptr @sleeper, ptr %data
  %argp = getelementptr i8, ptr %data, i64 8
  store ptr %gp, ptr %argp
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr @optimized, ptr %data)

  %other = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocRoot"(i64 16)
  store ptr @sleeper, ptr %other
  %byte = getelementptr i8, ptr %other, i64 1
  store i8 0, ptr %byte
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr @overlap, ptr %other)
  ret void
}
