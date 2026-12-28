package gotest

import (
	"cmp"
	"math"
	"reflect"
	"testing"
	u "unsafe"
)

func mustPanic(t *testing.T, label string, fn func()) {
	t.Helper()
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		fn()
	}()
	if !panicked {
		t.Fatalf("%s: expected panic, did not panic", label)
	}
}

func mustNotPanic(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s: unexpected panic: %v", label, r)
		}
	}()
	fn()
}

// --- Bug 1: Select two-step LHS assignment ---

func TestSpecSelectTwoStepLHSAssign(t *testing.T) {
	t.Run("IndexUsesPreAssignVar", func(t *testing.T) {
		i := 0
		var ok [2]bool
		ch := make(chan int, 1)
		ch <- 1
		select {
		case i, ok[i] = <-ch:
		}
		if i != 1 || !ok[0] || ok[1] {
			t.Fatalf("got i=%d ok=%v, want i=1 ok=[true false]", i, ok)
		}
	})

	t.Run("SideEffectIndexFunc", func(t *testing.T) {
		i := 0
		var ok [2]bool
		var order []int
		ch := make(chan int, 1)
		ch <- 1
		getCh := func() chan int {
			order = append(order, 1)
			return ch
		}
		idx := func() int {
			order = append(order, 2)
			return i
		}
		select {
		case i, ok[idx()] = <-getCh():
		}
		if i != 1 || !ok[0] || ok[1] {
			t.Fatalf("got i=%d ok=%v, want i=1 ok=[true false]", i, ok)
		}
		if len(order) != 2 || order[0] != 1 || order[1] != 2 {
			t.Fatalf("order=%v, want [1 2]", order)
		}
	})

	t.Run("MultiCaseAndClosedChan", func(t *testing.T) {
		i := 1
		var ok [2]bool
		ok[0], ok[1] = true, true
		ch1 := make(chan int)
		ch2 := make(chan int)
		close(ch2)
		select {
		case i, ok[i] = <-ch1:
			t.Fatal("unexpected receive from unready ch1")
		case i, ok[i] = <-ch2:
		}
		if i != 0 || !ok[0] || ok[1] {
			t.Fatalf("got i=%d ok=%v, want i=0 ok=[true false]", i, ok)
		}
	})

	t.Run("MapIndexAndPtrDeref", func(t *testing.T) {
		i := 0
		m := make(map[int]bool)
		ch := make(chan int, 1)
		ch <- 1
		select {
		case i, m[i] = <-ch:
		}
		if i != 1 || !m[0] || m[1] {
			t.Fatalf("got i=%d m=%v, want i=1 m[0]=true", i, m)
		}

		// Nil pointer on first LHS must still evaluate second LHS index before panicking.
		var nilPtr *int
		var arr [2]bool
		idxCalled := false
		idx := func() int {
			idxCalled = true
			return 0
		}
		ch <- 7
		mustPanic(t, "nil *ptr in select recv LHS", func() {
			select {
			case *nilPtr, arr[idx()] = <-ch:
			}
		})
		if !idxCalled || arr[0] || arr[1] {
			t.Fatalf("got idxCalled=%v arr=%v, want idxCalled=true arr=[false false]", idxCalled, arr)
		}

		// First LHS map store completes before second LHS nil *bool panics.
		m2 := make(map[int]int)
		var nilBool *bool
		ch <- 42
		mustPanic(t, "map then nil *bool in select recv LHS", func() {
			select {
			case m2[3], *nilBool = <-ch:
			}
		})
		if m2[3] != 42 {
			t.Fatalf("m2[3]=%d, want 42", m2[3])
		}
	})

	t.Run("DefineAndBlankAndDuplicateLHS", func(t *testing.T) {
		ch := make(chan int, 1)
		ch <- 9
		select {
		case x, ok := <-ch:
			if x != 9 || !ok {
				t.Fatalf("define got x=%d ok=%v, want 9 true", x, ok)
			}
		}

		var flags [2]bool
		ch <- 5
		select {
		case _, flags[1] = <-ch:
		}
		if flags[0] || !flags[1] {
			t.Fatalf("blank first LHS flags=%v, want [false true]", flags)
		}

		bch := make(chan bool, 1)
		bch <- false
		b := false
		select {
		case b, b = <-bch:
		}
		if !b {
			t.Fatalf("duplicate LHS b=%v, want true (second store wins)", b)
		}
	})
}

