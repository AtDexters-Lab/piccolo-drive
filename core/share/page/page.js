/* The disk as a file explorer, for whoever opens its link in a browser.
   It asks the box for the same things as our app does; core/wire says what they mean. */
(() => {
  'use strict';
  const $ = id => document.getElementById(id);
  const app = $('app'), list = $('items'), view = $('view'), stage = $('stage'), rail = $('rail');
  const el = (tag, cls, ...kids) => { const e = document.createElement(tag); if (cls) e.className = cls; e.append(...kids.filter(k => k != null && k !== false)); return e; };
  const NS = 'http://www.w3.org/2000/svg';
  const svg = name => { const s = document.createElementNS(NS, 'svg'), u = document.createElementNS(NS, 'use'); u.setAttribute('href', '#i-' + name); s.append(u); return s; };
  const button = (cls, name, label, fn) => { const b = el('button', cls, name && svg(name), label); b.type = 'button'; if (fn) b.onclick = fn; return b; };
  const store = { get(k) { try { return localStorage.getItem('drive-' + k); } catch { return null; } }, set(k, v) { try { localStorage.setItem('drive-' + k, v); } catch {} } };
  const rest = ms => new Promise(ok => setTimeout(ok, ms));
  const phone = () => app.clientWidth <= 640;
  const PLATFORM = navigator.userAgentData?.platform || navigator.platform || '';
  const WINDOWS = /^win/i.test(PLATFORM), KILO = WINDOWS ? 1024 : 1000; // each system counts its own way
  let touch = false; addEventListener('pointerdown', e => touch = e.pointerType !== 'mouse', true);

  /* ---------- Talking to the box ---------- */
  const BASE = '/d/' + location.pathname.split('/')[2] + '/';
  const newID = () => Array.from(crypto.getRandomValues(new Uint8Array(20)), b => 'abcdefghijklmnopqrstuvwxyz234567'[b & 31]).join('');
  let me = store.get('name') || '';
  const device = store.get('device') || newID(); store.set('device', device);
  const who = () => ({ 'X-Piccolo-Name': encodeURIComponent(me), 'X-Piccolo-Device': device });
  /* An error with a code is the box saying no. Any other means that it cannot be reached. */
  const ask = async (method, what, args, more = {}) => {
    const c = more.stop || new AbortController(), t = setTimeout(() => c.abort(), more.wait || 15000), path = `v1/${what}?${new URLSearchParams(args)}`, q = { method, headers: { ...who(), ...more.headers }, signal: c.signal };
    try {
      let r = null;
      if (loader.on) try { r = await loader.go(path, { ...q, body: await more.body?.arrayBuffer() }); } catch (e) { if (c.signal.aborted) throw e; }
      r ||= await fetch(BASE + path, { ...q, body: more.body, cache: 'no-store' }); const b = await r.json();
      if (!r.ok) throw Object.assign(new Error(b.text), { code: b.code || 'broken', status: r.status });
      return b;
    } finally { clearTimeout(t); }
  };
  const encode = path => path.split('/').map(encodeURIComponent).join('/');
  const whole = (n, save) => `${BASE}f${encode(n.path)}?v=${encodeURIComponent(n.ver)}${save ? '&save=1' : ''}`;
  const uploadOf = ver => ver[0] === 'u' ? ver.slice(1).split('-')[0] : '';
  const small = (n, part) => `${BASE}look/${uploadOf(n.ver) ? 'u' + uploadOf(n.ver) : n.ver}/${part}`;

  /* ---------- What is on the disk ---------- */
  const jobs = new Map(), guesses = new Map(); // files on their way from here, and what we know about them already
  const DISK = JSON.parse($('data').textContent) || { disk: document.title, start: '/', dirs: [] };
  let { epoch = '', seq = 0, size: total = 0, free = 0 } = DISK;
  const LOOK = !!DISK.readOnly, WHOLE = DISK.whole || Infinity; // a link only for looking, and the largest file somebody can download
  if (LOOK) { me = ''; app.classList.add('look'); }
  const KINDS = { video: /^(mov|mp4|m4v|mkv|webm|avi|mxf|mts|r3d|braw)$/, picture: /^(jpe?g|png|webp|gif|avif|heic|tiff?|psd|ai|exr|dng)$/, sound: /^(wav|mp3|aac|m4a|ogg|aif+|flac)$/, project: /^(aep|prproj|drp|fcpbundle|c4d|blend)$/, pages: /^pdf$/, text: /^(txt|md|srt|csv)$/ };
  const PLAYS = { video: /^(mp4|m4v|mov|webm)$/, sound: /^(mp3|m4a|aac|wav|flac|ogg)$/, picture: /^(jpe?g|png|webp|gif|avif)$/, pages: /^pdf$/ };
  const PROGRAMS = { aep: 'After Effects', prproj: 'Premiere Pro', drp: 'DaVinci Resolve', fcpbundle: 'Final Cut Pro', c4d: 'Cinema 4D', blend: 'Blender' };
  const ext = n => n.name.includes('.') ? n.name.split('.').pop().toLowerCase() : '';
  const kindOf = name => Object.keys(KINDS).find(k => KINDS[k].test(name.split('.').pop().toLowerCase())) || 'other';
  const under = (dir, name) => (dir === '/' ? '' : dir) + '/' + name;
  const all = new Map(), root = { path: '/', name: DISK.disk, dir: true, up: null };
  all.set('/', root);
  const forget = n => { if (all.get(n.path) === n) all.delete(n.path); n.gone = true; n.items?.forEach(forget); };
  /* learn takes in one folder. It returns what was not there before, if we knew the folder. */
  const learn = l => {
    const n = all.get(l.p); if (!n) return [];
    const had = n.items, now = new Set(), news = [];
    for (const e of l.e || []) {
      if (e.h) continue;
      const path = under(n.path, e.n); let k = all.get(path);
      if (k && k.dir !== !!e.d) { forget(k); k = null; }
      if (!k) { k = { path, name: e.n, dir: !!e.d, up: n }; all.set(path, k); if (had) news.push(k); }
      const id = uploadOf(e.v || ''), job = jobs.get(id);
      Object.assign(k, { size: e.s || 0, date: e.m, ver: e.v || '', by: e.b || '', added: !!e.w, arriving: !!e.a, look: { ...e.l, ...guesses.get(id) }, part: job ? job.part : e.part });
      if (job) job.node = k;
      k.kind = k.look.kind || kindOf(k.name);
      now.add(k);
    }
    had?.forEach(k => now.has(k) || forget(k));
    n.items = [...now];
    return news;
  };
  let asked = 0;
  /* load asks for a folder, or with deep for the folders right inside it. An answer that a newer one has overtaken does not count. */
  const load = async (path, deep) => {
    const my = ++asked, news = [];
    for (const l of await ask('GET', 'dir', deep ? { p: path, looks: 1, deep: 1 } : { p: path, looks: 1 }, { wait: 25000 })) {
      const n = all.get(l.p); if (!n || n.asked > my) continue;
      n.asked = my; news.push(...learn(l));
    }
    return news;
  };
  /* way asks for all folders that lead to a place at the same time. */
  const way = async path => {
    const parts = path.split('/').filter(Boolean), dirs = ['/', ...parts.map((_, i) => '/' + parts.slice(0, i + 1).join('/'))].filter(p => { const n = all.get(p); return !n || n.dir && !n.items; });
    const got = await Promise.allSettled(dirs.map(p => ask('GET', 'dir', { p, looks: 1 })));
    for (const g of got) if (g.status === 'fulfilled') g.value.forEach(learn);
    const lost = got.find(g => g.status === 'rejected' && !g.reason.code); if (lost) throw lost.reason;
  };
  DISK.dirs?.forEach(learn);
  /* Inside another app, such as Instagram, an iPhone has a browser that can do less than Safari: it has no worker.
     A film that cannot come directly there does not come through our relay instead, because that costs money and
     Safari is one step away. Only Safari itself calls itself both Version and Safari. */
  const AGENT = navigator.userAgent, INSIDE = (/iP(hone|ad|od)/.test(AGENT) || /Mac/.test(AGENT) && navigator.maxTouchPoints > 1) && !/Version\/.*Safari\//.test(AGENT);
  const loader = Loader(BASE, DISK.lookup, who, () => say(), INSIDE && (WHOLE < Infinity ? 25e6 : 2e6)); // on a public link most of a minute of film
  const HOW = 'Tap ⋯ in the corner of this window and open the page in your browser. Or copy the link and paste it in Safari.';
  /* We cannot try all of these browsers. So the box of a link for everybody notes how it went, and nothing about who it was. */
  const report = how => WHOLE < Infinity && ask('GET', 'told', { how, inside: INSIDE ? 1 : 0 }).catch(() => {});

  /* ---------- Saying sizes, lengths and dates ---------- */
  const bytes = b => { const g = KILO ** 3, m = KILO ** 2; return b >= 100 * g ? Math.round(b / g) + ' GB' : b >= g ? (b / g).toFixed(1) + ' GB' : b >= 10 * m ? Math.round(b / m) + ' MB' : b >= m ? (b / m).toFixed(1) + ' MB' : b ? Math.max(1, Math.round(b / KILO)) + ' KB' : '0 KB'; };
  const clock = s => s < 9.95 ? +s.toFixed(1) + ' s' : `${s >= 3600 ? Math.floor(s / 3600) + ':' : ''}${String(Math.floor(s / 60) % 60).padStart(s >= 3600 ? 2 : 1, '0')}:${String(Math.floor(s % 60)).padStart(2, '0')}`;
  const day = n => { const d = new Date(n.date), now = new Date(); if (now - d < 90e3 && now - d > -90e3) return 'Just now'; if (d.toDateString() === now.toDateString()) return 'Today, ' + d.toLocaleTimeString('en-IN', { hour: 'numeric', minute: '2-digit' }).toUpperCase(); return d.toLocaleDateString('en-GB', { day: 'numeric', month: 'short', year: 'numeric' }); };
  const many = (n, what) => `${n} ${what}${n === 1 ? '' : 's'}`;
  const count = n => n.items ? many(n.items.length, 'item') : '';
  const picsize = l => !l.w ? '' : l.w === 3840 && l.h === 2160 ? '4K' : l.w === 1920 && l.h === 1080 ? 'Full HD' : `${l.w} × ${l.h}`;
  const speed = l => l.fps ? Math.round(l.fps * 100) / 100 + ' fps' : '';
  const facts = n => [picsize(n.look), speed(n.look), n.look.format, bytes(n.size)].filter(Boolean).join(', ');
  const from = n => n.by && (n.by === me ? 'you' : n.by);
  const sub = n => query ? `In ${n.up.name}` : n.dir ? count(n) : n.arriving ? `Arriving${n.part ? ' ' + Math.floor(n.part * 100) + '%' : ''}, opens now` : [bytes(n.size), n.by && `from ${from(n)}`].filter(Boolean).join(', ');
  const nameOf = n => { const t = n.name, cut = !n.dir && t.length > 14 ? t.length - 8 : t.length, e = el('span', 'name', el('b', '', t.slice(0, cut)), cut < t.length && el('i', '', t.slice(cut))); e.title = t; return e; };

  /* ---------- The disk's light: it flickers while anything is read or written ---------- */
  const reasons = new Set();
  const light = (why, on) => { on ? reasons.add(why) : reasons.delete(why); app.classList.toggle('busy', reasons.size > 0); };
  const during = async p => { const k = {}; light(k, true); try { return await p; } finally { setTimeout(() => light(k, false), 500); } };

  /* ---------- Pictures of files ---------- */
  const has = (n, part) => n.look.has?.includes(part);
  const thumb = n => n.look.thumb || (has(n, 't') ? small(n, 't.jpg') : n.kind === 'picture' && PLAYS.picture.test(ext(n)) && n.size < 1.5e6 && !n.arriving ? whole(n) : '');
  const cover = n => { let best = null; const see = (k, deep) => { for (const x of k.items || []) x.dir ? deep && see(x, deep - 1) : thumb(x) && x.kind !== 'pages' && x.size > (best?.size || 0) && (best = x); }; see(n, 2); return best; };
  const strips = new Map();
  const stripOf = n => {
    if (!n.look.strip) return null; const src = n.look.stripUrl || small(n, 's.jpg'), had = strips.get(src); if (had) return had;
    const s = { url: '', ready: false }, im = new Image(), no = () => strips.delete(src); let late = false; strips.set(src, s); im.onload = () => { s.ready = true; }; im.onerror = no;
    loader.near(src, url => { im.src = s.url = url; if (late && shown && strips.get(small(shown, 's.jpg')) === s) cells(); }, no, true); late = true; return s;
  };
  const frameAt = (e, n, i) => { const { cols, rows } = n.look.strip; e.style.backgroundSize = `${cols * 100}% ${rows * 100}%`; e.style.backgroundPosition = `${cols > 1 ? i % cols / (cols - 1) * 100 : 0}% ${rows > 1 ? Math.floor(i / cols) / (rows - 1) * 100 : 0}%`; };
  const ring = part => { const s = document.createElementNS(NS, 'svg'); s.setAttribute('viewBox', '0 0 24 24'); s.setAttribute('class', 'ring'); for (let i = 0; i < 2; i++) { const c = document.createElementNS(NS, 'circle'); for (const [k, v] of Object.entries({ cx: 12, cy: 12, r: 9, pathLength: 100 })) c.setAttribute(k, v); s.append(c); } turn(s, part); return s; };
  const turn = (r, part) => { r.classList.toggle('open', part == null); r.lastChild.style.strokeDasharray = `${part == null ? 25 : Math.max(1, part * 100)} 100`; };
  const photo = (src, lazy, no) => { const i = el('img'); i.alt = ''; i.decoding = 'async'; i.draggable = false; loader.picture(i, src, lazy, no); return i; };
  const bars = (n, every) => (n.look.wave || Array(120).fill(.4)).filter((_, i) => i % every === 0).map(h => { const b = el('i'); b.style.height = h * 100 + '%'; return b; });

  const pic = n => {
    const p = el('div', 'pic');
    if (n.dir) { const c = cover(n); p.append(el('div', 'fold', el('div', 'back'), c && photo(thumb(c)), el('div', 'front'))); return p; }
    const t = thumb(n), l = n.look;
    if (t) { const i = photo(t, true, () => n.kind !== 'pages' && i.replaceWith(paper(n))); if (n.kind === 'pages') i.className = 'page'; p.append(i); }
    else if (n.kind === 'sound' && l.wave) p.append(el('div', 'wave', ...bars(n, 4)));
    else p.append(paper(n));
    if (l.len) p.append(el('span', 'long', clock(l.len)));
    if (n.arriving) p.append(ring(n.part));
    if (n.kind === 'video' && l.strip) {
      const skim = el('div', 'skim'), needle = el('i', 'needle'), long = p.querySelector('.long');
      p.append(skim, needle);
      p.onpointerenter = e => { if (e.pointerType === 'mouse') stripOf(n); };
      p.onpointermove = e => {
        const s = e.pointerType === 'mouse' && stripOf(n); if (!s || !s.ready) return;
        if (!p.classList.contains('skimming')) { skim.style.backgroundImage = `url("${s.url}")`; p.classList.add('skimming'); }
        const b = p.getBoundingClientRect(), x = Math.min(.999, Math.max(0, (e.clientX - b.left) / b.width));
        frameAt(skim, n, Math.floor(x * l.strip.n)); needle.style.left = x * 100 + '%'; if (long) long.textContent = clock(x * l.len);
      };
      p.onpointerleave = () => { p.classList.remove('skimming'); if (long) long.textContent = clock(l.len); };
    }
    return p;
  };
  const paper = n => el('div', 'doc ' + (n.kind === 'project' ? 'project' : n.kind === 'text' ? 'lines' : ''), n.kind === 'text' ? null : ext(n).slice(0, 5));

  /* ---------- The files, as tiles or a list ---------- */
  let here = all.get(DISK.start) || root, view_ = store.get('view') || (phone() ? 'list' : 'grid'), sort = { by: 'name', up: true }, picked = null, query = '', hits = [], drawn = 0, nodes = [];
  const start = here, fresh = new Set();
  const SORTS = { name: 'Name', when: 'Newest', size: 'Size', len: 'Length' };
  const key = { name: n => n.name, when: n => n.date, size: n => n.size, len: n => n.look.len || 0 };
  const compare = new Intl.Collator('en', { numeric: true, sensitivity: 'base' }).compare;
  const order = some => [...some].sort((a, b) => {
    if (a.dir !== b.dir) return a.dir ? -1 : 1;
    const x = key[sort.by](a), y = key[sort.by](b), d = typeof x === 'string' ? compare(x, y) : x - y;
    return (sort.up ? d : -d) || compare(a.name, b.name);
  });
  const showing = () => order(query ? hits : here.items || []);

  const card = n => {
    const c = n.dir && cover(n), l = n.look, sig = [n.ver, n.size, n.date, n.by, n.arriving, n.items?.length, c && thumb(c), thumb(n), l?.len, !!query].join();
    if (n.card?.sig === sig) return n.card;
    const e = el('div', 'item' + (query || n.arriving ? ' two' : ''), pic(n), nameOf(n), el('span', 'sub', sub(n)), el('span', 'len', l?.len ? clock(l.len) : ''), el('span', 'size', n.dir ? '' : bytes(n.size)), el('span', 'when', n.by ? `${n.by === me ? 'You' : n.by}, ${day(n).toLowerCase()}` : day(n)));
    e.sig = sig; e.node = n; e.setAttribute('role', 'option');
    e.setAttribute('aria-label', [n.name, n.dir && 'folder', sub(n), l?.len && clock(l.len)].filter(Boolean).join(', '));
    const d = button('icon dots', 'dots', '', ev => { ev.stopPropagation(); pick(n); const b = d.getBoundingClientRect(); fileMenu(n, b.right, b.bottom + 2, true); }); d.tabIndex = -1; d.setAttribute('aria-hidden', 'true'); e.append(d);
    e.onclick = () => touch || phone() ? go(n) : pick(n);
    e.ondblclick = () => go(n);
    e.oncontextmenu = ev => { ev.preventDefault(); if (touch && phone()) return; pick(n); fileMenu(n, ev.clientX, ev.clientY); };
    if (fresh.delete(n)) e.classList.add('new');
    return n.card = e;
  };
  const mark = e => { const yes = e.node === picked; e.setAttribute('aria-selected', yes); e.classList.toggle('at', yes); return e; };
  /* Thousands of pictures in one folder are drawn as they are scrolled to. */
  const more = n => { const next = nodes.slice(drawn, drawn + n); drawn += next.length; list.append(...next.map(card).map(mark)); };
  const drawItems = () => {
    const keep = list.scrollTop, had = Math.max(200, drawn);
    nodes = showing(); drawn = 0;
    list.className = 'items ' + view_; app.classList.toggle('has-list', view_ === 'list' && nodes.length > 0);
    if (nodes.length) { list.replaceChildren(); more(had); list.scrollTop = keep; }
    else if (!query && !here.items) list.replaceChildren(...Array.from({ length: 6 }, () => el('i', 'ghost')));
    else list.replaceChildren(el('p', 'none', query ? searching ? 'Looking…' : 'Nothing on this disk has that name.' : 'This folder is empty.'));
    $('cols').replaceChildren(el('span'), ...[['name', 'Name'], ['len', 'Length'], ['size', 'Size'], ['when', 'Changed']].map(([k, t]) => { const b = button(k + (sort.by === k && sort.up ? ' up' : ''), null, t, () => { sort = { by: k, up: sort.by === k ? !sort.up : k === 'name' }; draw(); }); if (sort.by === k) b.append(svg('open')); return b; }));
  };
  list.onscroll = () => { if (drawn < nodes.length && list.scrollTop + list.clientHeight * 3 > list.scrollHeight) more(200); };
  const draw = () => {
    drawItems();
    /* where you are */
    const trail = []; for (let n = here; n; n = n.up) trail.unshift(n);
    $('path').replaceChildren(...(query ? [button('', null, `Files named “${query}”`)] : trail.flatMap((n, i) => [i ? svg('right') : null, button('', null, n.name, () => go(n))]).filter(Boolean)));
    $('phonetitle').textContent = here.name; $('up').style.visibility = here.up ? '' : 'hidden';
    /* the disk and the folders on the way */
    const tree = [], folders = n => order(n.items || []).filter(k => k.dir);
    const walk = (n, d) => { const b = button('', 'folder', el('span', '', n.name), () => { still(); go(n); }); b.style.setProperty('--in', d); if (n === here && !query) b.setAttribute('aria-current', 'true'); tree.push(b); if (trail.includes(n)) folders(n).forEach(k => walk(k, d + 1)); };
    const disk = button('disk', null, null, () => { still(); go(root); }); disk.append(el('span', 'body', svg('disk'), el('i', 'lamp')), el('span', '', DISK.disk, el('small', 'state')));
    if (here === root && !query) disk.setAttribute('aria-current', 'true'); tree.push(disk); folders(root).slice(0, 200).forEach(k => walk(k, 1));
    $('tree').replaceChildren(...tree);
    $('sortname').textContent = SORTS[sort.by]; document.querySelectorAll('[data-view]').forEach(b => b.setAttribute('aria-pressed', b.dataset.view === view_));
    $('drop').textContent = `Drop to add to ${here.name}`; $('find').placeholder = `Search in ${DISK.disk}`;
    document.title = shown ? shown.name : here === root ? DISK.disk : `${here.name}, ${DISK.disk}`;
    say(); drawDetails();
  };
  const say = () => {
    const how = !DISK.lookup ? '' : loader.on ? ', direct' : ', through the relay';
    document.querySelectorAll('.state').forEach(e => e.textContent = e.closest('.where') ? `${DISK.disk} ${on ? 'is on' + how : 'cannot be reached'}` : on ? 'On' + how : 'Cannot be reached');
    $('used').textContent = total ? `${bytes(total - free)} of ${bytes(total)} used` : ''; $('meter').style.width = total ? Math.max(1.5, (total - free) / total * 100) + '%' : 0;
  };
  const pick = n => { picked = n; [...list.children].forEach(e => { if (!e.node) return; mark(e); if (e.node === n) e.scrollIntoView({ block: 'nearest' }); }); drawDetails(); };

  /* ---------- Details ---------- */
  const rows = n => { const l = n.look || {}; return (n.dir ? [['Holds', count(n)], ['Changed', n.date && day(n)]] : [['Kind', l.format || ext(n).toUpperCase()], ['Picture', l.w && `${l.w} × ${l.h}`], ['Speed', speed(l)], ['Length', l.len && clock(l.len)], ['Size', bytes(n.size)], ['Changed', day(n)], ['Added by', n.by && (n.by === me ? 'You' : n.by)], ['Credit', l.credit]]).filter(r => r[1]); };
  const drawDetails = () => {
    const d = $('details'); if (d.hidden) return; const n = picked || here;
    const p = pic(n); p.onclick = () => n !== here && go(n);
    const dl = el('dl'); for (const [k, v] of rows(n)) dl.append(el('dt', '', k), el('dd', '', v));
    const play = n.kind === 'video' || n.kind === 'sound', shut_ = button('icon', 'close', '', () => info(false)); shut_.setAttribute('aria-label', 'Close details');
    d.replaceChildren(el('header', '', 'Details', shut_), p, el('h2', '', n.name), dl, n.dir ? '' : el('div', 'acts', button('solid', play ? 'play' : null, play ? 'Play' : 'Open', () => go(n)), n.size <= WHOLE && button('soft', 'get', `Download, ${bytes(n.size)}`, () => get(n)), n.look.small && button('soft', 'get', `Download small copy, ${bytes(n.look.small)}`, () => get(n, true)) || ''));
  };
  const info = yes => { $('details').hidden = !yes; $('info').setAttribute('aria-pressed', yes); drawDetails(); };

  /* ---------- Menus and short messages ---------- */
  const menu = (x, y, entries, right) => {
    const m = $('menu'); m.replaceChildren(...entries.filter(e => e !== false && e !== undefined && e !== '').map(e => { if (!e) return el('hr'); const b = button('', e[0], null, () => { shut(); e[2](); }); b.append(el('span', '', e[1]), e[3] ? el('small', '', e[3]) : ''); b.setAttribute('role', 'menuitem'); return b; }));
    m.hidden = false; const a = app.getBoundingClientRect(), w = m.offsetWidth, h = m.offsetHeight;
    m.style.left = Math.max(8, Math.min(a.width - w - 8, x - a.left - (right ? w : 0))) + 'px'; m.style.top = Math.max(8, Math.min(a.height - h - 8, y - a.top)) + 'px';
    m.querySelector('button').focus({ preventScroll: true });
  };
  const shut = () => { if (!$('menu').hidden) { $('menu').hidden = true; if (view.hidden) list.focus({ preventScroll: true }); } };
  addEventListener('pointerdown', e => { if (!e.target.closest?.('.menu')) $('menu').hidden = true; }, true);
  $('menu').onkeydown = e => { const b = [...$('menu').querySelectorAll('button')], i = b.indexOf(document.activeElement); if (e.key === 'ArrowDown') b[(i + 1) % b.length].focus(); else if (e.key === 'ArrowUp') b[(i + b.length - 1) % b.length].focus(); else if (e.key === 'Escape') shut(); else return; e.preventDefault(); e.stopPropagation(); };
  const fileMenu = (n, x, y, right) => { const play = n.kind === 'video' || n.kind === 'sound'; menu(x, y, [
    [n.dir ? 'folder' : play ? 'play' : 'full', !n.dir && play ? 'Play' : 'Open', () => go(n)],
    !n.dir && n.size <= WHOLE && ['get', 'Download', () => get(n), bytes(n.size)],
    !n.dir && n.look.small && ['get', 'Download small copy', () => get(n, true), bytes(n.look.small)],
    ['link', phone() && navigator.share ? 'Share link to this' : 'Copy link to this', () => share(n)],
    ['info', 'Details', () => { pick(n); info(true); }],
  ], right); };
  let gone;
  const toast = (text, action, fn, ms) => { const t = $('toast'); t.replaceChildren(el('span', '', text), action ? button('', null, action, () => { t.hidden = true; fn(); }) : ''); t.hidden = true; void t.offsetWidth; t.hidden = false; clearTimeout(gone); gone = setTimeout(() => t.hidden = true, ms || (action ? 9000 : 4500)); };
  const link = n => location.origin + BASE.slice(0, -1) + (n && n !== root ? '#' + encode(n.path) : '');
  const copy = n => {
    const done = () => toast(n ? 'Link to this copied' : 'Link copied. Anyone who has it can open this disk.');
    navigator.clipboard.writeText(link(n)).then(done, () => box(false, true, head('Copy this link'), Object.assign(el('input'), { value: link(n), readOnly: true, ariaLabel: 'Link', onfocus: e => e.target.select() }), el('div', 'acts', button('solid', null, 'Done', unbox))));
  };
  const share = n => phone() && navigator.share ? navigator.share({ title: n ? n.name : DISK.disk, url: link(n) }).catch(e => { if (e.name !== 'AbortError') copy(n); }) : copy(n);
  const get = async (n, copy_) => {
    if (INSIDE && DISK.lookup?.length && !loader.worker) return box(false, true, head('Open in Safari to download'), el('p', '', HOW), el('div', 'acts', button('soft', null, 'Not now', unbox), button('solid', 'link', 'Copy link', () => { unbox(); copy(n); })));
    const name = copy_ ? n.name.replace(/\.[^.]*$/, '') + ' small copy.mp4' : n.name, size = copy_ ? n.look.small : n.size, src = copy_ ? small(n, 'v.mp4') + '?save=' + encodeURIComponent(name) : whole(n, true);
    const stop = new AbortController(), t = $('toast'); let says = null, ours = false; going = true; setTimeout(() => going = false, 6000); toast(`Downloading ${name}, ${bytes(size)}`);
    const told = part => { // the page collects it, so it says how far it is, but not over another message or another file
      const text = `Downloading ${name}, ${Math.floor(part * 100)}% of ${bytes(size)}`; if (!ours) { ours = true; saving++; }
      if (says?.isConnected && !t.hidden) says.textContent = text;
      else if ((t.hidden || !says) && (view.hidden || shown === n)) { toast(text, 'Stop', () => stop.abort(), 1e9); says = t.firstChild; }
    };
    try { await loader.save(src, name, size, stop.signal, told); if (ours && (says?.isConnected || t.hidden)) toast(`Downloaded ${name}`); }
    catch { if (!stop.signal.aborted) toast(`Could not download ${name}`, 'Try again', () => get(n, copy_)); } finally { if (ours) saving--; }
  };
  let going = false, saving = 0; // going to a download, so this page stays; and how many it collects itself

  /* ---------- Boxes: the name, and taking the disk to the computer ---------- */
  const box = (big, dismiss, ...kids) => { $('box').className = 'box' + (big ? ' big' : ''); $('box').replaceChildren(...kids); $('over').hidden = false; $('shell').inert = true; $('over').onmousedown = e => { if (e.target === $('over')) e.preventDefault(); }; $('over').onclick = e => { if (dismiss === true && e.target === $('over')) unbox(); }; $('over').onkeydown = e => { if (dismiss && e.key === 'Escape') { e.stopPropagation(); unbox(); } }; ($('box').querySelector('input') || $('box').querySelector('.solid'))?.focus({ preventScroll: true }); };
  const unbox = () => { $('over').hidden = true; $('shell').inert = !view.hidden; };
  const head = text => { const h = el('h2', '', text); h.id = 'boxname'; return h; };
  const askName = again => {
    const input = Object.assign(el('input'), { id: 'your-name', type: 'text', autocomplete: 'given-name', maxLength: 30, enterKeyHint: 'go', value: me });
    const label = el('label', '', 'Your name'); label.htmlFor = 'your-name';
    const go_ = el('button', 'solid', again ? 'Save' : 'Open'), form = el('form', '', label, input, el('div', 'acts', go_)); form.noValidate = true;
    form.onsubmit = e => { e.preventDefault(); const n = input.value.trim(); if (!n) return input.focus(); me = n; store.set('name', n); unbox(); faces(); draw(); list.focus({ preventScroll: true }); listen(); };
    box(false, !!again, el('div', 'which', el('span', 'body', svg('disk'), el('i', 'lamp'))), head(again ? 'Your name' : `Open ${DISK.disk}`), el('p', '', 'Others who are on this disk will see your name.'), form);
  };
  const useBox = () => {
    const how = `There it looks like a drive of your own: you open its files in your own programs${LOOK ? '' : ', and save your work beside them'}.`;
    if (!WINDOWS) return box(false, true, head('On a Windows computer'), el('p', '', `Open this link there to have ${DISK.disk} in File Explorer. ${how}`), el('p', '', `Here you can look at the files${WHOLE < Infinity ? ' and play the films' : ', play the films and download everything'}.`), el('div', 'acts', button('soft', null, 'Not now', unbox), button('solid', 'link', phone() && navigator.share ? 'Share link' : 'Copy link', () => { unbox(); share(); })));
    const line = (name, text, cls) => el('p', cls || '', svg(name), text), some = order(start.items || []).slice(0, 4);
    box(true, true, el('div', 'mini', el('div', '', line('screen', 'This PC'), line('disk', DISK.disk, 'on')), el('div', '', ...some.map(n => line(n.dir ? 'folder' : 'full', n.name)))),
      head(`Open ${DISK.disk} in File Explorer`), el('p', '', `${how} ${LOOK ? 'Nothing on it can be changed' : 'What is on the disk already can’t be changed'} or deleted.`), el('p', '', 'This needs our app, Piccolo Drive.' + (DISK.app ? '' : ' If nothing opens, it is not on this computer yet.')),
      el('div', 'acts', DISK.app ? button('soft', null, 'Get the app', getApp) : button('soft', null, 'Not now', unbox), button('solid', 'screen', 'Open in File Explorer', e => { e.currentTarget.disabled = true; openApp().then(ok => ok || !DISK.app ? unbox() : getApp()); })));
  };
  const appLink = () => link() + (DISK.key ? '#' + DISK.key : ''); // by its key our app knows the disk from anything that poses as it
  // A browser does not say whether the app is there. But when the app opens, or
  // the browser asks about it first, this window is not in front any more.
  const openApp = () => new Promise(done => {
    const late = setTimeout(() => { removeEventListener('blur', yes); done(false); }, 2500), yes = () => { clearTimeout(late); done(true); };
    addEventListener('blur', yes, { once: true });
    location.href = 'piccolo-drive:' + appLink();
  });
  // It comes in a ZIP file, because Edge hides a program it does not know behind
  // two menus. People come back here between the steps and click anywhere, so
  // that does not close them.
  const getApp = () => {
    const get = Object.assign(el('a', 'solid', svg('get'), 'Download'), { href: DISK.app, rel: 'noreferrer' }), done = button('soft', null, 'Not now', unbox);
    get.onclick = () => { navigator.clipboard?.writeText(appLink()).catch(() => {}); done.textContent = 'Done'; }; // the app takes the link from there when it starts for the first time
    box(true, 'key', head('Install Piccolo Drive'), el('ol', '', el('li', '', 'Download the app. Open the downloaded file, then “Piccolo Drive” in it.'), el('li', '', 'Windows does not know the app yet: choose “More info”, then “Run anyway”.'), el('li', '', `Choose “Install”, “Yes” and “Connect”. ${DISK.disk} opens in File Explorer.`)),
      el('div', 'acts', done, get));
  };

  /* ---------- Who is here ---------- */
  let others = [], crowd = 0;
  const faces = () => { const some = [me, ...others].filter(Boolean); $('faces').replaceChildren(...some.slice(0, 5).map((p, i) => { const li = el('li', '', [...p.trim()][0].toUpperCase()); li.title = i ? p : `${p}, you`; li.setAttribute('aria-label', li.title); if (!i) li.onclick = () => askName(true); return li; }), ...(some.length > 5 ? [el('li', '', '+' + (some.length - 5))] : [])); };

  /* ---------- Moving around: every folder and file has its own address, so Back works ---------- */
  let pushed = false; // the folder is one step back
  const go = n => { if (n.dir && query) still(); const h = '#' + encode(n.path); if (location.hash === h) return route(); if (!n.dir && view.hidden) pushed = n.up === here; location.hash = h; };
  const placeOf = hash => { try { const p = hash.slice(1).split('/').map(decodeURIComponent).join('/'); return p[0] === '/' ? p.replace(/(.)\/+$/, '$1') : ''; } catch { return ''; } };
  let moves = 0, been = false; // in a folder
  const route = async () => {
    const my = ++moves, path = placeOf(location.hash) || !me && DISK.first || start.path; let n = all.get(path);
    if (!n || n.dir && !n.items) {
      if (n && view.hidden) { here = n; picked = null; draw(); }
      try { await during(way(path)); } catch { if (my === moves) lost(); return; } // it goes on when the disk is back
      if (my !== moves) return;
      n = all.get(path);
      if (!n || n.dir && !n.items) {
        toast(`“${path.split('/').pop()}” is not on the disk any more.`);
        let up = path; do up = up.slice(0, up.lastIndexOf('/')) || '/'; while (!all.get(up)?.items && up !== '/');
        return swap(all.get(up) || root);
      }
    }
    const folder = n.dir ? n : n.up, moved = folder !== here;
    if (moved) { here = folder; picked = null; }
    if (n.dir) { closeView(); if (moved) picked = null; draw(); if (moved) list.scrollTop = 0; been = true; if (!me && !LOOK && $('over').hidden) askName(); } else { if (moved) draw(); showView(n); }
    ahead(folder);
  };
  /* What is right inside the folders here is asked for now, so the next click needs no trip to the disk. */
  const ahead = async n => {
    const dirs = (n.items || []).filter(k => k.dir), redraw = () => { if (here === n && !query) draw(); };
    try {
      if (dirs.some(k => !k.items)) { await load(n.path, true); redraw(); }
      const blank = dirs.filter(k => !cover(k) && k.items?.some(x => x.dir && !x.items)).slice(0, 12);
      if (blank.length && here === n) { await Promise.all(blank.map(k => load(k.path, true))); redraw(); }
    } catch {}
  };
  addEventListener('hashchange', route);

  /* ---------- Looking at one file ---------- */
  let shown = null, media = null, raf = 0;
  const tc = s => { const F = Math.round(shown?.look.fps || 24), f = Math.floor(Math.max(0, s) * F + 1e-4), p = x => String(x).padStart(2, '0'); return `${p(Math.floor(f / F / 3600))}:${p(Math.floor(f / F / 60) % 60)}:${p(Math.floor(f / F) % 60)}:${p(f % F)}`; };
  const long = () => media && isFinite(media.duration) && media.duration || shown?.look.len || 1;
  const tick = () => { cancelAnimationFrame(raf); if (!media) return; const t = drag?.at ?? media.currentTime; $('playhead').style.left = Math.min(100, t / long() * 100) + '%'; $('tc').textContent = tc(t); rail.setAttribute('aria-valuenow', Math.round(t / long() * 100)); rail.setAttribute('aria-valuetext', tc(t)); if (!media.paused) raf = requestAnimationFrame(tick); };
  const playing = () => { const go_ = media && !media.paused; $('pp').firstChild.firstChild.setAttribute('href', go_ ? '#i-pause' : '#i-play'); $('pp').setAttribute('aria-label', go_ ? 'Pause' : 'Play'); if (go_) $('bigplay').hidden = true; light('play', go_); tick(); };
  const toggle = () => media && (media.paused ? media.play().catch(() => {}) : media.pause());
  let slow = 0;
  const waiting = yes => { clearTimeout(slow); if (yes) slow = setTimeout(() => stage.classList.add('waiting'), 350); else stage.classList.remove('waiting'); };
  const cells = () => {
    const c = $('cells'); c.replaceChildren(); if (!shown) return;
    if (shown.kind === 'sound') { c.className = 'cells sound'; c.append(...bars(shown, 1)); return; }
    c.className = 'cells'; const s = stripOf(shown); if (!s?.url) return; const { strip } = shown.look, n = Math.max(4, Math.round(rail.clientWidth / (rail.clientHeight * 16 / 9)));
    for (let i = 0; i < n; i++) { const f = el('i'); f.style.backgroundImage = `url("${s.url}")`; frameAt(f, shown, Math.min(strip.n - 1, Math.floor((i + .5) / n * strip.n))); c.append(f); }
  };
  /* A studio often has small copies already, in a folder Proxy beside the originals. */
  const proxy = async n => {
    const p = n.up.items?.find(k => k.dir && /^prox(y|ies)$/i.test(k.name)); if (!p) return null;
    if (!p.items) await load(p.path).catch(() => {});
    const base = x => x.name.replace(/\.[^.]*$/, '').toLowerCase();
    return p.items?.find(k => !k.dir && base(k) === base(n) && PLAYS.video.test(ext(k))) || null;
  };
  const sources = async n => {
    if (n.look.src) return [n.look.src];
    const own = PLAYS[n.kind]?.test(ext(n)) ? whole(n) : null;
    if (n.kind === 'sound') return [has(n, 'a') && small(n, 'a.mp3'), own].filter(Boolean);
    if (has(n, 'v')) return [small(n, 'v.mp4')];
    const p = await proxy(n);
    return [p && whole(p), own].filter(Boolean);
  };
  const instead = n => n.size <= WHOLE ? 'Download it, or open it in your own program.' : WINDOWS ? 'Open the disk in File Explorer, and your own programs can.' : 'It is too big to download with this link.';
  const cannot = (n, title, text, act) => {
    const c = el('div', 'card', el('div', 'doc', ext(n)), el('h3', '', title), el('p', '', text), el('div', 'acts', ...act ? [act] : [WINDOWS && button('solid', 'screen', 'Open in File Explorer', useBox), n.size <= WHOLE && button('soft', 'get', `Download, ${bytes(n.size)}`, () => get(n))]));
    if (n.kind !== 'project') c.firstChild.classList.add('plain');
    $('player').hidden = true; $('bigplay').hidden = true; waiting(false); stage.replaceChildren(c);
  };
  const safari = (n, why) => { if (why) report(why); stopMedia(); cannot(n, `Open in Safari to ${n.kind === 'video' ? 'play' : n.kind === 'sound' ? 'listen' : 'see this'}`, HOW, button('solid', 'link', 'Copy link', () => copy(n))); };
  const showView = async n => {
    $('toast').hidden = true; // it would cover the film
    const again = shown !== n; if (again) stopMedia(); shown = n; view.hidden = false; $('shell').inert = true; $('menu').hidden = true; document.title = n.name;
    $('vname').textContent = n.name; vfacts(); $('vopen').hidden = LOOK ? been : !!me; $('vget').hidden = n.size > WHOLE && !n.look.small; // somebody new has not seen yet that there is a disk behind it
    const files = showing().filter(k => !k.dir), i = files.indexOf(n); $('vprev').hidden = i <= 0; $('vnext').hidden = i < 0 || i === files.length - 1; view.files = files;
    if (!again) return;
    const l = n.look; stage.replaceChildren(); $('player').hidden = true; $('bigplay').hidden = true; waiting(false);
    view.focus({ preventScroll: true });
    if (n.kind === 'video' && poster(n)) { const i = photo(poster(n)); i.className = 'still'; stage.append(i); }
    if (n.kind === 'video' || n.kind === 'sound') {
      waiting(true); const from = await sources(n); if (shown !== n) return;
      if (!from.length) return cannot(n, 'There is no small copy of this yet', 'Browsers cannot play this kind of file. ' + instead(n));
      $('player').hidden = false; play(n, from);
    } else if (n.kind === 'picture' && (has(n, 'p') || l.src || PLAYS.picture.test(ext(n)))) {
      waiting(true); const i = photo(l.src || (has(n, 'p') ? small(n, 'p.jpg') : whole(n)), false, why => shown === n && (INSIDE && /line|big/.test(why) ? safari(n) : cannot(n, 'This picture does not open here', instead(n))));
      i.onload = () => waiting(false); stage.append(i);
    } else if (n.kind === 'pages' && l.pages && has(n, 'b')) {
      const p = el('div', 'pages'); for (let k = 1; k <= l.pages; k++) { const im = photo(small(n, `b-${String(k).padStart(2, '0')}.jpg`), true, why => INSIDE && why === 'line' && shown === n && safari(n)); im.alt = `Page ${k}`; if (l.w) im.style.aspectRatio = `${l.w}/${l.h}`; p.append(im); } p.tabIndex = 0; stage.append(p);
    } else if (n.kind === 'text' && n.size < 2e6) {
      const p = el('div', 'paper'); p.tabIndex = 0; waiting(true);
      try {
        const b = n.size ? await loader.bytes(whole(n)) : new Uint8Array(); let t;
        if (b[0] === 255 && b[1] === 254) t = new TextDecoder('utf-16le').decode(b); else try { t = new TextDecoder('utf-8', { fatal: true }).decode(b); } catch { t = new TextDecoder('windows-1252').decode(b); }
        if (shown !== n) return; p.textContent = t.replace(/\r\n?/g, '\n'); waiting(false); stage.replaceChildren(p);
      } catch (e) { if (shown === n) INSIDE && e.why === 'line' ? safari(n) : cannot(n, 'This file does not open here', 'Download it to read it.'); }
    } else if (n.kind === 'project') { const its = PROGRAMS[ext(n)] || 'its own program'; cannot(n, l.format || 'A project file', `It opens in ${its}. ${WINDOWS ? 'With the disk in File Explorer' : 'On a Windows computer'} you can ${LOOK ? 'open' : 'work on'} it right from ${WINDOWS ? 'there' : 'this disk'}.`); }
    else cannot(n, l.format || 'This opens on your computer', 'Browsers cannot show this kind of file. ' + instead(n));
  };
  const poster = n => has(n, 'p') ? small(n, 'p.jpg') : thumb(n);
  const play = (n, from, usual) => {
    const film = n.kind === 'video'; let k = 0;
    media = el(film ? 'video' : 'audio'); media.playsInline = true; media.preload = 'auto'; media.loop = n.look.len < 10; const m = media, stop = m.own = new AbortController(); if (film && poster(n)) loader.near(poster(n), url => { m.poster = url; });
    media.muted = film && n.look.sound === false; // a film without sound may start by itself on a phone
    media.onplay = media.onpause = media.onended = playing;
    media.ontimeupdate = media.onloadedmetadata = () => { $('tcend').textContent = tc(long()); if (media?.paused) tick(); };
    media.onwaiting = media.onstalled = () => { if (!media.paused && media.readyState < 3) waiting(true); }; media.oncanplay = () => { waiting(false); if (!$('cells').firstChild) cells(); }; media.onplaying = () => { waiting(false); stage.querySelector('.still')?.remove(); };
    media.onseeking = () => waiting(true); media.onseeked = () => { waiting(false); if (drag) follow(); tick(); };
    media.onerror = () => waiting(true); // the loader goes on from there, or says that it cannot
    media.onclick = () => touch && !media.paused ? $('player').classList.toggle('away') : toggle();
    $('player').classList.remove('away'); $('mute').style.visibility = film && n.look.sound === false ? 'hidden' : '';
    stage.append(media); if (!film) stage.append(el('div', 'bigwave', ...bars(n, 2)));
    $('tcend').textContent = tc(n.look.len || 0); $('tc').textContent = tc(0); $('playhead').style.left = 0; if (film) $('cells').replaceChildren(); else cells(); // first the film, then the pictures of its timeline
    const begin = () => m.play().catch(e => { if (e.name === 'NotAllowedError' && shown === n) { waiting(false); $('bigplay').hidden = false; } playing(); });
    waiting(true);
    const start = () => loader.play(m, from[k], { film, usual, signal: stop.signal, set: begin, told: () => report('plays') }).catch(e => {
      if (media !== m) return; const why = e.why || 'broken';
      if (why === 'not') return ++k < from.length ? start() : cannot(n, 'This film does not play here', 'Browsers know only some kinds of video. ' + instead(n));
      if (INSIDE) return safari(n, why);
      report(why); stopMedia(); m.remove(); play(n, from, true);
    });
    start();
  };
  $('bigplay').onclick = () => { $('bigplay').hidden = true; toggle(); };
  const vfacts = () => { if (!shown) return; const f = $('vfacts'), l = shown.look; $('vcredit').textContent = (l.credit || '').replace(/^./, c => c.toUpperCase()); if (shown.arriving) f.replaceChildren(el('span', 'arriving', shown.by === me ? 'You are still adding this.' : `${shown.by || 'Somebody'} is still adding this. What is here already plays.`)); else f.textContent = has(shown, 'v') || has(shown, 'a') ? `${l.note || 'Small copy'}. Original: ${facts(shown)}` : facts(shown); };
  const stopMedia = () => { waiting(false); if (media) { const m = media; media = null; m.own?.abort(); for (const k of ['play', 'pause', 'ended', 'timeupdate', 'loadedmetadata', 'waiting', 'stalled', 'playing', 'canplay', 'seeking', 'seeked', 'error']) m['on' + k] = null; m.pause(); m.removeAttribute('src'); m.load(); } drag = null; cancelAnimationFrame(raf); light('play', false); };
  const closeView = () => { if (view.hidden) return; if (document.fullscreenElement) document.exitFullscreen().catch(() => {}); stopMedia(); const was = shown; shown = null; view.hidden = true; stage.replaceChildren(); $('shell').inert = false; pick(was.gone ? null : was); list.focus({ preventScroll: true }); };
  const swap = n => location.replace('#' + encode(n.path)); // only that part: an app may have put something behind the address, and without it the page would load again
  // Behind the film that somebody new sees first is all of the project, and not only the folder with that film.
  const leave = () => { if (pushed && !shown?.gone) { pushed = false; history.back(); } else swap(!been && shown?.path === DISK.first ? start : here); };
  const step = d => { const f = view.files, k = f[f.indexOf(shown) + d]; if (k) swap(k); };
  // A link gets passed on. So one line says what it was shared with: in a film beside the button that opens the disk, and in the folders of a link only for looking. Whoever has given a name works here and knows.
  for (const p of document.querySelectorAll('.about')) { p.hidden = !LOOK && p.parentNode === $('sheet'); if (WHOLE < Infinity) p.querySelector('a').search = '?utm_source=demo'; }
  $('vopen').textContent = `Open ${DISK.disk}`; $('vback').onclick = $('vopen').onclick = leave; $('vprev').onclick = () => step(-1); $('vnext').onclick = () => step(1); $('pp').onclick = toggle;
  $('vfinder').onclick = useBox; $('vget').onclick = () => {
    const n = shown, r = $('vget').getBoundingClientRect(); if (!n.look.small || n.size > WHOLE) return get(n, n.size > WHOLE);
    menu(r.right, r.bottom + 6, [['get', 'Small copy', () => get(n, true), bytes(n.look.small)], ['get', 'Original', () => get(n), bytes(n.size)]], true);
  };
  $('mute').onclick = () => { if (media) { media.muted = !media.muted; $('mute').firstChild.firstChild.setAttribute('href', media.muted ? '#i-mute' : '#i-loud'); } };
  $('full').onclick = () => { try { if (document.fullscreenElement) document.exitFullscreen(); else if (view.requestFullscreen) view.requestFullscreen().catch(() => {}); else media?.webkitEnterFullscreen?.(); } catch {} };

  /* The timeline. While somebody drags along it, one jump is under way at a time, and the next goes to where the pointer is by then. */
  const at = e => { const b = rail.getBoundingClientRect(); return Math.min(1, Math.max(0, (e.clientX - b.left) / b.width)); };
  let drag = null;
  const follow = () => { if (media && drag && !media.seeking && Math.abs(media.currentTime - drag.at) > .02) media.currentTime = drag.at; };
  const peek = x => { const p = $('peek'); if (!shown?.look.strip) return; const s = stripOf(shown), n = shown.look.strip.n; p.hidden = false; p.style.backgroundImage = s.url && `url("${s.url}")`; frameAt(p, shown, Math.min(n - 1, Math.floor(x * n))); const w = rail.clientWidth; p.style.left = Math.min(w - 112, Math.max(112, x * w)) + 'px'; p.firstChild.textContent = tc(x * long()); };
  const seek = x => { drag.at = Math.min(long() - .05, x * long()); follow(); tick(); };
  rail.onpointermove = e => { const x = at(e); peek(x); if (drag) seek(x); };
  rail.onpointerdown = e => { if (!media) return; rail.setPointerCapture(e.pointerId); drag = { on: !media.paused }; media.pause(); const x = at(e); peek(x); seek(x); };
  rail.onpointerup = rail.onpointercancel = e => { const d = drag; drag = null; if (d && media) { if (Math.abs(media.currentTime - d.at) > .02) media.currentTime = d.at; if (d.on) media.play().catch(() => {}); } if (e.pointerType !== 'mouse') $('peek').hidden = true; };
  rail.onpointerleave = () => { if (!drag) $('peek').hidden = true; };
  view.onkeydown = e => {
    if (e.metaKey || e.ctrlKey || e.altKey) return; const k = e.key.toLowerCase(), fps = shown?.look.fps || 24, film = media && shown.kind === 'video', nudge = s => { media.pause(); media.currentTime = Math.min(long() - .01, Math.max(0, media.currentTime + s)); };
    if (k === 'escape') leave(); else if ((k === ' ' && !e.target.closest('button:not(#pp)')) || k === 'k') media ? toggle() : leave();
    else if (k === 'arrowdown' && !e.target.closest('.pages,.paper')) step(1); else if (k === 'arrowup' && !e.target.closest('.pages,.paper')) step(-1);
    else if (k === 'arrowright') film ? nudge((e.shiftKey ? 10 : 1) / fps) : media ? nudge(5) : step(1); else if (k === 'arrowleft') film ? nudge(-(e.shiftKey ? 10 : 1) / fps) : media ? nudge(-5) : step(-1);
    else if (k === 'l' && media) nudge(5), media.play(); else if (k === 'j' && media) nudge(-5), media.play(); else if (k === 'm') $('mute').click(); else if (k === 'f') $('full').click(); else return;
    e.preventDefault();
  };
  new ResizeObserver(() => { if (!view.hidden && $('cells').firstChild) cells(); }).observe(rail);

  /* ---------- Keys in the list, as in any file explorer ---------- */
  list.onkeydown = e => {
    if (!nodes.length && e.key !== 'Backspace' || e.metaKey || e.ctrlKey || e.altKey) return;
    const i = nodes.indexOf(picked), across = view_ === 'grid' ? getComputedStyle(list).gridTemplateColumns.split(' ').length : 1;
    const to = { ArrowRight: view_ === 'grid' ? i + 1 : null, ArrowLeft: view_ === 'grid' ? i - 1 : null, ArrowDown: i < 0 ? 0 : i + across, ArrowUp: i < 0 ? 0 : i - across, Home: 0, End: nodes.length - 1 }[e.key];
    if (to != null) { const k = Math.min(nodes.length - 1, Math.max(0, to)); if (k >= drawn) more(k - drawn + 50); pick(nodes[k]); }
    else if ((e.key === 'Enter' || e.key === ' ') && picked) go(picked); else if (e.key === 'Backspace' && here.up) go(here.up);
    else if (e.key === 'ContextMenu' && picked) { const b = picked.card.getBoundingClientRect(); fileMenu(picked, b.left + 40, b.top + 40); } else if (e.key === 'Escape') { picked = null; draw(); }
    else if (e.key === '/') $('find').focus(); else return;
    e.preventDefault();
  };
  list.onclick = e => { if (e.target === list && picked) { picked = null; draw(); } };

  /* ---------- Searching: what is known here at once, and the rest from the disk ---------- */
  let searching = 0, typed = 0;
  const still = () => { $('find').value = query = ''; hits = []; searching = 0; app.classList.remove('searching'); };
  const seek_ = () => {
    query = $('find').value.trim(); picked = null; clearTimeout(typed); searching = 0;
    const q = query.toLowerCase(), known = () => [...all.values()].filter(n => n.up && n.name.toLowerCase().includes(q));
    hits = q ? known() : [];
    if (q) { const my = searching = Math.random(); typed = setTimeout(async () => {
      try { for (const l of await during(ask('GET', 'find', { q }))) { if (!all.get(l.p)) await way(l.p).catch(() => {}); } } catch {}
      if (searching === my) { searching = 0; hits = known(); draw(); }
    }, 250); }
    draw();
  };

  /* ---------- Buttons ---------- */
  const set = v => { view_ = v; store.set('view', v); draw(); };
  document.querySelectorAll('[data-view]').forEach(b => b.onclick = () => set(b.dataset.view));
  const sortMenu = b => { const r = b.getBoundingClientRect(); menu(r.right, r.bottom + 4, Object.entries(SORTS).map(([k, t]) => [sort.by === k ? 'check' : 'sort', t, () => { sort = { by: k, up: k === 'name' }; draw(); }]), true); };
  $('sort').onclick = () => sortMenu($('sort'));
  $('info').onclick = () => info($('details').hidden);
  $('up').onclick = () => here.up && go(here.up);
  $('share').onclick = () => copy();
  for (const b of [$('finder'), $('vfinder')]) b.lastChild.textContent = WINDOWS ? 'Open in File Explorer' : 'On a Windows computer';
  $('finder').onclick = useBox; $('vfinder').hidden = !WINDOWS;
  $('more').onclick = () => { const r = $('more').getBoundingClientRect(); menu(r.right, r.bottom, [[view_ === 'list' ? 'grid' : 'list', view_ === 'list' ? 'Show as tiles' : 'Show as a list', () => set(view_ === 'list' ? 'grid' : 'list')], ['sort', 'Sort by', () => sortMenu($('more')), SORTS[sort.by]], null, ['link', navigator.share ? 'Share link' : 'Copy link', () => share()], ['screen', 'On a Windows computer', useBox]], true); };
  $('find').oninput = seek_;
  $('find').onkeydown = e => { if (e.key === 'Escape') { still(); draw(); list.focus(); } if (e.key === 'ArrowDown') { list.focus(); list.onkeydown(e); } if (e.key === 'Enter') { e.target.blur(); list.focus(); } };
  $('searchopen').onclick = () => { app.classList.add('searching'); $('find').focus(); };
  $('searchshut').onclick = () => { still(); draw(); };

  /* ---------- Adding files: others can open them while they are still on their way ---------- */
  const PART = 1 << 20, waitText = s => s < 8 ? 'a few seconds' : s < 55 ? `about ${Math.ceil(s / 10) * 10} seconds` : s < 90 ? 'about a minute' : s < 5400 ? `about ${Math.round(s / 60)} minutes` : `about ${Math.round(s / 3600)} hours`;
  const REFUSALS = { full: 'The disk has no room for it.', gone: 'Somebody has removed it.', 'not-found': 'The folder is not there any more.', long: 'Its name is too long for this disk.' };
  const mine = [], pace = [];
  let active = 0, awake = null;
  /* steady asks until there is an answer: the line may break, and the disk may be away for a while. */
  const steady = async (j, method, what, args, more) => {
    for (let bad = 0; ; bad++) {
      if (j.over) throw j.over;
      try { return await ask(method, what, args, more?.()); }
      catch (e) { if (e.code && e.code !== 'busy') throw e; if (j.file && bad === 2) await j.file.slice(0, 1).arrayBuffer().catch(() => { throw Object.assign(new Error(), { code: 'moved' }); }); await rest(Math.min(5000, 400 * (bad + 1))); }
    }
  };
  const sendParts = async (j, missing) => {
    const { file } = j, taken = new Uint8Array(Math.ceil(file.size / PART)).fill(missing ? 1 : 0); let first = 0, wanted = [];
    for (const [a, b] of missing || []) for (let i = Math.floor(a / PART); i * PART < b; i++) taken[i] = 0;
    /* What somebody is waiting for goes first. */
    const next = () => { for (const [a] of wanted) { const i = Math.floor(a / PART); if (i < taken.length && !taken[i]) return i; } while (taken[first]) first++; return first < taken.length ? first : -1; };
    const line = async () => {
      for (let i; !j.over && (i = next()) >= 0;) {
        taken[i] = 1; const at = i * PART;
        const u = await steady(j, 'PUT', `new/${j.id}`, { at, n: ++j.n, size: file.size }, () => ({ body: file.slice(at, at + PART), wait: 120000 }));
        wanted = u.want || []; pace.push([Date.now(), Math.min(PART, file.size - at)]); j.part = Math.max(j.part, u.have / file.size); if (j.node) j.node.part = j.part; paint(j);
      }
    };
    const lines = Array.from({ length: 4 }, line);
    try { await Promise.all(lines); } catch (e) { j.over = e; await Promise.allSettled(lines); throw e; }
  };
  const run = async j => {
    const { file } = j, dot = file.name.lastIndexOf('.') > 0 ? file.name.lastIndexOf('.') : file.name.length;
    for (let k = 1; ; k++) {
      const name = k > 1 ? `${file.name.slice(0, dot)} (${k})${file.name.slice(dot)}` : file.name;
      try { await steady(j, 'POST', 'new', { id: j.id, p: under(j.dir, name), size: file.size, mtime: file.lastModified }); j.name = name; break; } catch (e) { if (e.code !== 'exists' || k > 99) throw e; }
    }
    const seen = look(j).catch(() => {}); if (all.get(j.dir)?.items) renew([j.dir]).catch(() => {});
    await sendParts(j); await Promise.race([seen, rest(8000)]);
    for (let k = 0; ; k++) {
      try { return await steady(j, 'POST', `new/${j.id}/done`, { size: file.size, n: ++j.n, mtime: file.lastModified, have: file.size }, () => ({ wait: 60000 })); }
      catch (e) { if (e.code !== 'not-ready' || k > 20) throw e; }
      const got = await steady(j, 'GET', `new/${j.id}`, { n: ++j.n }); if (got.landed) return;
      const gaps = []; let to = 0; for (const [a, b] of [...got.parts || [], [file.size, file.size]]) { if (a > to) gaps.push([to, a]); to = b; }
      await sendParts(j, gaps); if (!gaps.length) await rest(300);
    }
  };
  const bring = async j => {
    active++; j.on = true; drawTray();
    for (let k = 0; !j.done && !j.bad; k++) {
      try { await run(j); j.done = true; j.part = 1; }
      catch (e) { j.over = null; if (e.code === 'not-found' && k < 3 && all.get(j.dir) && !all.get(j.dir).gone) { j.n += 1000; continue; } j.bad = e.code === 'moved' ? 'It was moved or changed on your device.' : REFUSALS[e.code] || 'It could not be added.'; }
    }
    if (j.node) { j.node.part = j.part; }
    active--; paint(j); if (all.get(j.dir)?.items) renew([j.dir]).catch(() => {});
    begin();
  };
  const begin = () => {
    for (const j of mine) { if (active >= 3) break; if (!j.on) bring(j); }
    const going = active > 0; light('add', going);
    if (going && !awake) { awake = navigator.wakeLock?.request('screen').catch(() => null) || Promise.resolve(); } else if (!going && awake) { awake.then(w => w?.release()).catch(() => {}); awake = null; pace.length = 0; }
  };
  const paint = j => {
    const n = j.node, e = n?.card; if (e) { e.querySelector('.sub').textContent = sub(n); const r = e.querySelector('.ring'); if (r) j.part < 1 ? turn(r, j.part) : r.remove(); }
    if (n && shown === n) vfacts(); drawTray();
  };
  let trayFor = 0;
  const drawTray = () => {
    const t = $('tray'); if (!mine.length) { trayFor = 0; t.hidden = true; return; } const going = mine.filter(j => !j.done && !j.bad), done = mine.filter(j => j.done);
    if (t.hidden || trayFor !== mine.length) {
      trayFor = mine.length; const x = button('icon', 'close', '', () => { if (mine.some(j => !j.done && !j.bad)) { const yes = t.classList.toggle('shut'); x.setAttribute('aria-label', yes ? 'Show them' : 'Hide them'); } else { mine.length = 0; drawTray(); } }); x.setAttribute('aria-label', 'Hide them');
      t.replaceChildren(el('header', '', el('span'), x), el('ul', '', ...mine.slice(0, 200).map(j => { const li = el('li', '', el('div', 'pic', paper({ name: j.file.name, kind: kindOf(j.file.name) })), el('div', '', nameOf({ name: j.file.name }), el('div', 'sub')), ring(0)); li.onclick = () => j.node && !j.node.gone && go(j.node); li.job = j; return li; })), el('footer')); t.hidden = false;
    }
    t.querySelector('header span').textContent = going.length ? `Adding ${many(going.length, 'file')}` : done.length ? `${many(done.length, 'file')} added` : 'Not added';
    for (const li of t.querySelectorAll('li')) {
      const j = li.job, p = li.querySelector('.pic'), url = guesses.get(j.id)?.thumb; if (url && !p.querySelector('img')) p.replaceChildren(photo(url));
      li.querySelector('.sub').textContent = j.bad || (j.done ? `${bytes(j.file.size)}, in ${all.get(j.dir)?.name || 'its folder'}` : j.on ? 'Others can open it already' : 'Waiting'); li.classList.toggle('bad', !!j.bad);
      const r = li.querySelector(':scope > .ring'); if (r) j.done ? r.replaceWith(svg('check')) : j.bad ? r.remove() : turn(r, j.part);
    }
    while (pace.length > 1 && Date.now() - pace[0][0] > 12000) pace.shift();
    const left = going.reduce((s, j) => s + j.file.size * (1 - j.part), 0), span = pace.length > 5 && (pace.at(-1)[0] - pace[0][0]) / 1000, rate = span > .5 ? pace.slice(1).reduce((s, p) => s + p[1], 0) / span : 0;
    t.querySelector('footer').replaceChildren(...(going.length ? [el('b', '', 'Keep this page open'), ` until everything has arrived${rate ? ', ' + waitText(left / rate) : ''}.`] : done.length ? [el('b', '', 'Everything has arrived.'), ' You can close this page.'] : ['']));
  };
  /* This computer has the whole file already. So it makes the picture and the strip, and the others see what it is before it is there. */
  const look = async j => {
    const { file } = j, kind = kindOf(file.name), url = URL.createObjectURL(file), known = g => { guesses.set(j.id, { ...guesses.get(j.id), ...g }); if (j.node) { j.node.look = { ...j.node.look, ...g }; j.node.kind = j.node.look.kind || j.node.kind; if (j.node.up === here) draw(); } drawTray(); };
    const jpeg = (c, q) => new Promise((ok, no) => c.toBlob(b => b ? ok(b) : no(new Error('no picture')), 'image/jpeg', q)), sheet = (w, h) => { const c = el('canvas'); c.width = w; c.height = h; const x = c.getContext('2d'); x.fillStyle = '#0d1113'; x.fillRect(0, 0, w, h); return [c, x]; };
    const fit = (x, what, w, h, at, cw, ch) => { const s = Math.min(cw / w, ch / h); x.drawImage(what, at[0] + (cw - w * s) / 2, at[1] + (ch - h * s) / 2, w * s, h * s); };
    const put = async (part, blob, args) => ask('PUT', `new/${j.id}/look/${part}`, args, { body: blob, wait: 60000 });
    if (kind === 'picture' && PLAYS.picture.test(file.name.split('.').pop().toLowerCase())) {
      const i = new Image(); i.src = url; await i.decode(); const w = i.naturalWidth, h = i.naturalHeight, [c, x] = sheet(480, 270), s = Math.max(480 / w, 270 / h); x.drawImage(i, (480 - w * s) / 2, (270 - h * s) / 2, w * s, h * s);
      const b = await jpeg(c, .82); known({ kind, src: url, thumb: URL.createObjectURL(b), w, h }); return put('t.jpg', b, { kind, w, h });
    }
    if (kind === 'sound' && PLAYS.sound.test(file.name.split('.').pop().toLowerCase())) return known({ src: url });
    if (kind !== 'video' || !PLAYS.video.test(file.name.split('.').pop().toLowerCase())) return;
    const v = el('video'); v.muted = true; v.playsInline = true; v.preload = 'auto'; v.src = url;
    const until = (ev, ms) => new Promise((ok, no) => { v.addEventListener(ev, ok, { once: true }); v.addEventListener('error', () => no(new Error(ev)), { once: true }); setTimeout(() => no(new Error(ev)), ms); });
    await until('loadeddata', 8000); const len = v.duration, w = v.videoWidth, h = v.videoHeight, facts = { kind, ms: Math.round(len * 1000), w, h }; if (!w || !isFinite(len)) return;
    const shot = async (x, at, cw, ch, t) => { const done = until('seeked', 4000); v.currentTime = t; await done; fit(x, v, w, h, at, cw, ch); };
    const [one, x1] = sheet(480, 270); await shot(x1, [0, 0], 480, 270, Math.min(1.5, len / 3)); const b = await jpeg(one, .82);
    known({ kind, src: url, thumb: URL.createObjectURL(b), len, w, h }); await put('t.jpg', b, facts);
    const N = 16, [all_, x] = sheet(240 * 8, 135 * 2); for (let i = 0; i < N; i++) await shot(x, [i % 8 * 240, Math.floor(i / 8) * 135], 240, 135, (i + .5) / N * len);
    const s = await jpeg(all_, .72); known({ strip: { cols: 8, rows: 2, n: N }, stripUrl: URL.createObjectURL(s) }); v.removeAttribute('src'); v.load(); await put('s.jpg', s, { ...facts, cols: 8, rows: 2, n: N });
  };
  const add = (files, dir = here.path) => {
    if (!me) return askName();
    if (mine.length && mine.every(j => j.done || j.bad)) mine.length = 0;
    const some = [...files].filter(f => !/^(\.|thumbs\.db$|desktop\.ini$)/i.test((f.file || f).name)); if (!some.length) return;
    for (const f of some) { const file = f.file || f, j = { file, dir: f.dir || dir, id: newID(), n: 0, part: 0 }; if (file.size > free) j.on = !!(j.bad = REFUSALS.full); mine.push(j); jobs.set(j.id, j); }
    $('tray').classList.remove('shut'); drawTray(); begin();
  };
  /* A dropped folder comes with everything in it. */
  const drop = async items => {
    const at = here.path, found = [], walk = async (e, dir) => {
      if (e.isFile) return found.push({ file: await new Promise((ok, no) => e.file(ok, no)), dir });
      const path = under(dir, e.name); await ask('POST', 'mkdir', { p: path }).catch(x => { if (x.code !== 'exists') throw x; });
      const r = e.createReader(); for (let some; (some = await new Promise((ok, no) => r.readEntries(ok, no))).length;) for (const k of some) await walk(k, path);
    };
    const roots = items.map(i => i.webkitGetAsEntry?.()).filter(Boolean);
    try { for (const e of roots) await walk(e, at); if (roots.some(e => e.isDirectory)) await renew([at]); } catch { toast('This folder could not be added.'); }
    add(found);
  };
  const choose = () => on ? $('pick').click() : toast(`${DISK.disk} cannot be reached right now.`);
  $('add').onclick = $('fab').onclick = choose;
  $('pick').onchange = e => { const f = [...e.target.files]; e.target.value = ''; add(f); };
  let hover = 0; const files = e => [...(e.dataTransfer?.types || [])].includes('Files');
  addEventListener('dragenter', e => { if (files(e) && on && me && view.hidden) { hover++; $('drop').hidden = false; } });
  addEventListener('dragleave', e => { if (files(e) && hover && !--hover) $('drop').hidden = true; });
  addEventListener('dragover', e => e.preventDefault());
  addEventListener('drop', e => { e.preventDefault(); hover = 0; $('drop').hidden = true; if (on && me && view.hidden && files(e)) drop([...e.dataTransfer.items].filter(i => i.kind === 'file')); });
  addEventListener('beforeunload', e => { if (saving || active && !going) e.preventDefault(); });

  /* ---------- News from the disk ---------- */
  let on = true, poll = null, heard = Date.now();
  const lost = () => {
    if (!on) return; on = false; app.classList.add('off'); $('notice').hidden = false;
    $('notice').textContent = navigator.onLine === false ? 'You are offline. This page goes on by itself as soon as you are back.' : `${DISK.disk} cannot be reached right now. This page goes on by itself as soon as it is back.`; say();
  };
  const back = () => { heard = Date.now(); if (on) return; on = true; app.classList.remove('off'); $('notice').hidden = true; loader.again(); say(); route(); };
  const renew = async dirs => {
    const loaded = dirs.filter(p => all.get(p)?.items), shownVer = shown?.ver;
    const got = await Promise.allSettled(loaded.map(p => load(p)));
    got.forEach((g, i) => { if (g.status === 'rejected' && g.reason.code === 'not-found') { const n = all.get(loaded[i]); if (n && n !== root) { n.up.items = n.up.items.filter(k => k !== n); forget(n); } } });
    const news = got.flatMap(g => g.value || []);
    if (here.gone) { let n = here; while (n.gone) n = n.up || root; toast(`“${here.name}” is not on the disk any more.`); return swap(n); }
    if (shown?.gone) { toast(`“${shown.name}” is not on the disk any more.`); return leave(); }
    news.filter(n => n.up === here).forEach(n => fresh.add(n));
    if (picked?.gone) picked = null;
    if (query) hits = hits.filter(n => !n.gone);
    draw(); if (shown) { vfacts(); if (shown.ver !== shownVer && !media && !shown.arriving) { const n = shown; shown = null; showView(n); } }
    const n = news.find(k => !k.dir && k.by && k.by !== me); if (n && !document.hidden && view.hidden) toast(`${n.by} ${n.arriving ? 'is adding' : 'added'} ${n.name}`, 'Open', () => go(n));
  };
  const listen = async () => {
    poll?.abort(); const mine = poll = new AbortController();
    for (let bad = 0; poll === mine;) {
      try {
        if (!on) { await ask('GET', 'hello', {}, { stop: mine }); if (poll !== mine) return; back(); } // the next one is answered only when there is news
        const c = await ask('GET', 'changes', { epoch, since: seq, crowd }, { wait: 40000, stop: mine }); if (poll !== mine) return;
        const again = c.epoch !== epoch || c.reset; bad = 0; back();
        epoch = c.epoch; seq = c.seq; if (c.free) free = c.free;
        if (c.crowd !== crowd || again) { crowd = c.crowd || 0; others = c.people || []; faces(); }
        if (again) await renew([...all.values()].filter(n => n.dir && n.items).map(n => n.path)); else if (c.dirs?.length) await renew(c.dirs); else say();
      } catch (e) {
        if (poll !== mine) return;
        if (e.status === 401) { location.reload(); return; } // the link was switched off
        if (++bad > 1 || Date.now() - heard > 35000) lost();
        await rest(Math.min(5000, 700 * bad)); if (mine.signal.aborted) return listen();
      }
    }
  };
  document.addEventListener('visibilitychange', () => { if (!document.hidden && (me || LOOK) && Date.now() - heard > 26000) listen(); });
  addEventListener('online', () => (me || LOOK) && listen());

  new ResizeObserver(() => { const p = phone(); if (p !== app.wasPhone) { app.wasPhone = p; if (!store.get('view')) view_ = p ? 'list' : 'grid'; draw(); } }).observe(app);
  if (location.hash && !placeOf(location.hash)) history.replaceState(null, '', location.pathname); // that part is for our app
  faces(); route(); if (me || LOOK) listen(); // the name is asked for when somebody comes to the folders
})();
