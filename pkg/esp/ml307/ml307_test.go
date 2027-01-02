package ml307

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

type fakeLink struct {
	chunks   [][]byte
	writes   [][]byte
	writeErr error
	readErr  error
	flushErr error
	flushed  int
}

func (f *fakeLink) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	f.writes = append(f.writes, append([]byte(nil), p...))
	return len(p), nil
}
func (f *fakeLink) Read(p []byte, timeoutMs int) (int, error) {
	if f.readErr != nil {
		return 0, f.readErr
	}
	if len(f.chunks) == 0 {
		return 0, nil
	}
	c := f.chunks[0]
	f.chunks = f.chunks[1:]
	n := copy(p, c)
	return n, nil
}
func (f *fakeLink) FlushInput() error { f.flushed++; return f.flushErr }

type fakeCtrl struct {
	dtr, power []bool
	err        error
}

func (c *fakeCtrl) SetDTR(high bool) error {
	if c.err != nil {
		return c.err
	}
	c.dtr = append(c.dtr, high)
	return nil
}
func (c *fakeCtrl) SetPower(on bool) error {
	if c.err != nil {
		return c.err
	}
	c.power = append(c.power, on)
	return nil
}

func newTestModem(t *testing.T, l *fakeLink, c Control) *Modem {
	t.Helper()
	m, err := New(l, c)
	if err != nil {
		t.Fatal(err)
	}
	m.SetSleep(func(time.Duration) {})
	return m
}

func TestATAndStatus(t *testing.T) {
	l := &fakeLink{chunks: [][]byte{
		[]byte("AT\r\r\nOK\r\n"),
		[]byte("CMCC / ML307Y\r\nOK\r\n"),
		[]byte("ML307Y-DL\r\nOK\r\n"),
		[]byte("+CEREG: 2,1,\"1234\",\"5678\",7\r\n\r\nOK\r\n"),
		[]byte("+CEREG: 0,0\r\nOK\r\n"),
	}}
	m := newTestModem(t, l, nil)
	text, err := m.AT("AT", 50)
	if err != nil || !bytes.Contains([]byte(text), []byte("OK")) {
		t.Fatalf("AT = %q, %v", text, err)
	}
	if string(l.writes[0]) != "AT\r\n" {
		t.Fatalf("write = %q", l.writes[0])
	}
	if text, err := m.ATI(50); err != nil || !bytes.Contains([]byte(text), []byte("ML307Y")) {
		t.Fatalf("ATI = %q, %v", text, err)
	}
	if text, err := m.GMR(50); err != nil || !bytes.Contains([]byte(text), []byte("DL")) {
		t.Fatalf("GMR = %q, %v", text, err)
	}
	reg, err := m.CEReg(50)
	if err != nil || reg.Stat != 1 || !reg.Registered {
		t.Fatalf("CEReg = %+v, %v", reg, err)
	}
	reg, err = m.CEReg(50)
	if err != nil || reg.Stat != 0 || reg.Registered {
		t.Fatalf("CEReg2 = %+v, %v", reg, err)
	}
}

func TestATErrorsAndTimeout(t *testing.T) {
	l := &fakeLink{chunks: [][]byte{
		[]byte("ERROR\r\n"),
		[]byte("+CME ERROR: 4\r\n"),
		[]byte("garbage\r\n"),
		[]byte("+CEREG: bad\r\nOK\r\n"),
	}}
	m := newTestModem(t, l, nil)
	if _, err := m.AT("X", 50); !errors.Is(err, ErrATError) {
		t.Fatalf("ERROR = %v", err)
	}
	if _, err := m.AT("X", 50); !errors.Is(err, ErrCMEError) {
		t.Fatalf("CME = %v", err)
	}
	if _, err := newTestModem(t, &fakeLink{}, nil).AT("X", 2); !errors.Is(err, ErrTimeout) {
		t.Fatalf("timeout = %v", err)
	}
	if _, err := m.CEReg(50); !errors.Is(err, ErrBadURC) {
		t.Fatalf("bad cereg = %v", err)
	}
	if _, err := m.AT("", 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("empty = %v", err)
	}
	if _, err := m.AT("AT", 0); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("timeout0 = %v", err)
	}
	if _, err := New(nil, nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("New nil = %v", err)
	}
	var nilm *Modem
	if _, err := nilm.AT("AT", 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil AT = %v", err)
	}
	if err := nilm.Send(1, []byte("x"), 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Send = %v", err)
	}
	if _, err := nilm.Recv(1, 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Recv = %v", err)
	}
	if _, err := nilm.ATI(10); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil ATI = %v", err)
	}
	if _, err := nilm.GMR(10); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil GMR = %v", err)
	}
	if _, err := nilm.CEReg(10); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil CEReg = %v", err)
	}
	if err := nilm.CloseTCP(1, 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil CloseTCP = %v", err)
	}

	// Link write/flush/read failures.
	boom := errors.New("boom")
	l = &fakeLink{flushErr: boom}
	m = newTestModem(t, l, nil)
	if _, err := m.AT("AT", 10); !errors.Is(err, boom) {
		t.Fatalf("flush err = %v", err)
	}
	l = &fakeLink{writeErr: boom}
	m = newTestModem(t, l, nil)
	if _, err := m.AT("AT", 10); !errors.Is(err, boom) {
		t.Fatalf("write err = %v", err)
	}
	l = &fakeLink{readErr: boom}
	m = newTestModem(t, l, nil)
	if _, err := m.AT("AT", 10); !errors.Is(err, boom) {
		t.Fatalf("read err = %v", err)
	}
}