// --- Bug 2: Evaluation order in expression lists ---

func evalOrderReturnCap(x []int, f func() int) (int, int, int) {
	return cap(x), f(), cap(x)
}

func evalOrderReturnLogical(x, y *bool, f func() int) (bool, int) {
	return *x && *y, f()
}

func TestSpecEvalOrderExprLists(t *testing.T) {
	t.Run("VarDeclCapLenMinMaxComplex", func(t *testing.T) {
		x := make([]int, 1, 1)
		f := func() int {
			x = make([]int, 3, 3)
			return 2
		}
		var a, b, c = cap(x), f(), cap(x)
		if a != 1 || b != 2 || c != 3 {
			t.Fatalf("var cap: got %d %d %d, want 1 2 3", a, b, c)
		}

		x = make([]int, 1, 1)
		a, b, c = len(x), f(), len(x)
		if a != 1 || b != 2 || c != 3 {
			t.Fatalf("assign len: got %d %d %d, want 1 2 3", a, b, c)
		}

		x = make([]int, 1, 1)
		a, b, c = evalOrderReturnCap(x, func() int {
			x = make([]int, 3, 3)
			return 2
		})
		// Note: x inside evalOrderReturnCap is a by-value slice parameter,
		// so test closure mutation on local slice directly too.
		_ = a
		_ = b
		_ = c
		retCap := func() (int, int, int) {
			s := make([]int, 1, 1)
			mut := func() int {
				s = make([]int, 3, 3)
				return 2
			}
			return cap(s), mut(), cap(s)
		}
		ra, rb, rc := retCap()
		if ra != 1 || rb != 2 || rc != 3 {
			t.Fatalf("return cap: got %d %d %d, want 1 2 3", ra, rb, rc)
		}

		n := 1
		g := func() int {
			n = 3
			return 2
		}
		d, e, h := min(n, 5), g(), min(n, 5)
		if d != 1 || e != 2 || h != 3 {
			t.Fatalf("min order: got %d %d %d, want 1 2 3", d, e, h)
		}

		n = 1
		d, e, h = max(n, 0), g(), max(n, 0)
		if d != 1 || e != 2 || h != 3 {
			t.Fatalf("max order: got %d %d %d, want 1 2 3", d, e, h)
		}

		z := complex(1.0, 2.0)
		mutZ := func() int {
			z = complex(4.0, 5.0)
			return 9
		}
		r1, mid, r2 := real(z), mutZ(), real(z)
		if r1 != 1 || mid != 9 || r2 != 4 {
			t.Fatalf("real order: got %v %v %v, want 1 9 4", r1, mid, r2)
		}
		z = complex(1.0, 2.0)
		i1, mid, i2 := imag(z), mutZ(), imag(z)
		if i1 != 2 || mid != 9 || i2 != 5 {
			t.Fatalf("imag order: got %v %v %v, want 2 9 5", i1, mid, i2)
		}
		fv := 1.0
		mutF := func() int {
			fv = 3.0
			return 2
		}
		c1, cmid, c2 := complex(fv, 0), mutF(), complex(fv, 0)
		if real(c1) != 1 || cmid != 2 || real(c2) != 3 {
			t.Fatalf("complex order: got %v %v %v, want 1 2 3", c1, cmid, c2)
		}
	})

	t.Run("ShortCircuitLogicalOperators", func(t *testing.T) {
		x, y := false, true
		f := func() int {
			x = true
			return 1
		}
		a, b := x && y, f()
		if a != false || b != 1 {
			t.Fatalf("&& define: got %v %d, want false 1", a, b)
		}

		x, y = true, false
		g := func() int {
			x = false
			return 2
		}
		c, d := x || y, g()
		if c != true || d != 2 {
			t.Fatalf("|| define: got %v %d, want true 2", c, d)
		}

		x, y = false, true
		var va, vb = x && y, f()
		if va != false || vb != 1 {
			t.Fatalf("&& var: got %v %d, want false 1", va, vb)
		}

		x, y = false, true
		ra, rb := evalOrderReturnLogical(&x, &y, f)
		if ra != false || rb != 1 {
			t.Fatalf("&& return: got %v %d, want false 1", ra, rb)
		}

		x, y = true, false
		var vc, vd = !(x || y), g()
		if vc != false || vd != 2 {
			t.Fatalf("!(||) var: got %v %d, want false 2", vc, vd)
		}
	})

	t.Run("CallArgsAndCompositeLit", func(t *testing.T) {
		x := make([]int, 1, 1)
		f := func() int {
			x = make([]int, 3, 3)
			return 2
		}
		collect := func(a, b, c int) [3]int { return [3]int{a, b, c} }
		got := collect(cap(x), f(), cap(x))
		if got != [3]int{1, 2, 3} {
			t.Fatalf("call args cap: got %v, want [1 2 3]", got)
		}
		x = make([]int, 1, 1)
		lit := []int{cap(x), f(), cap(x)}
		if len(lit) != 3 || lit[0] != 1 || lit[1] != 2 || lit[2] != 3 {
			t.Fatalf("slice lit cap: got %v, want [1 2 3]", lit)
		}
	})
}

