# One-shot breakpoint forensic: hit once, dump all registers plus the memory
# pointed to by a chosen register. Usage: python3 gdb-once.py PORT OUT PC REGIDX
import socket, sys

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
pc = sys.argv[3]; regidx = int(sys.argv[4]) if len(sys.argv) > 4 else 8

s = socket.create_connection(('127.0.0.1', port), timeout=30)
s.settimeout(30)
frame(s, 'qSupported:swbreak+')
print('bp', frame(s, f'Z0,{pc},4'), file=sys.stderr)
names = ['x0','ra','sp','gp','tp','t0','t1','t2','s0','s1','a0','a1','a2','a3','a4','a5','a6','a7',
         's2','s3','s4','s5','s6','s7','s8','s9','s10','s11','t3','t4','t5','t6']
with open(out, 'w') as f:
    for hit in range(3):
        stop = frame(s, 'c')
        f.write('stop: %s\n' % stop)
        if 'T05' not in stop:
            break
        regs = frame(s, 'g')
        w = [regs[i:i+8] for i in range(0, len(regs), 8)]
        vals = [int.from_bytes(bytes.fromhex(x), 'little') for x in w]
        for i, v in enumerate(vals[:32]):
            f.write('%-4s 0x%08x\n' % (names[i], v))
        ptr = vals[regidx]
        f.write('reg[%d]=0x%x dump:\n' % (regidx, ptr))
        if 0x1000 < ptr < 0x40000000:
            d = frame(s, f'm{ptr:x},40')
            f.write(d + '\n')
            raw = bytes.fromhex(d)
            f.write('ascii: %r\n' % raw)
        # re-arm at same pc
        frame(s, f'Z0,{pc},4')
s.close()
print('done')
