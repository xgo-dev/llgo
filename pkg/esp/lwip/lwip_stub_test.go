//go:build !llgo || !baremetal || (!esp32c3flash && !esp32s31)

package lwip

import "testing"

func TestStatsLineStub(t *testing.T) {
	if got := StatsLine(); got != "" {
		t.Errorf("StatsLine() = %q, want empty", got)
	}
}
