// LITTEST: POST-ABI linux/amd64
package main

import _ "unsafe"

type g struct{ id int }

//go:linkname park llgo.park
func park(gp *g)

// The body analysis consumes the external llgo.await symbol.
//
//go:linkname await C.llgo.await
func await()

var gp g
var a, b, arm, take bool
var result, key int32

//go:noinline
func tick() int32 { result++; return result }

func mandatory(a bool) {
	if a {
		park(&gp)
	}
	park(&gp)
}

func separate(a, b bool) {
	if a {
		park(&gp)
	} else if !b {
		return
	}
	park(&gp)
}

func shared(a, b bool) {
	if a {
		park(&gp)
	}
	if b {
		park(&gp)
	}
}

func loopHead(again bool) {
	for {
		park(&gp)
		if !again {
			return
		}
	}
}

func loopInside(again bool) {
	for i := int32(0); ; i++ {
		result = i
		if !again {
			return
		}
		park(&gp)
	}
}

func switchParks(k int32) {
	switch k {
	case 1, 2:
		park(&gp)
		result = 1
	default:
		park(&gp)
		result = 2
	}
}

func targets(stay bool) {
	if stay {
		for {
		}
	}
	park(&gp)
	park(&gp)
}

// Removing the native unwind edge leaves the deferred park unreachable.
// The loop still contains a reachable park.
func unreachablePark(wait bool) {
	defer park(&gp)
	for {
		if wait {
			park(&gp)
		}
	}
}

func entryPark(b bool) {
	park(&gp)
	if b {
		await()
		return
	}
	park(&gp)
}

func chain(a, take bool) {
	if a {
		park(&gp)
	}
	v := tick()
	result = v
	if arm {
		return
	}
	if take {
		park(&gp)
	}
	result = v
}

func parallel(a, arm, take bool) {
	if a {
		park(&gp)
		if !arm {
			goto second
		}
	}
	if !take {
		return
	}
second:
	park(&gp)
}

func rejoin(a, arm, take bool) {
	var v int32
	if a {
		park(&gp)
		if !arm {
			goto join
		}
	}
	v = tick()
join:
	result = v
	if take {
		park(&gp)
	}
}

func cyclicJoin(a, visitA, visitH, take bool) {
	if !a {
		goto head
	}
first:
	park(&gp)
	if !visitH {
		goto done
	}
head:
	if visitA {
		goto first
	}
done:
	if take {
		park(&gp)
	}
}

func workBeforePark(a bool) {
	if a {
		park(&gp)
	}
	v := tick()
	park(&gp)
	result = v
	park(&gp)
}

func uncopiedInput(a bool) {
	if !a {
		v := tick()
		park(&gp)
		result = v
	}
	park(&gp)
}

func parkPhiInput(k int32) {
	var v int32
	switch k {
	case 1:
		v = tick()
	case 2:
		v = 2
	default:
		park(&gp)
		v = 7
	}
	park(&gp)
	result = v
}

func count(n int32) int32 {
	if n == 0 {
		return 7
	}
	for ; n > 0; n-- {
		park(&gp)
		result = n
		park(&gp)
	}
	return result
}

func distinct(start, n int32) int32 {
	var v int32
	switch start {
	default:
		return n
	case 1:
		park(&gp)
		if n < 0 {
			result = -1
			return -1
		}
		fallthrough
	case 2:
		park(&gp)
		for i := int32(1); i <= n; i++ {
			v += i
			result = v
		}
	case 3:
		v = n
	}
	park(&gp)
	result = v
	return v
}

func mixed(first, again bool) int32 {
	if first {
		park(&gp)
	}
	v := tick()
	if again {
		park(&gp)
	}
	result = v
	return v
}

func worker() {
	result = mixed(a, b)
	mandatory(a)
	separate(a, b)
	shared(a, b)
	loopHead(a)
	loopInside(a)
	switchParks(key)
	targets(a)
	entryPark(b)
	chain(a, take)
	parallel(a, arm, take)
	rejoin(a, arm, take)
	cyclicJoin(a, b, arm, take)
	workBeforePark(a)
	uncopiedInput(a)
	parkPhiInput(key)
	result = count(key)
	result = distinct(key, result)
}

