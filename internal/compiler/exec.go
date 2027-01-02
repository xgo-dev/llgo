package compiler

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/internal/execgroup"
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
const (
	protocolVersion   = 12
	streamCopyBufSize = 32 << 10
)

// Payloads up to streamSpillThreshold remain in a single heap buffer without
// touching disk. Giant gob-encoded frames (> 16 MiB) spill transparently to a
// temporary file so huge GoIR packages and LIR CGUs are never double-buffered
// in Go heap. Declared as a var so unit tests can exercise spilling quickly.
var streamSpillThreshold uint64 = 16 << 20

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
	size int64
	file *os.File
	path string
}

type releasablePayload interface {
	releasePayload()
}

type frameSpillWriter struct {
	hash hash.Hash
	size uint64
	buf  bytes.Buffer
	file *os.File
	path string
	bw   *bufio.Writer
}

func newFrameSpillWriter() *frameSpillWriter {
	return &frameSpillWriter{hash: sha256.New()}
}

func (w *frameSpillWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.file == nil && w.size+uint64(len(p)) > streamSpillThreshold {
		if err := w.spill(); err != nil {
			return 0, err
		}
	}
	var (
		n   int
		err error
	)
	if w.file != nil {
		n, err = w.bw.Write(p)
	} else {
		n, err = w.buf.Write(p)
	}
	if n > 0 {
		_, _ = w.hash.Write(p[:n])
		w.size += uint64(n)
	}
	return n, err
}

func (w *frameSpillWriter) spill() error {
	f, err := os.CreateTemp("", "llgo-ipc-*")
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, streamCopyBufSize)
	if w.buf.Len() > 0 {
		if _, err := bw.Write(w.buf.Bytes()); err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			return err
		}
	}
	w.buf = bytes.Buffer{}
	w.file = f
	w.path = f.Name()
	w.bw = bw
	return nil
}

func (w *frameSpillWriter) writeTo(dst io.Writer) error {
	if w.file == nil {
		if w.buf.Len() == 0 {
			return nil
		}
		_, err := dst.Write(w.buf.Bytes())
		return err
	}
	if err := w.bw.Flush(); err != nil {
		return err
	}
	if _, err := w.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	buf := make([]byte, streamCopyBufSize)
	_, err := io.CopyBuffer(dst, w.file, buf)
	return err
}

func (w *frameSpillWriter) close() {
	if w.file != nil {
		_ = w.file.Close()
		_ = os.Remove(w.path)
		w.file = nil
		w.path = ""
		w.bw = nil
	}
	w.buf = bytes.Buffer{}
}

func send(w io.Writer, kind string, payload any) error {
	var h frameHeader
	h.Version = protocolVersion
	if len(kind) == 0 || len(kind) > len(h.Kind) || strings.IndexByte(kind, 0) >= 0 {
		return fmt.Errorf("compiler: invalid action %q", kind)
	}
	copy(h.Kind[:], kind)
	if data, raw := payload.([]byte); raw {
		h.Size = uint64(len(data))
		h.Digest = sha256.Sum256(data)
		if err := binary.Write(w, binary.LittleEndian, &h); err != nil {
			return err
		}
		if len(data) == 0 {
			return nil
		}
		_, err := w.Write(data)
		return err
	}
	sw := newFrameSpillWriter()
	defer sw.close()
	if err := gob.NewEncoder(sw).Encode(payload); err != nil {
		return err
	}
	h.Size = sw.size
	sw.hash.Sum(h.Digest[:0])
	if err := binary.Write(w, binary.LittleEndian, &h); err != nil {
		return err
	}
	return sw.writeTo(w)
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
	kind := strings.TrimRight(string(h.Kind[:]), "\x00")
	if h.Size <= streamSpillThreshold {
		data := make([]byte, int(h.Size))
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, err
		}
		if sha256.Sum256(data) != h.Digest {
			return nil, errors.New("compiler: action checksum mismatch")
		}
		return &frame{Kind: kind, Data: data}, nil
	}
	// Stream oversized frames directly to a temporary file while hashing so
	// truncated/corrupt headers or multi-megabyte payloads never double-buffer
	// in Go heap before gob decoding.
	f, err := os.CreateTemp("", "llgo-ipc-*")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(path)
	}
	bw := bufio.NewWriterSize(f, streamCopyBufSize)
	hasher := sha256.New()
	copyBuf := make([]byte, streamCopyBufSize)
	n, err := io.CopyBuffer(io.MultiWriter(bw, hasher), io.LimitReader(r, int64(h.Size)), copyBuf)
	if err != nil {
		cleanup()
		return nil, err
	}
	if uint64(n) != h.Size {
		cleanup()
		return nil, io.ErrUnexpectedEOF
	}
	if err := bw.Flush(); err != nil {
		cleanup()
		return nil, err
	}
	var sum [sha256.Size]byte
	hasher.Sum(sum[:0])
	if sum != h.Digest {
		cleanup()
		return nil, errors.New("compiler: action checksum mismatch")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, err
	}
	return &frame{Kind: kind, size: int64(h.Size), file: f, path: path}, nil
}

