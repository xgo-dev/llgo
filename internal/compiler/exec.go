package compiler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

// ExecStats accounts for child calls within a single build, including
// concurrent package and runtime actions. It is never part of a cache key.
type ExecStats struct {
	Processes, BytesSent, BytesReceived, StartNanos atomic.Int64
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
	Args []string
}

func (*Exec) Close() error { return nil }

// The wire format is private to a pair of tools. Protocol changes must not
// change any of the driver's semantic cache keys.
const protocolVersion = 2

type artifactRef struct {
	Kind    string
	Version uint32
	Digest  [32]byte
}

type frame struct {
	Ref  artifactRef
	Data []byte
}

func send(enc *gob.Encoder, kind string, payload any) error {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(payload); err != nil {
		return err
	}
	ref := artifactRef{Kind: kind, Version: protocolVersion, Digest: sha256.Sum256(buf.Bytes())}
	return enc.Encode(frame{Ref: ref, Data: buf.Bytes()})
}

func receive(dec *gob.Decoder) (*frame, error) {
	var msg frame
	if err := dec.Decode(&msg); err != nil {
		return nil, fmt.Errorf("compiler: read action: %w", err)
	}
	if msg.Ref.Version != protocolVersion {
		return nil, fmt.Errorf("compiler: unsupported protocol version %d", msg.Ref.Version)
	}
	if sha256.Sum256(msg.Data) != msg.Ref.Digest {
		return nil, errors.New("compiler: action checksum mismatch")
	}
	return &msg, nil
}

func (m *frame) decode(v any) error {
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
	cmd := exec.CommandContext(ctx, e.Path, e.Args...)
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
		stats.StartNanos.Add(time.Since(start).Nanoseconds())
		writer = countedWriter{in, &stats.BytesSent}
		reader = io.TeeReader(out, countedWriter{io.Discard, &stats.BytesReceived})
	}
	enc, dec := gob.NewEncoder(writer), gob.NewDecoder(reader)
	var msg *frame
	err = send(enc, kind, input)
	for err == nil {
		msg, err = receive(dec)
		if err != nil || msg.Ref.Kind != "body" {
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
	if msg.Ref.Kind != kind+".result" {
		return fmt.Errorf("compiler: unexpected %q response to %s", msg.Ref.Kind, kind)
	}
	return msg.decode(output)
}

// Serve executes exactly one action. stdin and stdout are reserved for the
// protocol. Tool failures go to stderr and must cause a non-zero exit.
func Serve(ctx context.Context, in io.Reader, out io.Writer, open BackendFactory) error {
	dec := gob.NewDecoder(in)
	msg, err := receive(dec)
	if err != nil {
		return err
	}
	enc := gob.NewEncoder(out)
	switch msg.Ref.Kind {
	case "lower":
		return serveLower(ctx, msg, dec, enc)
	case "emit":
		return serveEmit(ctx, msg, enc, open)
	case "compile":
		return serveCompile(ctx, msg, enc)
	case "analyze":
		return serveAnalysis(ctx, msg, enc)
	default:
		return fmt.Errorf("compiler: unknown action %q", msg.Ref.Kind)
	}
}