func TestPowerAndWake(t *testing.T) {
	l := &fakeLink{}
	c := &fakeCtrl{}
	m := newTestModem(t, l, c)
	if err := m.PowerOn(); err != nil {
		t.Fatal(err)
	}
	if len(c.dtr) != 1 || c.dtr[0] != false || len(c.power) != 1 || !c.power[0] {
		t.Fatalf("power ctrl = %+v", c)
	}
	if err := m.Wake(); err != nil {
		t.Fatal(err)
	}
	if len(c.dtr) < 3 || c.dtr[1] != true || c.dtr[2] != false {
		t.Fatalf("wake dtr = %v", c.dtr)
	}
	if err := m.PowerOff(); err != nil {
		t.Fatal(err)
	}
	if len(c.power) != 2 || c.power[1] != false {
		t.Fatalf("poweroff = %v", c.power)
	}
	if err := m.PowerCycle(time.Millisecond, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if len(c.power) != 4 || c.power[2] != false || c.power[3] != true {
		t.Fatalf("cycle = %v", c.power)
	}

	noc := newTestModem(t, &fakeLink{}, nil)
	if err := noc.Wake(); !errors.Is(err, ErrNoControl) {
		t.Fatalf("Wake no ctrl = %v", err)
	}
	if err := noc.PowerOn(); !errors.Is(err, ErrNoControl) {
		t.Fatalf("PowerOn no ctrl = %v", err)
	}
	if err := noc.PowerOff(); !errors.Is(err, ErrNoControl) {
		t.Fatalf("PowerOff no ctrl = %v", err)
	}
	if err := noc.PowerCycle(time.Millisecond, time.Millisecond); !errors.Is(err, ErrNoControl) {
		t.Fatalf("PowerCycle no ctrl = %v", err)
	}

	bad := newTestModem(t, &fakeLink{}, &fakeCtrl{err: errors.New("gpio")})
	if err := bad.Wake(); err == nil {
		t.Fatal("expected Wake error")
	}
	if err := bad.PowerOn(); err == nil {
		t.Fatal("expected PowerOn error")
	}
	if err := bad.PowerOff(); err == nil {
		t.Fatal("expected PowerOff error")
	}

	ok := newTestModem(t, &fakeLink{chunks: [][]byte{[]byte("OK\r\n")}}, c)
	if err := ok.Init(50); err != nil {
		t.Fatalf("Init = %v", err)
	}
	no := newTestModem(t, &fakeLink{}, c)
	if err := no.Init(1); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Init timeout = %v", err)
	}
	if err := no.Init(0); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("Init 0 = %v", err)
	}
}