func (m *frame) decode(v any) error {
	if dst, ok := v.(*[]byte); ok {
		if m.file == nil {
			*dst = m.Data
			return nil
		}
		if _, err := m.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		data := make([]byte, int(m.size))
		if _, err := io.ReadFull(m.file, data); err != nil {
			return err
		}
		*dst = data
		return nil
	}
	if m.file != nil {
		if _, err := m.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return gob.NewDecoder(bufio.NewReaderSize(m.file, streamCopyBufSize)).Decode(v)
	}
	return gob.NewDecoder(bytes.NewReader(m.Data)).Decode(v)
}

func (m *frame) close() {
	if m == nil {
		return
	}
	m.Data = nil
	if m.file != nil {
		_ = m.file.Close()
		_ = os.Remove(m.path)
		m.file = nil
		m.path = ""
	}
}

func (e *Exec) invoke(ctx context.Context, kind string, input, output any) error {
	return e.exchangeWith(ctx, kind, input, output, "", nil)
}

func (e *Exec) exchange(ctx context.Context, kind string, input, output any, bodies *BodySource) error {
	var onMsg func(*frame, io.Writer) error
	if bodies != nil {
		onMsg = bodies.respond
	}
	return e.exchangeWith(ctx, kind, input, output, "body", onMsg)
}

// On Windows a canceled clang may still hold its output open briefly
// after the worker exits. Retry sharing failures for at most 630 ms.
func removeEmitDir(dir string) {
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		if os.RemoveAll(dir) == nil || runtime.GOOS != "windows" || delay > 320*time.Millisecond {
			return
		}
		time.Sleep(delay)
	}
}

func (e *Exec) exchangeWith(ctx context.Context, kind string, input, output any, reqKind string, onMsg func(*frame, io.Writer) error) error {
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
	cancellableEmit := kind == "emit" && ctx.Done() != nil
	if emit, ok := input.(*emitInput); ok && cancellableEmit && (emit.Options.EmitObject || emit.Options.EmitBitcode) {
		// A killed worker can't run deferred cleanups. Give the worker
		// and clang a private subtree the driver owns until Wait returns.
		dir, err := os.MkdirTemp(emit.Config.TempDir, "llgo-emit-*")
		if err != nil {
			return fmt.Errorf("compiler: create emission directory: %w", err)
		}
		defer removeEmitDir(dir)
		emit.Config.TempDir = dir
		cmd.Env = append(cmd.Environ(), "TMPDIR="+dir, "TMP="+dir, "TEMP="+dir)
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
	// Only emission launches external tools. Put the worker and any
	// clang/cc1/llc descendants in one cancellation scope.
	start := time.Now()
	var release func()
	if cancellableEmit {
		release, err = execgroup.Start(cmd)
	} else {
		err = cmd.Start()
	}
	if err != nil {
		return fmt.Errorf("compiler: start %s: %w", kind, err)
	}
	if release != nil {
		defer release()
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
	if rel, ok := input.(releasablePayload); ok {
		rel.releasePayload()
	}
	input = nil
	for err == nil {
		msg, err = receive(dec)
		if err != nil || onMsg == nil || msg.Kind != reqKind {
			break
		}
		err = onMsg(msg, enc)
		msg.close()
		msg = nil
	}
	defer msg.close()
	// End the conversation even if a body/export lookup failed. Do not return an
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
	defer msg.close()
	enc := out
	switch msg.Kind {
	case "lower":
		return serveLower(ctx, msg, dec, enc)
	case "emit":
		return serveEmit(ctx, msg, enc, open)
	case "compile":
		return serveCompile(ctx, msg, dec, enc)
	case "analyze":
		return serveAnalysis(ctx, msg, enc)
	default:
		return fmt.Errorf("compiler: unknown action %q", msg.Kind)
	}
}
