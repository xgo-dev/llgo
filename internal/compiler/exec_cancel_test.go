//go:build unix || windows

package compiler

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

func TestExecCancelEmit(t *testing.T) {
	child := subprocess(t)
	clang := filepath.Join(t.TempDir(), "clang.exe")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", clang, "./testdata/hangingclang.go").CombinedOutput(); err != nil {
		t.Fatalf("build clang stand-in: %v\n%s", err, out)
	}
	scratch := t.TempDir()
	be, err := llvm.New(llvm.Config{ClangPath: clang, ExtraArgs: []string{"-fno-ident"}, TempDir: scratch, CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	req := &CodegenRequest{Emit: &EmitRequest{
		Config: be.ActionConfig(), BackendID: be.ID(), Fingerprint: be.Fingerprint(),
		IR: "define void @f() { ret void }", Options: backend.Options{Target: spec, EmitObject: true},
	}}
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ambient := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, ambient)
	}
	t.Setenv("LLGO_TEST_CLANG_ADDR", ln.Addr().String())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := child.GenerateCode(ctx, req)
		done <- err
		ln.Close()
	}()
	// Don't cancel until the real worker has launched clang and clang has
	// created its output. The connection is owned by clang alone.
	ln.SetDeadline(time.Now().Add(20 * time.Second))
	conn, err := ln.Accept()
	if err != nil {
		select {
		case err := <-done:
			t.Fatalf("compiler exited before clang started: %v", err)
		default:
			t.Fatal(err)
		}
	}
	defer conn.Close()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled emission returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canceled compiler did not exit")
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("clang survived compiler cancellation: %v", err)
	}
	for _, dir := range []string{scratch, ambient} {
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Errorf("emission left scratch files under %s: %v, %v", dir, files, err)
		}
	}
	// Cleanup must leave the request and its original directory reusable.
	t.Setenv("LLGO_TEST_CLANG_ADDR", "")
	got, err := child.GenerateCode(t.Context(), req)
	if err != nil || got == nil || got.Output == nil || string(got.Output.Object) != "object" {
		t.Fatalf("retry after canceled emission: %v, %v", got, err)
	}
}
