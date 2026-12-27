package monitor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/flash"
	"github.com/xgo-dev/llgo/target"
)

type streamMockPort struct {
	mu      sync.Mutex
	chunks  [][]byte
	readErr error
	block   chan struct{}
	written bytes.Buffer
	closed  bool
	onWrite func([]byte)
}

func (p *streamMockPort) Read(buf []byte) (int, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return 0, io.EOF
		}
		if len(p.chunks) > 0 {
			chunk := p.chunks[0]
			n := copy(buf, chunk)
			if n < len(chunk) {
				p.chunks[0] = chunk[n:]
			} else {
				p.chunks = p.chunks[1:]
			}
			p.mu.Unlock()
			return n, nil
		}
		block := p.block
		rerr := p.readErr
		p.mu.Unlock()

		if block != nil {
			<-block
			continue
		}
		if rerr != nil {
			return 0, rerr
		}
		return 0, io.EOF
	}
}

func (p *streamMockPort) Write(b []byte) (int, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	n, err := p.written.Write(b)
	cb := p.onWrite
	p.mu.Unlock()
	if cb != nil {
		cb(b)
	}
	return n, err
}

func (p *streamMockPort) SetDTR(bool) error { return nil }
func (p *streamMockPort) SetRTS(bool) error { return nil }

func (p *streamMockPort) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	block := p.block
	p.block = nil
	p.mu.Unlock()
	if block != nil {
		close(block)
	}
	return nil
}

func (p *streamMockPort) WrittenString() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.written.String()
}

type mockBackend struct {
	openFn func(name string, mode flash.SerialMode) (flash.SerialPort, error)
	listFn func() ([]flash.PortInfo, error)
}

func (b *mockBackend) Open(name string, mode flash.SerialMode) (flash.SerialPort, error) {
	return b.openFn(name, mode)
}

func (b *mockBackend) ListPorts() ([]flash.PortInfo, error) {
	if b.listFn != nil {
		return b.listFn()
	}
	return nil, nil
}

func TestExtractPanicAddresses(t *testing.T) {
	cases := []struct {
		line      string
		wantPanic bool
		wantAddrs []uint64
	}{
		{
			line:      "panic: runtime error at 0x08001234: nil pointer dereference",
			wantPanic: true,
			wantAddrs: []uint64{0x08001234},
		},
		{
			line:      "Backtrace: 0x400d1234:0x3ffb1234 0x400d5678:0x3ffb1250 0x400d1234:0x3ffb1290",
			wantPanic: false,
			wantAddrs: []uint64{0x400d1234, 0x400d5678},
		},
		{
			line:      "MEPC    : 0x42001234  RA      : 0x42001456  SP      : 0x3fc91200",
			wantPanic: false,
			wantAddrs: []uint64{0x42001234, 0x42001456},
		},
		{
			line:      "HardFault pc=0x08001000 lr=0x08001025",
			wantPanic: false,
			wantAddrs: []uint64{0x08001000, 0x08001025},
		},
		{
			line:      "  #0 0x401014 in ???",
			wantPanic: false,
			wantAddrs: []uint64{0x401014},
		},
		{
			line:      "Guru Meditation Error: Core 0 panic'ed at 0x400d9999",
			wantPanic: false,
			wantAddrs: []uint64{0x400d9999},
		},
		{
			// Normal application hex output must NOT trigger false positives.
			line:      "sensor i2c addr=0x3c status=0x0001 temp=24.5C",
			wantPanic: false,
			wantAddrs: nil,
		},
	}
	for _, tc := range cases {
		isPanic, addrs := ExtractPanicAddresses(tc.line)
		if isPanic != tc.wantPanic || !slices.Equal(addrs, tc.wantAddrs) {
			t.Errorf("ExtractPanicAddresses(%q) = (%v, %#x), want (%v, %#x)",
				tc.line, isPanic, addrs, tc.wantPanic, tc.wantAddrs)
		}
	}
}

