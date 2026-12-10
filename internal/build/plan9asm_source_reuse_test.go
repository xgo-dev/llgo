package build

import (
	"os"
	"sync"
	"testing"
)

func TestPlan9AsmPreprocessReusedAcrossFingerprintAndCapture(t *testing.T) {
	ctx, pkg := assemblyLanguageTestFixture(t, "example.com/plan9reuse", false, false)
	ctx.plan9AsmSources = &sync.Map{}
	asm := assemblyLanguageTestWrite(t, pkg.Dir, "entry_amd64.s", "#include \"body.h\"\n")
	header := assemblyLanguageTestWrite(t, pkg.Dir, "body.h", "#define VALUE 11\nTEXT ·Foo(SB),4,$0-0\nMOVQ $VALUE, AX\nRET\n")
	pkg.OtherFiles = []string{asm, header}

	digests, err := digestPlan9AsmFiles(ctx, pkg, []string{asm})
	if err != nil {
		t.Fatal(err)
	}
	if len(digests) != 1 {
		t.Fatalf("digests = %#v, want 1", digests)
	}
	// Removing the included header proves captureSelectedPlan9Asm reuses
	// the in-build preprocessed source instead of re-expanding from disk.
	if err := os.Remove(header); err != nil {
		t.Fatal(err)
	}
	sources, err := captureSelectedPlan9Asm(ctx, pkg, []string{asm})
	if err != nil {
		t.Fatalf("captureSelectedPlan9Asm failed to reuse cached preprocessed source: %v", err)
	}
	if len(sources) != 1 || digestBytes(sources[0].source) != digests[0].SourceHash {
		t.Fatalf("captured source hash mismatch: got %q, want %q", digestBytes(sources[0].source), digests[0].SourceHash)
	}
}

func TestPackageAssemblyPlainPlan9IncludeOnlyRemainsObserved(t *testing.T) {
	ctx, pkg := assemblyLanguageTestFixture(t, "example.com/plan9", false, false)
	asm := assemblyLanguageTestWrite(t, pkg.Dir, "entry_amd64.s", "#include \"body.h\"\n")
	header := assemblyLanguageTestWrite(t, pkg.Dir, "body.h", "#define VALUE 1\nTEXT ·Foo(SB),4,$0-0\nMOVQ $VALUE, AX\nRET\n")
	pkg.OtherFiles = []string{asm, header}
	files, err := pkgSFiles(ctx, pkg)
	if err != nil {
		t.Fatal(err)
	}
	assemblyLanguageTestPaths(t, files, []string{asm})
	assemblyLanguageTestPaths(t, assemblyLanguageTestNativeOwners(t, ctx, pkg), nil)
	fingerprint := func() string {
		t.Helper()
		manifest := newManifestBuilder()
		if err := ctx.collectPackageInputs(manifest, &aPackage{Package: pkg}); err != nil {
			t.Fatal(err)
		}
		if len(manifest.pkg.Plan9AsmFiles) != 1 || manifest.pkg.Plan9AsmFiles[0].Path != asm {
			t.Fatalf("include-only Plan 9 source was dropped: %+v", manifest.pkg.Plan9AsmFiles)
		}
		return manifest.Fingerprint()
	}
	before := fingerprint()
	info, err := os.Stat(header)
	if err != nil {
		t.Fatal(err)
	}
	assemblyLanguageTestWrite(t, pkg.Dir, "body.h", "#define VALUE 2\nTEXT ·Foo(SB),4,$0-0\nMOVQ $VALUE, AX\nRET\n")
	if err := os.Chtimes(header, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if before == fingerprint() {
		t.Fatal("included Plan 9 body changed without changing its expanded fingerprint")
	}
	sigs, err := plan9asmSigsForPkg(ctx, pkg.PkgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := sigs[pkg.PkgPath+".Foo"]; !present {
		t.Fatalf("include-only public TEXT disappeared from signatures: %v", sigs)
	}
}
