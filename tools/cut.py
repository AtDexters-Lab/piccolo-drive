# cut.py WORKDIR VMDIR SHARE NAME SEED PEOPLE SECONDS CUTS [IOPS]
# Several people work on four disks inside a small machine. Every write and
# every flush is noted in order (qemu: blklogwrites). Afterwards the disks are
# built as they would be after a power cut at any write:
#   o  all writes up to the cut are there (a disk without a cache of its own)
#   c  of the writes since the last flush only some are there (a disk with a
#      cache that forgets): each with a chance of 10, 50 or 90 %
# With LAZY=8 the disk ignores flushes: of the last 8 MB only some are there.
# A second machine mounts each of them, starts the box and looks.
# VMDIR needs a kernel, vmlinuz, and root/ with a static busybox in usr/bin (bin is a link to
# that), the kernel's modules for the four formats and Btrfs, cut-init.sh as init, and cut.test:
#   CGO_ENABLED=0 go test -c -o VMDIR/root/cut.test ./cmd/piccolo-share
# SHARE is the box: CGO_ENABLED=0 go build -buildvcs=false -o SHARE ./cmd/piccolo-share
# 60 cuts take about 7 minutes: cut.py /dev/shm/cuts VMDIR SHARE a 1 8 12 60
import json, os, random, re, shutil, struct, subprocess, sys, time
wd, vm, share, name = sys.argv[1:5]
seed, people, secs, cuts = (int(x) for x in sys.argv[5:9])
iops = int(sys.argv[9]) if len(sys.argv) > 9 else 0
here = os.path.dirname(os.path.abspath(__file__))
SIZE, P1, P2, S = 400 << 20, 2048, 10240, 512
lazy = int(os.environ.get('LAZY', 0))
disks = os.environ.get('ON', 'exfat vfat ntfs ext4').split() # btrfs works too
d = os.path.join(wd, name); shutil.rmtree(d, ignore_errors=True); os.makedirs(d); os.chdir(d)
run = lambda *a: subprocess.run(a, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
for x in disks:
    mb = (SIZE - P2 * S) >> 20
    with open('p2', 'wb') as f: f.truncate(mb << 20)
    if x == 'exfat': run('python3', '-I', here + '/exfat.py', 'p2', str(mb))
    if x == 'vfat': run('mkfs.vfat', '-F', '32', 'p2')
    if x == 'ntfs': run('mkfs.ntfs', '-F', '-f', '-q', 'p2')
    if x == 'ext4': run('mkfs.ext4', '-q', '-F', '-J', 'size=8', 'p2')
    if x == 'btrfs': run('mkfs.btrfs', '-q', '-f', 'p2')
    with open(x + '.base', 'wb') as f:
        f.truncate(SIZE)
        f.seek(446)
        for a, b, kind in ((P1, P2 - P1, 0x83), (P2, SIZE // S - P2, 0x83)):
            f.write(struct.pack('<B3sB3sII', 0, b'\xfe\xff\xff', kind, b'\xfe\xff\xff', a, b))
        f.seek(510); f.write(b'\x55\xaa')
    run('dd', 'if=p2', 'of=' + x + '.base', 'bs=1M', 'seek=5', 'conv=notrunc,sparse')
    os.remove('p2')
    run('cp', '--sparse=always', x + '.base', x + '.img')
    open(x + '.log', 'wb').close()
def pack(todo):
    r = os.path.join(d, 'root'); shutil.rmtree(r, ignore_errors=True)
    run('cp', '-a', vm + '/root', r); shutil.copy(share, r + '/share')
    with open(r + '/todo', 'w') as f: f.write(todo)
    subprocess.run('find . | cpio -o -H newc --quiet | gzip -1 > ../initrd.gz', shell=True, cwd=r, check=True)
    shutil.rmtree(r)
def boot(drives, console, limit):
    q = ['qemu-system-x86_64', '-m', '1400', '-smp', '4', '-cpu', 'max', '-accel', 'tcg,thread=multi', '-kernel', vm + '/vmlinuz', '-initrd', 'initrd.gz',
         '-append', 'console=ttyS0 quiet panic=-1 mitigations=off', '-display', 'none', '-serial', 'file:' + console, '-no-reboot', '-nic', 'none'] + drives
    p = subprocess.Popen(q, stdin=subprocess.DEVNULL)
    try: p.wait(limit)
    except subprocess.TimeoutExpired: p.kill(); p.wait(); print('the machine had to be stopped')
mounts = dict(exfat='mount -t exfat', vfat='mount -t vfat -o utf8=1', ntfs='mount -t ntfs3 -o force', ext4='mount -t ext4 -o noinit_itable', btrfs='mount -t btrfs -o ' + os.environ.get('BTRFS', 'rw'))
todo = ''.join(f'{mounts[x]} /dev/vd{"abcd"[i]}2 /m/{x}\n' for i, x in enumerate(disks))
todo += 'DISKS="' + ' '.join(f'{x}:/dev/vd{"abcd"[i]}1' for i, x in enumerate(disks)) + f'" PEOPLE={people} SEED={seed} SECONDS_={secs} /cut.test -test.run TestCutWork -test.timeout 0 2>&1 | grep -v sharing\nsync\n'
pack(todo)
drives = []
for i, x in enumerate(disks):
    drives += ['-blockdev', f'driver=file,node-name=f{i},filename={x}.img', '-blockdev', f'driver=file,node-name=g{i},filename={x}.log',
               '-blockdev', f'driver=blklogwrites,node-name=w{i},file=f{i},log=g{i},log-sector-size=512']
    top = f'w{i}'
    if iops:
        drives += ['-object', f'throttle-group,id=tg{i},x-iops-total={iops}', '-blockdev', f'driver=throttle,node-name=t{i},throttle-group=tg{i},file=w{i}']; top = f't{i}'
    drives += ['-device', f'virtio-blk-pci,drive={top},write-cache=on']
for attempt in range(5): # the kernel sometimes stumbles in this emulator while it starts
    t = time.time(); boot(drives, 'work.txt', secs + 120)
    out = open('work.txt', errors='replace').read()
    if out.count('WORKED') == len(disks): break
    for x in disks:
        run('cp', '--sparse=always', x + '.base', x + '.img'); open(x + '.log', 'wb').close()
print(f'worked for {time.time()-t:.0f} s:', '; '.join(re.findall(r'WORKED (.*)', out)) or out[-3000:])

rng = random.Random(seed)
plan = {}
for x in disks:
    os.remove(x + '.img')
    f = open(x + '.log', 'rb'); magic, version, n, ss = struct.unpack('<QQQI', f.read(28))
    assert magic == 0x6a736677736872 and ss == 512, (hex(magic), ss)
    end = os.path.getsize(x + '.log'); at = 512; ents = []
    while at < end and len(ents) < n:
        f.seek(at); sec, nr, flags, dl = struct.unpack('<QQQQ', f.read(32)); at += 512
        if flags & 1: ents.append((None, 0, 0))
        if nr and not flags & 4: ents.append((sec, nr, at)); at += nr * 512
    # who has begun by when
    first = {}
    for i, (sec, nr, a) in enumerate(ents):
        if sec is not None and P1 <= sec < P2: first.setdefault((sec - P1) // 512, i)
    start = max(first.values()) if len(first) == people else None
    work = [i for i, e in enumerate(ents) if e[0] is not None and e[0] >= P2 and start is not None and i > start]
    print(f'{x}: {len(ents)} writes and flushes, {sum(e[0] is None for e in ents)} flushes, {end>>20} MB; {len(work)} places to cut')
    if not work: continue
    plan[x] = []
    base = open(x + '.base', 'rb').read()
    with open(f'all-{x}.img', 'wb') as g:
        g.truncate(SIZE * cuts)
        filled = [i for i in range(0, SIZE, 1 << 16) if base[i:i + (1 << 16)].strip(b'\0')]
        for k in range(cuts):
            c = rng.choice(work) + 1
            flush = max((i for i in range(c) if ents[i][0] is None), default=0)
            if lazy: # a disk that says it is done while the last megabytes are only in its own memory
                left, flush = lazy << 20, c
                while flush and left > 0: flush -= 1; left -= ents[flush][1] * 512
            keep = rng.choice([.1, .5, .9] if lazy else [1, 1, .1, .5, .9])
            off = k * SIZE
            for i in filled: g.seek(off + i); g.write(base[i:i + (1 << 16)])
            lost = []
            for i in range(c):
                sec, nr, a = ents[i]
                if sec is None: continue
                if i > flush and sec >= P2 and rng.random() >= keep:
                    lost.append(i); continue
                f.seek(a); g.seek(off + sec * 512); g.write(f.read(nr * 512))
            plan[x].append(dict(cut=c, flush=flush, keep=keep, lost=len(lost), window=c - flush))
    del base
json.dump(plan, open('plan.json', 'w'))
print('disks built,', subprocess.run('du -sm . | cut -f1', shell=True, capture_output=True, text=True).stdout.strip(), 'MB')
# what the file system's own check says about each FAT disk before anybody mounts it
if 'vfat' in plan:
    with open('fsck.txt', 'w') as rep:
        for k in range(cuts):
            run('dd', 'if=all-vfat.img', 'of=one', 'bs=1M', f'skip={k * (SIZE >> 20) + 5}', f'count={(SIZE >> 20) - 5}', 'conv=sparse')
            r = subprocess.run(['/usr/sbin/fsck.vfat', '-n', 'one'], capture_output=True, text=True, errors='replace')
            rep.write(f'FSCK {k} {r.returncode} {plan["vfat"][k]["keep"]}\n{r.stdout}\n')
        os.remove('one')
    rep = open('fsck.txt').read().split('FSCK ')[1:]
    print('fsck.vfat: two names for the same data on', sum('share clusters' in x for x in rep), 'of', cuts, '; data without a name on', sum('eclaimed' in x or 'eclaim' in x for x in rep))
todo = '''one() { # disk, letter, number, how to mount
  n=0; while [ $n -lt %d ]; do
    losetup -o $((n*%d+%d)) /dev/loop$3 /dev/vd$2 || echo "BAD $1 $n LOSETUP"
    if $4 /dev/loop$3 /m/$1 2>/tmp/err.$1; then
      FS=$1 N=$n PEOPLE=%d TOLD=/dev/vd$2 AT=$((n*%d+%d)) /cut.test -test.run TestCutCheck -test.v 2>&1 | grep -v "^===\\|^---\\|^PASS\\|sharing"
      umount /m/$1 || echo "BAD $1 $n UMOUNT"
    else echo "BAD $1 $n MOUNT: $(cat /tmp/err.$1) $(dmesg | tail -2)"; fi
    losetup -d /dev/loop$3; n=$((n+1))
  done; echo "ALL $1"; }
''' % (cuts, SIZE, P2 * S, people, SIZE, P1 * S)
use = [x for x in disks if x in plan]
for i, x in enumerate(use): todo += f'one {x} {"abcd"[i]} {i} "{mounts[x]}" &\n'
pack(todo + 'wait\n')
t = time.time()
for attempt in range(5):
  if attempt and out.count('CHECKED'): break
  boot([y for x in use for y in ('-drive', f'file=all-{x}.img,if=virtio,format=raw,cache=unsafe')], 'check.txt', 1500)
  out = open('check.txt', errors='replace').read().replace('\r', '')
for x in use:
    ok = {int(a): int(b) for a, b in re.findall(rf'^CHECKED {x} (\d+) bad (\d+)', out, re.M)}
    kinds = {}
    for a, k in set(re.findall(rf'^BAD {x} (\d+) ([A-Z-]+)', out, re.M)): kinds.setdefault(k, set()).add(int(a))
    print(f'{x}: {len(ok)} of {cuts} checked, {sum(v == 0 for v in ok.values())} right;', {k: {('ordered' if all(plan[x][a]['keep'] == 1 for a in [b]) else 'cache') + f' {b}' for b in v} if len(v) < 4 else f"{sum(plan[x][b]['keep'] == 1 for b in v)} ordered + {sum(plan[x][b]['keep'] != 1 for b in v)} cache" for k, v in kinds.items()})
print(f'checked in {time.time()-t:.0f} s')
for x in disks:
    for y in (f'all-{x}.img', x + '.base'):
        if os.path.exists(y) and not os.environ.get('KEEP'): os.remove(y)
