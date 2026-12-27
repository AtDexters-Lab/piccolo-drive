# pace.py DIR PORT KEYFILE: how fast the box program is on this disk, asked from the box itself
import http.client, json, os, random, statistics as st, subprocess, sys, threading, time, urllib.parse
top, port, key = sys.argv[1], int(sys.argv[2]), open(sys.argv[3]).read().strip()
MB = 1 << 20; H = {'Authorization': 'Bearer ' + key, 'X-Piccolo-Device': 'raj-pc', 'X-Piccolo-Name': 'Raj'}
loc = threading.local()
def ask(method, path, q, body=b'', head={}):
    if not hasattr(loc, 'c'): loc.c = http.client.HTTPConnection('127.0.0.1', port, timeout=100)
    loc.c.request(method, path + '?' + urllib.parse.urlencode(q), body, {**H, **head}); r = loc.c.getresponse(); x = r.read()
    if r.status >= 300: raise SystemExit(f'{method} {path[:14]}: {r.status} {x[:200]!r}')
    return x
def nid(): return ''.join(random.choices('abcdefghijklmnopqrstuvwxyz0123456789', k=20))
def save(p, parts, size, base=None):
    i = nid(); q = dict(p=p, id=i, size=size)
    if base: q.update(replace=1, base='*' + base)
    ask('POST', '/v1/new', q)
    for at, b in parts: ask('PUT', '/v1/new/' + i, dict(at=at, holes=1), b)
    q = dict(size=size, mtime=1700000000000, have=sum(len(b) for _, b in parts))
    if base: q.update(keep=size, **{'from': 'u' + base})
    ask('POST', '/v1/new/' + i + '/done', q); return i
def ms(f):
    t = time.time(); f(); return (time.time() - t) * 1000
def show(what, l): print(f'   {what}: usually {st.median(l):.0f} ms, at worst {max(l):.0f} ms', flush=True)
small = os.urandom(20000); ids = {}
ask('POST', '/v1/mkdir', dict(p='/small'))
def one(p): ids[p] = save(p, [(0, small)], len(small))
show('40 small files, one after the other', [ms(lambda: one(f'/small/a{i}')) for i in range(40)])
def lane(k):
    for i in range(25): one(f'/small/b{k}-{i}')
t = time.time(); w = [threading.Thread(target=lane, args=(k,)) for k in range(6)]; [x.start() for x in w]; [x.join() for x in w]
print(f'   150 small files, six at a time: {(time.time() - t) / 150 * 1000:.0f} ms each', flush=True)
show('20 renames', [ms(lambda: ask('POST', '/v1/move', dict(p=f'/small/a{i}', to=f'/small/c{i}', v='*' + ids[f'/small/a{i}']))) for i in range(20)])
show('20 deletions', [ms(lambda: ask('POST', '/v1/remove', dict(p=f'/small/c{i}', v='*' + ids[f'/small/a{i}']))) for i in range(20)])
film = os.path.join(top, 'film.mov'); n = 300; block = os.urandom(MB)
if not os.path.exists(film):
    with open(film, 'wb') as f:
        for i in range(200): f.write(block)
        os.fsync(f.fileno())
subprocess.run('echo 3 > /proc/sys/vm/drop_caches', shell=True)
look, read, stop = [], [], threading.Event()
def other():
    r = random.Random(3)
    while not stop.wait(0.2):
        look.append(ms(lambda: ask('GET', '/v1/dir', dict(p='/small')))); at = r.randrange(190) * MB
        read.append(ms(lambda: ask('GET', '/v1/file', dict(p='/film.mov'), head={'Range': f'bytes={at}-{at + MB - 1}'})))
x = threading.Thread(target=other); x.start(); t = time.time()
big = save('/big.mov', [(i * MB, block) for i in range(n)], n * MB); d = time.time() - t; stop.set(); x.join()
print(f'   {n} MB arrive at {n / d:.0f} MB/s; meanwhile', flush=True); show('   a look into a folder', look); show('   1 MB somewhere in a film', read)
print(f'   3 bytes of it changed: {ms(lambda: save("/big.mov", [(100 * MB + 5, b"new")], n * MB, big)):.0f} ms', flush=True)
subprocess.run('sync; echo 3 > /proc/sys/vm/drop_caches', shell=True); t = time.time(); f = open(top + '/big.mov', 'rb', buffering=0)
while f.read(MB): pass
print(f'   reading it from the disk: {n / (time.time() - t):.0f} MB/s', flush=True)
