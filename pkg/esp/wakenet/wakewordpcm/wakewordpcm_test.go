package wakewordpcm

import "testing"

func TestRawAndPCM(t *testing.T) {
	if len(Raw) == 0 || len(Raw)%2 != 0 {
		t.Fatalf("Raw length %d is not non-empty even bytes", len(Raw))
	}
	pcm := PCM()
	if len(pcm) != len(Raw)/2 {
		t.Fatalf("PCM length %d, want %d", len(pcm), len(Raw)/2)
	}
	// Cached second call must return the same backing slice.
	if pcm2 := PCM(); &pcm2[0] != &pcm[0] {
		t.Fatalf("PCM did not cache its decoded slice")
	}
}
