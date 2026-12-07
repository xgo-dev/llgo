declare void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr, ptr)
declare void @p.F()
declare void @p.read()
declare void @p.pinned()
declare void @p.apply(ptr)
declare i32 @p.Add(i32)
declare void @helper()
declare void @llgo.park()

define void @q.Start() {
  call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc"(ptr @q.worker, ptr null)
  ret void
}

define internal ptr @q.worker(ptr %arg) {
  call void @p.F()
  %x = call i32 @p.Add(i32 2)
  call void @helper()
  %n = call i32 @q.count(ptr %arg, i32 3)
  call void @p.read()
  %mixed = call i32 @q.mixed(i1 true, i1 false, ptr %arg)
  %distinct = call i32 @q.distinct(i32 1, i32 3, ptr %arg)
  call void @p.pinned()
  call void @p.apply(ptr %arg)
  ret ptr null
}

define internal i32 @q.count(ptr %out, i32 %n) {
entry:
  %fast = icmp eq i32 %n, 0
  br i1 %fast, label %immediate, label %loop
immediate:
  ret i32 7
loop:
  %i = phi i32 [ %n, %entry ], [ %next, %loop ]
  call void @llgo.park()
  store volatile i32 %i, ptr %out
  call void @llgo.park()
  %next = sub i32 %i, 1
  %more = icmp sgt i32 %next, 0
  br i1 %more, label %loop, label %exit
exit:
  %v = load volatile i32, ptr %out
  ret i32 %v
}

define internal i32 @q.mixed(i1 %a, i1 %b, ptr %out) {
entry:
  br i1 %a, label %first, label %middle
first:
  call void @llgo.park()
  br label %middle
middle:
  %v = call i32 @q.tick(ptr %out)
  br i1 %b, label %second, label %done
second:
  call void @llgo.park()
  br label %done
done:
  store volatile i32 %v, ptr %out
  ret i32 %v
}

define internal i32 @q.tick(ptr %out) {
  %n = load volatile i32, ptr %out
  %next = add i32 %n, 1
  store volatile i32 %next, ptr %out
  %v = add i32 %next, 41
  ret i32 %v
}

define internal i32 @q.acc(i32 %sum, i32 %i, ptr %progress) {
  %next = add i32 %sum, %i
  store volatile i32 %next, ptr %progress
  ret i32 %next
}

define i32 @q.distinct(i32 %start, i32 %x, ptr %out) {
entry:
  %dst = getelementptr i32, ptr %out, i32 1
  switch i32 %start, label %fast [
    i32 1, label %A
    i32 2, label %B
    i32 3, label %C
  ]
fast:
  ret i32 %x
A:
  call void @llgo.park()
  %bad = icmp slt i32 %x, 0
  br i1 %bad, label %error, label %B
error:
  store volatile i32 -1, ptr %dst
  ret i32 -1
B:
  call void @llgo.park()
  br label %loop
loop:
  %i = phi i32 [ 1, %B ], [ %inc, %body ]
  %sum = phi i32 [ 0, %B ], [ %next, %body ]
  %more = icmp sle i32 %i, %x
  br i1 %more, label %body, label %C
body:
  %next = call i32 @q.acc(i32 %sum, i32 %i, ptr %out)
  %inc = add i32 %i, 1
  br label %loop
C:
  %value = phi i32 [ %x, %entry ], [ %sum, %loop ]
  call void @llgo.park()
  store volatile i32 %value, ptr %dst
  ret i32 %value
}
