# Multi-breakpoint hit-sequence tracer over the emu gdb stub.
# Usage: python3 gdb-trace-bps.py PORT OUTFILE SECONDS addr1 addr2 ...
# Records the order of breakpoint hits (PC read from the 'g' register packet,
# index 32) and prints a summary: hit counts per address, first-hit order.
import socket, sys, time

def frame(sock, cmd):
    cs = sum(cmd.encode()) & 0xff
    sock.sendall(b'+')
    sock.sendall(f'${cmd}#{cs:02x}'.encode())
    buf = b''
    while True:
        buf += sock.recv(4096)
        if b'#' in buf and b'$' in buf:
            end = buf.index(b'#')
            if len(buf) >= end + 3:
                break
    payload = buf[buf.index(b'$')+1:buf.index(b'#')]
    sock.sendall(b'+')
    return payload.decode()

port = int(sys.argv[1]); out = sys.argv[2]
dur = float(sys.argv[3]); addrs = sys.argv[4:]

s = socket.create_connection(('127.0.0.1', port), timeout=30)
s.settimeout(30)
frame(s, 'qSupported:swbreak+')
for a in addrs:
    print('bp', a, frame(s, f'Z0,{a},4'), file=sys.stderr)

hits = []
t0 = time.time()
s.settimeout(dur)
while time.time() - t0 < dur:
    try:
        stop = frame(s, 'c')
    except socket.timeout:
        break
    if 'T05' not in stop and 'T02' not in stop:
        hits.append(('stop:' + stop[:12],))
        break
    regs = frame(s, 'g')
    w = [regs[i:i+8] for i in range(0, len(regs), 8)]
    if len(w) > 32:
        pc = int.from_bytes(bytes.fromhex(w[32]), 'little')
        a0 = int.from_bytes(bytes.fromhex(w[14]), 'little')
        ra = int.from_bytes(bytes.fromhex(w[1]), 'little')
        hits.append((pc, a0))
        # re-arm: emu swbreak may need re-insert; harmless if idempotent
        frame(s, f'Z0,{pc:x},4')
s.close()
with open(out, 'w') as f:
    f.write('addrs: ' + ' '.join(addrs) + '\n')
    f.write('hits: ' + ' '.join('%s/a0=%s' % (hex(h[0]), hex(h[1])) for h in hits if isinstance(h, tuple)) + '\n')
    from collections import Counter
    cnt = Counter(h[0] for h in hits if isinstance(h, tuple))
    for a, c in cnt.most_common():
        f.write('0x%x: %d\n' % (a, c))
print('done', len(hits), file=sys.stderr)
