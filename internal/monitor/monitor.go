// Package monitor implements a pure-Go serial monitor with automatic
// panic/backtrace address detection and DWARF/ELF/PCLN symbolization.
package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/internal/flash"
	"github.com/xgo-dev/llgo/target"
)

const (
	defaultBaudRate       = 115200
	defaultWaitTime       = 3 * time.Second
	defaultPollInterval   = 50 * time.Millisecond
	defaultReconnectDelay = 200 * time.Millisecond
)

// Options configures a live serial monitoring session.
type Options struct {
	Spec           *target.Spec        // Optional resolved target spec (supplies SerialPort USB VID/PID filters).
	Port           string              // Explicit serial port or comma-separated candidates (empty for auto-discovery).
	SerialPorts    []string            // Optional explicit USB VID:PID list overriding Spec.SerialPort.
	BaudRate       int                 // Baud rate; defaults to 115200.
	Executable     string              // Optional ELF/Mach-O/PE path for panic/backtrace symbolization.
	PCLNTab        string              // Optional explicit .pclntab sidecar path.
	Symbolizer     Symbolizer          // Optional pre-built or mock symbolizer (takes precedence over Executable).
	WaitTime       time.Duration       // Max time to wait while opening the initial serial connection (default 3s).
	PollInterval   time.Duration       // Retry interval when opening a serial port (default 50ms).
	Reconnect      bool                // Reconnect automatically after serial EOF or device reset until ctx cancels.
	ReconnectDelay time.Duration       // Delay between reconnect attempts (default 200ms).
	MaxReconnects  int                 // Maximum reconnect cycles when Reconnect is true (0 = unlimited).
	NormalizeCRLF  *bool               // Normalize CRLF to LF in serial output (defaults to true).
	Quiet          bool                // Suppress connection status banners.
	Verbose        bool                // Print verbose diagnostics to Stderr.
	Input          io.Reader           // Interactive input stream; defaults to platform TTY unless DisableInput is true.
	DisableInput   bool                // Disable reading interactive input / opening the host TTY.
	Output         io.Writer           // Serial output destination; defaults to os.Stdout.
	Stderr         io.Writer           // Diagnostic message destination; defaults to os.Stderr.
	Serial         flash.SerialBackend // Optional injectable serial backend (defaults to OS backend).
}

