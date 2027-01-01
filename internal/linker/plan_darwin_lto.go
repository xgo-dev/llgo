package linker

import (
	"cmp"
	"strings"

	"github.com/xgo-dev/llgo/toolchain"
)

func appendDarwinLTOArgs(args []string, cfg Config, tools toolchain.NativeToolchain, tool, extLD string, directLD bool) ([]string, int, string) {
	if cfg.LTOMode == LTOOff {
		return args, 0, ""
	}
	preserveDarwinDebug := !cfg.StripDebug && (!cfg.Strip || cfg.PreserveDebug)
	ltoObjIdx, ltoObjPrefix := 0, ""
	if directLD {
		if tools.LibLTO != "" && !isDarwinLLDLinker(tool) && !hasDarwinFlag(cfg, "-lto_library") {
			args = append(args, "-lto_library", tools.LibLTO)
		}
		if preserveDarwinDebug && !isDarwinLLDLinker(tool) && !hasDarwinFlag(cfg, "-object_path_lto") {
			args = append(args, "-object_path_lto", cfg.Output+".lto.o")
			ltoObjIdx = len(args)
		}
		if ltoNum := ltoOptLevelNum(cfg.OptLevel); ltoNum != "" {
			if isDarwinLLDLinker(tool) {
				args = append(args, "--lto-O"+ltoNum)
			} else {
				args = append(args, "-mllvm", "-O"+ltoNum)
			}
		}
		if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
			args = append(args, "-cache_path_lto", cfg.LTOCacheDir)
		}
		if cfg.DisableShrinkWrap {
			args = append(args, "-mllvm", "-enable-shrink-wrap=false")
		}
		return args, ltoObjIdx, ltoObjPrefix
	}

	effLinker := cmp.Or(extLD, tools.Linker)
	if tools.LibLTO != "" && !isDarwinLLDLinker(effLinker) && !hasDarwinFlag(cfg, "-lto_library") {
		args = append(args, "-Wl,-lto_library,"+tools.LibLTO)
	}
	if preserveDarwinDebug && !isDarwinLLDLinker(effLinker) && !hasDarwinFlag(cfg, "-object_path_lto") {
		ltoObjPrefix = "-Wl,-object_path_lto,"
		args = append(args, ltoObjPrefix+cfg.Output+".lto.o")
		ltoObjIdx = len(args)
	}
	if ltoNum := ltoOptLevelNum(cfg.OptLevel); ltoNum != "" {
		if isDarwinLLDLinker(effLinker) {
			args = append(args, "-Wl,--lto-O"+ltoNum)
		} else {
			args = append(args, "-Wl,-mllvm,-O"+ltoNum)
		}
	}
	return args, ltoObjIdx, ltoObjPrefix
}

func hasDarwinFlag(cfg Config, name string) bool {
	match := func(tok string) bool {
		return tok == name || strings.HasPrefix(tok, name+"=")
	}
	if cfg.Target != nil && forEachFlagToken(cfg.Target.LDFlags, match) {
		return true
	}
	return forEachFlagToken(cfg.ExtraFlags, match) || forEachFlagToken(cfg.ExtLDFlags, match)
}
