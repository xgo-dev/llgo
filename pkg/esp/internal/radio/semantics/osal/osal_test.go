package osal

import "testing"

type fakeHooks struct {
	now     uint64
	yield   bool
	task    TaskID
	yields  int
	onYield func()
}

func (h *fakeHooks) NowUs() uint64 { return h.now }
func (h *fakeHooks) Yield() bool {
	h.yields++
	if h.onYield != nil {
		h.onYield()
	}
	return h.yield
}
func (h *fakeHooks) CurrentTask() TaskID { return h.task }

func TestSemaphoreBasic(t *testing.T) {
	var nilSem *Semaphore
	if nilSem.TryTake() || nilSem.Give() || nilSem.Count() != 0 {
		t.Fatal("nil semaphore should reject operations")
	}
	nilSem.Delete()
	nilSem.Init(1, 1)
	if nilSem.Take(&fakeHooks{}, 0, false, true) {
		t.Fatal("nil receiver Take should fail")
	}

	s := &Semaphore{}
	s.Init(0, 5)
	if got := s.Count(); got != 1 {
		t.Fatalf("max=0/init=5: count=%d, want 1", got)
	}
	if !s.TryTake() || s.TryTake() {
		t.Fatal("TryTake should consume the only count")
	}
	if !s.Give() || s.Give() {
		t.Fatal("Give should respect maxCount")
	}
	s.Init(2, 5)
	if got := s.Count(); got != 2 {
		t.Fatalf("init clamped: count=%d, want 2", got)
	}
	if !s.TryTake() || !s.TryTake() || s.TryTake() {
		t.Fatal("two takes then empty")
	}
	s.Delete()
	if s.TryTake() || s.Give() || s.Count() != 0 {
		t.Fatal("deleted semaphore should reject use")
	}
	s.Init(2, 1)
	if s.Count() != 1 || !s.Give() || s.Count() != 2 {
		t.Fatal("Init should make deleted slot reusable")
	}
}

func TestSemaphoreTake(t *testing.T) {
	s := &Semaphore{}
	s.Init(1, 0)
	h := &fakeHooks{yield: true}
	if s.Take(nil, 10, false, true) {
		t.Fatal("nil hooks should fail")
	}
	if s.Take(h, 0, false, false) {
		t.Fatal("nonblocking empty take should fail")
	}
	if h.yields != 1 {
		t.Fatalf("nonblocking failed take should yield, got %d", h.yields)
	}
	s.Give()
	h.yields = 0
	if !s.Take(h, 0, false, false) || h.yields != 0 {
		t.Fatal("nonblocking take should succeed without yield")
	}

	// Finite timeout advances only through Yield.
	s.Init(1, 0)
	h = &fakeHooks{yield: true}
	h.onYield = func() { h.now += 5 }
	if s.Take(h, 10, false, true) {
		t.Fatal("empty semaphore should time out")
	}
	if h.yields != 2 {
		t.Fatalf("timeout yields=%d, want 2", h.yields)
	}

	// Yield gate false aborts a blocking take.
	h = &fakeHooks{yield: false}
	if s.Take(h, 100, false, true) || s.Take(h, 0, true, true) {
		t.Fatal("yield=false should abort take")
	}

	// Forever wait can be satisfied by another task during Yield.
	s.Init(1, 0)
	h = &fakeHooks{yield: true}
	h.onYield = func() { s.Give() }
	if !s.Take(h, 0, true, true) || s.Count() != 0 {
		t.Fatal("forever take should succeed after Give")
	}

	// A deleted semaphore rejects a blocking wait without yielding.
	s.Init(1, 0)
	s.Delete()
	h = &fakeHooks{yield: true}
	if s.Take(h, 0, true, true) || h.yields != 0 {
		t.Fatal("deleted blocking take should return false immediately")
	}

	// Zero-value semaphore has an unbounded Give guard path.
	var z Semaphore
	if !z.Give() || z.Count() != 1 || !z.TryTake() {
		t.Fatal("zero-value semaphore should still support Give/TryTake")
	}
	var ub Semaphore
	ub.InitUnbounded(0)
	if !ub.Give() || !ub.Give() || ub.Count() != 2 {
		t.Fatal("unbounded semaphore should accept multiple gives")
	}
	ub.Delete()
	ub.InitUnbounded(0)
	if ub.Count() != 0 || !ub.Give() {
		t.Fatal("InitUnbounded should reset deleted slot")
	}
	var nilUB *Semaphore
	nilUB.InitUnbounded(0)
}

