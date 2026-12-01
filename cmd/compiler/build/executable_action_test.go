// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/clang"
)

func TestMachOLinkInputs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Mach-O uses POSIX paths")
	}
	raw := []byte("\x00LLD 22\x00\x10/sdk/lib.a\x00\x10member.o\x00\x10/tmp/hidden\x00\x11/first/lib.a\x00\x40/bin/app\x00")
	files, missing, ok := machOLinkInputs(raw, "/tmp/hidden", "/bin/app")
	if !ok || !slices.Equal(files, []string{"/sdk/lib.a", "member.o"}) || !slices.Equal(missing, []string{"/first/lib.a"}) {
		t.Fatal(files, missing, ok)
	}
	for _, bad := range [][]byte{raw[:len(raw)-1], bytes.ReplaceAll(raw, []byte("/bin/app"), []byte("/else")), append(slices.Clone(raw), 0x55, 'x', 0)} {
		if _, _, ok := machOLinkInputs(bad, "", "/bin/app"); ok {
			t.Fatal("accepted incomplete or unsupported linker record")
		}
	}
}

func TestBuildArtifactValidatesOutputAndSources(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mach-O dependency_info")
	}
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := t.TempDir()
	out := filepath.Join(dir, "testapp")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/action\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\nimport _ \"embed\"\n//go:embed value\nvar v string\nfunc main(){print(v)}\n")
	writeFile(t, filepath.Join(dir, "value"), "one")
	run := func(stage, want string, hit bool) {
		t.Helper()
		checkMachOAction(t, dir, out, out, stage, want, hit)
	}
	run("cold", "one", false)
	run("warm", "one", true)
	writeFile(t, filepath.Join(dir, "value"), "two")
	run("embed-edit", "two", false)
	if err := os.WriteFile(out, []byte("replaced"), 0755); err != nil {
		t.Fatal(err)
	}
	run("tamper", "two", false)
	run("recovered", "two", true)
	bundle := nativeDSYMPath(out)
	marker := dsymMarkerPath(bundle)
	if err := os.MkdirAll(filepath.Dir(marker), 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, marker, generatedDSYMMarker)
	run("stale-dsym", "two", false)
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Fatalf("generated dSYM still present: %v", err)
	}

}

func checkMachOAction(t *testing.T, dir, explicitOutput, output, stage, want string, hit bool) {
	t.Helper()
	conf := NewDefaultConf(ModeBuild)
	conf.OutFile = explicitOutput
	conf.BuildTrace = filepath.Join(dir, stage+".json")
	_, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	trace, err := os.ReadFile(conf.BuildTrace)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(trace, []byte(`"reuse executable"`)) != hit || bytes.Contains(trace, []byte(`"linker driver"`)) == hit {
		t.Fatalf("%s: expected executable cache hit=%t", stage, hit)
	}
	got, err := exec.Command(output).CombinedOutput()
	if err != nil || string(got) != want {
		t.Fatalf("%s: output %q, %v", stage, got, err)
	}
}

func TestBuildArtifactDetectsNativeArchiveAndShadow(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mach-O dependency_info")
	}
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir, early, late := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/nativeaction\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "main.go"), fmt.Sprintf(`package main
/*
#cgo LDFLAGS: -L%s -L%s -lactionprobe
int actionprobe(void);
*/
import "C"
func main() { print(int(C.actionprobe())) }
`, early, late))
	library := func(target string, value int) {
		t.Helper()
		scratch := t.TempDir()
		src, obj := filepath.Join(scratch, "value.c"), filepath.Join(scratch, "value.o")
		writeFile(t, src, fmt.Sprintf("int actionprobe(void) { return %d; }\n", value))
		for _, command := range [][]string{{"clang", "-c", src, "-o", obj}, {"ar", "rcs", filepath.Join(target, "libactionprobe.a"), obj}} {
			if data, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v\n%s", command, err, data)
			}
		}
	}
	check := func(stage, want string, hit bool) {
		t.Helper()
		checkMachOAction(t, dir, "", filepath.Join(dir, "nativeaction"), stage, want, hit)
	}
	library(late, 7)
	check("cold", "7", false)
	check("warm", "7", true)
	library(late, 9)
	check("library-edit", "9", false)
	library(early, 11)
	check("shadow", "11", false)
	check("warm-shadow", "11", true)
}