func TestOpenTCP(t *testing.T) {
	// +MIPOPEN in the same reply as OK.
	l := &fakeLink{chunks: [][]byte{[]byte("+MIPOPEN: 1,0\r\nOK\r\n")}}
	m := newTestModem(t, l, nil)
	if err := m.OpenTCP(1, "example.com", 80, 1000); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(l.writes[0], []byte("AT+MIPOPEN=1,\"TCP\",\"example.com\",80,1,0,0\r\n")) {
		t.Fatalf("open cmd = %q", l.writes[0])
	}

	// OK first, +MIPOPEN in the next chunk.
	l = &fakeLink{chunks: [][]byte{[]byte("OK\r\n"), []byte("+MIPOPEN: 2,0\r\n")}}
	m = newTestModem(t, l, nil)
	if err := m.OpenTCP(2, "h", 1234, 2000); err != nil {
		t.Fatal(err)
	}

	// Connect failure code.
	l = &fakeLink{chunks: [][]byte{[]byte("+MIPOPEN: 1,3\r\nOK\r\n")}}
	m = newTestModem(t, l, nil)
	if err := m.OpenTCP(1, "h", 80, 1000); !errors.Is(err, ErrConnect) {
		t.Fatalf("connect fail = %v", err)
	}
	l = &fakeLink{chunks: [][]byte{[]byte("OK\r\n"), []byte("+MIPOPEN: 1,3\r\n")}}
	m = newTestModem(t, l, nil)
	if err := m.OpenTCP(1, "h", 80, 1000); !errors.Is(err, ErrConnect) {
		t.Fatalf("connect fail2 = %v", err)
	}

	// Wrong fd in URC then timeout.
	l = &fakeLink{chunks: [][]byte{[]byte("OK\r\n"), []byte("+MIPOPEN: 2,0\r\n")}}
	m = newTestModem(t, l, nil)
	if err := m.OpenTCP(1, "h", 80, 1); !errors.Is(err, ErrTimeout) {
		t.Fatalf("open timeout = %v", err)
	}

	for _, tc := range []struct {
		fd       int
		host     string
		port, tm int
	}{
		{-1, "h", 80, 10}, {6, "h", 80, 10}, {1, "", 80, 10}, {1, "h", 0, 10}, {1, "h", 70000, 10}, {1, "h", 80, 0},
	} {
		if err := m.OpenTCP(tc.fd, tc.host, tc.port, tc.tm); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("OpenTCP %+v = %v", tc, err)
		}
	}
}

func TestSendAndRecv(t *testing.T) {
	l := &fakeLink{chunks: [][]byte{
		[]byte("+MIPSEND: 1,5\r\n> "),
		[]byte("OK\r\n"),
	}}
	m := newTestModem(t, l, nil)
	if err := m.Send(1, []byte("hello"), 100); err != nil {
		t.Fatal(err)
	}
	if len(l.writes) != 2 || !bytes.Equal(l.writes[1], []byte("hello")) {
		t.Fatalf("writes = %q", l.writes)
	}

	// Prompt followed by CME error.
	l = &fakeLink{chunks: [][]byte{[]byte("+CME ERROR: 553\r\n")}}
	m = newTestModem(t, l, nil)
	if err := m.Send(1, []byte("x"), 100); !errors.Is(err, ErrCMEError) {
		t.Fatalf("send cme = %v", err)
	}
	// Prompt timeout.
	l = &fakeLink{}
	m = newTestModem(t, l, nil)
	if err := m.Send(1, []byte("x"), 1); !errors.Is(err, ErrPrompt) {
		t.Fatalf("send prompt timeout = %v", err)
	}
	// Invalid args.
	if err := m.Send(-1, []byte("x"), 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatal("fd")
	}
	if err := m.Send(1, nil, 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatal("empty data")
	}
	if err := m.Send(1, []byte("x"), 0); !errors.Is(err, ErrInvalidArg) {
		t.Fatal("timeout")
	}
	if err := (&Modem{}).Send(1, []byte("x"), 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatal("nil link")
	}

	// Recv TCP payload across chunks, then UDP, then disconnect.
	l = &fakeLink{chunks: [][]byte{
		[]byte("+MIPURC: \"rtcp\",1,5,HEL"),
		[]byte("LO\r\n"),
		[]byte("+MIPURC: \"rudp\",2,3,abc\r\n"),
		[]byte("+MIPURC: \"disconn\",1,7\r\n"),
	}}
	m = newTestModem(t, l, nil)
	got, err := m.Recv(1, 100)
	if err != nil || string(got) != "HELLO" {
		t.Fatalf("Recv tcp = %q, %v", got, err)
	}
	got, err = m.Recv(2, 100)
	if err != nil || string(got) != "abc" {
		t.Fatalf("Recv udp = %q, %v", got, err)
	}
	if _, err := m.Recv(1, 100); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("Recv disconn = %v", err)
	}
	if _, err := m.Recv(1, 1); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Recv timeout = %v", err)
	}
	if _, err := m.Recv(-1, 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatal("recv fd")
	}
	if _, err := m.Recv(1, 0); !errors.Is(err, ErrInvalidArg) {
		t.Fatal("recv timeout")
	}
	if _, err := (&Modem{}).Recv(1, 10); !errors.Is(err, ErrInvalidArg) {
		t.Fatal("recv nil link")
	}

	// A URC before OK is queued and returned later.
	l = &fakeLink{chunks: [][]byte{
		[]byte("+MIPURC: \"rtcp\",3,2,hi\r\nOK\r\n"),
	}}
	m = newTestModem(t, l, nil)
	if _, err := m.AT("AT", 50); err != nil {
		t.Fatal(err)
	}
	got, err = m.Recv(3, 50)
	if err != nil || string(got) != "hi" {
		t.Fatalf("queued Recv = %q, %v", got, err)
	}

	// CloseTCP.
	l = &fakeLink{chunks: [][]byte{[]byte("OK\r\n")}}
	m = newTestModem(t, l, nil)
	if err := m.CloseTCP(1, 50); err != nil {
		t.Fatal(err)
	}
	if err := m.CloseTCP(9, 50); !errors.Is(err, ErrInvalidArg) {
		t.Fatal("close fd")
	}
	if err := m.CloseTCP(1, 0); !errors.Is(err, ErrInvalidArg) {
		t.Fatal("close timeout")
	}
}

