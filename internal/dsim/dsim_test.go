package dsim

import "testing"

func TestCheckNodeVerifyAndParseSummary(t *testing.T) {
	a := NewCheckNode(1, 0, 100)
	b := NewCheckNode(2, 0, 200)
	a.Mutate(b, b)
	if err := a.Verify(2); err != nil {
		t.Fatalf("Verify(clean): %v", err)
	}
	a.Payload[3] ^= 1
	if err := a.Verify(0); err == nil {
		t.Fatal("Verify failed to detect payload corruption")
	}

	line := "LLGO_DSIM_SUMMARY seed=42 digest=0x0123456789abcdef steps=99 switches=31 clock_jumps=5 gc_inj=4 preempt_inj=3 sysmon=2 oracle=120 vns=5000000 events=300 exit=0\n"
	st, ok := ParseSummaryLine(line)
	if !ok {
		t.Fatal("ParseSummaryLine failed")
	}
	if st.Seed != 42 || st.TraceDigest != 0x0123456789abcdef || st.Steps != 99 || st.Switches != 31 || st.ClockJumps != 5 || st.GCInjected != 4 || st.OracleChecks != 120 {
		t.Fatalf("unexpected parsed stats: %+v", st)
	}
}