// --- Bug 3 & Bug 4 (alias): Multi-result tuple args to unsafe/min/max ---

func minPairGeneric[T cmp.Ordered](fn func() (T, T)) T {
	return min(fn())
}

func maxTripleGeneric[T cmp.Ordered](fn func() (T, T, T)) T {
	return max(fn())
}

func TestSpecMultiResultBuiltinsAndUnsafeAlias(t *testing.T) {
	t.Run("UnsafeTupleForwarding", func(t *testing.T) {
		nilPair := func() (u.Pointer, int) { return nil, 0 }
		if u.Add(nilPair()) != nil {
			t.Fatal("unsafe.Add(nil, 0) != nil")
		}

		buf := [4]byte{'g', 'o', 'i', 'r'}
		addPair := func() (u.Pointer, int) { return u.Pointer(&buf[0]), 2 }
		if *(*byte)(u.Add(addPair())) != 'i' {
			t.Fatal("unsafe.Add(pair()) read wrong byte")
		}

		slicePair := func() (*byte, int) { return &buf[1], 2 }
		sl := u.Slice(slicePair())
		if len(sl) != 2 || sl[0] != 'o' || sl[1] != 'i' {
			t.Fatalf("unsafe.Slice(pair()) = %q, want \"oi\"", sl)
		}

		strPair := func() (*byte, int) { return &buf[0], 4 }
		st := u.String(strPair())
		if st != "goir" {
			t.Fatalf("unsafe.String(pair()) = %q, want \"goir\"", st)
		}

		// Unsigned narrower offsets must zero-extend (not sign-extend); signed must sign-extend.
		var bigBuf [513]byte
		u8Pair := func() (u.Pointer, uint8) { return u.Pointer(&bigBuf[256]), 255 }
		if got := u.Add(u8Pair()); got != u.Pointer(&bigBuf[511]) {
			t.Fatalf("unsafe.Add(tuple uint8(255)) = %p, want %p", got, &bigBuf[511])
		}
		if got := u.Add(u.Pointer(&bigBuf[256]), uint8(255)); got != u.Pointer(&bigBuf[511]) {
			t.Fatalf("unsafe.Add(direct uint8(255)) = %p, want %p", got, &bigBuf[511])
		}
		i8Pair := func() (u.Pointer, int8) { return u.Pointer(&bigBuf[256]), -1 }
		if got := u.Add(i8Pair()); got != u.Pointer(&bigBuf[255]) {
			t.Fatalf("unsafe.Add(tuple int8(-1)) = %p, want %p", got, &bigBuf[255])
		}
		if got := u.Add(u.Pointer(&bigBuf[256]), int8(-1)); got != u.Pointer(&bigBuf[255]) {
			t.Fatalf("unsafe.Add(direct int8(-1)) = %p, want %p", got, &bigBuf[255])
		}
		var u16Buf [65537]byte
		u16Pair := func() (u.Pointer, uint16) { return u.Pointer(&u16Buf[1]), 65535 }
		if got := u.Add(u16Pair()); got != u.Pointer(&u16Buf[65536]) {
			t.Fatalf("unsafe.Add(tuple uint16(65535)) = %p, want %p", got, &u16Buf[65536])
		}
		if got := u.Add(u.Pointer(&u16Buf[1]), uint16(65535)); got != u.Pointer(&u16Buf[65536]) {
			t.Fatalf("unsafe.Add(direct uint16(65535)) = %p, want %p", got, &u16Buf[65536])
		}
	})

	t.Run("MinMaxTupleForwarding", func(t *testing.T) {
		pair := func() (int, int) { return 7, 2 }
		rev := func() (int, int) { return 2, 7 }
		if got := min(pair()); got != 2 {
			t.Fatalf("min(pair()) = %d, want 2", got)
		}
		if got := max(rev()); got != 7 {
			t.Fatalf("max(rev()) = %d, want 7", got)
		}

		triple := func() (int, int, int) { return 9, 1, 5 }
		if got := min(triple()); got != 1 {
			t.Fatalf("min(triple()) = %d, want 1", got)
		}
		if got := max(triple()); got != 9 {
			t.Fatalf("max(triple()) = %d, want 9", got)
		}

		strTriple := func() (string, string, string) { return "pear", "apple", "mango" }
		if got := min(strTriple()); got != "apple" {
			t.Fatalf("min(strTriple()) = %q, want \"apple\"", got)
		}
		if got := max(strTriple()); got != "pear" {
			t.Fatalf("max(strTriple()) = %q, want \"pear\"", got)
		}

		nanSecond := func() (float64, float64) { return 1.0, math.NaN() }
		nanFirst := func() (float64, float64) { return math.NaN(), 1.0 }
		if !math.IsNaN(min(nanSecond())) || !math.IsNaN(max(nanSecond())) {
			t.Fatal("min/max(1.0, NaN) must be NaN")
		}
		if !math.IsNaN(min(nanFirst())) || !math.IsNaN(max(nanFirst())) {
			t.Fatal("min/max(NaN, 1.0) must be NaN")
		}

		posZero := 0.0
		negZero := math.Copysign(0, -1)
		zeros := func() (float64, float64) { return posZero, negZero }
		if !math.Signbit(min(zeros())) {
			t.Fatal("min(+0.0, -0.0) must be -0.0")
		}
		if math.Signbit(max(zeros())) {
			t.Fatal("max(+0.0, -0.0) must be +0.0")
		}

		if got := minPairGeneric(pair); got != 2 {
			t.Fatalf("minPairGeneric = %d, want 2", got)
		}
		if got := maxTripleGeneric(strTriple); got != "pear" {
			t.Fatalf("maxTripleGeneric = %q, want \"pear\"", got)
		}
	})
}