func TestMutexBasic(t *testing.T) {
	var nilM *Mutex
	nilM.Init()
	nilM.Delete()
	h := &fakeHooks{task: 1, yield: true}
	if nilM.Lock(h, 1) || nilM.Unlock(h) {
		t.Fatal("nil mutex should reject operations")
	}

	var m Mutex
	m.Init()
	if m.Lock(nil, 1) || m.Unlock(nil) {
		t.Fatal("nil hooks should reject mutex operations")
	}
	if !m.Lock(h, 100) || !m.Lock(h, 100) {
		t.Fatal("same task should recursively lock")
	}
	if !m.Unlock(h) || !m.Unlock(h) || m.Unlock(h) {
		t.Fatal("recursive unlock count mismatch")
	}

	if !m.Lock(h, 100) {
		t.Fatal("lock after full unlock")
	}
	other := &fakeHooks{task: 2, yield: false}
	if m.Lock(other, 100) {
		t.Fatal("other task with yield=false should not lock")
	}
	other = &fakeHooks{task: 2, yield: true}
	other.onYield = func() { other.now += 5 }
	if m.Lock(other, 5) {
		t.Fatal("other task should time out")
	}
	if m.Unlock(other) {
		t.Fatal("wrong owner unlock should fail")
	}
	if !m.Unlock(h) {
		t.Fatal("owner unlock should succeed")
	}
	if m.Unlock(h) {
		t.Fatal("unlock with zero count should fail")
	}

	m.Delete()
	if m.Lock(h, 100) || m.Unlock(h) {
		t.Fatal("deleted mutex should reject use")
	}
	m.Init()
	if !m.Lock(h, 100) || !m.Unlock(h) {
		t.Fatal("Init should make deleted mutex reusable")
	}

	var z Mutex
	if !z.Lock(h, 100) || !z.Unlock(h) {
		t.Fatal("zero-value mutex should work")
	}
}

func TestEventGroup(t *testing.T) {
	var nilG *EventGroup
	nilG.Init()
	nilG.Delete()
	if nilG.SetBits(1) != 0 || nilG.ClearBits(1) != 0 {
		t.Fatal("nil event group should return zero")
	}
	h := &fakeHooks{yield: true}
	if nilG.Wait(h, 1, false, false, 0, false, false) != 0 {
		t.Fatal("nil event group wait should return zero")
	}

	var g EventGroup
	g.Init()
	if g.SetBits(1) != 1 || g.SetBits(2) != 3 || g.ClearBits(1) != 2 {
		t.Fatal("set/clear mask mismatch")
	}
	if g.Wait(nil, 2, false, false, 0, false, false) != 0 {
		t.Fatal("nil hooks wait should return zero")
	}
	if got := g.Wait(h, 2, true, true, 0, false, false); got != 2 {
		t.Fatalf("nonblocking wait snapshot=%d, want 2", got)
	}
	if g.ClearBits(0) != 0 {
		t.Fatal("clear-on-exit should have cleared bit 2")
	}

	if g.SetBits(1) != 1 {
		t.Fatal("set bit 1")
	}
	if got := g.Wait(h, 3, false, true, 0, false, true); got != 1 {
		t.Fatalf("timed wait snapshot=%d, want 1", got)
	}
	if got := g.Wait(h, 3, false, true, 0, false, false); got != 1 {
		t.Fatalf("nonblocking unsatisfied snapshot=%d, want 1", got)
	}

	// Zero wait bits: all-bits is immediately true; any-bits is not.
	if got := g.Wait(h, 0, false, true, 0, false, false); got != 1 {
		t.Fatalf("all-of-zero snapshot=%d, want 1", got)
	}
	if got := g.Wait(h, 0, false, false, 0, false, true); got != 1 {
		t.Fatalf("any-of-zero timeout snapshot=%d, want 1", got)
	}

	// Finite timeout advances via Yield.
	g.Init()
	h = &fakeHooks{yield: true}
	h.onYield = func() { h.now += 5 }
	if got := g.Wait(h, 4, false, false, 5, false, true); got != 0 {
		t.Fatalf("timeout snapshot=%d, want 0", got)
	}
	if h.yields != 1 {
		t.Fatalf("timeout yields=%d, want 1", h.yields)
	}

	// Yield=false aborts a blocking wait.
	h = &fakeHooks{yield: false}
	if got := g.Wait(h, 4, false, false, 100, true, true); got != 0 {
		t.Fatalf("yield-false snapshot=%d, want 0", got)
	}

	// Forever wait can be satisfied by another task during Yield.
	g.Init()
	h = &fakeHooks{yield: true}
	h.onYield = func() { g.SetBits(4) }
	if got := g.Wait(h, 4, true, false, 0, true, true); got != 4 {
		t.Fatalf("forever wait snapshot=%d, want 4", got)
	}

	// Delete while parked causes the next check to return zero.
	g.Init()
	h = &fakeHooks{yield: true}
	h.onYield = func() { g.Delete() }
	if got := g.Wait(h, 4, false, false, 0, true, true); got != 0 {
		t.Fatalf("deleted-during-wait snapshot=%d, want 0", got)
	}
	if g.SetBits(1) != 0 || g.ClearBits(1) != 0 || g.Wait(h, 1, false, false, 0, false, false) != 0 {
		t.Fatal("deleted group should reject use")
	}
	g.Init()
	if g.SetBits(1) != 1 {
		t.Fatal("Init should make deleted group reusable")
	}
}

