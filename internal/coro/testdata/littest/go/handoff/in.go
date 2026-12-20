// LITTEST: POST-ABI darwin/arm64
package main

//go:noinline
func pair(in chan int) (int, int) {
	return <-in, <-in
}

//go:noinline
func triple(in chan int) (int, int, int) {
	a, b := pair(in)
	return a, b, <-in
}

//go:noinline
func child(in chan int) int {
	a, b, c := triple(in)
	return a*100 + b*10 + c
}

//go:noinline
func bridge(in chan int) int { return child(in) + 1 }

func parent(in, out chan int) {
	out <- bridge(in)
}

func feed(in chan int) {
	in <- 4
	in <- 1
	in <- 9
}

func choose(a, b chan int, out chan int) {
	select {
	case v := <-a:
		out <- v
	case v := <-b:
		out <- v + 1
	}
}

//go:noinline
func late(in chan int) int {
	n := <-in
	if n == 0 {
		panic(85)
	}
	return n
}

//go:noinline
func withDefer(in chan int) (n int) {
	defer func() {
		if v := recover(); v != nil {
			n = v.(int) + 1
		}
	}()
	return late(in) + 1
}

func drain(in, out chan int) {
	out <- withDefer(in)
	out <- withDefer(in)
}

func sendZero(in chan int) { in <- 0 }

func main() {
	in := make(chan int)
	out := make(chan int)
	go parent(in, out)
	feed(in)
	println(<-out)
	go feed(in)
	println(bridge(in))
	go choose(make(chan int), in, out)
	in <- 6
	println(<-out)

	go drain(in, out)
	in <- 12
	println(<-out)
	in <- 0
	println(<-out)
	go sendZero(in)
	println(withDefer(in))
}

// FRONTEND-LABEL: define i64 @main.bridge(
// FRONTEND: call i64 @main.child(
// CHECK-LABEL: define i64 @main.bridge(
// CHECK: call i64 @main.child(
// CHECK-NEXT: %block.root.word = load i64, ptr @"{{.*}}.coroHandoff"
// CHECK-NEXT: store i64 0, ptr @"{{.*}}.coroHandoff"
// CHECK-NEXT: %block.root = inttoptr i64 %block.root.word to ptr
// CHECK: block.wait:
// CHECK: call void @"{{.*}}runtime.coroBlockOn"()
// CHECK: call fastcc i64 %await.resume.fn(ptr %block.root)
// CHECK: %block.result = phi i64
// CHECK-LABEL: define void @main.triple(ptr sret({ i64, i64, i64 })
// CHECK: call { i64, i64 } @main.pair(
// CHECK: call fastcc { i64, i64 } %await.resume.fn(
// CHECK: %await.result = phi { i64, i64 }
// CHECK-DAG: define internal fastcc void @main.triple.resume(
// CHECK-DAG: define internal fastcc { i64, i64 } @main.pair.resume(
// CHECK-DAG: define internal fastcc i64 @main.child.resume(