func TestSymbolizeStreamAndCRLFNormalization(t *testing.T) {
	elfBytes := buildSyntheticELF64(true, nil)
	sym, err := NewSymbolizerFromBytes(elfBytes, nil)
	if err != nil {
		t.Fatalf("NewSymbolizerFromBytes failed: %v", err)
	}

	input := strings.Join([]string{
		"boot ok\r\n",
		"i2c=0x401004\r\n", // normal line: must not be annotated
		"panic: runtime error at 0x401004: index out of range\r\n",
		"Backtrace: 0x401014:0x3ffb0000 0x401025:0x3ffb0020\r\n",
		"progress 50%\rprogress 100%\r\n",
		"MEPC : 0x401014", // unterminated final line at EOF
	}, "")

	// Feed 1 byte at a time to stress chunk-boundary CRLF and line buffering.
	var out bytes.Buffer
	sw := NewSymbolizingWriter(&out, sym, true)
	for i := 0; i < len(input); i++ {
		if _, err := sw.Write([]byte{input[i]}); err != nil {
			t.Fatalf("Write byte %d failed: %v", i, err)
		}
	}
	if err := sw.Flush(); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}

	want := strings.Join([]string{
		"boot ok\n",
		"i2c=0x401004\n",
		"panic: runtime error at 0x401004: index out of range\n",
		"[llgo: panic at main.boom.func1 (main.go:42:7)]\n",
		"Backtrace: 0x401014:0x3ffb0000 0x401025:0x3ffb0020\n",
		"[llgo: 0x401014 -> main.checkHelper (helper.go:12:3)]\n",
		"[llgo: 0x401025 -> main.boom.func1 (main.go:45)]\n",
		"progress 50%\rprogress 100%\n",
		"MEPC : 0x401014\n",
		"[llgo: 0x401014 -> main.checkHelper (helper.go:12:3)]\n",
	}, "")
	if out.String() != want {
		t.Fatalf("unexpected stream output:\n--- GOT ---\n%q\n--- WANT ---\n%q", out.String(), want)
	}

	// Verify SymbolizeStream with nil symbolizer still normalizes CRLF cleanly.
	var plain bytes.Buffer
	if err := SymbolizeStream(strings.NewReader("a\r\nb\r\n"), &plain, nil); err != nil {
		t.Fatalf("SymbolizeStream(nil) failed: %v", err)
	}
	if plain.String() != "a\nb\n" {
		t.Fatalf("got %q, want %q", plain.String(), "a\nb\n")
	}
}