func main() { go worker() }

// FRONTEND-LABEL: define void @main.shared(
// FRONTEND: call void @llgo.park(
// FRONTEND: call void @llgo.park(

// CHECK-LABEL: define void @main.chain(
// CHECK: [[TICK:%[0-9]+]] = call i32 @main.tick()
// CHECK-NEXT: store i32 [[TICK]], ptr @main.result
// CHECK: store ptr @main.chain.resume
// CHECK-LABEL: define i32 @main.count(
// CHECK: [[OUT:%[^ ]+]] = phi i32 [ %coro.out, %AfterCoroEnd ], {{.*}}[ 7, %_llgo_0 ]
// CHECK-NEXT: ret i32 [[OUT]]
// CHECK: %coro.out = phi i32 {{.*}}[ 0, %coro.park ]
// CHECK: %coro.handoff.word = ptrtoint ptr %coro.handoff to i64
// CHECK-NEXT: store i64 %coro.handoff.word, ptr @"{{.*}}.coroHandoff"
// CHECK-LABEL: define void @main.cyclicJoin(
// CHECK: store ptr @main.cyclicJoin.resume
// CHECK-LABEL: define i32 @main.distinct(
// CHECK: switch i32
// CHECK: %coro.result = phi i32 {{.*}}[ -1,
// CHECK-LABEL: define void @main.entryPark(
// CHECK: store ptr @main.entryPark.resume
// CHECK-LABEL: define void @main.loopHead(
// CHECK: store ptr @main.loopHead.resume
// CHECK-LABEL: define void @main.loopInside(
// CHECK: phi i32 [ 0,
// CHECK: store i32 {{%[0-9]+}}, ptr @main.result
// CHECK-LABEL: define void @main.mandatory(
// CHECK: store ptr @main.mandatory.resume
// CHECK-LABEL: define void @main.parallel(
// CHECK: store ptr @main.parallel.resume
// CHECK-LABEL: define void @main.parkPhiInput(
// CHECK: switch i32
// CHECK: phi i32 [ 7,
// CHECK: call i32 @main.tick()
// CHECK: store ptr @main.parkPhiInput.resume
// CHECK-LABEL: define void @main.rejoin(
// CHECK: call i32 @main.tick()
// CHECK: phi i32 {{.*}}[ 0,
// CHECK-LABEL: define void @main.separate(
// CHECK: store ptr @main.separate.resume
// CHECK-LABEL: define void @main.shared(
// CHECK: store ptr @main.shared.resume
// CHECK-LABEL: define void @main.switchParks(
// CHECK: switch i32 %0, label %[[OTHER:[^ ]+]] [
// CHECK-NEXT: i32 1, label %coro.alloc
// CHECK-NEXT: i32 2, label %coro.alloc
// CHECK: [[OTHER]]:
// CHECK-NEXT: [[SITE:%[^ ]+]] = phi i32 [ 1, %[[ENTRY:[^ ]+]] ]
// CHECK: %coro.site = phi i32 [ 0, %[[ENTRY]] ], [ [[SITE]], %[[OTHER]] ], [ 0, %[[ENTRY]] ]
// CHECK-LABEL: define void @main.targets(
// CHECK: store ptr @main.targets.resume
// CHECK-LABEL: define void @main.uncopiedInput(
// CHECK: [[V:%[0-9]+]] = call i32 @main.tick()
// CHECK: phi i32 [ [[V]], {{.*}} ], [ undef,
// CHECK-LABEL: define void @main.workBeforePark(
// CHECK: call i32 @main.tick()
// CHECK: store ptr @main.workBeforePark.resume
// CHECK-LABEL: define internal fastcc i32 @main.count.resume(
// CHECK: switch i2 %index
// CHECK: store i32 {{%[^,]+}}, ptr @main.result
// CHECK: ret i32 %coro.out

