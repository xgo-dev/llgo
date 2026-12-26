package compiler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

// ExecStats accounts for child calls within a single build, including
// concurrent package and runtime actions. It is never part of a cache key.
type ExecStats struct {
	Processes, BytesSent, BytesReceived atomic.Int64
	SpawnNanos                          atomic.Int64 // Cumulative time in cmd.Start across all compiler children.
}

type statsKey struct{}

func WithExecStats(ctx context.Context, stats *ExecStats) context.Context {
	return context.WithValue(ctx, statsKey{}, stats)
}

type countedWriter struct {
	io.Writer
	bytes *atomic.Int64
}

func (w countedWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.bytes.Add(int64(n))
	return n, err
}

// Exec runs one action per process using a matching compiler from the same
// toolchain. A failed action is never retried in the driver process.
type Exec struct {
	Path string
	Args []string // Empty selects llgo-compile's -action entry point.
}

func (*Exec) Close() error { return nil }

// The wire format is private to a pair of tools. Protocol changes must not
// change any of the driver's semantic cache keys.
const protocolVersion = 11

// Keep the envelope separate from the payload. In particular, never put a
// complete plan or an already encoded gob inside another gob message.
type frameHeader struct {
	Version uint32
	Kind    [16]byte
	Size    uint64
	Digest  [32]byte
}

type frame struct {
	Kind string
	Data []byte
}

func send(w io.Writer, kind string, payload any) error {
	data, raw := payload.([]byte)
	if !raw {
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(payload); err != nil {
			return err
		}
		data = buf.Bytes()
	}
	h := frameHeader{Version: protocolVersion, Size: uint64(len(data)), Digest: sha256.Sum256(data)}
	if len(kind) == 0 || len(kind) > len(h.Kind) || strings.IndexByte(kind, 0) >= 0 {
		return fmt.Errorf("compiler: invalid action %q", kind)
	}
	copy(h.Kind[:], kind)
	if err := binary.Write(w, binary.LittleEndian, &h); err != nil {
		return err
	}
	_, err := io.Copy(w, bytes.NewReader(data))
	return err
}

func receive(r io.Reader) (*frame, error) {
	var h frameHeader
	if err := binary.Read(r, binary.LittleEndian, &h); err != nil {
		return nil, fmt.Errorf("compiler: read action: %w", err)
	}
	if h.Version != protocolVersion {
		return nil, fmt.Errorf("compiler: unsupported protocol version %d", h.Version)
	}
	if h.Size > uint64(^uint(0)>>1) {
		return nil, errors.New("compiler: action too large")
	}
	// Avoid allocating an unbounded buffer on a truncated or corrupt header.
	var data []byte
	if h.Size <= 64<<20 {
		data = make([]byte, int(h.Size))
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, err
		}
	} else {
		var buf bytes.Buffer
		if _, err := io.CopyN(&buf, r, int64(h.Size)); err != nil {
			return nil, err
		}
		data = buf.Bytes()
	}
	if sha256.Sum256(data) != h.Digest {
		return nil, errors.New("compiler: action checksum mismatch")
	}
	return &frame{Kind: strings.TrimRight(string(h.Kind[:]), "\x00"), Data: data}, nil
}

func (m *frame) decode(v any) error {
	if dst, ok := v.(*[]byte); ok {
		*dst = m.Data
		return nil
	}
	return gob.NewDecoder(bytes.NewReader(m.Data)).Decode(v)
}

func (e *Exec) invoke(ctx context.Context, kind string, input, output any) error {
	return e.exchange(ctx, kind, input, output, nil)
}

func (e *Exec) exchange(ctx context.Context, kind string, input, output any, bodies *BodySource) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var stderr bytes.Buffer
	args := e.Args
	if len(args) == 0 {
		args = []string{"-action"}
	}
	cmd := exec.CommandContext(ctx, e.Path, args...)
	// PushVerify applies to the current process only. Carry the driver's
	// verification setting across the compiler boundary as well.
	if goir.VerifyEnabled() || lir.VerifyEnabled() {
		cmd.Env = append(cmd.Environ(), "LLGO_VERIFY=1")
	}
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("compiler: start %s: %w", kind, err)
	}
	var writer io.Writer = in
	var reader io.Reader = out
	if stats, _ := ctx.Value(statsKey{}).(*ExecStats); stats != nil {
		stats.Processes.Add(1)
		stats.SpawnNanos.Add(time.Since(start).Nanoseconds())
		writer = countedWriter{in, &stats.BytesSent}
		reader = io.TeeReader(out, countedWriter{io.Discard, &stats.BytesReceived})
	}
	enc, dec := writer, reader
	var msg *frame
	err = send(enc, kind, input)
	for err == nil {
		msg, err = receive(dec)
		if err != nil || msg.Kind != "body" {
			break
		}
		err = bodies.respond(msg, enc)
	}
	// End the conversation even if a body lookup failed. Do not return an
	// apparently successful result until the child has also exited cleanly.
	in.Close()
	out.Close()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil {
		return errors.Join(err, fmt.Errorf("compiler: %s subprocess: %w: %s", kind, waitErr, strings.TrimSpace(stderr.String())))
	}
	if err != nil {
		return err
	}
	if msg.Kind != kind+".result" {
		return fmt.Errorf("compiler: unexpected %q response to %s", msg.Kind, kind)
	}
	return msg.decode(output)
}

// Serve executes exactly one action. stdin and stdout are reserved for the
// protocol. Only emission uses open, which may be nil for other actions.
// Tool failures go to stderr and must cause a non-zero exit.
func Serve(ctx context.Context, in io.Reader, out io.Writer, open BackendFactory) error {
	dec := in
	msg, err := receive(dec)
	if err != nil {
		return err
	}
	enc := out
	switch msg.Kind {
	case "lower":
		return serveLower(ctx, msg, dec, enc)
	case "emit":
		return serveEmit(ctx, msg, enc, open)
	case "compile":
		return serveCompile(ctx, msg, enc)
	case "analyze":
		return serveAnalysis(ctx, msg, enc)
	default:
		return fmt.Errorf("compiler: unknown action %q", msg.Kind)
	}
}