func TestRunMonitorHeadlessStreamingAndInput(t *testing.T) {
	elfPath := filepath.Join(t.TempDir(), "firmware.elf")
	if err := os.WriteFile(elfPath, buildSyntheticELF64(true, nil), 0o644); err != nil {
		t.Fatal(err)
	}

	wroteCh := make(chan struct{}, 1)
	port := &streamMockPort{
		chunks: [][]byte{
			[]byte("hello\r\n"),
			[]byte("panic: runtime error at 0x401014: slice bounds\r\n"),
		},
		block: make(chan struct{}),
		onWrite: func([]byte) {
			select {
			case wroteCh <- struct{}{}:
			default:
			}
		},
	}

	var gotMode flash.SerialMode
	be := &mockBackend{
		listFn: func() ([]flash.PortInfo, error) {
			return []flash.PortInfo{
				{Name: "/dev/cu.usbmodem101", IsUSB: true, VID: "303a", PID: "1001"},
			}, nil
		},
		openFn: func(name string, mode flash.SerialMode) (flash.SerialPort, error) {
			gotMode = mode
			return port, nil
		},
	}

	// Close the blocking channel once input is forwarded so serial reaches EOF cleanly.
	go func() {
		<-wroteCh
		port.mu.Lock()
		blk := port.block
		port.block = nil
		port.mu.Unlock()
		if blk != nil {
			close(blk)
		}
	}()

	var stdout, stderr bytes.Buffer
	err := Run(context.Background(), Options{
		Spec:       &target.Spec{SerialPort: []string{"303a:1001"}},
		BaudRate:   921600,
		Executable: elfPath,
		Input:      strings.NewReader("status\n"),
		Output:     &stdout,
		Stderr:     &stderr,
		Serial:     be,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if gotMode.BaudRate != 921600 {
		t.Fatalf("got baud %d, want 921600", gotMode.BaudRate)
	}
	if port.WrittenString() != "status\n" {
		t.Fatalf("expected input forwarded to serial, got %q", port.WrittenString())
	}
	if !strings.Contains(stdout.String(), "[llgo: panic at main.checkHelper (helper.go:12:3)]") {
		t.Fatalf("expected DWARF symbolization in output, got:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Connected to /dev/cu.usbmodem101") {
		t.Fatalf("expected connect banner in stderr, got %q", stderr.String())
	}
}

func TestRunMonitorCtrlCAndContextCancel(t *testing.T) {
	t.Run("ctrl_c_in_input_exits_cleanly", func(t *testing.T) {
		port := &streamMockPort{block: make(chan struct{})}
		be := &mockBackend{
			openFn: func(name string, mode flash.SerialMode) (flash.SerialPort, error) {
				return port, nil
			},
		}
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write([]byte("hi\x03ignored"))
			_ = pw.Close()
		}()

		var out bytes.Buffer
		err := Run(context.Background(), Options{
			Port:   "/dev/ttyACM0",
			Input:  pr,
			Output: &out,
			Stderr: io.Discard,
			Quiet:  true,
			Serial: be,
		})
		if err != nil {
			t.Fatalf("expected nil on Ctrl-C exit, got %v", err)
		}
		if port.WrittenString() != "hi" {
			t.Fatalf("expected bytes before Ctrl-C forwarded, got %q", port.WrittenString())
		}
	})

	t.Run("context_cancellation_unblocks_reader", func(t *testing.T) {
		port := &streamMockPort{block: make(chan struct{})}
		be := &mockBackend{
			openFn: func(name string, mode flash.SerialMode) (flash.SerialPort, error) {
				return port, nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Options{
				Port:         "/dev/ttyACM0",
				DisableInput: true,
				Output:       io.Discard,
				Stderr:       io.Discard,
				Quiet:        true,
				Serial:       be,
			})
		}()
		time.Sleep(20 * time.Millisecond)
		cancel()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("expected nil on post-connect ctx cancel, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not exit promptly on context cancel")
		}
	})
}

func TestRunMonitorRetryAndReconnect(t *testing.T) {
	var mu sync.Mutex
	openAttempt := 0
	be := &mockBackend{
		openFn: func(name string, mode flash.SerialMode) (flash.SerialPort, error) {
			mu.Lock()
			openAttempt++
			n := openAttempt
			mu.Unlock()
			switch n {
			case 1, 2:
				return nil, errors.New("port still enumerating")
			case 3:
				return &streamMockPort{
					chunks: [][]byte{[]byte("before reset\r\n")},
				}, nil
			case 4:
				return nil, errors.New("rebooting")
			default:
				return &streamMockPort{
					chunks: [][]byte{[]byte("panic: runtime error at 0x08001000: fault\r\n")},
				}, nil
			}
		},
	}

	mockSym := SymbolizerFunc(func(addr uint64) (Location, bool) {
		if addr == 0x08001000 {
			return Location{FuncName: "main.afterReset", File: "board.go", Line: 77}, true
		}
		return Location{}, false
	})

	var stdout, stderr bytes.Buffer
	err := Run(context.Background(), Options{
		Port:           "/dev/ttyACM0",
		Symbolizer:     mockSym,
		DisableInput:   true,
		WaitTime:       500 * time.Millisecond,
		PollInterval:   5 * time.Millisecond,
		Reconnect:      true,
		ReconnectDelay: 5 * time.Millisecond,
		MaxReconnects:  1,
		Output:         &stdout,
		Stderr:         &stderr,
		Serial:         be,
	})
	if err != nil {
		t.Fatalf("Run with retry+reconnect failed: %v", err)
	}

	gotOut := stdout.String()
	if !strings.Contains(gotOut, "before reset\n") ||
		!strings.Contains(gotOut, "[llgo: panic at main.afterReset (board.go:77)]\n") {
		t.Fatalf("unexpected reconnected output:\n%s", gotOut)
	}
	if !strings.Contains(stderr.String(), "Reconnected to /dev/ttyACM0") {
		t.Fatalf("expected reconnect message in stderr, got:\n%s", stderr.String())
	}
}

func TestRunMonitorEdgeCases(t *testing.T) {
	t.Run("pre_canceled_context_returns_err", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := Run(ctx, Options{Port: "/dev/ttyACM0", DisableInput: true}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("input_eof_does_not_abort_serial_stream", func(t *testing.T) {
		port := &streamMockPort{
			chunks: [][]byte{[]byte("line1\r\n"), []byte("line2\r\n")},
		}
		be := &mockBackend{
			openFn: func(name string, mode flash.SerialMode) (flash.SerialPort, error) {
				return port, nil
			},
		}
		var out bytes.Buffer
		err := Run(context.Background(), Options{
			Port:   "/dev/ttyACM0",
			Input:  strings.NewReader(""),
			Output: &out,
			Stderr: io.Discard,
			Quiet:  true,
			Serial: be,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.String() != "line1\nline2\n" {
			t.Fatalf("got %q, want %q", out.String(), "line1\nline2\n")
		}
	})

	t.Run("serial_read_error_propagated_without_reconnect", func(t *testing.T) {
		boom := errors.New("usb cable unplugged")
		port := &streamMockPort{readErr: boom}
		be := &mockBackend{
			openFn: func(name string, mode flash.SerialMode) (flash.SerialPort, error) {
				return port, nil
			},
		}
		err := Run(context.Background(), Options{
			Port:         "/dev/ttyACM0",
			DisableInput: true,
			Output:       io.Discard,
			Stderr:       io.Discard,
			Quiet:        true,
			Serial:       be,
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected %v, got %v", boom, err)
		}
	})

	t.Run("preserve_crlf_when_normalization_disabled", func(t *testing.T) {
		rawCRLF := false
		port := &streamMockPort{
			chunks: [][]byte{[]byte("panic: runtime error at 0x1000: bad\r\n")},
		}
		be := &mockBackend{
			openFn: func(name string, mode flash.SerialMode) (flash.SerialPort, error) {
				return port, nil
			},
		}
		sym := SymbolizerFunc(func(addr uint64) (Location, bool) {
			if addr == 0x1000 {
				return Location{FuncName: "main.f", File: "x.go", Line: 5}, true
			}
			return Location{}, false
		})
		var out bytes.Buffer
		err := Run(context.Background(), Options{
			Port:          "/dev/ttyACM0",
			Symbolizer:    sym,
			DisableInput:  true,
			NormalizeCRLF: &rawCRLF,
			Output:        &out,
			Stderr:        io.Discard,
			Quiet:         true,
			Serial:        be,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := "panic: runtime error at 0x1000: bad\r\n[llgo: panic at main.f (x.go:5)]\n"
		if out.String() != want {
			t.Fatalf("got %q, want %q", out.String(), want)
		}
	})
}
