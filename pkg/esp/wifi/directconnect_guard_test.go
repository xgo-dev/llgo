// Host-build tests for DirectConnectGuard: the clock, the event subscription
// and the DirectConnect call are injected, so the full re-arm state machine
// runs without a radio.
package wifi

import (
	"testing"
	"time"
)

type guardEnv struct {
	guard *DirectConnectGuard
	sub   *Subscription
	now   time.Time
	calls []struct {
		bssid   [6]uint8
		channel int
	}
	rc int32
}

func newGuardEnv() *guardEnv {
	e := &guardEnv{now: time.Unix(1000, 0), rc: 7}
	e.sub = &Subscription{
		kinds: []EventKind{EvStaConnected, EvStaDisconnected},
		ch:    make(chan Event, subQueueLen),
	}
	bssid := [6]uint8{1, 2, 3, 4, 5, 6}
	e.guard = newDirectConnectGuard(bssid, 6, e.sub,
		func(b [6]uint8, ch int) int32 {
			e.calls = append(e.calls, struct {
				bssid   [6]uint8
				channel int
			}{b, ch})
			return e.rc
		},
		func() time.Time { return e.now })
	return e
}

func (e *guardEnv) advance(d time.Duration) { e.now = e.now.Add(d) }

func (e *guardEnv) deliver(kind int32) { e.sub.ch <- Event{Kind: kind} }

func TestDirectConnectGuardArmAndStallRearm(t *testing.T) {
	e := newGuardEnv()

	if rc := e.guard.Arm(); rc != 7 {
		t.Fatalf("Arm rc = %d, want 7", rc)
	}
	if len(e.calls) != 1 || e.calls[0].bssid != [6]uint8{1, 2, 3, 4, 5, 6} || e.calls[0].channel != 6 {
		t.Fatalf("Arm calls = %+v", e.calls)
	}
	if e.guard.Connected() {
		t.Fatal("Connected() true right after Arm")
	}

	// Before the stall interval Poll does nothing.
	e.advance(599 * time.Millisecond)
	if rc, re := e.guard.Poll(600); re || rc != 0 || len(e.calls) != 1 {
		t.Fatalf("early Poll = %d, %v (calls=%d)", rc, re, len(e.calls))
	}

	// At the interval it re-arms and restarts the clock.
	e.advance(time.Millisecond)
	e.rc = 5
	if rc, re := e.guard.Poll(600); !re || rc != 5 || len(e.calls) != 2 {
		t.Fatalf("stalled Poll = %d, %v (calls=%d)", rc, re, len(e.calls))
	}
	if _, re := e.guard.Poll(600); re || len(e.calls) != 2 {
		t.Fatalf("Poll right after a re-arm re-armed again: calls=%d", len(e.calls))
	}
}

func TestDirectConnectGuardConnectedStopsRearm(t *testing.T) {
	e := newGuardEnv()
	e.guard.Arm()
	e.deliver(EvStaConnected)
	e.advance(10 * time.Second)
	if rc, re := e.guard.Poll(600); re || rc != 0 || len(e.calls) != 1 {
		t.Fatalf("Poll after connect = %d, %v", rc, re)
	}
	if !e.guard.Connected() {
		t.Fatal("Connected() false after EvStaConnected")
	}
}

func TestDirectConnectGuardDisconnectAllowsRearm(t *testing.T) {
	e := newGuardEnv()
	e.guard.Arm()
	e.deliver(EvStaConnected)
	if _, re := e.guard.Poll(600); re {
		t.Fatal("Poll re-armed while connected")
	}

	// The association drops: Connected() clears and Poll re-arms once the
	// stall interval has passed since the last arm.
	e.deliver(EvStaDisconnected)
	e.advance(600 * time.Millisecond)
	e.rc = 3
	if rc, re := e.guard.Poll(600); !re || rc != 3 || len(e.calls) != 2 {
		t.Fatalf("Poll after disconnect = %d, %v (calls=%d)", rc, re, len(e.calls))
	}
	if e.guard.Connected() {
		t.Fatal("Connected() true after a re-arm following disconnect")
	}

	// And once the re-arm connects again, re-arming stops again.
	e.deliver(EvStaConnected)
	e.advance(10 * time.Second)
	if _, re := e.guard.Poll(600); re {
		t.Fatal("Poll re-armed after the retry connected")
	}
	if !e.guard.Connected() {
		t.Fatal("Connected() false after reconnect")
	}
}

func TestDirectConnectGuardDisconnectWithoutConnect(t *testing.T) {
	e := newGuardEnv()
	e.guard.Arm()
	// The blob's own ~7 s auth timeout: the station reports a disconnect
	// without ever having connected. The guard must keep retrying.
	e.advance(7000 * time.Millisecond)
	e.deliver(EvStaDisconnected)
	if _, re := e.guard.Poll(600); !re || len(e.calls) != 2 {
		t.Fatalf("Poll after bare disconnect rearmed=%v calls=%d", re, len(e.calls))
	}
	if e.guard.Connected() {
		t.Fatal("Connected() true after a bare disconnect")
	}
}

func TestDirectConnectGuardArmDrainsPendingEvents(t *testing.T) {
	e := newGuardEnv()
	e.deliver(EvStaConnected)
	// Arm drains the stale connect before restarting the attempt: the new
	// attempt has not connected yet.
	if e.guard.Arm(); e.guard.Connected() {
		t.Fatal("stale EvStaConnected survived Arm")
	}
	if _, re := e.guard.Poll(600); re {
		t.Fatal("Poll right after Arm re-armed")
	}
}

func TestDirectConnectGuardNonPositiveStall(t *testing.T) {
	e := newGuardEnv()
	e.guard.Arm()
	e.advance(time.Hour)
	for _, ms := range []int{0, -1, -600} {
		if rc, re := e.guard.Poll(ms); re || rc != 0 || len(e.calls) != 1 {
			t.Fatalf("Poll(%d) = %d, %v (calls=%d), want no re-arm", ms, rc, re, len(e.calls))
		}
	}
}

func TestDirectConnectGuardCloseDropsSubscription(t *testing.T) {
	e := newGuardEnv()
	// Register the guard's subscription with the fan-out so Close can find it.
	subscribers = append(subscribers, e.sub)
	t.Cleanup(func() { subscribers = nil })
	e.guard.Close()
	for _, s := range subscribers {
		if s == e.sub {
			t.Fatal("Close left the subscription registered")
		}
	}
}

func TestDirectConnectGuardIgnoresOtherEvents(t *testing.T) {
	e := newGuardEnv()
	e.guard.Arm()
	// An unrelated event on the queue is drained without touching state.
	e.sub.ch <- Event{Kind: EvStaStart}
	e.advance(600 * time.Millisecond)
	if _, re := e.guard.Poll(600); !re {
		t.Fatal("stalled Poll did not re-arm after an unrelated event")
	}
}
