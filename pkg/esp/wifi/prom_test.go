package wifi

import "testing"

func TestPromiscuousHostStubs(t *testing.T) {
	if err := PromiscuousBegin(6); err == nil {
		t.Fatal("PromiscuousBegin host stub reported success")
	}
	if err := PromiscuousEnd(); err == nil {
		t.Fatal("PromiscuousEnd host stub reported success")
	}
	if err := PromiscuousCycle(); err == nil {
		t.Fatal("PromiscuousCycle host stub reported success")
	}
	if PromiscuousCount() != 0 {
		t.Fatal("PromiscuousCount host stub is non-zero")
	}
}
