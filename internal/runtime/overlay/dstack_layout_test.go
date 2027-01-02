package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

// TestDStackLayoutMatchesRuntimeGo cross-checks internal/runtime/gc/dstack_abi.go
// against the dstackFrame, dstackChunk, g, and rtGAlloc structs in the runtime
// overlay on 64-bit targets so compiler inline hooks never drift from runtime.
func TestDStackLayoutMatchesRuntimeGo(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	var schedSrc, dstackSrc, sudogSrc, leafSrc []byte
	for _, sf := range ps.Sources {
		switch sf.Name {
		case "sched.go":
			schedSrc = sf.Src
		case "dstack.go":
			dstackSrc = sf.Src
		case "chan_sudog.go":
			sudogSrc = sf.Src
		case "chan_sync_time.go":
			leafSrc = sf.Src
		}
	}
	if len(schedSrc) == 0 || len(dstackSrc) == 0 || len(sudogSrc) == 0 || len(leafSrc) == 0 {
		t.Fatalf("missing overlay source(s): sched=%d dstack=%d sudog=%d leaf=%d", len(schedSrc), len(dstackSrc), len(sudogSrc), len(leafSrc))
	}

	fset := token.NewFileSet()
	keepTypes := map[string]bool{
		"shadowFrame": true, "mState": true, "tlsState": true,
		"coroFrameHeader": true, "sudog": true, "leafChanSendFrame": true,
		"gCoroState": true, "gInlineLeaf": true, "g": true,
		"rtGAlloc": true, "dstackFrame": true, "dstackChunk": true,
	}
	var typeDecls []ast.Decl
	// Stub opaque pointer targets referenced by g and rtGAlloc fields.
	for _, stub := range []string{"rtNotInHeap", "rtTimer", "coro", "rtChan", "selectWaitState"} {
		typeDecls = append(typeDecls, &ast.GenDecl{
			Tok: token.TYPE,
			Specs: []ast.Spec{&ast.TypeSpec{
				Name: ast.NewIdent(stub),
				Type: &ast.StructType{Fields: &ast.FieldList{}},
			}},
		})
	}
	// Copy needed constants from sched.go (inlineLeafBufSize).
	parseKeep := func(name string, src []byte) {
		f, perr := parser.ParseFile(fset, name, src, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			if gd.Tok == token.CONST {
				for _, sp := range gd.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, id := range vs.Names {
						if id.Name == "inlineLeafBufSize" {
							typeDecls = append(typeDecls, &ast.GenDecl{Tok: token.CONST, Specs: []ast.Spec{vs}})
						}
					}
				}
			}
			if gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				ts, ok := sp.(*ast.TypeSpec)
				if ok && keepTypes[ts.Name.Name] {
					typeDecls = append(typeDecls, &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}})
				}
			}
		}
	}
	parseKeep("sched.go", schedSrc)
	parseKeep("chan_sudog.go", sudogSrc)
	parseKeep("chan_sync_time.go", leafSrc)
	parseKeep("dstack.go", dstackSrc)

	trimmed := &ast.File{
		Name: ast.NewIdent("runtime"),
		Decls: append([]ast.Decl{
			&ast.GenDecl{Tok: token.IMPORT, Specs: []ast.Spec{
				&ast.ImportSpec{Path: &ast.BasicLit{Kind: token.STRING, Value: `"unsafe"`}},
			}},
		}, typeDecls...),
	}
	sizes := &gotypes.StdSizes{WordSize: 8, MaxAlign: 8}
	pkg, err := (&gotypes.Config{
		Sizes:    sizes,
		Importer: mapImporter{"unsafe": gotypes.Unsafe},
	}).Check("runtime", fset, []*ast.File{trimmed}, nil)
	if err != nil {
		t.Fatalf("typecheck dstack/sched types: %v", err)
	}

	checkStruct := func(name string, wantSize int64, want map[string]int64) {
		st := pkg.Scope().Lookup(name).Type().Underlying().(*gotypes.Struct)
		if gotSize := sizes.Sizeof(st); gotSize != wantSize {
			t.Fatalf("%s size = %d, want %d", name, gotSize, wantSize)
		}
		fields := make([]*gotypes.Var, st.NumFields())
		for i := range fields {
			fields[i] = st.Field(i)
		}
		offs := sizes.Offsetsof(fields)
		byName := make(map[string]int64, len(fields))
		for i, f := range fields {
			byName[f.Name()] = offs[i]
		}
		for fname, wantOff := range want {
			gotOff, ok := byName[fname]
			if !ok {
				t.Fatalf("%s missing field %q", name, fname)
			}
			if gotOff != wantOff {
				t.Fatalf("%s.%s offset = %d, want %d", name, fname, gotOff, wantOff)
			}
		}
	}

	checkStruct("dstackFrame", gc.DStackFrameHeaderSize, map[string]int64{
		"prev":      gc.DStackFramePrevOffset,
		"bitmap":    gc.DStackFrameBitmapOffset,
		"nwords":    gc.DStackFrameNWordsOffset,
		"chunkMark": gc.DStackFrameChunkMarkOffset,
		"owner":     gc.DStackFrameOwnerOffset,
	})
	checkStruct("dstackChunk", gc.DStackChunkHeaderSize, map[string]int64{
		"prev":    gc.DStackChunkPrevOffset,
		"next":    gc.DStackChunkNextOffset,
		"base":    gc.DStackChunkBaseOffset,
		"end":     gc.DStackChunkEndOffset,
		"sp":      gc.DStackChunkSPOffset,
		"top":     gc.DStackChunkTopOffset,
		"osBytes": gc.DStackChunkOSBytesOffset,
		"isStd":   gc.DStackChunkIsStdOffset,
	})
	checkStruct("g", 232, map[string]int64{
		"role":   gc.DStackGRoleOffset,
		"isCoro": gc.DStackGIsCoroOffset,
	})
	checkStruct("rtGAlloc", 256, map[string]int64{
		"creatorPC": gc.DStackGAllocCoroSlot,
		"coroOwner": gc.DStackGAllocNormalSlot,
	})
}