// --- Bug 5: Type switch with local type shadowing predeclared nil ---

func TestSpecTypeSwitchShadowedNil(t *testing.T) {
	t.Run("ShadowedLocalNilType", func(t *testing.T) {
		type nil int
		var x any = nil(7)

		matchedSingle := false
		switch v := x.(type) {
		case nil:
			matchedSingle = (v == nil(7))
		default:
			t.Fatal("single case shadowed nil did not match")
		}
		if !matchedSingle {
			t.Fatal("single case shadowed nil bound wrong value")
		}

		matchedMulti := false
		switch v := x.(type) {
		case nil, string:
			if nv, ok := v.(nil); ok && nv == nil(7) {
				matchedMulti = true
			}
		default:
			t.Fatal("multi case shadowed nil did not match")
		}
		if !matchedMulti {
			t.Fatal("multi case shadowed nil bound wrong value")
		}

		var empty any
		switch empty.(type) {
		case nil:
			t.Fatal("untyped nil interface must not match shadowed local type nil")
		default:
		}
	})

	t.Run("PredeclaredNilStillMatches", func(t *testing.T) {
		var empty any
		matchedSingle := false
		switch v := empty.(type) {
		case nil:
			matchedSingle = (v == nil)
		default:
			t.Fatal("predeclared single case nil did not match")
		}
		if !matchedSingle {
			t.Fatal("predeclared single case nil bound non-nil")
		}

		matchedMulti := false
		switch empty.(type) {
		case nil, string:
			matchedMulti = true
		default:
			t.Fatal("predeclared multi case nil did not match")
		}
		if !matchedMulti {
			t.Fatal("predeclared multi case nil failed")
		}

		var nonNil any = 7
		switch nonNil.(type) {
		case nil:
			t.Fatal("non-nil matched predeclared case nil")
		case int:
		default:
			t.Fatal("non-nil did not match int")
		}
	})
}

// --- Bug 6: Range over nil *[0]T and constant len/conversion expressions ---

