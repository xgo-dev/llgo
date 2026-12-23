package llvm

import (
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// LLVM 22 canonical target data layouts verified against upstream LLVM 22.
const (
	dlDarwinARM64  = "e-m:o-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-n32:64-S128-Fn32"
	dlDarwinAMD64  = "e-m:o-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-f80:128-n8:16:32:64-S128"
	dlLinuxAMD64   = "e-m:e-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-f80:128-n8:16:32:64-S128"
	dlLinuxARM64   = "e-m:e-p270:32:32-p271:32:32-p272:64:64-i8:8:32-i16:16:32-i64:64-i128:128-n32:64-S128-Fn32"
	dlLinux386     = "e-m:e-p:32:32-p270:32:32-p271:32:32-p272:64:64-i128:128-f64:32:64-f80:32-n8:16:32-S128"
	dlLinuxARM     = "e-m:e-p:32:32-Fi8-i64:64-v128:64:128-a:0:32-n32-S64"
	dlLinuxRISCV64 = "e-m:e-p:64:64-i64:64-i128:128-n32:64-S128"
	dlWindowsAMD64 = "e-m:w-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-f80:128-n8:16:32:64-S128"
	dlWindowsARM64 = "e-m:w-p270:32:32-p271:32:32-p272:64:64-p:64:64-i32:32-i64:64-i128:128-n32:64-S128-Fn32"
	dlWindows386   = "e-m:x-p:32:32-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-f80:128-n8:16:32-a:0:32-S32"
	dlWasm32       = "e-m:e-p:32:32-p10:8:8-p20:8:8-i64:64-i128:128-n32:64-S128-ni:1:10:20"
	dlWasm32Emsc   = "e-m:e-p:32:32-p10:8:8-p20:8:8-i64:64-i128:128-f128:64-n32:64-S128-ni:1:10:20"
	dlWasm64       = "e-m:e-p:64:64-p10:8:8-p20:8:8-i64:64-i128:128-n32:64-S128-ni:1:10:20"
	dlWasm64Emsc   = "e-m:e-p:64:64-p10:8:8-p20:8:8-i64:64-i128:128-f128:64-n32:64-S128-ni:1:10:20"
	dlThumb        = "e-m:e-p:32:32-Fi8-i64:64-v128:64:128-a:0:32-n32-S64"
	dlRISCV32      = "e-m:e-p:32:32-i64:64-n32-S128"
	dlGenericLE64  = "e-m:e-p:64:64-i64:64-n32:64-S128"
	dlGenericLE32  = "e-m:e-p:32:32-i64:64-n32-S128"
)

type resolvedTarget struct {
	triple             string
	dataLayout         string
	addrSize           int64
	addrIntType        string // "i64" or "i32"
	isMachO            bool
	isELF              bool
	isCOFF             bool
	isWasm             bool
	isBigEndian        bool
	defaultPersonality string
	cpu                string
	features           string
	relocModel         string
	codeModel          string
}

func resolveTarget(spec *target.Spec, addrSize int64) (resolvedTarget, error) {
	if addrSize != 4 && addrSize != 8 {
		return resolvedTarget{}, fmt.Errorf("llvm: unsupported CGU AddrSize %d", addrSize)
	}
	if spec != nil && spec.PtrSize() != 0 && spec.PtrSize() != addrSize {
		return resolvedTarget{}, fmt.Errorf("llvm: target PtrSize %d disagrees with CGU AddrSize %d", spec.PtrSize(), addrSize)
	}

	triple, err := resolveTriple(spec, addrSize)
	if err != nil {
		return resolvedTarget{}, err
	}
	if err := validateTargetTriple(triple); err != nil {
		return resolvedTarget{}, err
	}

	rt := resolvedTarget{
		triple:      triple,
		addrSize:    addrSize,
		addrIntType: "i64",
	}
	if addrSize == 4 {
		rt.addrIntType = "i32"
	}

	if spec != nil {
		rt.cpu = spec.CPU
		rt.features = spec.Features
		rt.relocModel = spec.RelocationModel
		rt.codeModel = spec.CodeModel
	}

	rt.dataLayout = resolveDataLayout(triple, addrSize)

	lt := strings.ToLower(triple)
	switch {
	case strings.Contains(lt, "darwin") || strings.Contains(lt, "macosx") || strings.Contains(lt, "ios"):
		rt.isMachO = true
	case strings.Contains(lt, "windows") || strings.Contains(lt, "win32") || strings.Contains(lt, "mingw"):
		rt.isCOFF = true
	case strings.HasPrefix(lt, "wasm"):
		rt.isWasm = true
		rt.isELF = false
	default:
		rt.isELF = true
	}

	rt.isBigEndian = strings.HasPrefix(rt.dataLayout, "E-")
	if rt.isCOFF && strings.Contains(lt, "msvc") {
		rt.defaultPersonality = "__C_specific_handler"
	} else {
		rt.defaultPersonality = "__gxx_personality_v0"
	}

	return rt, nil
}

func resolveTriple(spec *target.Spec, addrSize int64) (string, error) {
	if spec != nil && strings.TrimSpace(spec.Triple) != "" {
		return strings.TrimSpace(spec.Triple), nil
	}

	var goos, goarch, wasmProfile, wasmProvider string
	var buildTags []string
	if spec != nil {
		goos = strings.ToLower(strings.TrimSpace(spec.GOOS))
		goarch = strings.ToLower(strings.TrimSpace(spec.GOARCH))
		wasmProfile = strings.ToLower(strings.TrimSpace(spec.WasmProfile))
		wasmProvider = strings.ToLower(strings.TrimSpace(spec.WasmProvider))
		buildTags = spec.BuildTags
	}

	if goos == "" && goarch == "" {
		hostPtr := int64(^uintptr(0)>>63)*4 + 4
		if hostPtr == addrSize {
			goos = runtime.GOOS
			goarch = runtime.GOARCH
		} else if addrSize == 4 {
			return "i386-unknown-linux-gnu", nil
		} else {
			return "x86_64-unknown-linux-gnu", nil
		}
	}

	isWasm64 := addrSize == 8 ||
		wasmProfile == "j64" || wasmProfile == "w64" ||
		slices.Contains(buildTags, "llgo.wasm.emscripten.memory64")

	switch goos {
	case "darwin":
		switch goarch {
		case "arm64":
			return "arm64-apple-darwin", nil
		case "amd64":
			return "x86_64-apple-darwin", nil
		}
	case "linux":
		switch goarch {
		case "amd64":
			return "x86_64-unknown-linux-gnu", nil
		case "arm64":
			return "aarch64-unknown-linux-gnu", nil
		case "386":
			return "i386-unknown-linux-gnu", nil
		case "arm":
			return "armv7-unknown-linux-gnueabihf", nil
		case "riscv64":
			return "riscv64-unknown-linux-gnu", nil
		}
	case "windows":
		switch goarch {
		case "amd64":
			return "x86_64-pc-windows-msvc", nil
		case "arm64":
			return "aarch64-pc-windows-msvc", nil
		case "386":
			return "i386-pc-windows-msvc", nil
		}
	case "wasip1", "wasi":
		if isWasm64 {
			return "wasm64-unknown-wasip1", nil
		}
		return "wasm32-unknown-wasip1", nil
	case "js":
		isEmsc := wasmProvider == "emscripten" || slices.Contains(buildTags, "llgo.wasm.emscripten")
		if isWasm64 {
			if isEmsc {
				return "wasm64-unknown-emscripten", nil
			}
			return "wasm64-unknown-unknown", nil
		}
		if isEmsc {
			return "wasm32-unknown-emscripten", nil
		}
		return "wasm32-unknown-unknown", nil
	}

	if goarch == "wasm" {
		if isWasm64 {
			return "wasm64-unknown-unknown", nil
		}
		return "wasm32-unknown-unknown", nil
	}

	return "", fmt.Errorf("llvm: cannot derive LLVM triple from GOOS=%q GOARCH=%q", goos, goarch)
}

func resolveDataLayout(triple string, addrSize int64) string {
	lt := strings.ToLower(triple)
	arch, rest, _ := strings.Cut(lt, "-")

	isDarwin := strings.Contains(rest, "darwin") || strings.Contains(rest, "macosx") || strings.Contains(rest, "ios")
	isWindows := strings.Contains(rest, "windows") || strings.Contains(rest, "win32") || strings.Contains(rest, "mingw")
	isEmscripten := strings.Contains(rest, "emscripten")

	switch {
	case arch == "arm64" || arch == "aarch64":
		if isDarwin {
			return dlDarwinARM64
		}
		if isWindows {
			return dlWindowsARM64
		}
		return dlLinuxARM64

	case arch == "x86_64" || arch == "amd64":
		if isDarwin {
			return dlDarwinAMD64
		}
		if isWindows {
			return dlWindowsAMD64
		}
		return dlLinuxAMD64

	case arch == "i386" || arch == "i486" || arch == "i586" || arch == "i686":
		if isWindows {
			return dlWindows386
		}
		return dlLinux386

	case arch == "wasm32":
		if isEmscripten {
			return dlWasm32Emsc
		}
		return dlWasm32

	case arch == "wasm64":
		if isEmscripten {
			return dlWasm64Emsc
		}
		return dlWasm64

	case strings.HasPrefix(arch, "thumb"):
		return dlThumb

	case strings.HasPrefix(arch, "arm"):
		return dlLinuxARM

	case arch == "riscv32":
		return dlRISCV32

	case arch == "riscv64":
		return dlLinuxRISCV64
	}

	if addrSize == 4 {
		return dlGenericLE32
	}
	return dlGenericLE64
}

func validateTargetTriple(triple string) error {
	if triple == "" {
		return fmt.Errorf("llvm: empty target triple")
	}
	for i := 0; i < len(triple); i++ {
		c := triple[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return fmt.Errorf("llvm: invalid character %q in target triple %q", c, triple)
		}
	}
	return nil
}
