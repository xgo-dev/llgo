package osal

// WaitBudget is the shared timeout accounting used by OSAL blocking paths.
// It mirrors the existing unsigned elapsed-time check (now-start >= timeout)
// and leaves the target's actual park/yield step in Hooks.
type WaitBudget struct {
	startUs   uint64
	timeoutUs uint64
	forever   bool
	valid     bool
}

// StartWait captures a deadline budget. It always samples the clock so callers
// that previously compared a precomputed deadline retain the same order of
// clock reads; Expired ignores the sample when forever is true.
func StartWait(h Hooks, timeoutUs uint64, forever bool) WaitBudget {
	if h == nil {
		return WaitBudget{forever: forever}
	}
	return WaitBudget{startUs: h.NowUs(), timeoutUs: timeoutUs, forever: forever, valid: true}
}

// Expired reports whether a bounded wait has reached its timeout. A forever
// wait never expires.
func (w WaitBudget) Expired(h Hooks) bool {
	if w.forever || h == nil || !w.valid {
		return false
	}
	return h.NowUs()-w.startUs >= w.timeoutUs
}