func TestQueueBasic(t *testing.T) {
	var nilQ *Queue
	nilQ.Init(1, 1)
	nilQ.Delete()
	h := &fakeHooks{yield: true}
	if nilQ.Send(h, []byte{1}, 0, false, false, false) || nilQ.Recv(h, make([]byte, 1), 0, false, false) || nilQ.MsgWaiting() != 0 {
		t.Fatal("nil queue should reject operations")
	}

	var q Queue
	q.Init(0, 0)
	if q.MsgWaiting() != 0 {
		t.Fatal("new queue should be empty")
	}
	if q.Send(nil, []byte{1}, 0, false, false, false) {
		t.Fatal("nil hooks send should fail")
	}
	if q.Send(h, nil, 0, false, false, false) || q.Send(h, []byte{1}, 0, false, false, false) != true {
		t.Fatal("item bounds check failed")
	}
	if q.Send(h, []byte{1}, 0, false, false, false) || h.yields != 1 {
		t.Fatal("full nonblocking send should yield and fail")
	}
	out := make([]byte, 1)
	if !q.Recv(h, out, 0, false, false) || out[0] != 1 {
		t.Fatal("recv mismatch")
	}
	if q.Recv(h, out, 0, false, false) || h.yields != 2 {
		t.Fatal("empty nonblocking recv should yield and fail")
	}
	if q.Recv(h, nil, 0, false, false) {
		t.Fatal("short output buffer should fail")
	}

	// FIFO and front insertion.
	q.Init(3, 4)
	a, b, c := []byte{1, 0, 0, 0}, []byte{2, 0, 0, 0}, []byte{3, 0, 0, 0}
	if !q.Send(h, a, 0, false, false, false) || !q.Send(h, b, 0, false, false, false) {
		t.Fatal("back send failed")
	}
	if !q.Send(h, c, 0, false, false, true) {
		t.Fatal("front send failed")
	}
	if q.MsgWaiting() != 3 {
		t.Fatalf("MsgWaiting=%d, want 3", q.MsgWaiting())
	}
	buf := make([]byte, 4)
	if !q.Recv(h, buf, 0, false, false) || buf[0] != 3 {
		t.Fatalf("front order got %v", buf)
	}
	if !q.Recv(h, buf, 0, false, false) || buf[0] != 1 {
		t.Fatalf("FIFO order got %v", buf)
	}
	if !q.Recv(h, buf, 0, false, false) || buf[0] != 2 {
		t.Fatalf("FIFO order got %v", buf)
	}
	if q.Recv(h, buf, 0, false, false) {
		t.Fatal("queue should be empty")
	}

	// Send with too-short item and Recv/queue deleted paths.
	if q.Send(h, []byte{1}, 0, false, false, false) {
		t.Fatal("short item should be rejected")
	}
	q.Delete()
	if q.MsgWaiting() != 0 || q.Send(h, a, 0, false, false, false) || q.Recv(h, buf, 0, false, false) {
		t.Fatal("deleted queue should reject use")
	}
	q.Init(1, 2)
	if !q.Send(h, []byte{7, 8}, 0, false, false, false) {
		t.Fatal("Init should make deleted queue reusable")
	}
}

