package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/xgo-dev/llgo/internal/sizereport"
	"github.com/xgo-dev/llgo/target"
)

func emitSizeReport(
	w io.Writer,
	outPath string,
	spec *target.Spec,
	format, level string,
	wasmNames map[uint32]string,
	extraArtifacts []sizereport.Artifact,
) error {
	normFmt, err := sizereport.ValidateFormat(format)
	if err != nil {
		return err
	}
	normLevel, err := sizereport.ValidateLevel(level)
	if err != nil {
		return err
	}

	targetBin := debugWasmModulePath(spec, outPath)
	artifacts := make([]sizereport.Artifact, 0, len(extraArtifacts)+2)
	if info, serr := os.Stat(targetBin); serr == nil && info.Mode().IsRegular() {
		artifacts = append(artifacts, sizereport.Artifact{
			Path:   targetBin,
			Format: sizeArtifactFormat(spec, targetBin),
			Role:   "primary",
			Size:   info.Size(),
		})
	}
	if pclnPath := targetBin + ".pclntab"; pclnPath != targetBin {
		if info, serr := os.Stat(pclnPath); serr == nil && info.Mode().IsRegular() {
			artifacts = append(artifacts, sizereport.Artifact{
				Path:   pclnPath,
				Format: "pclntab",
				Role:   "runtime-symbols",
				Size:   info.Size(),
			})
		}
	}
	artifacts = append(artifacts, extraArtifacts...)

	report, err := sizereport.Analyze(targetBin, sizereport.Options{
		Level:     normLevel,
		WasmNames: wasmNames,
		Artifacts: artifacts,
	})
	if err != nil {
		return fmt.Errorf("size report: %w", err)
	}
	return sizereport.Write(w, report, normFmt)
}

func sizeArtifactFormat(spec *target.Spec, path string) string {
	switch ext := filepath.Ext(path); ext {
	case ".wasm":
		return "wasm"
	case ".bin", ".hex", ".img", ".uf2", ".zip":
		return ext[1:]
	case ".exe":
		return "pe"
	}
	if spec != nil {
		switch {
		case spec.IsWasm():
			return "wasm"
		case spec.IsDarwin():
			return "macho"
		case spec.IsWindows():
			return "pe"
		case spec.IsLinux(), spec.IsBareMetal():
			return "elf"
		}
	}
	return "binary"
}