// ANALYSIS-LABEL: @main.mandatory prefixes=[] returns=[_llgo_2] fastReturn=false{{$}}
// PATHS-LABEL: @main.mandatory init edges = 2
// PATHS-NEXT: copies = []
// PATHS-NEXT: first = [_llgo_0->_llgo_1 _llgo_0->_llgo_2]
// ANALYSIS-LABEL: @main.separate prefixes=[] returns=[_llgo_2 _llgo_4] fastReturn=true{{$}}
// PATHS-LABEL: @main.separate init edges = 2
// PATHS-NEXT: copies = []
// PATHS-NEXT: first = [_llgo_0->_llgo_1 _llgo_3->_llgo_2]
// ANALYSIS-LABEL: @main.shared prefixes=[_llgo_2] returns=[_llgo_4] fastReturn=true{{$}}
// PATHS-LABEL: @main.shared init edges = 2
// PATHS-NEXT: copies = [_llgo_2]
// PATHS-NEXT: first = [_llgo_0->_llgo_1 _llgo_2.first->_llgo_3]
// ANALYSIS-LABEL: @main.loopHead prefixes=[] returns=[_llgo_2] fastReturn=false{{$}}
// PATHS-LABEL: @main.loopHead init edges = 1
// PATHS-NEXT: copies = []
// PATHS-NEXT: first = [_llgo_0->_llgo_1]
// ANALYSIS-LABEL: @main.loopInside prefixes=[_llgo_1] returns=[_llgo_2] fastReturn=true{{$}}
// PATHS-LABEL: @main.loopInside init edges = 1
// PATHS-NEXT: copies = [_llgo_1]
// PATHS-NEXT: first = [_llgo_1.first->_llgo_3]
// ANALYSIS-LABEL: @main.switchParks prefixes=[] returns=[_llgo_1] fastReturn=false{{$}}
// PATHS-LABEL: @main.switchParks init edges = 3
// PATHS-NEXT: copies = []
// PATHS-NEXT: first = [_llgo_0->_llgo_2 _llgo_3->_llgo_2 _llgo_3->_llgo_4]
// ANALYSIS-LABEL: @main.targets prefixes=[] returns=[_llgo_1] fastReturn=false{{$}}
// PATHS-LABEL: @main.targets init edges = 1
// PATHS-NEXT: copies = []
// PATHS-NEXT: first = [_llgo_0->_llgo_1]
// ANALYSIS-LABEL: @main.entryPark prefixes=[] returns=[_llgo_1 _llgo_2] fastReturn=false{{$}}
// PATHS-LABEL: @main.entryPark init edges = 1
// PATHS-NEXT: copies = []
// PATHS-NEXT: first = [coro.park->_llgo_0]
// ANALYSIS-LABEL: @main.chain prefixes=[_llgo_2 _llgo_4] returns=[_llgo_3 _llgo_6] fastReturn=true{{$}}
// PATHS-LABEL: @main.chain init edges = 2
// PATHS-NEXT: copies = [_llgo_2 _llgo_4]
// PATHS-NEXT: first = [_llgo_0->_llgo_1 _llgo_4.first->_llgo_5]
// ANALYSIS-LABEL: @main.parallel prefixes=[_llgo_2] returns=[_llgo_3 _llgo_4] fastReturn=true{{$}}
// PATHS-LABEL: @main.parallel init edges = 2
// PATHS-NEXT: copies = [_llgo_2]
// PATHS-NEXT: first = [_llgo_0->_llgo_1 _llgo_2.first->_llgo_3]
// ANALYSIS-LABEL: @main.rejoin prefixes=[_llgo_2 _llgo_3] returns=[_llgo_5] fastReturn=true{{$}}
// PATHS-LABEL: @main.rejoin init edges = 2
// PATHS-NEXT: copies = [_llgo_2 _llgo_3]
// PATHS-NEXT: first = [_llgo_0->_llgo_1 _llgo_3.first->_llgo_4]
// ANALYSIS-LABEL: @main.cyclicJoin prefixes=[_llgo_1 _llgo_3] returns=[_llgo_5] fastReturn=true{{$}}
// PATHS-LABEL: @main.cyclicJoin init edges = 3
// PATHS-NEXT: copies = [_llgo_1 _llgo_3]
// PATHS-NEXT: first = [_llgo_0->_llgo_2 _llgo_1.first->_llgo_2 _llgo_3.first->_llgo_4]
// ANALYSIS-LABEL: @main.workBeforePark prefixes=[_llgo_2] returns=[_llgo_2] fastReturn=false{{$}}
// PATHS-LABEL: @main.workBeforePark init edges = 2
// PATHS-NEXT: copies = [coro.park]
// PATHS-NEXT: first = [_llgo_0->_llgo_1 coro.park.first->_llgo_2]
// ANALYSIS-LABEL: @main.uncopiedInput prefixes=[] returns=[_llgo_2] fastReturn=false{{$}}
// PATHS-LABEL: @main.uncopiedInput init edges = 2
// PATHS-NEXT: copies = []
// PATHS-NEXT: first = [_llgo_0->_llgo_2 coro.park->_llgo_1]
// ANALYSIS-LABEL: @main.parkPhiInput prefixes=[] returns=[_llgo_1] fastReturn=false{{$}}
// PATHS-LABEL: @main.parkPhiInput init edges = 3
// PATHS-NEXT: copies = []
// PATHS-NEXT: first = [_llgo_2->_llgo_1 _llgo_3->_llgo_1 _llgo_4->_llgo_5]
// PATHS: unreachable parks = 1
// ANALYSIS-LABEL: @main.unreachablePark prefixes=[_llgo_2] returns=[] fastReturn=false{{$}}
// PATHS-LABEL: @main.unreachablePark init edges = 1
// PATHS-NEXT: copies = [_llgo_2]
// PATHS-NEXT: first = [_llgo_2.first->_llgo_3]
// INPUTS-LABEL: define void @main.entryPark(
// INPUTS: call void @llgo.await()
// INPUTS-LABEL: define void @main.parkPhiInput(
// INPUTS: [[P:%[^ ]+]] = phi i32 [ 7, {{%[^ ]+}} ], [ [[IN:%[^,]+]], %coro.dispatch ]
// INPUTS: store i32 [[P]], ptr @main.result
// INPUTS: [[X:%[^ ]+]] = call i32 @main.tick()
// INPUTS: [[IN]] = phi i32 [ 2, {{%[^ ]+}} ], [ [[X]], {{%[^ ]+}} ], [ undef,
// INPUTS-LABEL: define void @main.uncopiedInput(
// INPUTS: [[X:%[^ ]+]] = call i32 @main.tick()
// INPUTS: store i32 [[IN:%[^,]+]], ptr @main.result
// INPUTS: [[IN]] = phi i32 [ [[X]], {{%[^ ]+}} ], [ undef,
// EDGES-LABEL: define i32 @main.distinct(
// EDGES: br i1 {{%[^,]+}}, label %coro.entry,
// EDGES: %coro.site = phi i32 {{.*}}[ 2,
// EDGES: [[HANDLE:%[^ ]+]] = call ptr @llvm.coro.begin(
// EDGES-NEXT: switch i32 %coro.site, label %{{[^ ]+}} [
// EDGES-NEXT: i32 1, label
// EDGES-NEXT: i32 2, label
// EDGES-NEXT: ]
// EDGES-NOT: call ptr @llvm.coro.begin(
// EDGES: call void @llvm.coro.end(ptr [[HANDLE]],
// EDGES-LABEL: define i32 @main.mixed(
// EDGES: [[ENTRY:_llgo_[0-9]+]]:
// EDGES-NEXT: br i1 {{%[^,]+}}, label %coro.entry, label %[[PLAIN:[^ ]+]]
// EDGES: [[PLAIN]]:
// EDGES-NEXT: {{%[^ ]+}} = call i32 @main.tick()
// EDGES-NEXT: br i1 {{%[^,]+}}, label %coro.entry,
// EDGES: %coro.site = phi i32 [ 0, %[[ENTRY]] ], [ 1, %[[PLAIN]] ]
