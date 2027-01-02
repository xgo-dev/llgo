package statetest

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestOverrideRestores(t *testing.T) {
	v := 1
	t.Run("set", func(t *testing.T) {
		Override(t, &v, 2)
		if v != 2 {
			t.Fatalf("v = %d, want 2", v)
		}
	})
	if v != 1 {
		t.Fatalf("v after cleanup = %d, want 1", v)
	}
}

func TestFakeSub(t *testing.T) {
	ev := bt.Event{Kind: 7}
	sub := NewFakeSub(errors.New("timeout"), ev)
	got, err := sub.Next(100)
	if err != nil || got != ev {
		t.Fatalf("Next = %+v, %v; want %+v", got, err, ev)
	}
	if len(sub.NextArg) != 1 || sub.NextArg[0] != 100 {
		t.Fatalf("NextArg = %v, want [100]", sub.NextArg)
	}
	if _, err := sub.Next(50); err == nil {
		t.Fatal("Next on empty fake succeeded")
	}
	sub.Err = errors.New("next failed")
	if _, err := sub.Next(10); err == nil || err.Error() != "next failed" {
		t.Fatalf("Next with Err = %v", err)
	}
	sub.Close()
	if !sub.Closed {
		t.Fatal("Close did not mark Closed")
	}
}

type testSub interface {
	Next(int32) (bt.Event, error)
	Close()
}

func TestReadyBT(t *testing.T) {
	ready := func() bool { return false }
	subscribe := func(...bt.EventKind) testSub { return nil }
	sub := NewFakeSub(errors.New("timeout"))
	ReadyBT(t, &ready, &subscribe, testSub(sub))
	if !ready() {
		t.Fatal("ReadyBT did not make ready true")
	}
	if subscribe(bt.EventKind(1)) != sub {
		t.Fatal("ReadyBT subscribe did not return sub")
	}
}

func TestNoWaitAndClock(t *testing.T) {
	gosched := func() { t.Fatal("original gosched called") }
	vTaskDelay := func(uint32) { t.Fatal("original vTaskDelay called") }
	NoWait(t, &gosched, &vTaskDelay)
	gosched()
	vTaskDelay(3)

	nowMs := func() int32 { return 0 }
	AdvancingClock(t, &nowMs, 5)
	if nowMs() != 5 || nowMs() != 10 {
		t.Fatalf("advancing clock did not step by 5")
	}
}

func TestCodeOf(t *testing.T) {
	if got := CodeOf(nil); got != 0 {
		t.Fatalf("CodeOf(nil) = %d", got)
	}
	err := esperr.Coded(0x123, "x")
	if got := CodeOf(err); got != 0x123 {
		t.Fatalf("CodeOf(coded) = %#x, want 0x123", got)
	}
}
