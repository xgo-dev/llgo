// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package dwarfcompress

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func lookupTool(name string) (string, bool) {
	candidates := []string{name}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		candidates = append(candidates, name+".exe")
	}
	for _, dir := range []string{os.Getenv("LLGO_TEST_LLD_DIR"), filepath.Dir(os.Getenv("LLVM_CONFIG"))} {
		if dir != "" && dir != "." {
			for _, cand := range candidates {
				path := filepath.Join(dir, cand)
				if _, err := os.Stat(path); err == nil {
					return path, true
				}
			}
		}
	}
	if path, err := exec.LookPath(name); err == nil {
		return path, true
	}
	return "", false
}

func nativeTool(t *testing.T, name string) string {
	t.Helper()
	path, ok := lookupTool(name)
	if !ok {
		t.Skipf("%s is not installed", name)
	}
	return path
}

func runTool(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %q: %v\n%s", name, args, err, out)
	}
	return string(out)
}

func TestNativeToolchainArtifacts(t *testing.T) {
	clang := nativeTool(t, "clang")
	for _, target := range []struct{ name, kind, triple, machine string }{
		{"ELF-amd64", "elf", "x86_64-unknown-linux-gnu", "x86_64"},
		{"ELF-arm64", "elf", "aarch64-unknown-linux-gnu", "aarch64"},
		{"ELF-386", "elf", "i686-unknown-linux-gnu", "i386"},
		{"PE-amd64", "pe", "x86_64-pc-windows-msvc", "x64"},
		{"PE-386", "pe", "i686-pc-windows-msvc", "x86"},
		{"PE-arm64", "pe", "aarch64-pc-windows-msvc", "arm64"},
		{"MachO-amd64", "macho", "x86_64-apple-macos11", "x86_64"},
		{"MachO-arm64", "macho", "arm64-apple-macos11", "arm64"},
	} {
		t.Run(target.name, func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(dir, "probe.c")
			var text strings.Builder
			for i := range 3000 {
				fmt.Fprintf(&text, "struct unique_type_%d { int x; long y; }; struct unique_type_%d global_%d;\n", i, i, i)
			}
			text.WriteString("int main(void) { return global_0.x; }\n")
			if err := os.WriteFile(source, []byte(text.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			object, image := filepath.Join(dir, "probe.o"), filepath.Join(dir, "probe")
			runTool(t, clang, "-target", target.triple, "-gdwarf-4", "-fno-stack-protector", "-c", source, "-o", object)
			switch target.kind {
			case "elf":
				runTool(t, nativeTool(t, "ld.lld"), "-e", "main", "-o", image, object)
			case "pe":
				runTool(t, nativeTool(t, "lld-link"), "/entry:main", "/machine:"+target.machine, "/subsystem:console", "/nodefaultlib", "/debug:dwarf", "/opt:noref", "/out:"+image, object)
			case "macho":
				runTool(t, nativeTool(t, "ld64.lld"), "-arch", target.machine, "-platform_version", "macos", "11.0", "11.0", "-e", "_main", "-o", image, object)
				dsym := filepath.Join(dir, "probe.dwarf")
				runTool(t, nativeTool(t, "dsymutil"), "-f", "-o", dsym, image)
				image = dsym
			}
			raw, err := os.ReadFile(image)
			if err != nil {
				t.Fatal(err)
			}
			out, err := Compress(raw)
			if err != nil {
				t.Fatal(err)
			}
			if len(out) >= len(raw) {
				t.Fatalf("native artifact did not shrink: %d -> %d", len(raw), len(out))
			}
			t.Logf("%d -> %d bytes", len(raw), len(out))

			compressedPath := filepath.Join(dir, "probe.compressed")
			if err := os.WriteFile(compressedPath, out, 0o600); err != nil {
				t.Fatal(err)
			}
			// llvm-dwarfdump supports ELF SHF_COMPRESSED and PE GNU .zdebug_*,
			// whereas Mach-O GNU __zdebug_* is verified via Go debug/macho + otool.
			if target.kind != "macho" {
				if dwarfdump, ok := lookupTool("llvm-dwarfdump"); ok {
					runTool(t, dwarfdump, "--verify", compressedPath)
				}
			}

			switch target.kind {
			case "elf":
				a, err := elf.NewFile(bytes.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				b, err := elf.NewFile(bytes.NewReader(out))
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(dwarfEntries(t, a), dwarfEntries(t, b)) {
					t.Fatal("native ELF DWARF changed")
				}
				if sec := b.Section(".debug_info"); sec == nil || sec.Flags&elf.SHF_COMPRESSED == 0 {
					t.Fatal("native ELF .debug_info not marked SHF_COMPRESSED")
				}
				for _, reader := range []string{"llvm-readelf", "readelf"} {
					if tool, ok := lookupTool(reader); ok {
						secOut := runTool(t, tool, "-S", compressedPath)
						if !strings.Contains(secOut, ".debug_info") {
							t.Fatalf("%s did not list .debug_info:\n%s", reader, secOut)
						}
						break
					}
				}
			case "pe":
				a, err := pe.NewFile(bytes.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				b, err := pe.NewFile(bytes.NewReader(out))
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(dwarfEntries(t, a), dwarfEntries(t, b)) {
					t.Fatal("native PE DWARF changed")
				}
				if runtime.GOOS == "windows" && (target.name == "PE-"+runtime.GOARCH || runtime.GOARCH == "amd64" && target.name == "PE-386") {
					for name, data := range map[string][]byte{"original": raw, "compressed": out} {
						executable := filepath.Join(dir, name+".exe")
						if err := os.WriteFile(executable, data, 0o755); err != nil {
							t.Fatal(err)
						}
						runTool(t, executable)
					}
				}
			case "macho":
				a, err := macho.NewFile(bytes.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				b, err := macho.NewFile(bytes.NewReader(out))
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(dwarfEntries(t, a), dwarfEntries(t, b)) {
					t.Fatal("native Mach-O DWARF changed")
				}
				if otool, ok := lookupTool("otool"); ok {
					otoolOut := runTool(t, otool, "-l", compressedPath)
					if !strings.Contains(otoolOut, "__zdebug_info") {
						t.Fatalf("otool -l missing __zdebug_info:\n%s", otoolOut)
					}
				}
			}
		})
	}
}
