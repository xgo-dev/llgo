package main

import (
	"bytes"
	"debug/macho"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/debugabi"
	"github.com/xgo-dev/llgo/internal/dwarfcompress"
	"github.com/xgo-dev/llgo/internal/sizereport"
	"github.com/xgo-dev/llgo/internal/wasmdebug"
	"github.com/xgo-dev/llgo/internal/wasmpack"
	"github.com/xgo-dev/llgo/target"
)

const generatedDSYMMarker = "llgo-zlib-dwarf-v1\n"

func debugWasmModulePath(spec *target.Spec, output string) string {
	if spec != nil && spec.IsWasm() {
		switch ext := strings.ToLower(filepath.Ext(output)); ext {
		case ".js", ".mjs", ".html":
			return output[:len(output)-len(ext)] + ".wasm"
		}
	}
	return output
}

func dwarfSidecarPath(modulePath string) string {
	return modulePath + ".debug"
}

func dsymBundlePath(output string) string {
	return output + ".dSYM"
}

func dsymMarkerFile(bundle string) string {
	return filepath.Join(bundle, "Contents", "Resources", "llgo-zlib-dwarf")
}

func removeGeneratedDSYM(output string) error {
	bundle := dsymBundlePath(output)
	marker, err := os.ReadFile(dsymMarkerFile(bundle))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(marker) == generatedDSYMMarker {
		return os.RemoveAll(bundle)
	}
	return nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(mode.Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func wasmDebuggerRecordForSpec(spec *target.Spec) debugabi.Record {
	ptrSize := uint8(4)
	if spec != nil && spec.PtrSize() == 8 {
		ptrSize = 8
	}
	return debugabi.NewRecord(ptrSize, debugabi.ByteOrderLittle)
}

func finalizeDebugArtifact(
	outPath string,
	spec *target.Spec,
	cfg build.Config,
	ldSpec build.LDFlagsSpec,
	verbose bool,
	stderr io.Writer,
) ([]sizereport.Artifact, error) {
	if outPath == "" || spec == nil {
		return nil, nil
	}
	effDbg := !build.EffectiveOmitDWARFWithArtifact(spec, cfg.Mode, false, cfg.DebugInfo, ldSpec, cfg.DebugArtifact)
	if spec.IsWasm() {
		return finalizeWasmDebugArtifact(outPath, spec, cfg, verbose, stderr)
	}
	return finalizeNativeDebugArtifact(outPath, spec, cfg, effDbg, verbose, stderr)
}

func finalizeWasmDebugArtifact(
	outPath string,
	spec *target.Spec,
	cfg build.Config,
	verbose bool,
	stderr io.Writer,
) ([]sizereport.Artifact, error) {
	modulePath := debugWasmModulePath(spec, outPath)
	sidecar := dwarfSidecarPath(modulePath)
	defaultDebugWasm := filepath.Join(filepath.Dir(modulePath), wasmpack.DefaultDebugWasmName(modulePath))
	if cfg.DebugArtifact != build.DebugArtifactExternal {
		_ = os.Remove(sidecar)
		if defaultDebugWasm != sidecar {
			_ = os.Remove(defaultDebugWasm)
		}
		if cfg.DebugArtifact != build.DebugArtifactEmbedded {
			return nil, nil
		}
		raw, err := os.ReadFile(modulePath)
		if err != nil {
			return nil, err
		}
		has, err := wasmdebug.HasDWARF(raw)
		if err != nil {
			return nil, fmt.Errorf("read embedded WebAssembly DWARF: %w", err)
		}
		if !has {
			return nil, fmt.Errorf("embedded WebAssembly debug artifact contains no DWARF")
		}
		raw, err = wasmdebug.SetDebuggerRecord(raw, wasmDebuggerRecordForSpec(spec))
		if err != nil {
			return nil, fmt.Errorf("add WebAssembly debugger ABI record: %w", err)
		}
		raw, _, err = wasmdebug.RefreshBuildID(raw)
		if err != nil {
			return nil, fmt.Errorf("add WebAssembly build ID: %w", err)
		}
		info, err := os.Stat(modulePath)
		if err != nil {
			return nil, err
		}
		if err := writeFileAtomic(modulePath, raw, info.Mode()); err != nil {
			return nil, err
		}
		if cfg.PCLNMode == build.PCLNExternal {
			if err := wasmpack.RebindPclntabFile(modulePath+".pclntab", raw); err != nil {
				return nil, fmt.Errorf("rebind WebAssembly pclntab fingerprint: %w", err)
			}
		}
		return nil, nil
	}

	raw, err := os.ReadFile(modulePath)
	if err != nil {
		return nil, err
	}
	hasDWARF, err := wasmdebug.HasDWARF(raw)
	if err != nil {
		return nil, fmt.Errorf("read WebAssembly DWARF state: %w", err)
	}
	extRef, hasExtRef, err := wasmdebug.ExternalURL(raw)
	if err != nil {
		return nil, fmt.Errorf("read WebAssembly external_debug_info: %w", err)
	}

	symbolsRaw := raw
	if !hasDWARF && hasExtRef {
		decodedRef, uerr := url.PathUnescape(extRef)
		if uerr != nil || decodedRef == "" || !filepath.IsLocal(filepath.FromSlash(decodedRef)) {
			return nil, fmt.Errorf("invalid existing external WebAssembly DWARF URL %q", extRef)
		}
		sidecar = filepath.Join(filepath.Dir(modulePath), filepath.FromSlash(decodedRef))
		symbolsRaw, err = os.ReadFile(sidecar)
		if err != nil {
			return nil, fmt.Errorf("read existing external WebAssembly DWARF %q: %w", sidecar, err)
		}
	} else {
		extRef = url.PathEscape(filepath.Base(sidecar))
	}

	symbolsRaw, err = wasmdebug.SetDebuggerRecord(symbolsRaw, wasmDebuggerRecordForSpec(spec))
	if err != nil {
		return nil, fmt.Errorf("add WebAssembly debugger ABI record: %w", err)
	}
	symbolsRaw, _, err = wasmdebug.RefreshBuildID(symbolsRaw)
	if err != nil {
		return nil, fmt.Errorf("add WebAssembly build ID: %w", err)
	}
	mainMod, err := wasmdebug.Externalize(symbolsRaw, extRef)
	if err != nil {
		return nil, fmt.Errorf("externalize WebAssembly DWARF: %w", err)
	}
	info, err := os.Stat(modulePath)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(sidecar, symbolsRaw, info.Mode()); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(modulePath, mainMod, info.Mode()); err != nil {
		_ = os.Remove(sidecar)
		return nil, err
	}
	if cfg.PCLNMode == build.PCLNExternal {
		if err := wasmpack.RebindPclntabFile(modulePath+".pclntab", mainMod); err != nil {
			return nil, fmt.Errorf("rebind WebAssembly pclntab fingerprint: %w", err)
		}
	}
	if verbose && stderr != nil {
		fmt.Fprintf(stderr, "llgo: external DWARF: %d bytes -> %s\n", len(symbolsRaw), sidecar)
	}
	return []sizereport.Artifact{{
		Path:   sidecar,
		Format: "wasm-dwarf",
		Role:   "debug",
		Size:   int64(len(symbolsRaw)),
	}}, nil
}

func finalizeNativeDebugArtifact(
	outPath string,
	spec *target.Spec,
	cfg build.Config,
	effDbg bool,
	verbose bool,
	stderr io.Writer,
) ([]sizereport.Artifact, error) {
	if cfg.Mode == build.ModeCArchive {
		return nil, nil
	}
	wantCompress := false
	if effDbg {
		if cfg.CompressDWARFSet {
			wantCompress = cfg.CompressDWARF
		} else if spec.IsLinux() && !spec.IsBareMetal() {
			wantCompress = true
		}
	}
	if !wantCompress {
		if spec.IsDarwin() {
			if err := removeGeneratedDSYM(outPath); err != nil {
				return nil, err
			}
		}
		if cfg.DebugArtifact == build.DebugArtifactExternal && effDbg && spec.IsDarwin() {
			return generateDarwinDSYM(outPath, false, verbose, stderr)
		}
		return nil, nil
	}

	switch {
	case spec.IsLinux():
		if err := compressArtifactDWARF(outPath); err != nil {
			return nil, err
		}
		return nil, nil
	case spec.IsWindows():
		if err := compressArtifactDWARF(outPath); err != nil {
			return nil, err
		}
		return nil, nil
	case spec.IsDarwin():
		return generateDarwinDSYM(outPath, true, verbose, stderr)
	default:
		return nil, nil
	}
}

func compressArtifactDWARF(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	compressed, err := dwarfcompress.Compress(raw)
	if err != nil {
		return fmt.Errorf("compress DWARF in %s: %w", path, err)
	}
	if bytes.Equal(raw, compressed) {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, compressed, st.Mode())
}

func generateDarwinDSYM(outPath string, compress bool, verbose bool, stderr io.Writer) ([]sizereport.Artifact, error) {
	dsymutil, err := exec.LookPath("dsymutil")
	if err != nil {
		return nil, fmt.Errorf("dsymutil not found on PATH for Mach-O dSYM generation: %w", err)
	}
	dir := filepath.Dir(outPath)
	base := filepath.Base(outPath)
	tmpDir, err := os.MkdirTemp(dir, "."+base+".dsym-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	tmpBundle := filepath.Join(tmpDir, base+".dSYM")
	inputArg := outPath
	if strings.HasPrefix(inputArg, "-") {
		inputArg = "." + string(filepath.Separator) + inputArg
	}
	cmd := exec.Command(dsymutil, inputArg, "-o", tmpBundle)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("generate dSYM via dsymutil: %w: %s", err, strings.TrimSpace(string(out)))
	}
	dwarfPath := filepath.Join(tmpBundle, "Contents", "Resources", "DWARF", base)
	if f, err := macho.Open(dwarfPath); err == nil {
		_, derr := f.DWARF()
		_ = f.Close()
		if derr != nil {
			return nil, fmt.Errorf("generated dSYM has no usable DWARF: %w", derr)
		}
	} else {
		return nil, fmt.Errorf("open generated dSYM %s: %w", dwarfPath, err)
	}
	if compress {
		if err := compressArtifactDWARF(dwarfPath); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dsymMarkerFile(tmpBundle), []byte(generatedDSYMMarker), 0o644); err != nil {
			return nil, err
		}
	}
	destBundle := dsymBundlePath(outPath)
	_ = os.RemoveAll(destBundle)
	if err := os.Rename(tmpBundle, destBundle); err != nil {
		return nil, fmt.Errorf("publish dSYM bundle %s: %w", destBundle, err)
	}
	finalDwarf := filepath.Join(destBundle, "Contents", "Resources", "DWARF", base)
	var size int64
	if st, serr := os.Stat(finalDwarf); serr == nil {
		size = st.Size()
	}
	if verbose && stderr != nil {
		fmt.Fprintf(stderr, "llgo: dSYM artifact: %d bytes -> %s\n", size, destBundle)
	}
	return []sizereport.Artifact{{
		Path:   finalDwarf,
		Format: "dsym",
		Role:   "debug",
		Size:   size,
	}}, nil
}