func TestParseURCAndStub(t *testing.T) {
	u, n, err := ParseURC([]byte("+MIPURC: \"rtcp\",4,3,xyz\r\n"))
	if err != nil || u.Kind != URCRTCP || u.FD != 4 || string(u.Data) != "xyz" || n == 0 {
		t.Fatalf("ParseURC = %+v %d %v", u, n, err)
	}
	if _, _, err := ParseURC([]byte("nothing")); !errors.Is(err, ErrBadURC) {
		t.Fatalf("bad ParseURC = %v", err)
	}
	if _, err := Open(DefaultConfig()); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Open stub = %v", err)
	}
	if c := DefaultConfig(); c.Port != 1 || c.TX != 43 || c.RX != 44 || c.DTR != 21 || c.Power != 45 || c.Baud != 115200 {
		t.Fatalf("DefaultConfig = %+v", c)
	}

	// malformed URC prefixes make progress and eventually drop.
	l := &fakeLink{chunks: [][]byte{[]byte("+MIPURC: nope +MIPURC: \"rtcp\",1,1,a\r\n")}}
	m := newTestModem(t, l, nil)
	got, err := m.Recv(1, 50)
	if err != nil || string(got) != "a" {
		t.Fatalf("malformed URC = %q, %v", got, err)
	}
}