// Run opens the configured serial port, streams output through the optional
// panic/backtrace symbolizer to opts.Output, and forwards interactive input to
// the target until ctx is canceled, Ctrl-C (0x03) is received, or the stream
// reaches EOF (when Reconnect is false).
//
// If ctx is canceled after connecting, Run closes the serial port cleanly and
// returns nil; if ctx is canceled before a connection is established, Run
// returns ctx.Err().
func Run(ctx context.Context, opts Options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	baud := opts.BaudRate
	if baud <= 0 {
		baud = defaultBaudRate
	}
	waitTime := opts.WaitTime
	if waitTime <= 0 {
		waitTime = defaultWaitTime
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	reconnectDelay := opts.ReconnectDelay
	if reconnectDelay <= 0 {
		reconnectDelay = defaultReconnectDelay
	}
	normalizeCRLF := true
	if opts.NormalizeCRLF != nil {
		normalizeCRLF = *opts.NormalizeCRLF
	}
	output := opts.Output
	if output == nil {
		output = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	backend := opts.Serial
	if backend == nil {
		backend = flash.DefaultSerialBackend()
	}

	sym := opts.Symbolizer
	if sym == nil && opts.Executable != "" {
		loaded, err := OpenSymbolizerWithPCLN(opts.Executable, opts.PCLNTab)
		if err != nil {
			if opts.Verbose {
				fmt.Fprintf(stderr, "monitor: symbolizer unavailable for %s: %v\n", opts.Executable, err)
			}
		} else {
			sym = loaded
		}
	}

	usbIDs := opts.SerialPorts
	if len(usbIDs) == 0 && opts.Spec != nil {
		usbIDs = opts.Spec.SerialPort
	}

	portName, err := flash.SelectPortByIDs(opts.Port, usbIDs, backend.ListPorts)
	if err != nil {
		return fmt.Errorf("monitor: failed to find port: %w", err)
	}

	if opts.Verbose {
		fmt.Fprintf(stderr, "Connecting to %s at %d baud\n", portName, baud)
	}

	conn, err := openWithRetry(ctx, backend, portName, baud, waitTime, pollInterval)
	if err != nil {
		return err
	}

	if !opts.Quiet {
		fmt.Fprintf(stderr, "Connected to %s. Press Ctrl-C to exit.\n", portName)
	}

	sessionCtx, cancelSession := context.WithCancel(ctx)
	defer cancelSession()

	var (
		portMu  sync.Mutex
		curConn = conn
	)
	getConn := func() flash.SerialPort {
		portMu.Lock()
		defer portMu.Unlock()
		return curConn
	}
	setConn := func(next flash.SerialPort) {
		portMu.Lock()
		old := curConn
		curConn = next
		portMu.Unlock()
		if old != nil && old != next {
			_ = old.Close()
		}
	}
	closeCurrent := func() {
		setConn(nil)
	}
	defer closeCurrent()

	// Ensure context cancellation immediately unblocks any pending serial Read.
	watchDone := make(chan struct{})
	go func() {
		select {
		case <-sessionCtx.Done():
			closeCurrent()
		case <-watchDone:
		}
	}()
	defer close(watchDone)

	// Optional interactive input forwarding goroutine.
	var inputCloser io.Closer
	var inputWG sync.WaitGroup
	inputErrCh := make(chan error, 1)
	if !opts.DisableInput {
		inReader := opts.Input
		if inReader == nil {
			tty, err := openInteractiveTTY()
			if err != nil {
				return fmt.Errorf("monitor: failed to open TTY: %w", err)
			}
			inReader = tty
			inputCloser = tty
		}
		inputWG.Add(1)
		go func() {
			defer inputWG.Done()
			buf := make([]byte, 256)
			for {
				n, rerr := inReader.Read(buf)
				if n > 0 {
					chunk := buf[:n]
					if idx := bytes.IndexByte(chunk, 0x03); idx >= 0 {
						// Ctrl-C in raw input ends the monitoring session cleanly.
						if idx > 0 {
							if c := getConn(); c != nil {
								_, _ = c.Write(chunk[:idx])
							}
						}
						cancelSession()
						return
					}
					if c := getConn(); c != nil {
						if _, werr := c.Write(chunk); werr != nil && !opts.Reconnect && sessionCtx.Err() == nil {
							select {
							case inputErrCh <- fmt.Errorf("monitor: serial write error: %w", werr):
							default:
							}
							cancelSession()
							return
						}
					}
				}
				if rerr != nil {
					// Input EOF (for example stdin=/dev/null or a finite test buffer)
					// simply stops input forwarding without aborting serial output.
					if errors.Is(rerr, io.EOF) || sessionCtx.Err() != nil {
						return
					}
					select {
					case inputErrCh <- fmt.Errorf("monitor: input read error: %w", rerr):
					default:
					}
					cancelSession()
					return
				}
			}
		}()
	}

	cleanupInput := func() {
		if inputCloser != nil {
			_ = inputCloser.Close()
		}
		if opts.Input == nil {
			inputWG.Wait()
		}
	}
	defer cleanupInput()

	sw := NewSymbolizingWriter(output, sym, normalizeCRLF)
	readBuf := make([]byte, 4096)
	reconnects := 0

	for {
		active := getConn()
		if active == nil {
			if sessionCtx.Err() != nil {
				_ = sw.Flush()
				break
			}
			return errors.New("monitor: serial connection closed unexpectedly")
		}

		n, rerr := active.Read(readBuf)
		if n > 0 {
			if _, werr := sw.Write(readBuf[:n]); werr != nil {
				cancelSession()
				return fmt.Errorf("monitor: output write error: %w", werr)
			}
		}
		if rerr == nil {
			continue
		}

		if err := sw.Flush(); err != nil && sessionCtx.Err() == nil {
			cancelSession()
			return fmt.Errorf("monitor: output flush error: %w", err)
		}

		if sessionCtx.Err() != nil {
			break
		}

		if !opts.Reconnect {
			cancelSession()
			if errors.Is(rerr, io.EOF) {
				return nil
			}
			return fmt.Errorf("monitor: serial read error: %w", rerr)
		}

		if opts.MaxReconnects > 0 && reconnects >= opts.MaxReconnects {
			cancelSession()
			if errors.Is(rerr, io.EOF) {
				return nil
			}
			return fmt.Errorf("monitor: serial read error after %d reconnects: %w", reconnects, rerr)
		}
		reconnects++

		if !opts.Quiet {
			fmt.Fprintf(stderr, "Disconnected from %s, waiting to reconnect...\n", portName)
		}
		closeCurrent()

		nextConn, ok := waitReconnect(sessionCtx, backend, opts.Port, usbIDs, &portName, baud, reconnectDelay)
		if !ok {
			break
		}
		setConn(nextConn)
		if !opts.Quiet {
			fmt.Fprintf(stderr, "Reconnected to %s.\n", portName)
		}
	}

	select {
	case err := <-inputErrCh:
		return err
	default:
		if opts.Verbose {
			fmt.Fprintf(stderr, "\nDisconnected from %s\n", portName)
		}
		return nil
	}
}

func openWithRetry(ctx context.Context, backend flash.SerialBackend, port string, baud int, waitTime, pollInterval time.Duration) (flash.SerialPort, error) {
	deadline := time.Now().Add(waitTime)
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, err := backend.Open(port, flash.SerialMode{BaudRate: baud})
		if err == nil {
			return conn, nil
		}
		lastErr = err
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("monitor: failed to open port %s: %w", port, lastErr)
		}
		wait := pollInterval
		if wait > remaining {
			wait = remaining
		}
		if err := sleepMonitor(ctx, wait); err != nil {
			return nil, err
		}
	}
}

func waitReconnect(ctx context.Context, backend flash.SerialBackend, requested string, usbIDs []string, portName *string, baud int, delay time.Duration) (flash.SerialPort, bool) {
	for {
		if err := sleepMonitor(ctx, delay); err != nil {
			return nil, false
		}
		if cand, err := flash.SelectPortByIDs(requested, usbIDs, backend.ListPorts); err == nil && cand != "" {
			*portName = cand
		}
		conn, err := backend.Open(*portName, flash.SerialMode{BaudRate: baud})
		if err == nil {
			return conn, true
		}
	}
}

func sleepMonitor(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