func TestQueueBlocking(t *testing.T) {
	h := &fakeHooks{yield: true}
	q := &Queue{}
	q.Init(1, 2)

	// Blocking send timeout.
	if !q.Send(h, []byte{1, 2}, 0, false, false, false) {
		t.Fatal("initial send")
	}
	h = &fakeHooks{yield: true}
	h.onYield = func() { h.now += 3 }
	if q.Send(h, []byte{3, 4}, 5, false, true, false) || h.yields != 2 {
		t.Fatalf("send timeout yields=%d", h.yields)
	}
	// Yield gate false.
	h = &fakeHooks{yield: false}
	if q.Send(h, []byte{3, 4}, 10, true, true, false) {
		t.Fatal("send yield=false should fail")
	}
	// Forever send succeeds when a receiver frees a slot during Yield.
	out := make([]byte, 2)
	h = &fakeHooks{yield: true}
	h.onYield = func() {
		if !q.Recv(&fakeHooks{yield: false}, out, 0, false, false) || out[0] != 1 {
			t.Fatal("background recv failed")
		}
	}
	if !q.Send(h, []byte{5, 6}, 0, true, true, true) {
		t.Fatal("forever front send should succeed")
	}
	if !q.Recv(&fakeHooks{yield: false}, out, 0, false, false) || out[0] != 5 {
		t.Fatal("drain sent item failed")
	}

	// Blocking recv timeout.
	h = &fakeHooks{yield: true}
	h.onYield = func() { h.now += 3 }
	if q.Recv(h, out, 5, false, true) || h.yields != 2 {
		t.Fatalf("recv timeout yields=%d", h.yields)
	}
	// Yield gate false.
	h = &fakeHooks{yield: false}
	if q.Recv(h, out, 10, true, true) {
		t.Fatal("recv yield=false should fail")
	}
	// Forever recv succeeds when a sender posts during Yield.
	h = &fakeHooks{yield: true}
	h.onYield = func() {
		if !q.Send(&fakeHooks{yield: false}, []byte{9, 8}, 0, false, false, false) {
			t.Fatal("background send failed")
		}
	}
	if !q.Recv(h, out, 0, true, true) || out[0] != 9 {
		t.Fatal("forever recv should succeed")
	}
	// Foreground empty, then delete during a blocking recv.
	h = &fakeHooks{yield: true}
	h.onYield = func() { q.Delete() }
	if q.Recv(h, out, 0, true, true) {
		t.Fatal("deleted during recv should fail")
	}
	q.Init(1, 2)
	if !q.Send(h, []byte{1, 2}, 0, false, false, false) {
		t.Fatal("initial fill")
	}
	h = &fakeHooks{yield: true}
	h.onYield = func() { q.Delete() }
	if q.Send(h, []byte{3, 4}, 0, true, true, false) {
		t.Fatal("deleted during blocking send should fail")
	}
}

type fakeIdentity struct {
	cur TaskID
	set []TaskID
}

func (f *fakeIdentity) Current() TaskID { return f.cur }
func (f *fakeIdentity) Set(id TaskID) TaskID {
	prev := f.cur
	f.cur = id
	f.set = append(f.set, id)
	return prev
}

func TestPreserveTask(t *testing.T) {
	restore := PreserveTask(nil)
	restore() // no-op

	id := &fakeIdentity{cur: 7}
	restore = PreserveTask(id)
	id.Set(9)
	if id.Current() != 9 {
		t.Fatal("Set did not update identity")
	}
	restore()
	if id.Current() != 7 {
		t.Fatalf("restore left identity=%d, want 7", id.Current())
	}
	if len(id.set) != 2 {
		t.Fatalf("Set calls=%d, want 2", len(id.set))
	}
}

func TestWaitBudget(t *testing.T) {
	h := &fakeHooks{now: 100}
	b := StartWait(h, 50, false)
	if b.Expired(h) {
		t.Fatal("budget should not expire at start")
	}
	h.now = 149
	if b.Expired(h) {
		t.Fatal("budget should not expire just before deadline")
	}
	h.now = 150
	if !b.Expired(h) {
		t.Fatal("budget should expire at deadline")
	}
	forever := StartWait(h, 1, true)
	h.now = 1 << 60
	if forever.Expired(h) {
		t.Fatal("forever budget should never expire")
	}
	if StartWait(nil, 1, false).Expired(h) || forever.Expired(nil) {
		t.Fatal("nil hooks should not expire")
	}
}
