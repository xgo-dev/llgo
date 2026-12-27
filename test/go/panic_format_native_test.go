//go:build !wasm

package gotest

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
)

type panicFormatNamedString string
type panicFormatNamedBool bool
type panicFormatNamedInt64 int64
type panicFormatNamedUint64 uint64
type panicFormatNamedFloat64 float64
type panicFormatNamedComplex128 complex128
type panicFormatStruct struct{ x int }

//go:noinline
func panicFormatUnrecoveredChain() {
	defer func() {
		panic("inner-chain")
	}()
	panic("outer-chain")
}

//go:noinline
func panicFormatRecoveredChain() {
	defer func() {
		_ = recover()
		panic("replacement-chain")
	}()
	panic("original-chain")
}

//go:noinline
func panicFormatTypeAssertion() {
	var v any = 42
	_ = v.(string)
}

func TestUncaughtPanicValueAndChainFormatting(t *testing.T) {
	const childEnv = "LLGO_TEST_PANIC_FORMAT_CASE"
	cases := []struct {
		name  string
		fn    func()
		wants []string
	}{
		{
			name:  "bool_true",
			fn:    func() { panic(true) },
			wants: []string{"panic: true", "goroutine ", "[running]:"},
		},
		{
			name:  "int64_min",
			fn:    func() { panic(int64(math.MinInt64)) },
			wants: []string{"panic: -9223372036854775808"},
		},
		{
			name:  "uint64_max",
			fn:    func() { panic(uint64(math.MaxUint64)) },
			wants: []string{"panic: 18446744073709551615"},
		},
		{
			name:  "float64",
			fn:    func() { panic(float64(3.25)) },
			wants: []string{"panic: 3.25"},
		},
		{
			name:  "complex128",
			fn:    func() { panic(complex(1.5, -2.5)) },
			wants: []string{"panic: (1.5-2.5i)"},
		},
		{
			name:  "multiline_string",
			fn:    func() { panic("line1\nline2") },
			wants: []string{"panic: line1\n\tline2"},
		},
		{
			name:  "named_string",
			fn:    func() { panic(panicFormatNamedString("hello\nworld")) },
			wants: []string{`.panicFormatNamedString("hello` + "\n\t" + `world")`},
		},
		{
			name:  "named_bool",
			fn:    func() { panic(panicFormatNamedBool(false)) },
			wants: []string{".panicFormatNamedBool(false)"},
		},
		{
			name:  "named_int64",
			fn:    func() { panic(panicFormatNamedInt64(math.MinInt64)) },
			wants: []string{".panicFormatNamedInt64(-9223372036854775808)"},
		},
		{
			name:  "named_uint64",
			fn:    func() { panic(panicFormatNamedUint64(math.MaxUint64)) },
			wants: []string{".panicFormatNamedUint64(18446744073709551615)"},
		},
		{
			name:  "named_float64",
			fn:    func() { panic(panicFormatNamedFloat64(-1.5)) },
			wants: []string{".panicFormatNamedFloat64(-1.5)"},
		},
		{
			name:  "named_complex128",
			fn:    func() { panic(panicFormatNamedComplex128(complex(2, 3))) },
			wants: []string{".panicFormatNamedComplex128(2+3i)"},
		},
		{
			name:  "panic_nil",
			fn:    func() { panic(nil) },
			wants: []string{"panic called with nil argument"},
		},
		{
			name:  "errors_new",
			fn:    func() { panic(errors.New("err-boom")) },
			wants: []string{"panic: err-boom"},
		},
		{
			name:  "fmt_errorf_wrap",
			fn:    func() { panic(fmt.Errorf("wrap: %w", errors.New("inner-err"))) },
			wants: []string{"panic: wrap: inner-err"},
		},
		{
			name:  "type_assertion_error",
			fn:    panicFormatTypeAssertion,
			wants: []string{"panic: interface conversion:", "panicFormatTypeAssertion"},
		},
		{
			name:  "struct_fallback",
			fn:    func() { panic(panicFormatStruct{x: 7}) },
			wants: []string{".panicFormatStruct) 0x"},
		},
		{
			name:  "unrecovered_chain",
			fn:    panicFormatUnrecoveredChain,
			wants: []string{"panic: outer-chain", "\tpanic: inner-chain", "panicFormatUnrecoveredChain"},
		},
		{
			name:  "recovered_replacement_chain",
			fn:    panicFormatRecoveredChain,
			wants: []string{"panic: original-chain [recovered]", "\tpanic: replacement-chain", "panicFormatRecoveredChain"},
		},
	}

	if mode := os.Getenv(childEnv); mode != "" {
		for _, tc := range cases {
			if tc.name == mode {
				tc.fn()
			}
		}
		t.Fatalf("unknown panic format case %q", mode)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestUncaughtPanicValueAndChainFormatting$")
			cmd.Env = append(os.Environ(), childEnv+"="+tc.name)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("case %s unexpectedly succeeded:\n%s", tc.name, out)
			}
			got := string(out)
			for _, want := range tc.wants {
				if !strings.Contains(got, want) {
					t.Fatalf("case %s output missing %q:\n%s", tc.name, want, got)
				}
			}
		})
	}
}
