// Package statetest holds shared fakes for the host-build state-machine tests
// of the bt profiles.
package statetest

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// Override replaces *p for the duration of the test and restores it in Cleanup.
func Override[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// FakeSub feeds scripted events through Next and reports timeoutErr when empty.
type FakeSub struct {
	Ch      chan bt.Event
	Closed  bool
	NextArg []int32
	Err     error
	timeout error
}

// NewFakeSub builds a subscription fake whose Next reports timeoutErr when the
// scripted events are exhausted.
func NewFakeSub(timeoutErr error, events ...bt.Event) *FakeSub {
	s := &FakeSub{Ch: make(chan bt.Event, len(events)+1), timeout: timeoutErr}
	for _, ev := range events {
		s.Ch <- ev
	}
	return s
}

func (f *FakeSub) Next(timeoutMs int32) (bt.Event, error) {
	f.NextArg = append(f.NextArg, timeoutMs)
	if f.Err != nil {
		return bt.Event{}, f.Err
	}
	select {
	case ev := <-f.Ch:
		return ev, nil
	default:
		return bt.Event{}, f.timeout
	}
}

func (f *FakeSub) Close() { f.Closed = true }

// ReadyBT installs a ready bt seam and a subscribe seam returning sub.
func ReadyBT[T any](t *testing.T, ready *func() bool, subscribe *func(...bt.EventKind) T, sub T) {
	Override(t, ready, func() bool { return true })
	Override(t, subscribe, func(kinds ...bt.EventKind) T { return sub })
}

// NoWait makes the scheduler/delay seams immediate for deterministic tests.
func NoWait(t *testing.T, gosched *func(), vTaskDelay *func(uint32)) {
	Override(t, gosched, func() {})
	Override(t, vTaskDelay, func(uint32) {})
}

// AdvancingClock makes nowMs advance by step on every call.
func AdvancingClock(t *testing.T, nowMs *func() int32, step int32) {
	var now int32
	Override(t, nowMs, func() int32 {
		now += step
		return now
	})
}

func CodeOf(err error) int32 {
	if err == nil {
		return 0
	}
	return esperr.Code(err)
}
