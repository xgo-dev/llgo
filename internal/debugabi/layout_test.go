/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package debugabi

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

type stubImporter struct {
	sizes gotypes.Sizes
	cache map[string]*gotypes.Package
	abi   *gotypes.Package
}

func (imp *stubImporter) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if pkg, ok := imp.cache[path]; ok {
		return pkg, nil
	}
	if path == "internal/abi" && imp.abi != nil {
		return imp.abi, nil
	}
	ptrSize := imp.sizes.Sizeof(gotypes.Typ[gotypes.Uintptr])
	var src string
	switch path {
	case "internal/goarch":
		src = fmt.Sprintf("package goarch\nconst PtrSize = %d\nconst BigEndian = false\nconst IsWasm = 0\n", ptrSize)
	case "internal/goexperiment":
		src = "package goexperiment\nconst SwissMap = true\n"
	case "internal/runtime/math":
		src = "package math\nfunc MulUintptr(a, b uintptr) (uintptr, bool) { return a * b, false }\n"
	case "internal/runtime/sys":
		src = "package sys\nfunc TrailingZeros64(x uint64) int { return 0 }\nfunc OnesCount64(x uint64) int { return 0 }\n"
	default:
		return nil, fmt.Errorf("unexpected import %q", path)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "stub.go", src, 0)
	if err != nil {
		return nil, err
	}
	conf := gotypes.Config{Sizes: imp.sizes, Importer: imp}
	pkg, err := conf.Check(path, fset, []*ast.File{f}, nil)
	if err != nil {
		return nil, err
	}
	imp.cache[path] = pkg
	return pkg, nil
}

