# GDB RSP: breakpoint at the crash PC, then dump full register file when hit.
# Usage: python3 gdb-break.py PORT OUTFILE [PC_HEX]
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

port = int(sys.argv[1])
out = sys.argv[2]
pc = sys.argv[3] if len(sys.argv) > 3 else '4006a83c'

s = socket.create_connection(('127.0.0.1', port), timeout=30)
s.settimeout(30)

print(frame(s, 'qSupported:swbreak+'), file=sys.stderr)
# halt state (gdb-halt): read regs first
regs0 = frame(s, 'g')
ok = frame(s, f'Z0,{pc},4')
print('bp set:', ok, file=sys.stderr)
# loop: hit the breakpoint repeatedly, dump s3 each time, stop when s3 is a
# small integer (the corrupt run) or after N hits.
def regs_read():
    r = frame(s, 'g')
    words = [r[i:i+8] for i in range(0, len(r), 8)]
    vals = [int.from_bytes(bytes.fromhex(w), 'little') for w in words]
    return r, vals
hist = []
regs = None
for n in range(60):
    cont = frame(s, 'c')
    r, v = regs_read()
    s3v = v[19] if len(v) > 19 else -1
    hist.append((n, hex(s3v), v[11], v[12]))
    print('hit', n, hex(s3v), 'a1=', hex(v[11]), 'a2=', hex(v[12]), cont[:20], file=sys.stderr)
    if 0 < s3v < 0x10000:
        regs = r
        break
    if 'T05' not in cont:
        regs = r
        break
print('hits:', hist[-5:], file=sys.stderr)
with open(out, 'w') as f:
    f.write('regs-at-entry:\n%s\n' % regs0)
    f.write('bp@%s stop: %s\n' % (pc, cont))
    f.write('regs-at-bp:\n%s\n' % regs)
    # stack window around sp (sp = x2, 32-bit, little-endian words in 'g' order)
    # RISC-V g-order: x0..x31 then pcs etc. sp is index 2.
    words = [regs[i:i+8] for i in range(0, len(regs), 8)]
    if len(words) > 2:
        sp = int.from_bytes(bytes.fromhex(words[2]), 'little')
        f.write('sp=0x%x\n' % sp)
    # dump a stack window below sp
    if len(words) > 2:
        lo = (sp & ~0xf) - 0x100
        d = frame(s, f'm{lo:x},100')
        if not d.startswith('E'):
            f.write('stack-%s:\n%s\n' % (hex(lo), d))
s.close()
print('done')