func TestSpecRangeNilArrayAndConstLen(t *testing.T) {
	t.Run("NilZeroLenArrayPtr", func(t *testing.T) {
		var nilArr0 *[0]int
		mustNotPanic(t, "for range nil *[0]int", func() {
			for range nilArr0 {
				t.Fatal("unexpected iteration")
			}
		})
		mustNotPanic(t, "for i := range nil *[0]int", func() {
			for i := range nilArr0 {
				t.Fatalf("unexpected iteration %d", i)
			}
		})
		mustNotPanic(t, "for i, _ := range nil *[0]int", func() {
			for i, _ := range nilArr0 {
				t.Fatalf("unexpected iteration %d", i)
			}
		})
		mustNotPanic(t, "for _, v := range nil *[0]int", func() {
			for _, v := range nilArr0 {
				t.Fatalf("unexpected iteration %d", v)
			}
		})
	})

	t.Run("NilNonZeroArrayPtr", func(t *testing.T) {
		var nilArr1 *[1]int
		count := 0
		mustNotPanic(t, "for range nil *[1]int", func() {
			for range nilArr1 {
				count++
			}
		})
		if count != 1 {
			t.Fatalf("count=%d, want 1", count)
		}
		count = 0
		mustNotPanic(t, "for i := range nil *[1]int", func() {
			for i := range nilArr1 {
				count += i + 1
			}
		})
		if count != 1 {
			t.Fatalf("count=%d, want 1", count)
		}
		count = 0
		mustNotPanic(t, "for i, _ := range nil *[1]int", func() {
			for i, _ := range nilArr1 {
				count += i + 1
			}
		})
		if count != 1 {
			t.Fatalf("count=%d, want 1", count)
		}
		mustPanic(t, "for _, v := range nil *[1]int", func() {
			for _, v := range nilArr1 {
				_ = v
			}
		})
	})

	t.Run("NilNestedArrayWithConstIndexExpr", func(t *testing.T) {
		var nilArr2 *[2][3]int
		var sum int
		mustNotPanic(t, "for i := range nilArr2[len(\"x\")]", func() {
			for i := range nilArr2[len("x")] {
				sum += i
			}
		})
		if sum != 3 {
			t.Fatalf("sum=%d, want 3", sum)
		}
		sum = 0
		mustNotPanic(t, "for range nilArr2[len(\"x\")]", func() {
			for range nilArr2[len("x")] {
				sum++
			}
		})
		if sum != 3 {
			t.Fatalf("count=%d, want 3", sum)
		}
		sum = 0
		mustNotPanic(t, "for i := range nilArr2[int(1)]", func() {
			for i := range nilArr2[int(1)] {
				sum += i
			}
		})
		if sum != 3 {
			t.Fatalf("conv sum=%d, want 3", sum)
		}
		var sample int
		sum = 0
		mustNotPanic(t, "for i := range nilArr2[Sizeof-Sizeof]", func() {
			for i := range nilArr2[u.Sizeof(sample)-u.Sizeof(sample)] {
				sum += i
			}
		})
		if sum != 3 {
			t.Fatalf("sizeof sum=%d, want 3", sum)
		}
		mustPanic(t, "for _, v := range nilArr2[len(\"x\")]", func() {
			for _, v := range nilArr2[len("x")] {
				_ = v
			}
		})

		var nilArrPtr *[2]*[3]int
		mustNotPanic(t, "len/cap nilArrPtr[0]", func() {
			if len(nilArrPtr[0]) != 3 || cap(nilArrPtr[0]) != 3 {
				t.Fatal("len/cap mismatch")
			}
		})
		sum = 0
		mustNotPanic(t, "for i := range nilArrPtr[0]", func() {
			for i := range nilArrPtr[0] {
				sum += i
			}
		})
		if sum != 3 {
			t.Fatalf("nilArrPtr sum=%d, want 3", sum)
		}
	})

	t.Run("GenericNonConstLenCapAndRange", func(t *testing.T) {
		mustPanic(t, "generic len(*p) on ~*[2]int", func() { _ = genericLenPtrArr[*[2]int](nil) })
		mustPanic(t, "generic cap(*p) on ~*[2]int", func() { _ = genericCapPtrArr[*[2]int](nil) })
		mustPanic(t, "generic len(*p) on ~[2]int", func() { _ = genericLenArr[[2]int](nil) })
		mustPanic(t, "generic cap(*p) on ~[2]int", func() { _ = genericCapArr[[2]int](nil) })
		mustPanic(t, "generic range *p on ~[2]int", func() { _ = genericRangeArr[[2]int](nil) })
		mustPanic(t, "generic range *p on ~*[2]int", func() { _ = genericRangePtrArr[*[2]int](nil) })
		if got := genericConstLenNestedPtr[int](nil); got != 3 {
			t.Fatalf("genericConstLenNestedPtr(nil) = %d, want 3", got)
		}
	})
}

