package runtimeabi

import (
	"runtime"
	"strings"
	"testing"
)

func checkLineDir(t *testing.T, wantFile string, wantLine int) {
	t.Helper()
	_, f, l, ok := runtime.Caller(1)
	if !ok {
		t.Fatal("Caller(1) failed")
	}
	wantSuffix := "/" + strings.TrimPrefix(wantFile, "/")
	if (f != wantFile && !strings.HasSuffix(f, wantSuffix)) || l != wantLine {
		t.Fatalf("line directive got %s:%d, want %s:%d", f, l, wantFile, wantLine)
	}
}

func TestTracebackLineDirectives(t *testing.T) {
//line :1
	checkLineDir(t, "??", 1)
//line /virtual/path.go:123
	checkLineDir(t, "/virtual/path.go", 123)
//line c:/win/file.go:456
	checkLineDir(t, "c:/win/file.go", 456)
	/*line :77:5*/ checkLineDir(t, "c:/win/file.go", 77)
}
