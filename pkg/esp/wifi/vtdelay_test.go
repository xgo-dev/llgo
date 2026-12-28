package wifi

import (
	"testing"
	"time"
)

func TestVTaskDelayDuration(t *testing.T) {
	checks := []struct {
		ticks uint32
		want  time.Duration
	}{
		{0, 0},
		{1, 10 * time.Millisecond},
		{10, 100 * time.Millisecond},
		{100, time.Second},
	}
	for _, c := range checks {
		if got := vTaskDelayDuration(c.ticks); got != c.want {
			t.Errorf("vTaskDelayDuration(%d) = %v, want %v", c.ticks, got, c.want)
		}
	}
}
