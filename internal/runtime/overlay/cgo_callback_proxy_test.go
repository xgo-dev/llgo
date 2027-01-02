package overlay_test

import (
	"os"
	"strings"
	"testing"
)

// TestCgoCallbackNestedProxySelection verifies the source-level contract:
// vendortask marks its scheduler proxy goroutines, and nested synchronous
// C->Go steps select only those proxies instead of ordinary handler Gs.
func TestCgoCallbackNestedProxySelection(t *testing.T) {
	body, err := os.ReadFile("_files/runtime/cgo_callback_step.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(body)
	for _, want := range []string{
		"func rtCgoCallbackStep() bool",
		"rtCgoStepDepth++",
		"if rtCgoStepDepth > 1 {",
		"rtCgoProxyStepOnce(mp, nil)",
		"func rtMarkVendorProxy()",
		"func rtClearVendorProxy()",
		"func pRunqTakeProxy(",
		"func globRunqTakeProxy()",
		"hasFlag(gFlagVendorProxy)",
		"func rtCgoProxyStepOnce(",
		"rtStepG(gp)",
		"func rtCgoSleepProxy(",
		"func rtCgoCallbackSleep(ns int64)",
		"if rtCgoStepDepth > 0 {",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("cgo_callback_step.go missing %q", want)
		}
	}
	task, err := os.ReadFile("../../../pkg/esp/internal/vendortask/task.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"rtMarkVendorProxy()",
		"defer rtClearVendorProxy()",
		"//go:linkname rtMarkVendorProxy runtime.rtMarkVendorProxy",
		"//go:linkname rtClearVendorProxy runtime.rtClearVendorProxy",
	} {
		if !strings.Contains(string(task), want) {
			t.Errorf("vendortask/task.go missing %q", want)
		}
	}
	radio, err := os.ReadFile("../../../pkg/esp/internal/radio/osal_esp32c3.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"//go:linkname rtMarkVendorProxy runtime.rtMarkVendorProxy",
		"rtMarkVendorProxy()",
	} {
		if !strings.Contains(string(radio), want) {
			t.Errorf("radio/osal_esp32c3.go missing %q", want)
		}
	}
}

type proxyQItem struct {
	id    uint32
	proxy bool
}

// proxyRunqSelect models the single-M runq/runnext/global selection used by
// rtCgoProxyStepOnce: only marked proxies are removed; non-proxy entries keep
// their FIFO order across both queues.
func proxyRunqSelect(local []proxyQItem, global []proxyQItem) (proxyQItem, []proxyQItem, []proxyQItem, bool) {
	for i, item := range local {
		if !item.proxy {
			continue
		}
		out := append(append([]proxyQItem{}, local[:i]...), local[i+1:]...)
		return item, out, global, true
	}
	for i, item := range global {
		if !item.proxy {
			continue
		}
		out := append(append([]proxyQItem{}, global[:i]...), global[i+1:]...)
		return item, local, out, true
	}
	return proxyQItem{}, local, global, false
}

func TestCgoProxyRunqSelectionModel(t *testing.T) {
	local := []proxyQItem{{1, false}, {2, true}, {3, false}, {4, true}}
	global := []proxyQItem{{5, false}, {6, true}, {7, false}}
	got, local, global, ok := proxyRunqSelect(local, global)
	if !ok || got.id != 2 {
		t.Fatalf("first selection = %+v ok=%v, want proxy 2", got, ok)
	}
	if len(local) != 3 || local[0].id != 1 || local[1].id != 3 || local[2].id != 4 {
		t.Fatalf("local order after removal = %+v", local)
	}
	if len(global) != 3 || global[0].id != 5 || global[1].id != 6 || global[2].id != 7 {
		t.Fatalf("global queue changed unexpectedly: %+v", global)
	}
	got, local, global, ok = proxyRunqSelect(local, global)
	if !ok || got.id != 4 || len(local) != 2 || local[0].id != 1 || local[1].id != 3 {
		t.Fatalf("second local selection = %+v local=%+v", got, local)
	}
	got, local, global, ok = proxyRunqSelect(local, global)
	if !ok || got.id != 6 || len(local) != 2 || len(global) != 2 || global[0].id != 5 || global[1].id != 7 {
		t.Fatalf("global selection = %+v local=%+v global=%+v", got, local, global)
	}
	got, local, global, ok = proxyRunqSelect(local, global)
	if ok || len(local) != 2 || len(global) != 2 {
		t.Fatalf("non-proxy queues must not be selected: got=%+v ok=%v", got, ok)
	}
}
