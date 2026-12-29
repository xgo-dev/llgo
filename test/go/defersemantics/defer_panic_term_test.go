package defersemantics_test

import (
	"slices"
	"testing"
)

func deferPanicTermEnd(events *[]string) {
	if recovered := recover(); recovered != nil {
		defer panic(recovered)
		*events = append(*events, "will panic in defer")
	}
	*events = append(*events, "end")
}

func TestDeferRecoverRepanicBlockTermination(t *testing.T) {
	var events []string
	var repanicked any
	func() {
		defer func() {
			repanicked = recover()
		}()
		func() {
			defer deferPanicTermEnd(&events)
			panic("panic in main")
		}()
	}()
	wantEvents := []string{"will panic in defer", "end"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	if repanicked != "panic in main" {
		t.Fatalf("repanicked = %v, want %q", repanicked, "panic in main")
	}
}