func loadGOROOTABI(t *testing.T, arch string) (*gotypes.Package, gotypes.Sizes) {
	t.Helper()
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	abiDir := filepath.Join(goroot, "src", "internal", "abi")
	entries, err := os.ReadDir(abiDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", abiDir, err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "type.go" || name == "iface.go" || name == "escape.go" ||
			name == "compiletype.go" || strings.HasPrefix(name, "map") {
			src, err := os.ReadFile(filepath.Join(abiDir, name))
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			f, err := parser.ParseFile(fset, name, src, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			files = append(files, f)
		}
	}
	sizes := gotypes.SizesFor("gc", arch)
	imp := &stubImporter{sizes: sizes, cache: make(map[string]*gotypes.Package)}
	pkg, err := (&gotypes.Config{Sizes: sizes, Importer: imp}).Check("internal/abi", fset, files, nil)
	if err != nil {
		t.Fatalf("typecheck GOROOT internal/abi (%s): %v", arch, err)
	}
	return pkg, sizes
}

func loadGOROOTSwissMapTypes(t *testing.T, abiPkg *gotypes.Package, sizes gotypes.Sizes) *gotypes.Package {
	t.Helper()
	goroot := runtime.GOROOT()
	mapsDir := filepath.Join(goroot, "src", "internal", "runtime", "maps")
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range []string{"map.go", "table.go", "group.go"} {
		src, err := os.ReadFile(filepath.Join(mapsDir, name))
		if err != nil {
			t.Skipf("GOROOT internal/runtime/maps/%s unavailable: %v", name, err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		// Keep only type/const declarations so package checks cleanly without platform-specific helpers.
		trimmed := &ast.File{Name: f.Name, Imports: f.Imports}
		for _, decl := range f.Decls {
			if gd, ok := decl.(*ast.GenDecl); ok && (gd.Tok == token.IMPORT || gd.Tok == token.TYPE) {
				trimmed.Decls = append(trimmed.Decls, gd)
			}
		}
		files = append(files, trimmed)
	}
	// Strip unused imports cleanly via a synthetic minimal declaration set parsed from the struct types.
	imp := &stubImporter{sizes: sizes, cache: make(map[string]*gotypes.Package), abi: abiPkg}
	conf := gotypes.Config{
		Sizes:    sizes,
		Importer: imp,
		Error:    func(error) {},
	}
	pkg, _ := conf.Check("internal/runtime/maps", fset, files, nil)
	if pkg == nil {
		t.Fatal("failed to inspect internal/runtime/maps")
	}
	return pkg
}

func structLayout(t *testing.T, pkg *gotypes.Package, sizes gotypes.Sizes, name string) (int64, map[string]int64) {
	t.Helper()
	obj := pkg.Scope().Lookup(name)
	if obj == nil {
		t.Fatalf("package %s missing type %q", pkg.Path(), name)
	}
	st, ok := obj.Type().Underlying().(*gotypes.Struct)
	if !ok {
		t.Fatalf("%s.%s is not a struct", pkg.Path(), name)
	}
	fields := make([]*gotypes.Var, st.NumFields())
	for i := range fields {
		fields[i] = st.Field(i)
	}
	offs := sizes.Offsetsof(fields)
	out := make(map[string]int64, len(fields))
	for i, f := range fields {
		out[f.Name()] = offs[i]
	}
	return sizes.Sizeof(st), out
}

func assertOffset(t *testing.T, label string, got int, want int64) {
	t.Helper()
	if int64(got) != want {
		t.Errorf("%s = %d, want %d", label, got, want)
	}
}

func TestRuntimeLayoutMatchesGOROOTABIAndSwissMap(t *testing.T) {
	layout, err := DefaultRuntimeLayout()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		arch       string
		rtOffs     map[string]int
		ifaceOffs  map[string]int
		mapOffs    map[string]int
		wantTypeSz int64
		wantMapSz  int64
	}{
		{
			arch:       "amd64",
			rtOffs:     layout.RuntimeType.Offsets64,
			ifaceOffs:  layout.Interface.Offsets64,
			mapOffs:    layout.Map.Offsets64,
			wantTypeSz: ABITypeSize64,
			wantMapSz:  SwissMapSize64,
		},
		{
			arch:       "386",
			rtOffs:     layout.RuntimeType.Offsets32,
			ifaceOffs:  layout.Interface.Offsets32,
			mapOffs:    layout.Map.Offsets32,
			wantTypeSz: ABITypeSize32,
			wantMapSz:  SwissMapSize32,
		},
	} {
		t.Run(tc.arch, func(t *testing.T) {
			abiPkg, sizes := loadGOROOTABI(t, tc.arch)

			typeSz, typeOffs := structLayout(t, abiPkg, sizes, "Type")
			if typeSz != tc.wantTypeSz {
				t.Fatalf("abi.Type size = %d, want %d", typeSz, tc.wantTypeSz)
			}
			assertOffset(t, "runtime_type.size", tc.rtOffs["size"], typeSz)
			assertOffset(t, "runtime_type.size_field", tc.rtOffs["size_field"], typeOffs["Size_"])
			assertOffset(t, "runtime_type.ptr_bytes", tc.rtOffs["ptr_bytes"], typeOffs["PtrBytes"])
			assertOffset(t, "runtime_type.hash", tc.rtOffs["hash"], typeOffs["Hash"])
			assertOffset(t, "runtime_type.tflag", tc.rtOffs["tflag"], typeOffs["TFlag"])
			assertOffset(t, "runtime_type.align", tc.rtOffs["align"], typeOffs["Align_"])
			assertOffset(t, "runtime_type.field_align", tc.rtOffs["field_align"], typeOffs["FieldAlign_"])
			assertOffset(t, "runtime_type.kind", tc.rtOffs["kind"], typeOffs["Kind_"])
			assertOffset(t, "runtime_type.equal", tc.rtOffs["equal"], typeOffs["Equal"])
			assertOffset(t, "runtime_type.gc_data", tc.rtOffs["gc_data"], typeOffs["GCData"])
			assertOffset(t, "runtime_type.str", tc.rtOffs["str"], typeOffs["Str"])
			assertOffset(t, "runtime_type.ptr_to_this", tc.rtOffs["ptr_to_this"], typeOffs["PtrToThis"])

			_, itabOffs := structLayout(t, abiPkg, sizes, "ITab")
			assertOffset(t, "interface.itab_inter", tc.ifaceOffs["itab_inter"], itabOffs["Inter"])
			assertOffset(t, "interface.itab_type", tc.ifaceOffs["itab_type"], itabOffs["Type"])
			assertOffset(t, "interface.itab_hash", tc.ifaceOffs["itab_hash"], itabOffs["Hash"])
			assertOffset(t, "interface.itab_fun", tc.ifaceOffs["itab_fun"], itabOffs["Fun"])

			mapsPkg := loadGOROOTSwissMapTypes(t, abiPkg, sizes)
			mapSz, mOffs := structLayout(t, mapsPkg, sizes, "Map")
			if mapSz != tc.wantMapSz {
				t.Fatalf("maps.Map size = %d, want %d", mapSz, tc.wantMapSz)
			}
			assertOffset(t, "map.map_size", tc.mapOffs["map_size"], mapSz)
			assertOffset(t, "map.used", tc.mapOffs["used"], mOffs["used"])
			assertOffset(t, "map.seed", tc.mapOffs["seed"], mOffs["seed"])
			assertOffset(t, "map.dir_ptr", tc.mapOffs["dir_ptr"], mOffs["dirPtr"])
			assertOffset(t, "map.dir_len", tc.mapOffs["dir_len"], mOffs["dirLen"])
			assertOffset(t, "map.global_depth", tc.mapOffs["global_depth"], mOffs["globalDepth"])
			assertOffset(t, "map.global_shift", tc.mapOffs["global_shift"], mOffs["globalShift"])
			assertOffset(t, "map.writing", tc.mapOffs["writing"], mOffs["writing"])
			assertOffset(t, "map.tombstone_possible", tc.mapOffs["tombstone_possible"], mOffs["tombstonePossible"])
			assertOffset(t, "map.clear_seq", tc.mapOffs["clear_seq"], mOffs["clearSeq"])

			tblSz, tblOffs := structLayout(t, mapsPkg, sizes, "table")
			_, grpOffs := structLayout(t, mapsPkg, sizes, "groupsReference")
			assertOffset(t, "map.table_size", tc.mapOffs["table_size"], tblSz)
			assertOffset(t, "map.table_used", tc.mapOffs["table_used"], tblOffs["used"])
			assertOffset(t, "map.table_capacity", tc.mapOffs["table_capacity"], tblOffs["capacity"])
			assertOffset(t, "map.table_growth_left", tc.mapOffs["table_growth_left"], tblOffs["growthLeft"])
			assertOffset(t, "map.table_local_depth", tc.mapOffs["table_local_depth"], tblOffs["localDepth"])
			assertOffset(t, "map.table_index", tc.mapOffs["table_index"], tblOffs["index"])
			assertOffset(t, "map.table_groups_data", tc.mapOffs["table_groups_data"], tblOffs["groups"]+grpOffs["data"])
			assertOffset(t, "map.table_groups_length_mask", tc.mapOffs["table_groups_length_mask"], tblOffs["groups"]+grpOffs["lengthMask"])
		})
	}
}

func TestRuntimeLayoutMatchesDevOverlayStructs(t *testing.T) {
	layout, err := DefaultRuntimeLayout()
	if err != nil {
		t.Fatal(err)
	}

	rtDir := filepath.Join("..", "runtime", "overlay", "_files", "runtime")
	neededFiles := []string{"sched.go", "chan_sudog.go", "chan_sync_time.go", "atomic.go", "sched_pool.go", "iface.go", "iface_dynamic.go"}
	fset := token.NewFileSet()
	var files []*ast.File
	hasGlobal := make(map[string]bool)
	for _, name := range neededFiles {
		src, err := os.ReadFile(filepath.Join(rtDir, name))
		if err != nil {
			t.Fatalf("read runtime overlay %s: %v", name, err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		trimmed := &ast.File{Name: f.Name}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			switch gd.Tok {
			case token.IMPORT, token.TYPE, token.CONST:
				trimmed.Decls = append(trimmed.Decls, gd)
			case token.VAR:
				for _, spec := range gd.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						for _, id := range vs.Names {
							hasGlobal[id.Name] = true
						}
					}
				}
			}
		}
		files = append(files, trimmed)
	}

	// Verify the exact runtime globals referenced by the goroutine and RTTI schema exist.
	for _, sym := range []string{
		"rtSched", "rtAllGPtr", "rtAllGLen", "rtAllGBoot",
		"reflectOffPtrs", "reflectOffNext",
	} {
		if !hasGlobal[sym] {
			t.Errorf("runtime overlay missing expected global %q", sym)
		}
	}

	// Add minimal stubs for opaque pointer-only types referenced by g/sudog.
	stubFile, err := parser.ParseFile(fset, "stubs.go", "package runtime\ntype rtNotInHeap struct{}\ntype selectWaitState struct{}\ntype rtTimer struct{}\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, stubFile)

	for _, tc := range []struct {
		arch     string
		chanOffs map[string]int
		gOffs    map[string]int
	}{
		{arch: "amd64", chanOffs: layout.Channel.Offsets64, gOffs: layout.Goroutine.Offsets64},
		{arch: "386", chanOffs: layout.Channel.Offsets32, gOffs: layout.Goroutine.Offsets32},
	} {
		t.Run(tc.arch, func(t *testing.T) {
			sizes := gotypes.SizesFor("gc", tc.arch)
			conf := gotypes.Config{
				Sizes:    sizes,
				Importer: &stubImporter{sizes: sizes, cache: make(map[string]*gotypes.Package)},
				Error:    func(error) {},
			}
			pkg, _ := conf.Check("runtime", fset, files, nil)
			if pkg == nil {
				t.Fatal("failed to typecheck runtime overlay struct declarations")
			}

			// Verify runtime.g layout (232B on 64-bit, 164B on 32-bit), including embedded g.coro.
			gSz, gOffs := structLayout(t, pkg, sizes, "g")
			_, coroOffs := structLayout(t, pkg, sizes, "gCoroState")
			assertOffset(t, "goroutine.g_size", tc.gOffs["g_size"], gSz)
			assertOffset(t, "g.coro.rootFrame", tc.gOffs["root_frame"], gOffs["coro"]+coroOffs["rootFrame"])
			assertOffset(t, "g.coro.activeFrame", tc.gOffs["active_frame"], gOffs["coro"]+coroOffs["activeFrame"])
			for schemaKey, fieldName := range map[string]string{
				"gc_frame":       "gcFrame",
				"m":              "m",
				"goid":           "goid",
				"fn":             "fn",
				"sched_next":     "schedNext",
				"prof_labels":    "profLabels",
				"exec_kind":      "execKind",
				"park_state":     "parkState",
				"locked_parked":  "lockedParked",
				"m_park_futex":   "mParkFutex",
				"flags":          "flags",
				"allg_idx":       "allGIdx",
				"locked_count":   "lockedCount",
				"status":         "status",
				"wait_reason":    "waitReason",
				"role":           "role",
				"is_func_val":    "isFuncVal",
				"is_coro":        "isCoro",
				"panic_on_fault": "panicOnFault",
				"inline_wait":    "inlineWait",
				"inline_leaf":    "inlineLeaf",
				"timer":          "timer",
			} {
				assertOffset(t, "g."+fieldName, tc.gOffs[schemaKey], gOffs[fieldName])
			}

			// Verify runtime.schedState, runtime.mState, runtime.coroFrameHeader.
			_, schedOffs := structLayout(t, pkg, sizes, "schedState")
			assertOffset(t, "schedState.mainG", tc.gOffs["sched_main_g"], schedOffs["mainG"])
			assertOffset(t, "schedState.mainInited", tc.gOffs["sched_main_inited"], schedOffs["mainInited"])

			_, mOffs := structLayout(t, pkg, sizes, "mState")
			assertOffset(t, "mState.cState", tc.gOffs["m_cstate"], mOffs["cState"])
			assertOffset(t, "mState.id", tc.gOffs["m_id"], mOffs["id"])

			hdrSz, hdrOffs := structLayout(t, pkg, sizes, "coroFrameHeader")
			assertOffset(t, "coroFrameHeader.size", tc.gOffs["coro_hdr_size"], hdrSz)
			assertOffset(t, "coroFrameHeader.child", tc.gOffs["coro_child"], hdrOffs["child"])
			assertOffset(t, "coroFrameHeader.resume", tc.gOffs["coro_resume"], hdrOffs["resume"])
			assertOffset(t, "coroFrameHeader.state", tc.gOffs["coro_state"], hdrOffs["state"])
			assertOffset(t, "coroFrameHeader.flags", tc.gOffs["coro_flags"], hdrOffs["flags"])

			// Verify runtime.rtChan layout (88B on 64-bit, 52B on 32-bit).
			chSz, chOffs := structLayout(t, pkg, sizes, "rtChan")
			assertOffset(t, "rtChan.size", tc.chanOffs["size"], chSz)
			for schemaKey, fieldName := range map[string]string{
				"lock":         "lock",
				"qcount":       "qcount",
				"buf":          "buf",
				"elem_size":    "elemSize",
				"cap":          "cap",
				"send_idx":     "sendIdx",
				"recv_idx":     "recvIdx",
				"closed":       "closed",
				"elem_has_ptr": "elemHasPtr",
				"closed_flag":  "closedFlag",
				"recvq":        "recvq",
				"sendq":        "sendq",
			} {
				assertOffset(t, "rtChan."+fieldName, tc.chanOffs[schemaKey], chOffs[fieldName])
			}

			// Verify goroutine status and waitReason constants match runtime/sched.go.
			checkConst := func(name string, want uint8) {
				obj := pkg.Scope().Lookup(name)
				c, ok := obj.(*gotypes.Const)
				if !ok {
					t.Errorf("runtime missing const %q", name)
					return
				}
				v, ok := constant.Uint64Val(c.Val())
				if !ok || uint8(v) != want {
					t.Errorf("runtime.%s = %v, want %d", name, c.Val(), want)
				}
			}
			checkConst("gIdle", GStatusIdle)
			checkConst("gRunnable", GStatusRunnable)
			checkConst("gRunning", GStatusRunning)
			checkConst("gWaiting", GStatusWaiting)
			checkConst("gDead", GStatusDead)
			for code, label := range map[uint8]string{
				GStatusIdle:     "idle",
				GStatusRunnable: "runnable",
				GStatusRunning:  "running",
				GStatusWaiting:  "waiting",
				GStatusDead:     "dead",
			} {
				if got := layout.Goroutine.StatusNames[strconv.Itoa(int(code))]; got != label {
					t.Errorf("status_names[%d] = %q, want %q", code, got, label)
				}
			}
			checkConst("waitReasonZero", WaitReasonZero)
			checkConst("waitReasonChanSend", WaitReasonChanSend)
			checkConst("waitReasonChanRecv", WaitReasonChanRecv)
			checkConst("waitReasonSelect", WaitReasonSelect)
			checkConst("waitReasonSleep", WaitReasonSleep)
			checkConst("waitReasonSema", WaitReasonSema)
			checkConst("waitReasonNotifyList", WaitReasonNotifyList)
			checkConst("waitReasonNetpoll", WaitReasonNetpoll)
			checkConst("waitReasonCoroutine", WaitReasonCoroutine)
			checkConst("waitReasonGosched", WaitReasonGosched)
			// Verify debugabi layout v4 g.role and g.execKind constants & names.
			checkConst("gRoleNormal", GRoleNormal)
			checkConst("gRoleMain", GRoleMain)
			checkConst("gRoleForeignExt", GRoleForeignExt)
			checkConst("gExecDirectThread", uint8(GExecDirectThread))
			checkConst("gExecStackless", uint8(GExecStackless))
			checkConst("gExecStackful", uint8(GExecStackful))
			for code, label := range map[uint8]string{
				GRoleNormal:     "normal",
				GRoleMain:       "main",
				GRoleForeignExt: "foreign",
			} {
				if got := layout.Goroutine.RoleNames[strconv.Itoa(int(code))]; got != label {
					t.Errorf("role_names[%d] = %q, want %q", code, got, label)
				}
			}
			for code, label := range map[uint32]string{
				GExecDirectThread: "direct",
				GExecStackless:    "stackless",
				GExecStackful:     "stackful",
			} {
				if got := layout.Goroutine.ExecKindNames[strconv.Itoa(int(code))]; got != label {
					t.Errorf("exec_kind_names[%d] = %q, want %q", code, got, label)
				}
			}

			// Verify v4 byte decoding across all 5 goroutine kinds
			// (normalG, stackless mainG, direct mainG, locked normalG, foreignExtG).
			type decodedG struct {
				name           string
				role           uint8
				execKind       uint32
				lockedCount    uint16
				wantIsMain     bool
				wantStackless  bool
				wantDirectPark bool
			}
			for _, gCase := range []decodedG{
				{"normalG", GRoleNormal, GExecStackless, 0, false, true, false},
				{"mainG_stackless", GRoleMain, GExecStackless, 0, true, true, false},
				{"mainG_direct", GRoleMain, GExecDirectThread, 0, true, false, true},
				{"locked_normalG", GRoleNormal, GExecStackless, 1, false, true, true},
				{"foreignExtG", GRoleForeignExt, GExecDirectThread, 0, false, false, true},
			} {
				raw := make([]byte, tc.gOffs["g_size"])
				raw[tc.gOffs["role"]] = gCase.role
				offExec := tc.gOffs["exec_kind"]
				raw[offExec] = byte(gCase.execKind)
				raw[offExec+1] = byte(gCase.execKind >> 8)
				raw[offExec+2] = byte(gCase.execKind >> 16)
				raw[offExec+3] = byte(gCase.execKind >> 24)
				offLock := tc.gOffs["locked_count"]
				raw[offLock] = byte(gCase.lockedCount)
				raw[offLock+1] = byte(gCase.lockedCount >> 8)

				gotIsMain := raw[tc.gOffs["role"]] == GRoleMain
				gotExec := uint32(raw[offExec]) | uint32(raw[offExec+1])<<8 | uint32(raw[offExec+2])<<16 | uint32(raw[offExec+3])<<24
				gotStackless := gotExec == GExecStackless
				gotLock := uint16(raw[offLock]) | uint16(raw[offLock+1])<<8
				gotDirectPark := gotLock > 0 || gotExec != GExecStackless
				if gotIsMain != gCase.wantIsMain || gotStackless != gCase.wantStackless || gotDirectPark != gCase.wantDirectPark {
					t.Errorf("%s: decoded (isMain=%v stackless=%v directPark=%v), want (%v %v %v)",
						gCase.name, gotIsMain, gotStackless, gotDirectPark,
						gCase.wantIsMain, gCase.wantStackless, gCase.wantDirectPark)
				}
			}
		})
	}
}
