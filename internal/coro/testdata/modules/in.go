// LITTEST: POST-ABI
package modules

// DEFS-LABEL: define void @p.F()
// DEFS: call void @llgo.park(), !llgo.coro.call [[DUAL:![0-9]+]]
// DEFS: [[DUAL]] = !{!"dual"}

// ORDINARY: call void @p.F(){{$}}
// ORDINARY-NEXT: %x = call i32 @p.Add(i32 1){{$}}

// WORKER-LABEL: define internal ptr @q.worker(
// WORKER: call void @p.F(), !llgo.coro.call [[MD:![0-9]+]]{{$}}
// WORKER-NEXT: %x = call i32 @p.Add(i32 2){{$}}
// WORKER-NEXT: call void @helper(){{$}}
// WORKER: [[MD]] = !{!"dual"}

// INLINE-LABEL: define available_externally void @p.F()
// INLINE: call void @llgo.park(), !llgo.coro.call [[DUAL:![0-9]+]]
// INLINE: [[DUAL]] = !{!"dual"}
