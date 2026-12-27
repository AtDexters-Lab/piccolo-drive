# truth.py DEV [cache on|off]: does this disk really save what it says it saved? Overwrites 1 GB in the middle of DEV.
import ctypes, fcntl, glob, mmap, os, random, struct, sys, time
dev = sys.argv[1]; name = os.path.basename(dev)
class Hdr(ctypes.Structure):
    _fields_ = [('id', ctypes.c_int), ('dir', ctypes.c_int), ('cl', ctypes.c_ubyte), ('sl', ctypes.c_ubyte), ('iov', ctypes.c_ushort), ('n', ctypes.c_uint),
        ('data', ctypes.c_void_p), ('cmd', ctypes.c_void_p), ('sense', ctypes.c_void_p), ('timeout', ctypes.c_uint), ('flags', ctypes.c_uint), ('pack', ctypes.c_int),
        ('usr', ctypes.c_void_p), ('status', ctypes.c_ubyte), ('masked', ctypes.c_ubyte), ('msg', ctypes.c_ubyte), ('swr', ctypes.c_ubyte), ('host', ctypes.c_ushort),
        ('driver', ctypes.c_ushort), ('resid', ctypes.c_int), ('duration', ctypes.c_uint), ('info', ctypes.c_uint)]
fd = os.open(dev, os.O_RDWR | os.O_DIRECT)
def scsi(cmd, n=0):
    data, c, sense = ctypes.create_string_buffer(max(n, 1)), ctypes.create_string_buffer(bytes(cmd), len(cmd)), ctypes.create_string_buffer(32)
    h = Hdr(id=ord('S'), dir=-3 if n else -1, cl=len(cmd), sl=32, n=n, data=ctypes.addressof(data) if n else None, cmd=ctypes.addressof(c), sense=ctypes.addressof(sense), timeout=30000)
    t = time.time(); fcntl.ioctl(fd, 0x2285, h)
    return h.status or h.host or (h.driver & 0xf7), data.raw[:n], sense.raw[:h.swr], (time.time() - t) * 1000
def ata(command, feature=0, n=0, ext=0):
    proto, flags = (4, 0x0e) if n else (3, 0x00)
    return scsi([0x85, proto << 1 | ext, flags, 0, feature, 0, 1 if n else 0, 0, 0, 0, 0, 0, 0, 0, command, 0], n)
def identify():
    bad, d, sense, _ = ata(0xEC, n=512)
    if bad or not any(d): return 'the adapter does not pass on questions to the disk (%s %s)' % (bad, sense.hex())
    w = struct.unpack('<256H', d); text = b''.join(struct.pack('>H', x) for x in w[27:47]).decode('ascii', 'replace').strip()
    return '%s, %d turns a minute, write memory: can %s, is %s; flush %s; sleep level %s' % (text, w[217], bool(w[82] & 32), 'ON' if w[85] & 32 else 'off', bool(w[83] & 0x3000), hex(w[91]) if w[86] & 8 else 'off')
print(identify())
if len(sys.argv) > 3:
    bad, _, sense, _ = ata(0xEF, 0x02 if sys.argv[3] == 'on' else 0x82); print('memory', sys.argv[3], ':', 'refused ' + sense.hex() if bad else 'accepted'); print(identify())
ct = glob.glob('/sys/block/%s/device/scsi_disk/*/cache_type' % name)[0]
def cache(x): open(ct, 'w').write(x); return open(ct).read().strip()
size = int(open('/sys/block/%s/size' % name).read()) * 512; mid = size // 2 & ~0xfffff
buf = mmap.mmap(-1, 1 << 20); buf.write(os.urandom(1 << 20))
one = memoryview(buf)[:4096]
flushes = lambda: int((open('/sys/block/%s/stat' % name).read().split() + ['0'] * 17)[15])
def same(n, flush):
    t = time.time()
    for _ in range(n):
        os.pwrite(fd, one, mid)
        if flush: os.fdatasync(fd)
    return (time.time() - t) / n * 1000
def spread(n, flush):
    r = random.Random(7); t = time.time()
    for _ in range(n): os.pwrite(fd, one, mid + r.randrange(1 << 18) * 4096)
    a = (time.time() - t) * 1000; t = time.time()
    if flush: os.fdatasync(fd)
    return a, (time.time() - t) * 1000
for how in ('write through', 'temporary write back'):
    cache(how); f = flushes(); os.pwrite(fd, one, mid); time.sleep(1)
    print('== Linux thinks: %s' % how)
    print('   the same 4 KB again and again: %.2f ms each' % same(100, False))
    if how != 'write through':
        print('   the same with a flush after each: %.2f ms each' % same(100, True))
    for n in (16, 64, 256):
        time.sleep(1.5); print('   %d small pieces far apart: %.0f ms, then a flush: %.0f ms' % ((n,) + spread(n, True)))
    print('   flush commands sent: %d' % (flushes() - f))
