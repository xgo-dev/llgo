package build

import (
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"go/ast"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/buildenv"
	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/lto"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
)

func TestBinaryCodecSupport(t *testing.T) {
	base := Config{Mode: ModeBuild, BuildMode: BuildModeExe, OptLevel: optlevel.Oz,
		DeadcodeDrop: true, DisableGoGlobalDCE: true, LTO: lto.Full}
	for _, tc := range []struct {
		name    string
		thin    bool
		overlay bool
		alias   bool
		want    bool
	}{
		{name: "closed Go inputs", want: buildenv.Dev},
		{name: "Thin LTO", thin: true},
		{name: "source overlay", overlay: true},
		{name: "binary linker alias", alias: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := packages.Config{Mode: packages.LoadAllSyntax, Dir: filepath.Join("testdata", "binary-fixed")}
			initial, err := packages.Load(&cfg, ".")
			if err != nil || len(initial) != 1 || packages.PrintErrors(initial) != 0 {
				t.Fatalf("load binary fixture: %v", err)
			}
			conf := base
			if tc.thin {
				conf.LTO = lto.Thin
			}
			if tc.overlay {
				conf.SourceOverlay = map[string]SourceOverlayFile{"encoding/binary/binary.go": {}}
			}
			if tc.alias {
				initial[0].Syntax[0].Comments = append(initial[0].Syntax[0].Comments, &ast.CommentGroup{
					List: []*ast.Comment{{Text: "//go:linkname nativePacket encoding/binary.Encode"}},
				})
			}
			library := initial[0].Imports["encoding/binary"]
			shortBuffer, err := prepareBinaryCodecSupport(&conf, cl.Options{}, runtime.GOROOT(), library)
			if err != nil {
				t.Fatal(err)
			}
			changed, err := specializeBinaryCodecs(&conf, cl.Options{}, runtime.GOROOT(), library, initial, nil, shortBuffer)
			if err != nil {
				t.Fatal(err)
			}
			if (len(changed) != 0) != tc.want {
				t.Fatalf("rewritten = %d packages, want enabled %v", len(changed), tc.want)
			}
		})
	}
}
