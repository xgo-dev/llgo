// LITTEST: POST-ABI linux/amd64
package main

import "unsafe"

//go:linkname await C.llgo.await
func await(unsafe.Pointer)

func caller(child unsafe.Pointer) int32 {
	await(child)
	return 7
}

//go:linkname park C.llgo.park
func park(unsafe.Pointer)

func B() { park(nil) }

func plain()

func callB() {
	plain()
	B()
	B()
}

func indirect(f func()) { f() }

func conditional(register, early bool) {
	if register {
		defer plain()
		B()
		return
	}
	if early {
		return
	}
	B()
}

func main() {}

// AWAIT-LABEL: define i32 @main.caller(
// AWAIT: %await.handoff = icmp ne ptr [[H:%[^, ]+]], null
// AWAIT-NEXT: br i1 %await.handoff, label %await.first, label %[[NEXT:[^, ]+]]
// AWAIT: await.first:
// AWAIT-NEXT: %await.first.fn = load ptr, ptr [[H]]
// AWAIT-NEXT: br label %await.inspect
// AWAIT: await.inspect:
// AWAIT-NEXT: %await.fn = phi ptr [ %await.first.fn, %await.first ], [ %await.resumed.fn, %await.resume ]
// AWAIT-NEXT: %await.panicked = icmp eq ptr %await.fn, @panic_marker
// AWAIT-NEXT: br i1 %await.panicked, label %await.panic, label %await.wait
// AWAIT: await.wait:
// AWAIT-NEXT: [[STATE:%[^ ]+]] = call i8 @llvm.coro.suspend(token none, i1 false)
// AWAIT-NEXT: switch i8 [[STATE]], label %coro.end [
// AWAIT-NEXT: i8 0, label %await.resume
// AWAIT: await.resume:
// AWAIT-NEXT: call void @llvm.coro.resume(ptr [[H]])
// AWAIT-NEXT: %await.resumed.fn = load ptr, ptr [[H]]
// AWAIT-NEXT: %await.complete = icmp eq ptr %await.resumed.fn, null
// AWAIT-NEXT: br i1 %await.complete, label %await.done, label %await.inspect
// AWAIT: await.done:
// AWAIT-NEXT: call void @llvm.coro.destroy(ptr [[H]])
// AWAIT-NEXT: br label %[[NEXT]]
// AWAIT: await.panic:
// AWAIT: call void @"{{.*}}.(*g).movePanicToDefer"(ptr %await.g, ptr %await.top, ptr %await.defer)
// AWAIT-NEXT: store ptr null, ptr [[H]]
// AWAIT-NEXT: call void @llvm.coro.destroy(ptr [[H]])
// AWAIT-NEXT: br label %panic.out
// AWAIT: %coro.out = phi i32 {{.*}}[ 0, %await.wait ]

// CALL-LABEL: define void @main.callB(
// CALL: call void @main.plain()
// CALL-NOT: asm sideeffect
// CALL: call void @main.B()
// CALL-NEXT: %await.child = call ptr asm sideeffect "", "={r11}"()
// CALL-NEXT: %await.handoff = icmp ne ptr %await.child, null
// CALL: %await.first.fn = load ptr, ptr %await.child
// CALL: call void @llvm.coro.resume(ptr %await.child)
// CALL: call void @llvm.coro.destroy(ptr %await.child)
// CALL: call void @main.B()
// CALL-NEXT: [[SECOND:%[^ ]+]] = call ptr asm sideeffect "", "={r11}"()
// CALL-NEXT: {{%[^ ]+}} = icmp ne ptr [[SECOND]], null

// INDIRECT-LABEL: define void @"main.indirect$coro"(
// INDIRECT: call void %{{[^ (]+}}(ptr nest
// INDIRECT-NEXT: [[H:%[^ ]+]] = call ptr asm sideeffect "", "={r11}"()
// INDIRECT-NEXT: [[HANDOFF:%[^ ]+]] = icmp ne ptr [[H]], null
// INDIRECT-NEXT: br i1 [[HANDOFF]], label %await.first, label %{{[^, ]+}}

// CONDITIONAL-LABEL: define void @main.conditional(
// CONDITIONAL: await.panic{{[0-9]*}}:
// CONDITIONAL: call void @llvm.coro.destroy(
// CONDITIONAL-NEXT: br label %panic.check
// CONDITIONAL: await.panic{{[0-9]*}}:
// CONDITIONAL: call void @llvm.coro.destroy(
// CONDITIONAL-NEXT: br label %panic.check
// CONDITIONAL: panic.check:
// CONDITIONAL: [[MINE:%[^ ]+]] = phi ptr {{(\[ null, %await\.panic[0-9]* \], \[ %defer\.frame, %await\.panic[0-9]* \]|\[ %defer\.frame, %await\.panic[0-9]* \], \[ null, %await\.panic[0-9]* \])}}
// CONDITIONAL: %defer.registered = icmp ne ptr [[MINE]], null
// CONDITIONAL-NEXT: %defer.owns = icmp eq ptr %defer.head, [[MINE]]
