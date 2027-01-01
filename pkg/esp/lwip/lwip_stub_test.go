//go:build !llgo || !baremetal || !esp32c3flash

package lwip

import "testing"

func TestStatsLineStub(t *testing.T) {
	if got := StatsLine(); got != "" {
		t.Errorf("StatsLine() = %q, want empty", got)
	}
}