func TestExecutableActionLinkArgsAndMachOValidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Mach-O uses POSIX paths")
	}

	// machOLibraryFlag
	for _, tc := range []struct {
		arg  string
		want bool
	}{
		{"-lm", true},
		{"-lSystem", true},
		{"-l", false},
		{"-l/usr/lib/foo", false},
		{"-lfoo,bar", false},
		{"-lazy-lSystem", false},
		{"-load_hidden", false},
		{"-lto_library", false},
	} {
		if got := machOLibraryFlag(tc.arg); got != tc.want {
			t.Errorf("machOLibraryFlag(%q) = %v, want %v", tc.arg, got, tc.want)
		}
	}

	// executableLinkArgs valid & invalid combinations
	validArgs := []string{
		"-target", "arm64-apple-darwin",
		"-o", "/tmp/out",
		"-framework", "Foundation",
		"-rpath", "/usr/local/lib",
		"-isysroot", "/SDK",
		"-Xlinker", "-dead_strip",
		"-Xlinker", "-unexported_symbols_list", "-Xlinker", "/tmp/hidden.txt",
		"/tmp/main.o",
		"-L/usr/local/lib",
		"-F/Library/Frameworks",
		"--sysroot=/SDK",
		"-lSystem",
		"-Wl,-u,_sym",
		"-fuse-ld=lld", "-Qunused-arguments", "-Wno-unused-command-line-argument",
		"-Wl,--error-limit=0", "-Wl,--icf=none", "-gdwarf-4", "-g", "-O2",
	}
	if !executableLinkArgs(validArgs) {
		t.Fatal("expected validArgs to be accepted")
	}
	for _, bad := range [][]string{
		{"-target"},
		{"-o", "-bad"},
		{"-rpath", "@loader_path"},
		{"-Xlinker"},
		{"-Xlinker", "-unknown"},
		{"-Xlinker", "-unexported_symbols_list", "-Xlinker"},
		{"-Xlinker", "-unexported_symbols_list", "-bad", "/abs"},
		{"-Xlinker", "-unexported_symbols_list", "-Xlinker", "relative.txt"},
		{"-Wl,-u,_a,_b"},
		{"-custom-unknown-flag"},
	} {
		if executableLinkArgs(bad) {
			t.Errorf("executableLinkArgs(%v) = true, want false", bad)
		}
	}

	// ordinaryMachOLink valid & invalid combinations
	validJob := []string{
		"/usr/bin/ld64.lld",
		"-platform_version", "macos", "14.0.0", "14.0.0",
		"-arch", "arm64",
		"-o", "/tmp/out",
		"-syslibroot", "/SDK",
		"-framework", "CoreFoundation",
		"-rpath", "/usr/local/lib",
		"-u", "_sym",
		"-unexported_symbols_list", "/tmp/hidden.txt",
		"-mllvm", "-enable-linkonceodr-outlining",
		"-demangle", "-dynamic", "-dead_strip", "--error-limit=0", "--icf=none",
		"/tmp/main.o", "-L/usr/local/lib", "-F/Library/Frameworks", "-lSystem",
	}
	if !ordinaryMachOLink(validJob) {
		t.Fatal("expected validJob to be accepted")
	}
	for _, bad := range [][]string{
		{"/usr/bin/ld64.lld", "-platform_version", "macos", "14.0"},
		{"/usr/bin/ld64.lld", "-arch"},
		{"/usr/bin/ld64.lld", "-mllvm"},
		{"/usr/bin/ld64.lld", "-mllvm", "-other-opt"},
		{"/usr/bin/ld64.lld", "-sectcreate", "__DATA", "__x", "/tmp/x"},
	} {
		if ordinaryMachOLink(bad) {
			t.Errorf("ordinaryMachOLink(%v) = true, want false", bad)
		}
	}
}

