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
	"time"
)

// Exec runs one action per process using a matching compiler from the same
// toolchain. A failed action is never retried in the driver process.
type Exec struct {
	Path string
	Args []string
}

func (*Exec) Close() error { return nil }

// The wire format is private to a pair of tools. Protocol changes must not
// change any of the driver's semantic cache keys.
const protocolVersion = 1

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
	if err := ctx.Err(); err != nil {
		return err
	}
	var buf, stderr bytes.Buffer
	if err := send(gob.NewEncoder(&buf), kind, input); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, e.Path, e.Args...)
	cmd.Stdin = &buf
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("compiler: %s subprocess: %w: %s", kind, err, strings.TrimSpace(stderr.String()))
	}
	msg, err := receive(gob.NewDecoder(bytes.NewReader(data)))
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
func Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	msg, err := receive(gob.NewDecoder(in))
	if err != nil {
		return err
	}
	enc := gob.NewEncoder(out)
	switch msg.Ref.Kind {
	case "compile":
		return serveCompile(ctx, msg, enc)
	case "analyze":
		return serveAnalysis(ctx, msg, enc)
	default:
		return fmt.Errorf("compiler: unknown action %q", msg.Ref.Kind)
	}
}
