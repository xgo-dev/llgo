target datalayout = "e-p:64:64-i64:64-n8:16:32:64"

declare token @llvm.coro.id(i32, ptr, ptr, ptr)
declare ptr @llvm.coro.begin(token, ptr)
declare i8 @llvm.coro.suspend(token, i1)
declare void @llvm.coro.end(ptr, i1, token)
declare void @llvm.coro.resume(ptr)
declare void @use()

define ptr @pause(ptr %storage) presplitcoroutine {
entry:
  %id = call token @llvm.coro.id(i32 0, ptr null, ptr null, ptr null)
  %h = call ptr @llvm.coro.begin(token %id, ptr %storage)
  %s = call i8 @llvm.coro.suspend(token none, i1 false)
  switch i8 %s, label %leave [i8 0, label %work
                               i8 1, label %leave]
work:
  call void @use()
  br label %leave
leave:
  call void @llvm.coro.end(ptr %h, i1 false, token none)
  ret ptr %h
}

define void @drive(ptr %h) {
  call void @llvm.coro.resume(ptr %h)
  ret void
}