func TestExecutableActionMatchesSidecarsStagePublishAndFatArchives(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes and Mach-O archives")
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "app")
	receiptPath := filepath.Join(dir, "receipts", "app.json")

	// executableMatches edge cases
	if executableMatches(out, "abc", 0o755) {
		t.Fatal("missing file should not match")
	}
	subDir := filepath.Join(dir, "adir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if executableMatches(subDir, "abc", 0o755) {
		t.Fatal("directory should not match")
	}
	if err := os.WriteFile(out, []byte("bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := digestFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if executableMatches(out, h, 0o644) {
		t.Fatal("non-executable file should not match")
	}
	if err := os.Chmod(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if executableMatches(out, h, 0o750) || executableMatches(out, "wrong", 0o755) {
		t.Fatal("mismatched mode or hash should not match")
	}
	if !executableMatches(out, h, 0o755) {
		t.Fatal("expected valid executable match")
	}

	// stage() rejects non-regular output and existing sidecars
	aDir := &executableAction{output: subDir, path: receiptPath}
	if aDir.stage() {
		t.Fatal("stage should reject directory output")
	}
	a := &executableAction{output: out, path: receiptPath}
	if a.hasSidecars() {
		t.Fatal("expected no sidecars")
	}
	pclnSidecar := pclnSidecarPath(out)
	writeFile(t, pclnSidecar, "pcln")
	if !a.hasSidecars() || a.stage() {
		t.Fatal("stage should reject output with existing sidecar")
	}
	if err := os.Remove(pclnSidecar); err != nil {
		t.Fatal(err)
	}

	// stage() and publish()
	if !a.stage() {
		t.Fatal("expected stage() to succeed")
	}
	defer os.RemoveAll(filepath.Dir(a.staged))
	if err := os.WriteFile(a.staged, []byte("new-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.record = &executableReceipt{Action: "act-key", Files: map[string]string{"/a": "b"}}
	if err := a.publish(); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if a.record.OutputHash == "" || a.record.OutputMode != 0o755 {
		t.Fatalf("publish did not populate OutputHash/OutputMode: %+v", a.record)
	}
	if _, err := os.Stat(receiptPath); err != nil {
		t.Fatalf("expected receipt file written: %v", err)
	}
	// publish() fails when staged file is missing
	if err := (&executableAction{staged: filepath.Join(dir, "missing"), output: out}).publish(); err == nil {
		t.Fatal("expected publish error for missing staged file")
	}

	// fatRegularArchives valid and invalid inputs
	if fatRegularArchives(filepath.Join(dir, "missing.a")) {
		t.Fatal("missing file should not be fat archive")
	}
	badMagic := filepath.Join(dir, "badmagic.a")
	writeFile(t, badMagic, "not-a-fat-archive")
	if fatRegularArchives(badMagic) {
		t.Fatal("bad magic should fail")
	}
	zeroArch := filepath.Join(dir, "zeroarch.a")
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], 0xcafebabe)
	binary.BigEndian.PutUint32(hdr[4:8], 0)
	if err := os.WriteFile(zeroArch, hdr[:], 0o644); err != nil {
		t.Fatal(err)
	}
	if fatRegularArchives(zeroArch) {
		t.Fatal("n=0 should fail")
	}
	truncArch := filepath.Join(dir, "trunc.a")
	binary.BigEndian.PutUint32(hdr[4:8], 1)
	if err := os.WriteFile(truncArch, hdr[:], 0o644); err != nil {
		t.Fatal(err)
	}
	if fatRegularArchives(truncArch) {
		t.Fatal("truncated arch table should fail")
	}
	badMember := filepath.Join(dir, "badmember.a")
	var fatBuf bytes.Buffer
	fatBuf.Write(hdr[:])
	var archEntry [20]byte
	binary.BigEndian.PutUint32(archEntry[8:12], 28) // offset right after header+entry
	fatBuf.Write(archEntry[:])
	fatBuf.WriteString("NOTARCH!")
	if err := os.WriteFile(badMember, fatBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if fatRegularArchives(badMember) {
		t.Fatal("bad member magic should fail")
	}
	goodFat := filepath.Join(dir, "goodfat.a")
	fatBuf.Reset()
	fatBuf.Write(hdr[:])
	fatBuf.Write(archEntry[:])
	fatBuf.WriteString("!<arch>\n")
	if err := os.WriteFile(goodFat, fatBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if !fatRegularArchives(goodFat) {
		t.Fatal("expected valid fat regular archive to succeed")
	}
}

func makeMinimalRegularArchive(t *testing.T, path, memberName string) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("!<arch>\n")
	body := []byte("objdata")
	header := fmt.Sprintf("%-16s%-12d%-6d%-6d%-8o%-10d`\n", memberName, 0, 0, 0, 0o644, len(body))
	buf.WriteString(header)
	buf.Write(body)
	if len(body)%2 != 0 {
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExecutableActionDriverJobTrackAndHit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake clang++ driver test")
	}
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	existingLibDir := filepath.Join(dir, "libs")
	missingLibDir := filepath.Join(dir, "missing-libs")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(existingLibDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ldPath := filepath.Join(binDir, "ld64.lld")
	codesignPath := filepath.Join(binDir, "codesign")
	clangPath := filepath.Join(binDir, "clang++")
	otherDriver := filepath.Join(binDir, "mycc")
	for _, p := range []string{ldPath, codesignPath, otherDriver} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$FAKE_CLANG_MODE" = "fail" ]; then
  exit 1
elif [ "$FAKE_CLANG_MODE" = "badld" ]; then
  echo '"/usr/bin/ld" "-o" "/tmp/app"'
  exit 0
elif [ "$FAKE_CLANG_MODE" = "twojobs" ]; then
  echo '"%s" "-o" "/tmp/a"'
  echo '"%s" "-o" "/tmp/b"'
  exit 0
fi
echo 'clang version 22.0'
echo '"%s" "-platform_version" "macos" "14.0" "14.0" "-arch" "arm64" "-o" "/tmp/app" "-L%s" "-L%s" "-F%s" "-syslibroot" "%s" "-lSystem" "-dead_strip"'
`, ldPath, ldPath, ldPath, existingLibDir, missingLibDir, existingLibDir, existingLibDir)
	if err := os.WriteFile(clangPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseCtx := &context{
		commands:  commandEnv{dir: workDir, environ: os.Environ()},
		buildConf: &Config{Goos: "darwin", Goarch: "arm64", BuildMode: BuildModeExe},
	}

	// Reject non-existent / non-clang driver / bad args.
	if _, _, ok := executableDriverJob(baseCtx, clang.NewLinker(clang.Config{Linker: "definitely-no-such-driver-xyz"}), nil); ok {
		t.Fatal("expected missing driver to fail")
	}
	if _, _, ok := executableDriverJob(baseCtx, clang.NewLinker(clang.Config{Linker: otherDriver}), nil); ok {
		t.Fatal("expected non-clang driver to fail")
	}
	if _, _, ok := executableDriverJob(baseCtx, clang.NewLinker(clang.Config{Linker: clangPath}), []string{"-bad-flag"}); ok {
		t.Fatal("expected unsupported link flag to fail")
	}

	// Probe failure, non-lld job, multiple jobs.
	for _, mode := range []string{"fail", "badld", "twojobs"} {
		ctx := &context{commands: commandEnv{dir: workDir, environ: append(os.Environ(), "FAKE_CLANG_MODE="+mode)}}
		if _, _, ok := executableDriverJob(ctx, clang.NewLinker(clang.Config{Linker: clangPath}), []string{"-o", "/tmp/app"}); ok {
			t.Fatalf("mode %s unexpectedly succeeded", mode)
		}
	}

	// Valid driver job.
	cmd := clang.NewLinker(clang.Config{Linker: clangPath})
	jobHash, tools, ok := executableDriverJob(baseCtx, cmd, []string{"-o", "/tmp/app"})
	if !ok || jobHash == "" || len(tools) != 3 {
		t.Fatalf("executableDriverJob failed: hash=%q tools=%v ok=%v", jobHash, tools, ok)
	}

	// Build a real minimal regular archive, a fat archive, and test track() + hit().
	archivePath := filepath.Join(dir, "libfoo.a")
	makeMinimalRegularArchive(t, archivePath, "foo.o")
	stagedOut := filepath.Join(dir, "staged-app")
	finalOut := filepath.Join(dir, "final-app")
	if err := os.WriteFile(stagedOut, []byte("exe-bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	receiptPath := filepath.Join(dir, "receipts", "exe.json")
	if err := os.MkdirAll(filepath.Dir(receiptPath), 0o755); err != nil {
		t.Fatal(err)
	}
	hiddenFile := filepath.Join(dir, "hidden.txt")
	missingCand := filepath.Join(dir, "absent.a")

	act := &executableAction{
		key:    "action-key-1",
		path:   receiptPath,
		output: finalOut,
		staged: stagedOut,
	}
	extraFlags, finish := act.track(baseCtx, cmd, []string{"-o", finalOut}, []string{"-unexported_symbols_list", hiddenFile})
	if len(extraFlags) != 4 || finish == nil {
		t.Fatalf("track failed: flags=%v", extraFlags)
	}
	depInfoPath := extraFlags[3]
	depInfo := strings.Join([]string{
		"\x00LLD 22",
		"\x10" + archivePath,
		"\x10foo.o",
		"\x10" + hiddenFile,
		"\x11" + missingCand,
		"\x40" + stagedOut,
	}, "\x00") + "\x00"
	if err := os.WriteFile(depInfoPath, []byte(depInfo), 0o644); err != nil {
		t.Fatal(err)
	}
	finish()
	if act.record == nil || act.record.Files[archivePath] == "" {
		t.Fatalf("track finish did not record archive input: %+v", act.record)
	}
	if err := act.publish(); err != nil {
		t.Fatalf("publish: %v", err)
	}

	// Wire baseCtx.crossCompile so baseCtx.linker() uses our fake clang++.
	baseCtx.crossCompile.Linker = clangPath
	if !act.hit(baseCtx) {
		t.Fatal("expected executableAction.hit() to return true")
	}

	// Negative hit checks: input modified, missing candidate appeared, sidecar present, output modified, wrong key.
	if err := os.WriteFile(missingCand, []byte("shadow"), 0o644); err != nil {
		t.Fatal(err)
	}
	if act.hit(baseCtx) {
		t.Fatal("hit() should fail when missing candidate appears")
	}
	_ = os.Remove(missingCand)
	if !act.hit(baseCtx) {
		t.Fatal("hit() should recover after missing candidate removed")
	}
	if err := os.WriteFile(archivePath, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if act.hit(baseCtx) {
		t.Fatal("hit() should fail when archive digest changes")
	}
	makeMinimalRegularArchive(t, archivePath, "foo.o")
	writeFile(t, dwarfSidecarPath(finalOut), "stale")
	if act.hit(baseCtx) {
		t.Fatal("hit() should fail when sidecar exists")
	}
	_ = os.Remove(dwarfSidecarPath(finalOut))
	actWrongKey := &executableAction{key: "other-key", path: receiptPath, output: finalOut}
	if actWrongKey.hit(baseCtx) {
		t.Fatal("hit() should fail on action key mismatch")
	}
	if (&executableAction{key: "k", path: filepath.Join(dir, "no-receipt.json"), output: finalOut}).hit(baseCtx) {
		t.Fatal("hit() should fail on missing receipt")
	}
	// Verify close() handles nil lock cleanly.
	act.close()

	// Exercise track() error branches: bad depinfo, unknown member, colliding workDir file, missing input file.
	for _, badDep := range []string{
		"corrupt",
		"\x00LLD 22\x00\x10unknown.o\x00\x40" + stagedOut + "\x00",
		"\x00LLD 22\x00\x10sub/foo.o\x00\x40" + stagedOut + "\x00",
		"\x00LLD 22\x00\x10" + filepath.Join(dir, "missing-input.o") + "\x00\x40" + stagedOut + "\x00",
	} {
		a2 := &executableAction{key: "k", path: receiptPath, output: finalOut, staged: stagedOut}
		ef, fin := a2.track(baseCtx, cmd, []string{"-o", finalOut}, nil)
		_ = os.WriteFile(ef[3], []byte(badDep), 0o644)
		fin()
		if a2.record != nil {
			t.Fatalf("expected nil record for bad depinfo %q", badDep)
		}
	}
	// Corrupt .a archive that is neither regular nor fat archive.
	corruptArchive := filepath.Join(dir, "corrupt.a")
	writeFile(t, corruptArchive, "garbage")
	a3 := &executableAction{key: "k", path: receiptPath, output: finalOut, staged: stagedOut}
	ef3, fin3 := a3.track(baseCtx, cmd, []string{"-o", finalOut}, nil)
	_ = os.WriteFile(ef3[3], []byte("\x00LLD 22\x00\x10"+corruptArchive+"\x00\x40"+stagedOut+"\x00"), 0o644)
	fin3()
	if a3.record != nil {
		t.Fatal("expected nil record for corrupt archive")
	}
	// Workdir colliding relative member file.
	writeFile(t, filepath.Join(workDir, "foo.o"), "collision")
	a4 := &executableAction{key: "k", path: receiptPath, output: finalOut, staged: stagedOut}
	ef4, fin4 := a4.track(baseCtx, cmd, []string{"-o", finalOut}, nil)
	_ = os.WriteFile(ef4[3], []byte("\x00LLD 22\x00\x10"+archivePath+"\x00\x10foo.o\x00\x40"+stagedOut+"\x00"), 0o644)
	fin4()
	if a4.record != nil {
		t.Fatal("expected nil record when relative member collides with workDir file")
	}

	// machOLinkInputs invalid opcodes, non-abs op!=0x10 path, and mismatched output path.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"rel_missing", "\x00LLD\x00\x11rel/missing.a\x00\x40" + stagedOut + "\x00"},
		{"wrong_output", "\x00LLD\x00\x10" + archivePath + "\x00\x40/other/out\x00"},
		{"unknown_op", "\x00LLD\x00\x99" + archivePath + "\x00\x40" + stagedOut + "\x00"},
	} {
		if _, _, ok := machOLinkInputs([]byte(tc.raw), "", stagedOut); ok {
			t.Fatalf("machOLinkInputs(%s) = ok, want false", tc.name)
		}
	}

	// executableMatches rejects mismatched output file bytes and executableAction.hit() rejects mismatched output/driverJob.
	writeFile(t, finalOut, "tampered-output-bytes")
	_ = os.Chmod(finalOut, 0o755)
	if act.hit(baseCtx) {
		t.Fatal("hit() should fail when output bytes do not match receipt")
	}
	// track() fails cleanly when driver job is rejected (disallowed flag).
	aBadFlag := &executableAction{key: "k", path: receiptPath, output: finalOut, staged: stagedOut}
	if ef, fin := aBadFlag.track(baseCtx, cmd, []string{"-Wl,-T,custom.ld", "-o", finalOut}, nil); ef != nil || fin != nil {
		t.Fatal("track() should reject disallowed linker flags")
	}
}