func TestInternalBranches(t *testing.T) {
	// itoa covers negative path (used only by internal callers).
	if itoa(0) != "0" || itoa(123) != "123" || itoa(-7) != "-7" {
		t.Fatal("itoa")
	}
	// parseMIPOpen malformed variants.
	for _, s := range []string{"+MIPOPEN:", "+MIPOPEN: x,0", "+MIPOPEN: 1", "+MIPOPEN: 1,", "+MIPOPEN: 1;0"} {
		if _, ok := parseMIPOpen([]byte(s), 1); ok {
			t.Fatalf("parseMIPOpen(%q) unexpectedly ok", s)
		}
	}
	if c, ok := parseMIPOpen([]byte("+MIPOPEN: 1, 0\r\n"), 1); !ok || c != 0 {
		t.Fatalf("parseMIPOpen valid = %d %v", c, ok)
	}

	// CEReg malformed lines.
	for _, reply := range []string{
		"OK\r\n",
		"+CEREG: bad\r\nOK\r\n",
		"+CEREG: 2\r\nOK\r\n",
		"+CEREG: 2,x\r\nOK\r\n",
	} {
		m := newTestModem(t, &fakeLink{chunks: [][]byte{[]byte(reply)}}, nil)
		if _, err := m.CEReg(50); !errors.Is(err, ErrBadURC) {
			t.Fatalf("CEReg(%q) = %v", reply, err)
		}
	}

	// URC malformed branches.
	cases := []string{
		"+MIPURC:",
		"+MIPURC: \"rtcp",
		"+MIPURC: \"rtcp\",1",
		"+MIPURC: \"rtcp\",1,5",
		"+MIPURC: \"rtcp\",1,5,",
		"+MIPURC: \"rtcp\",x,5,abc",
		"+MIPURC: \"rtcp\",1,x,abc",
		"+MIPURC: \"rtcp\",1,5xabc",
		"+MIPURC: \"other\",1,0,",
	}
	for _, s := range cases {
		m := &Modem{rx: []byte(s)}
		m.extractURCs()
		if len(m.urcs) != 0 {
			t.Fatalf("extractURCs(%q) = %+v", s, m.urcs)
		}
	}
	// incomplete URC remains buffered, then completes.
	m := &Modem{rx: []byte("+MIPURC: \"rtcp\",1,3,ab")}
	m.extractURCs()
	if len(m.urcs) != 0 || len(m.rx) == 0 {
		t.Fatal("incomplete URC should remain")
	}
	m.rx = append(m.rx, []byte("c\r\n")...)
	m.extractURCs()
	if len(m.urcs) != 1 || string(m.urcs[0].Data) != "abc" {
		t.Fatalf("completed URC = %+v", m.urcs)
	}
	if _, _, ok := parseUint([]byte("999999999999"), 0); ok {
		t.Fatal("parseUint overflow accepted")
	}
	if _, _, ok := parseUint([]byte("10737418241"), 0); ok {
		t.Fatal("parseUint accepted a value above 1<<30")
	}
	if v, _, ok := parseUint([]byte("1073741824"), 0); !ok || v != 1<<30 {
		t.Fatalf("parseUint boundary = %d, %v; want 1<<30", v, ok)
	}

	// PowerCycle error on power off and on.
	boom := errors.New("gpio")
	l := &fakeLink{}
	m = newTestModem(t, l, &fakeCtrl{err: boom})
	if err := m.PowerCycle(time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("PowerCycle error")
	}
	if err := m.Init(10); err == nil {
		t.Fatal("Init power error")
	}
	// fake control that fails on the second call.
	cc := &seqCtrl{}
	m = newTestModem(t, l, cc)
	if err := m.Wake(); err == nil {
		t.Fatal("Wake second DTR error")
	}
	cc = &seqCtrl{}
	m = newTestModem(t, l, cc)
	if err := m.PowerCycle(time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("PowerCycle second error")
	}

	// waitMIPOpen read error and Send write error.
	m = newTestModem(t, &fakeLink{readErr: boom}, nil)
	if err := m.waitMIPOpen(1, 10); !errors.Is(err, boom) {
		t.Fatalf("waitMIPOpen err = %v", err)
	}
	m = newTestModem(t, &fakeLink{writeErr: boom}, nil)
	if err := m.Send(1, []byte("x"), 10); !errors.Is(err, boom) {
		t.Fatalf("Send write err = %v", err)
	}
	// Send with prompt and write failure.
	l = &fakeLink{chunks: [][]byte{[]byte("> ")}}
	m = newTestModem(t, l, nil)
	l.writeErr = nil
	if err := m.Send(1, []byte("x"), 50); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Send reply timeout = %v", err)
	}

	// Recv read error.
	m = newTestModem(t, &fakeLink{readErr: boom}, nil)
	if _, err := m.Recv(1, 10); !errors.Is(err, boom) {
		t.Fatalf("Recv read err = %v", err)
	}
	// Init with link read error.
	m = newTestModem(t, &fakeLink{readErr: boom}, nil)
	if err := m.Init(1); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Init read err = %v", err)
	}
	// CloseTCP AT error.
	m = newTestModem(t, &fakeLink{chunks: [][]byte{[]byte("ERROR\r\n")}}, nil)
	if err := m.CloseTCP(1, 50); !errors.Is(err, ErrATError) {
		t.Fatalf("CloseTCP err = %v", err)
	}
	// OpenTCP AT error.
	m = newTestModem(t, &fakeLink{chunks: [][]byte{[]byte("ERROR\r\n")}}, nil)
	if err := m.OpenTCP(1, "h", 80, 50); !errors.Is(err, ErrATError) {
		t.Fatalf("OpenTCP AT err = %v", err)
	}
}

type seqCtrl struct{ n int }

func (c *seqCtrl) SetDTR(high bool) error {
	c.n++
	if c.n == 2 {
		return errors.New("second")
	}
	return nil
}
func (c *seqCtrl) SetPower(on bool) error {
	c.n++
	if c.n == 3 {
		return errors.New("third")
	}
	return nil
}

func TestClose(t *testing.T) {
	var m *Modem
	if err := m.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
	m, _ = New(&fakeLink{}, nil)
	if err := m.Close(); err != nil {
		t.Fatalf("New Close = %v", err)
	}
	calls := 0
	boom := errors.New("close boom")
	m, _ = New(&fakeLink{}, nil)
	m.close = func() error { calls++; return boom }
	if err := m.Close(); !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("Close = %v calls=%d", err, calls)
	}
	if err := m.Close(); err != nil || calls != 1 {
		t.Fatalf("second Close = %v calls=%d", err, calls)
	}
}
