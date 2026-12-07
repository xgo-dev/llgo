// LITTEST: POST-ABI
package modules

// Either true edge can enter init directly. tick executes on the incoming
// path before selecting the second park.
// BODY-LABEL: define internal i32 @q.mixed(
// BODY: [[ENTRY:entry[0-9]*]]:
// BODY-NEXT: br i1 %a, label %coro.entry, label %[[PLAIN:[^ ]+]]
// BODY: [[PLAIN]]:
// BODY-NEXT: {{%[^ ]+}} = call i32 @q.tick(ptr %out)
// BODY-NEXT: br i1 %b, label %coro.entry, label %{{[^ ]+}}
// BODY: %coro.site = phi i32 [ {{[0-9]+}}, %[[PLAIN]] ], [ {{[0-9]+}}, %[[ENTRY]] ]
//
// The switch can reach A, B or C first. One switch edge goes straight to
// init; distinct incoming labels preserve the three site numbers.
// BODY-LABEL: define i32 @q.distinct(
// BODY: switch i32 %start, label %{{[^ ]+}} [
// BODY: i32 {{[123]}}, label %coro.entry
// BODY: %coro.site = phi i32 {{.*}}
// BODY: [[HANDLE:%[^ ]+]] = call ptr @llvm.coro.begin(
// BODY-NEXT: switch i32 %coro.site, label %{{[^ ]+}} [
// BODY-NEXT: i32 {{[0-9]+}}, label %{{[^ ]+}}
// BODY-NEXT: i32 {{[0-9]+}}, label %{{[^ ]+}}
// BODY-NEXT: ]
// BODY-NOT: call ptr @llvm.coro.begin(
// BODY: call void @llvm.coro.end(ptr [[HANDLE]],

// DEFS-LABEL: define void @p.F()
// DEFS: call void @llgo.park(){{$}}

// ORDINARY: call void @p.F(){{$}}
// ORDINARY-NEXT: %x = call i32 @p.Add(i32 1){{$}}

// WORKER-LABEL: define internal ptr @q.worker(
// WORKER: call void @p.F(){{$}}
// WORKER-NEXT: %x = call i32 @p.Add(i32 2){{$}}
// WORKER-NEXT: call void @helper(){{$}}
// WORKER-NEXT: %n = call i32 @q.count(ptr %arg, i32 3){{$}}
//
// count(0) completes with 7. A park contributes zero to the same native ret.
// WORKER-LABEL: define internal i32 @q.count(
// WORKER: call ptr @"{{.*}}.AllocZAligned"(i64 {{[0-9]+}}, i64 {{[0-9]+}})
// WORKER: store ptr @q.count.resume
// WORKER: phi i32 {{.*}}[ 7, %{{[^ ]+}} ]
// WORKER: call void @llvm.sideeffect() [ "llgo.coro.result"(i32 {{%[^)]+}}) ]
// WORKER: store ptr null
// WORKER: [[OUT:%[^ ]+]] = phi i32 {{.*}}[ 0, %{{[^ ]+}} ]
// WORKER-NEXT: ret i32 [[OUT]]
//
// Either park may be first. With neither, tick's native result returns directly.
// WORKER-LABEL: define internal i32 @q.mixed(
// WORKER: br i1 %a, label %[[ALLOC:[^, ]+]], label %[[TICK:[^ ]+]]
// WORKER: [[TICK]]:
// WORKER: [[V:%[^ ]+]] = call i32 @q.tick(ptr %out)
// WORKER-NEXT: br i1 %b, label %[[ALLOC]], label %[[FAST:[^ ]+]]
// WORKER: [[RET:%[^ ]+]] = phi i32 {{.*}}[ [[V]], %[[FAST]] ]
// WORKER-NEXT: ret i32 [[RET]]
// WORKER: [[FAST]]:
// WORKER-NEXT: store volatile i32 [[V]], ptr %out
// WORKER: [[ALLOC]]:
// WORKER: call ptr @"{{.*}}.AllocZAligned"(
// WORKER: store ptr @q.mixed.resume
//
// The two parks have separate states. Only the first resume writes to out;
// the second continues the loop or finishes the invocation.
// WORKER-LABEL: define internal fastcc void @q.count.resume(
// WORKER: switch i2
// WORKER-NEXT: i2 0, label %resume.0
// WORKER-NEXT: i2 1, label %resume.1
// WORKER: store volatile i32
// WORKER: store i2 1,
// WORKER: sub i32
// WORKER: load volatile i32
// WORKER: call void @llvm.sideeffect() [ "llgo.coro.result"(i32 {{%[^)]+}}) ]
// WORKER: store ptr null
// WORKER: ret void

// After the first resume, tick executes once and the second park reuses the frame.
// WORKER-LABEL: define internal fastcc void @q.mixed.resume(
// WORKER-NOT: AllocZAligned
// WORKER: switch i2
// WORKER-NEXT: i2 0, label %resume.0
// WORKER-NEXT: i2 1, label %resume.1
// WORKER: call i32 @q.tick(
// WORKER: store i2 1,
// WORKER: store volatile i32
// WORKER: store ptr null

// A can finish early, B resumes into a loop, and C writes the selected value.
// WORKER-LABEL: define internal fastcc void @q.distinct.resume(
// WORKER: switch i2
// WORKER-NEXT: i2 0, label %resume.0
// WORKER-NEXT: i2 1, label %resume.1
// WORKER-NEXT: i2 -2, label %resume.2
// WORKER: resume.0:
// WORKER: icmp slt i32
// WORKER: store volatile i32 -1
// WORKER: resume.1:
// WORKER: icmp sle i32
// WORKER: call i32 @q.acc(
// WORKER: resume.2:
// WORKER: store volatile i32
// WORKER: call void @llvm.sideeffect() [ "llgo.coro.result"(i32 {{%[^)]+}}) ]

// INLINE-LABEL: define available_externally void @p.F()
// INLINE: call void @llgo.park(){{$}}

// DEFS-LABEL: define void @p.read()
// DEFS-NEXT: store volatile i32 1, ptr @p.result
// DEFS-NEXT: ret void
// DEFS-LABEL: define void @"p.read$coro"()
// DEFS: store ptr @"p.read$coro.resume"
// DEFS-LABEL: define void @p.pinned()
// DEFS-NEXT: call void @llgo.park()
// DEFS-NEXT: ret void
// DEFS-LABEL: define void @p.apply(ptr %f)
// DEFS-NEXT: call void %f()
// DEFS-NEXT: ret void
// DEFS-LABEL: define void @"p.F$coro"()
// DEFS: store ptr @"p.F$coro.resume"
// DEFS-LABEL: define internal fastcc void @"p.read$coro.resume"(
// DEFS: store volatile i32 2, ptr @p.result
// INLINE-LABEL: define available_externally void @"p.F$coro"()
