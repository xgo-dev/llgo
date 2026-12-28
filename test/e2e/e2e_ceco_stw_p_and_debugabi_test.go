package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestE2E_CECO_STWShrinkAndDebugABI verifies:
//  1. User Go code executing on a retired proc during GOMAXPROCS(2->1) STW
//     shrink never observes gTLS.p == nil or a retired proc ID after STW ends.
//  2. Live compiled runtime.g instances across all 5 goroutine kinds (mainG in
//     init, mainG stackless in main, child normalG, LockOSThread normalG, and
//     foreign C callback extG) encode exact debugabi layout v4 field values at
//     the schema's declared offsets.
func TestE2E_CECO_STWShrinkAndDebugABI(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") ||
		(runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("multi-M pthread tests require 64-bit Darwin/Linux")
	}
	requireClang(t)
	t.Parallel()

	var ldFlags []string
	if runtime.GOOS == "linux" {
		ldFlags = []string{"-lpthread"}
	}

	t.Run("post_stw_shrink_user_go_never_observes_nil_p", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/stwnilp\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"
)

//go:linkname tlsPtr runtime.tlsPtr
func tlsPtr() unsafe.Pointer

//go:nosplit
func currentProcID() int32 {
	p := *(*unsafe.Pointer)(unsafe.Add(tlsPtr(), 5*unsafe.Sizeof(uintptr(0))))
	if p == nil {
		return -1
	}
	return *(*int32)(p)
}

func main() {
	var (
		nilPObs      atomic.Int64
		retiredPObs  atomic.Int64
		postChecks   atomic.Int64
		sawProc1     atomic.Int64
		shrunkNow    atomic.Int32
		stopChild    atomic.Int32
		childRunning atomic.Int32
	)

	const rounds = 25
	for r := 0; r < rounds; r++ {
		runtime.GOMAXPROCS(2)
		shrunkNow.Store(0)
		stopChild.Store(0)
		childRunning.Store(0)
		done := make(chan struct{})

		go func() {
			defer close(done)
			childRunning.Store(1)
			for stopChild.Load() == 0 {
				pid := currentProcID()
				if pid < 0 {
					nilPObs.Add(1)
				} else if pid == 1 {
					sawProc1.Add(1)
				}
				if shrunkNow.Load() != 0 {
					postChecks.Add(1)
					if pid < 0 {
						nilPObs.Add(1)
					} else if pid >= 1 {
						retiredPObs.Add(1)
					}
				}
			}
		}()

		// Hold proc 0 in main while worker M1 picks up the child on proc 1.
		// If main itself happened to resume on proc 1, yield once to move to proc 0.
		for i := 0; i < 64 && currentProcID() != 0; i++ {
			runtime.Gosched()
		}
		target := sawProc1.Load() + 50
		for i := 0; i < 5_000_000 && sawProc1.Load() < target; i++ {
		}
		runtime.GOMAXPROCS(1)
		shrunkNow.Store(1)
		// Wait until child actually runs post-shrink checks on proc 0.
		postTarget := postChecks.Load() + 50
		for i := 0; i < 200 && postChecks.Load() < postTarget; i++ {
			time.Sleep(time.Millisecond)
		}
		stopChild.Store(1)
		<-done
	}

	if nilPObs.Load() != 0 {
		panic("observed gTLS.p == nil in user Go code after STW shrink")
	}
	if retiredPObs.Load() != 0 {
		panic("observed retired proc id >= GOMAXPROCS in user Go code after STW shrink")
	}
	if sawProc1.Load() == 0 || postChecks.Load() == 0 {
		panic("insufficient concurrent proc-1 / post-shrink coverage")
	}
	println("POST_STW_SHRINK_VALID_P_OK")
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:     modDir,
			Output:  filepath.Join(t.TempDir(), "stwnilp"),
			Opt:     "-O2",
			GC:      "precise",
			Coro:    "stackless",
			LDFlags: ldFlags,
		})
		for i := 0; i < 5; i++ {
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "POST_STW_SHRINK_VALID_P_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("live_runtime_g_debugabi_v4_field_values", func(t *testing.T) {
		t.Parallel()
		schemaPath := filepath.Join("..", "..", "internal", "debugabi", "schema_v1.json")
		raw, err := os.ReadFile(schemaPath)
		if err != nil {
			t.Fatalf("read %s: %v", schemaPath, err)
		}
		var schema struct {
			RuntimeLayoutVersion int `json:"runtime_layout_version"`
			RuntimeLayouts       map[string]struct {
				Goroutine struct {
					Offsets64     map[string]int    `json:"offsets_64"`
					RoleNames     map[string]string `json:"role_names"`
					ExecKindNames map[string]string `json:"exec_kind_names"`
				} `json:"goroutine"`
			} `json:"runtime_layouts"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("decode %s: %v", schemaPath, err)
		}
		if schema.RuntimeLayoutVersion != 4 {
			t.Fatalf("schema runtime_layout_version = %d, want 4", schema.RuntimeLayoutVersion)
		}
		v4, ok := schema.RuntimeLayouts["4"]
		if !ok {
			t.Fatalf("schema missing runtime_layouts[\"4\"]")
		}
		offExec := v4.Goroutine.Offsets64["exec_kind"]
		offRole := v4.Goroutine.Offsets64["role"]
		offLocked := v4.Goroutine.Offsets64["locked_count"]
		if v4.Goroutine.RoleNames["0"] != "normal" ||
			v4.Goroutine.RoleNames["1"] != "main" ||
			v4.Goroutine.RoleNames["2"] != "foreign" ||
			v4.Goroutine.ExecKindNames["0"] != "direct" ||
			v4.Goroutine.ExecKindNames["1"] != "stackless" {
			t.Fatalf("unexpected v4 enum names: role=%v exec=%v", v4.Goroutine.RoleNames, v4.Goroutine.ExecKindNames)
		}

		mainSrc := fmt.Sprintf(`package main

import (
	"runtime"
	"sync/atomic"
	"unsafe"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

//go:linkname tlsPtr runtime.tlsPtr
func tlsPtr() unsafe.Pointer

const (
	offExecKind    = uintptr(%d)
	offRole        = uintptr(%d)
	offLockedCount = uintptr(%d)

	wantRoleNormal     = uint8(%d)
	wantRoleMain       = uint8(%d)
	wantRoleForeignExt = uint8(%d)
	wantExecDirect     = uint32(%d)
	wantExecStackless  = uint32(%d)
)

func readCurGFields() (role uint8, execKind uint32, locked uint16) {
	gp := *(*unsafe.Pointer)(unsafe.Add(tlsPtr(), 3*unsafe.Sizeof(uintptr(0))))
	if gp == nil {
		panic("nil curG")
	}
	role = *(*uint8)(unsafe.Add(gp, offRole))
	execKind = *(*uint32)(unsafe.Add(gp, offExecKind))
	locked = *(*uint16)(unsafe.Add(gp, offLockedCount))
	return role, execKind, locked
}

var (
	initRole   uint8
	initExec   uint32
	initLocked uint16
	extOK      atomic.Int32
)

func init() {
	initRole, initExec, initLocked = readCurGFields()
}

func foreignCheckCB() {
	role, execKind, locked := readCurGFields()
	if role != wantRoleForeignExt || execKind != wantExecDirect || locked != 0 {
		panic("foreign extG debugabi v4 mismatch")
	}
	extOK.Store(1)
}

func main() {
	if initRole != wantRoleMain || initExec != wantExecDirect || initLocked != 0 {
		panic("init mainG debugabi v4 mismatch")
	}

	mainRole, mainExec, mainLocked := readCurGFields()
	if mainRole != wantRoleMain || mainExec != wantExecStackless || mainLocked != 0 {
		panic("stackless mainG debugabi v4 mismatch")
	}

	childDone := make(chan struct{})
	go func() {
		defer close(childDone)
		role, execKind, locked := readCurGFields()
		if role != wantRoleNormal || execKind != wantExecStackless || locked != 0 {
			panic("child normalG debugabi v4 mismatch")
		}
	}()
	<-childDone

	lockedDone := make(chan struct{})
	go func() {
		defer close(lockedDone)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		role, execKind, locked := readCurGFields()
		if role != wantRoleNormal || execKind != wantExecStackless || locked != 1 {
			panic("locked child normalG debugabi v4 mismatch")
		}
	}()
	<-lockedDone

	if startCB(0, VoidCB(foreignCheckCB)) != 0 {
		panic("pthread_create failed")
	}
	joinCB(0)
	if extOK.Load() != 1 {
		panic("foreign extG callback did not verify")
	}
	println("LIVE_RUNTIME_G_DEBUGABI_V4_OK")
}
`,
			offExec, offRole, offLocked,
			0, 1, 2,
			0, 1,
		)

		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/debugabiv4\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", unifiedSchedStressHelperC)
		writeTestFile(t, modDir, "main.go", mainSrc)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:     modDir,
			Output:  filepath.Join(t.TempDir(), "debugabiv4"),
			Opt:     "-O2",
			GC:      "precise",
			Coro:    "stackless",
			LDFlags: ldFlags,
		})
		got := runNativeBinaryBounded(t, binPath, 15*time.Second)
		if !strings.Contains(got, "LIVE_RUNTIME_G_DEBUGABI_V4_OK") {
			t.Fatalf("unexpected output: %q", got)
		}
	})
}
