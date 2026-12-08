package build

import (
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/buildenv"
	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/crosscompile"
	"github.com/xgo-dev/llgo/cmd/compiler/lto"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
)

func TestEmbeddedSizePruningConfig(t *testing.T) {
	conf := Config{Target: "esp32c3-flash", BuildMode: BuildModeExe, Mode: ModeBuild,
		OptLevel: optlevel.Oz, LTO: lto.Full, DeadcodeDrop: true, DisableGoGlobalDCE: true}
	target := crosscompile.Export{ExtraFiles: []string{"targets/device/esp/esp32c3.S"}}
	if got := embeddedSizePruningConfig(&conf, target, cl.Options{}); got != buildenv.Dev {
		t.Fatalf("bundled boot file: pruning = %v", got)
	}
	target.ExtraFiles = append(target.ExtraFiles, "foreign.c")
	if embeddedSizePruningConfig(&conf, target, cl.Options{}) {
		t.Fatal("foreign boot file did not disable pruning")
	}
}

func TestEmbeddedConsoleProfile(t *testing.T) {
	conf := Config{Target: "esp32c3-flash", OptLevel: optlevel.Oz, LTO: lto.Full}
	target := crosscompile.Export{Libc: "newlib-esp32"}
	if !embeddedConsoleProfile(&conf, target) {
		t.Fatal("ESP32-C3 size profile did not enable the console writer")
	}
	conf.Tags = "llgo.baremetal.cstdio"
	if embeddedConsoleProfile(&conf, target) {
		t.Fatal("C stdio profile enabled the direct console writer")
	}
	conf.Tags = ""
	conf.LTO = lto.Thin
	if embeddedConsoleProfile(&conf, target) {
		t.Fatal("Thin LTO enabled the direct console writer")
	}
}