func genericLenPtrArr[T ~*[2]int](p *T) int { return len(*p) }
func genericCapPtrArr[T ~*[2]int](p *T) int { return cap(*p) }
func genericLenArr[T ~[2]int](p *T) int     { return len(*p) }
func genericCapArr[T ~[2]int](p *T) int     { return cap(*p) }
func genericRangeArr[T ~[2]int](p *T) int {
	n := 0
	for range *p {
		n++
	}
	return n
}
func genericRangePtrArr[T ~*[2]int](p *T) int {
	n := 0
	for range *p {
		n++
	}
	return n
}
func genericConstLenNestedPtr[T any](p *[2]*[3]T) int { return len(p[0]) }

// --- Bug 7: Generic type identity for embedded vs explicit struct fields ---

type specIdentT int
type specIdentUnexp int
type specAliasA = int
type specAliasB = int

type specBox[X any] struct{ V X }

func makeSpecBox[X any](v X) any {
	return specBox[X]{V: v}
}

func TestSpecGenericStructEmbeddedIdentity(t *testing.T) {
	var x any = specBox[struct{ specIdentT }]{}
	if _, ok := x.(specBox[struct{ specIdentT specIdentT }]); ok {
		t.Fatal("Box[struct{ T }] matched Box[struct{ T T }]")
	}

	a := makeSpecBox(struct{ specIdentT }{})
	b := makeSpecBox(struct{ specIdentT specIdentT }{})
	_, okA := a.(specBox[struct{ specIdentT }])
	_, okB := b.(specBox[struct{ specIdentT specIdentT }])
	_, okCross := a.(specBox[struct{ specIdentT specIdentT }])
	if !okA || !okB || okCross {
		t.Fatalf("got okA=%v okB=%v okCross=%v, want true true false", okA, okB, okCross)
	}

	c := makeSpecBox(struct{ *specIdentT }{})
	d := makeSpecBox(struct{ specIdentT *specIdentT }{})
	if reflect.TypeOf(c) == reflect.TypeOf(d) || reflect.TypeOf(c) == reflect.TypeOf(a) {
		t.Fatal("pointer-embedded struct collided with explicit or value-embedded struct")
	}

	e1 := makeSpecBox(struct{ specAliasA }{})
	e2 := makeSpecBox(struct{ specAliasB }{})
	e3 := makeSpecBox(struct{ int }{})
	e4 := makeSpecBox(struct{ specAliasA int }{})
	typesList := []reflect.Type{
		reflect.TypeOf(e1),
		reflect.TypeOf(e2),
		reflect.TypeOf(e3),
		reflect.TypeOf(e4),
	}
	for i := range typesList {
		for j := i + 1; j < len(typesList); j++ {
			if typesList[i] == typesList[j] {
				t.Fatalf("alias/basic embedded struct types %d and %d collided: %v", i, j, typesList[i])
			}
		}
	}

	u1 := makeSpecBox(struct{ specIdentUnexp }{})
	u2 := makeSpecBox(struct{ specIdentUnexp specIdentUnexp }{})
	u3 := makeSpecBox(struct{ *specIdentUnexp }{})
	if reflect.TypeOf(u1) == reflect.TypeOf(u2) || reflect.TypeOf(u1) == reflect.TypeOf(u3) || reflect.TypeOf(u2) == reflect.TypeOf(u3) {
		t.Fatal("unexported embedded struct types collided")
	}

	t1 := makeSpecBox(struct {
		specIdentT "a"
	}{})
	t2 := makeSpecBox(struct {
		specIdentT "b"
	}{})
	if reflect.TypeOf(t1) == reflect.TypeOf(t2) || reflect.TypeOf(t1) == reflect.TypeOf(a) {
		t.Fatal("tagged embedded struct types collided")
	}
}
