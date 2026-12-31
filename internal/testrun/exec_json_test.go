package testrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func TestBuildTestBinaryArgsStandardFlags(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "work")
	args := buildTestBinaryArgsForDir(build.TestOptions{
		JSON:              true,
		Verbose:           true,
		Run:               "TestA",
		CPU:               "1,4",
		FullPath:          true,
		Shuffle:           "123",
		OutputDir:         "profiles",
		CPUProfile:        "cpu.prof",
		MemProfile:        "mem.prof",
		MemProfileRate:    0,
		HasMemProfileRate: true,
		BlockProfile:      "block.prof",
		MutexProfile:      "mutex.prof",
		Trace:             "exec.trace",
		Args:              []string{"-flag=1"},
	}, cfgDir)

	wantOutDir := filepath.Join(cfgDir, "profiles")
	want := []string{
		"-test.v=test2json",
		"-test.run=TestA",
		"-test.cpu=1,4",
		"-test.timeout=10m0s",
		"-test.fullpath",
		"-test.shuffle=123",
		"-test.outputdir=" + wantOutDir,
		"-test.cpuprofile=cpu.prof",
		"-test.memprofile=mem.prof",
		"-test.memprofilerate=0",
		"-test.blockprofile=block.prof",
		"-test.mutexprofile=mutex.prof",
		"-test.trace=exec.trace",
		"-flag=1",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("buildTestBinaryArgsForDir mismatch:\ngot:  %q\nwant: %q", args, want)
	}

	// Omitting -outputdir when -trace is set defaults -test.outputdir to cfgDir.
	traceOnly := buildTestBinaryArgsForDir(build.TestOptions{Trace: "t.out"}, cfgDir)
	if !slices.Contains(traceOnly, "-test.outputdir="+cfgDir) || !slices.Contains(traceOnly, "-test.trace=t.out") {
		t.Fatalf("unexpected traceOnly args: %q", traceOnly)
	}
}

func TestBuildTestExecCommandAndValidation(t *testing.T) {
	cmd, err := buildTestExecCommand(context.Background(), "/tmp/pkg.test", []string{"-test.v"}, `env "MY_KEY=hello world"`)
	if err != nil {
		t.Fatalf("buildTestExecCommand: %v", err)
	}
	wantArgs := []string{"env", "MY_KEY=hello world", "/tmp/pkg.test", "-test.v"}
	if !slices.Equal(cmd.Args, wantArgs) {
		t.Fatalf("cmd.Args = %q, want %q", cmd.Args, wantArgs)
	}

	if err := validateTestOptions(build.TestOptions{Shuffle: "invalid"}); err == nil {
		t.Fatal("expected invalid -shuffle error")
	}
	if err := validateTestOptions(build.TestOptions{Shuffle: "on"}); err != nil {
		t.Fatalf("unexpected error for -shuffle=on: %v", err)
	}
	if err := validateTestOptions(build.TestOptions{Exec: `env "unterminated`}); err == nil {
		t.Fatal("expected invalid -exec quote error")
	}
	if err := validateTestOptions(build.TestOptions{CPU: "1,4"}); err != nil {
		t.Fatalf("unexpected error for -cpu=1,4: %v", err)
	}
	if err := validateTestOptions(build.TestOptions{CPU: "1,0"}); err == nil {
		t.Fatal("expected invalid -cpu=1,0 error")
	}
	if err := validateTestOptions(build.TestOptions{CPU: "generic"}); err == nil {
		t.Fatal("expected invalid -cpu=generic error")
	}
}

func TestEmitJSONEventsNoTestFilesAndBuildFailed(t *testing.T) {
	var noTestBuf bytes.Buffer
	emitNoTestFilesOutput(&noTestBuf, "example.com/empty", true)
	var evs []struct {
		Action      string
		Package     string
		FailedBuild string
	}
	dec := json.NewDecoder(&noTestBuf)
	for dec.More() {
		var ev struct {
			Action      string
			Package     string
			FailedBuild string
		}
		if err := dec.Decode(&ev); err != nil {
			t.Fatalf("decode no-test JSON: %v", err)
		}
		evs = append(evs, ev)
	}
	if len(evs) == 0 || evs[len(evs)-1].Action != "skip" || evs[len(evs)-1].Package != "example.com/empty" {
		t.Fatalf("unexpected no-test JSON events: %+v", evs)
	}

	var failBuf bytes.Buffer
	emitBuildFailedOutput(&failBuf, "example.com/broken", errors.New("compile error"), true)
	evs = nil
	dec = json.NewDecoder(&failBuf)
	for dec.More() {
		var ev struct {
			Action      string
			Package     string
			FailedBuild string
		}
		if err := dec.Decode(&ev); err != nil {
			t.Fatalf("decode build-failed JSON: %v", err)
		}
		evs = append(evs, ev)
	}
	if len(evs) == 0 || evs[len(evs)-1].Action != "fail" || evs[len(evs)-1].FailedBuild != "example.com/broken" {
		t.Fatalf("unexpected build-failed JSON events: %+v", evs)
	}
}
