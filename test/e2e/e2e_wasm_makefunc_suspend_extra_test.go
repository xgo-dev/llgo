package e2e

// wasmMakeFuncSuspendExtraSrc holds the EH, Goexit, concurrent stress, and
// dynamic direct-interface aggregate test suites concatenated into
// TestE2E_WasmMakeFuncAndMethodValueSuspend so both E2E files stay compact.
const wasmMakeFuncSuspendExtraSrc = `
func (s *Svc) GoexitAfterSuspend(trace *string) int64 {
	defer func() {
		*trace += "method->"
	}()
	runtime.Gosched()
	_ = chanRoundTrip(4)
	runtime.GC()
	runtime.Goexit()
	return 888
}

func callMFRecover(fn func(int64) int64, x int64) (got int64, rec any, order string) {
	got = 77
	defer func() {
		order += "2"
		rec = recover()
	}()
	defer func() {
		order += "1"
	}()
	got = fn(x)
	return got, nil, order
}

func testPanicRecoverSuite() {
	// Case A: panic + recover INSIDE MakeFunc callback after suspending.
	mfRecInside := reflect.MakeFunc(
		reflect.TypeOf((func(int64) (int64, *Payload))(nil)),
		func(args []reflect.Value) []reflect.Value {
			x := args[0].Int()
			var res int64
			var out *Payload
			func() {
				defer func() {
					if r := recover(); r != nil {
						res = x + 300
						out = makePayload(res, fmt.Sprintf("rec:%v", r))
					}
				}()
				runtime.Gosched()
				_ = chanRoundTrip(x)
				runtime.GC()
				panic("inner-mf")
			}()
			return []reflect.Value{reflect.ValueOf(res), reflect.ValueOf(out)}
		},
	).Interface().(func(int64) (int64, *Payload))
	rn, rp := mfRecInside(11)
	runtime.GC()
	if rn != 311 {
		fail(fmt.Sprintf("mfRecInside n=%d want 311", rn))
	}
	checkPayload("mfRecInside.p", rp, 311, "rec:inner-mf")

	// Case B1: panic escaping MakeFunc callback AFTER suspending, recovered by caller.
	mfPanicSusp := reflect.MakeFunc(
		reflect.TypeOf((func(int64) int64)(nil)),
		func(args []reflect.Value) []reflect.Value {
			runtime.Gosched()
			v := chanRoundTrip(args[0].Int())
			runtime.GC()
			panic(fmt.Sprintf("mf-susp-panic-%d", v))
		},
	).Interface().(func(int64) int64)
	got, rec, ord := callMFRecover(mfPanicSusp, 16)
	if got != 77 || rec != "mf-susp-panic-32" || ord != "12" {
		fail(fmt.Sprintf("mfPanicSusp got=(%d,%v,%q) want (77,mf-susp-panic-32,12)", got, rec, ord))
	}

	// Case B2: sync panic escaping MakeFunc callback (without suspending).
	mfPanicSync := reflect.MakeFunc(
		reflect.TypeOf((func(int64) int64)(nil)),
		func(args []reflect.Value) []reflect.Value {
			panic(fmt.Sprintf("mf-sync-panic-%d", args[0].Int()))
		},
	).Interface().(func(int64) int64)
	got, rec, ord = callMFRecover(mfPanicSync, 9)
	if got != 77 || rec != "mf-sync-panic-9" || ord != "12" {
		fail(fmt.Sprintf("mfPanicSync got=(%d,%v,%q) want (77,mf-sync-panic-9,12)", got, rec, ord))
	}

	// Case C: panic + recover INSIDE and ESCAPING bound MethodByName after suspending.
	svc := &Svc{Base: 1000, Name: "eh"}
	vSvc := reflect.ValueOf(svc)

	mvRecInside := vSvc.MethodByName("RecoverInsideSuspend").Interface().(func(int64) (int64, *Payload))
	mn, mp := mvRecInside(23)
	runtime.GC()
	if mn != 1523 {
		fail(fmt.Sprintf("mvRecInside n=%d want 1523", mn))
	}
	checkPayload("mvRecInside.p", mp, 1523, "mv-rec-inside")

	mvPanicSusp := vSvc.MethodByName("PanicAfterSuspend").Interface().(func(int64) int64)
	got, rec, ord = callMFRecover(mvPanicSusp, 18)
	if got != 77 || rec != "mv-panic-36" || ord != "12" {
		fail(fmt.Sprintf("mvPanicSusp got=(%d,%v,%q) want (77,mv-panic-36,12)", got, rec, ord))
	}

	// Case D: suspending defer during panic unwinding inside a suspending MakeFunc.
	mfSuspDefer := reflect.MakeFunc(
		reflect.TypeOf((func(int64) (int64, *Payload))(nil)),
		func(args []reflect.Value) []reflect.Value {
			x := args[0].Int()
			var res int64
			var out *Payload
			func() {
				defer func() {
					runtime.Gosched()
					v := chanRoundTrip(x)
					runtime.GC()
					if r := recover(); r != nil {
						res = v + 700
						out = makePayload(res, fmt.Sprintf("sdef:%v", r))
					}
				}()
				runtime.Gosched()
				panic("susp-defer-boom")
			}()
			return []reflect.Value{reflect.ValueOf(res), reflect.ValueOf(out)}
		},
	).Interface().(func(int64) (int64, *Payload))
	sn, sp := mfSuspDefer(14)
	runtime.GC()
	if sn != 728 {
		fail(fmt.Sprintf("mfSuspDefer n=%d want 728", sn))
	}
	checkPayload("mfSuspDefer.p", sp, 728, "sdef:susp-defer-boom")

	// Case E: runtime.Goexit() unwinding through rtWasmMakeFuncResume AND
	// rtWasmReflectCallResume (both MethodByName().Call and bound method value).
	goexitTrace := make(chan string, 3)
	go func() {
		var tr string
		defer func() {
			tr += "outer"
			goexitTrace <- tr
		}()
		mfExit := reflect.MakeFunc(
			reflect.TypeOf((func() int64)(nil)),
			func([]reflect.Value) []reflect.Value {
				defer func() { tr += "mf->" }()
				runtime.Gosched()
				_ = chanRoundTrip(3)
				runtime.Goexit()
				return []reflect.Value{reflect.ValueOf(int64(999))}
			},
		).Interface().(func() int64)
		_ = mfExit()
		tr += "UNREACHABLE"
	}()
	if got := <-goexitTrace; got != "mf->outer" {
		fail(fmt.Sprintf("mf Goexit trace=%q want mf->outer", got))
	}

	// Compiled method via MethodByName(...).Call -> rtWasmReflectCallResume Goexit.
	go func() {
		var tr string
		defer func() {
			tr += "outer"
			goexitTrace <- tr
		}()
		_ = vSvc.MethodByName("GoexitAfterSuspend").Call([]reflect.Value{reflect.ValueOf(&tr)})
		tr += "UNREACHABLE"
	}()
	if got := <-goexitTrace; got != "method->outer" {
		fail(fmt.Sprintf("reflectcall Goexit trace=%q want method->outer", got))
	}

	// Materialized bound method value -> rtWasmReflectCallResume -> rtWasmMakeFuncResume Goexit.
	go func() {
		var tr string
		defer func() {
			tr += "outer"
			goexitTrace <- tr
		}()
		mvExit := vSvc.MethodByName("GoexitAfterSuspend").Interface().(func(*string) int64)
		_ = mvExit(&tr)
		tr += "UNREACHABLE"
	}()
	if got := <-goexitTrace; got != "method->outer" {
		fail(fmt.Sprintf("mv Goexit trace=%q want method->outer", got))
	}
}

func testConcurrentAndDynIfaceSuite() {
	svc := &Svc{Base: 500, Name: "conc"}
	mvPtr := reflect.ValueOf(svc).MethodByName("ComputePtr").Interface().(func(*Payload) *Payload)
	mfPtr := reflect.MakeFunc(
		reflect.TypeOf((func(*Payload) *Payload)(nil)),
		func(args []reflect.Value) []reflect.Value {
			in := args[0].Interface().(*Payload)
			runtime.Gosched()
			v := chanRoundTrip(in.ID)
			runtime.GC()
			return []reflect.Value{reflect.ValueOf(makePayload(v+3, "c:"+in.Tag))}
		},
	).Interface().(func(*Payload) *Payload)

	// 8 goroutines concurrently sharing the same MakeFunc and MethodByName closures.
	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		id := int64(i + 1)
		go func() {
			defer wg.Done()
			for r := int64(0); r < 4; r++ {
				k := id*10 + r
				tag := fmt.Sprintf("w%d-%d", id, r)
				gotMF := mfPtr(makePayload(k, tag))
				checkPayload("conc.mf", gotMF, k*2+3, "c:"+tag)
				gotMV := mvPtr(makePayload(k, tag))
				checkPayload("conc.mv", gotMV, 500+k*2, "conc:"+tag)
			}
		}()
	}
	wg.Wait()

	// Synchronous (non-suspending) MakeFunc + MethodByName under GOGC=1.
	mfSync := reflect.MakeFunc(
		reflect.TypeOf((func(*Payload) *Payload)(nil)),
		func(args []reflect.Value) []reflect.Value {
			in := args[0].Interface().(*Payload)
			runtime.GC()
			return []reflect.Value{reflect.ValueOf(makePayload(in.ID+1, in.Tag+"-sync"))}
		},
	).Interface().(func(*Payload) *Payload)
	for i := int64(0); i < 16; i++ {
		p := mfSync(makePayload(i, "s"))
		runtime.GC()
		checkPayload("sync.mf", p, i+1, "s-sync")
	}

	// Dynamic direct-interface aggregate (struct{ *Svc }) calling suspending Doer.Do.
	dynT := reflect.StructOf([]reflect.StructField{{
		Name:      "Svc",
		Type:      reflect.TypeOf((*Svc)(nil)),
		Anonymous: true,
	}})
	dynV := reflect.New(dynT).Elem()
	dynV.Field(0).Set(reflect.ValueOf(svc))
	var dynDoer Doer = dynV.Interface().(Doer)
	dn, dp := dynDoer.Do(27, makePayload(27, "dyn"))
	runtime.GC()
	if dn != 554 {
		fail(fmt.Sprintf("dynDoer.Do n=%d want 554", dn))
	}
	checkPayload("dynDoer.Do.p", dp, 54, "dyn-iface")
}

func main() {
	testMakeFuncSuite()
	testMethodValueAndReflectCallSuite()
	testPanicRecoverSuite()
	testConcurrentAndDynIfaceSuite()
	fmt.Println("WASM-MAKEFUNC-SUSPEND-ALL-PASS")
}
`
