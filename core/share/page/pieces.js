/* Where a browser has no worker (sw.js), a film cannot ask for its content over the direct line. On an iPhone every
   browser inside another app is like that, Instagram's for instance. There the page brings the content itself and
   hands it to the player: something small as a whole, a longer film a piece at a time, cut from the file as it lies
   on the disk. Nobody can try all those browsers beforehand, so play also sees whether the film really runs. */
window.Pieces = line => {
  'use strict';
  const PART = 4 << 20, SMALL = 2e6, MOST = 20e6, AHEAD = 30, PATIENCE = 12000, MS = window.ManagedMediaSource || window.MediaSource;
  const fault = why => Object.assign(new Error(why), { why });
  const join = parts => { const b = new Uint8Array(parts.reduce((n, p) => n + p.length, 0)); let at = 0; for (const p of parts) { b.set(p, at); at += p.length; } return b; };

  /* get brings bytes from..to of a file, and goes on where it was when the line breaks. */
  const get = async (path, from, to, signal) => {
    const out = []; let at = from, total = Infinity, kind = '', tries = 0;
    while (at <= Math.min(to, total - 1)) {
      if (!await line.ready(PATIENCE) || ++tries > 8) throw fault('line');
      let good = false, status = 0; const was = at;
      await line.go(path, {
        signal, headers: { Range: `bytes=${at}-${Math.min(to, total - 1, at + PART - 1)}` },
        head: r => { const h = new Headers(r.headers); status = r.status; good = status === 206; if (good) { total = +h.get('Content-Range').split('/')[1]; kind = h.get('Content-Type') || ''; } },
        part: b => { if (good) { out.push(b); at += b.length; } },
      }).catch(e => { if (signal.aborted) throw e; return new Promise(ok => setTimeout(ok, 200)); });
      if (status && !good) throw fault('gone');
      if (at > was) tries = 0;
    }
    return { b: join(out), total, kind };
  };
  /* whole returns an address for something small. a is its beginning, if somebody has that already. */
  const whole = async (path, signal, most = MOST, a = null) => {
    a ||= await get(path, 0, PART - 1, signal); if (a.total > most) throw fault('big');
    const b = a.b.length < a.total && await get(path, a.b.length, a.total - 1, signal);
    return URL.createObjectURL(new Blob(b ? [a.b, b.b] : [a.b], { type: a.kind }));
  };

  /* ---------- Reading what a film says about itself (MP4 and QuickTime) ---------- */
  const name = (d, o) => String.fromCharCode(d.getUint8(o), d.getUint8(o + 1), d.getUint8(o + 2), d.getUint8(o + 3));
  const big = (d, o) => d.getUint32(o) * 2 ** 32 + d.getUint32(o + 4);
  const raw = d => new Uint8Array(d.buffer, d.byteOffset, d.byteLength);
  const inside = (d, from = 0) => {
    const all = {};
    for (let o = from; o + 8 <= d.byteLength;) {
      const n = d.getUint32(o) === 1 ? big(d, o + 8) : d.getUint32(o), h = d.getUint32(o) === 1 ? 16 : 8; if (n < h || o + n > d.byteLength) break;
      (all[name(d, o + 4)] ??= []).push(new DataView(d.buffer, d.byteOffset + o + h, n - h)); o += n;
    }
    return all;
  };
  const index = async (path, signal, first) => {
    const part = async (a, b) => b < first.b.length ? first.b.subarray(a, b + 1) : (await get(path, a, b, signal)).b;
    for (let at = 0; at + 16 <= first.total;) {
      const h = await part(at, at + 15), d = new DataView(h.buffer, h.byteOffset, 16), n = d.getUint32(0) === 1 ? big(d, 8) : d.getUint32(0); if (n < 8) break;
      if (name(d, 4) === 'moov') { if (n > 64e6) break; const b = await part(at + 8, at + n - 1); return new DataView(b.buffer, b.byteOffset, b.length); }
      at += n;
    }
    throw fault('kind');
  };
  /* aac says which kind of AAC it is. */
  const aac = d => {
    let o = 4; const next = () => { const t = d.getUint8(o++); while (d.getUint8(o++) & 128); return t; };
    next(); const f = d.getUint8(o + 2); o += 3 + (f & 128 ? 2 : 0); if (f & 64) o += d.getUint8(o) + 1; if (f & 32) o += 2;
    if (next() !== 4 || d.getUint8(o) !== 0x40) throw fault('kind'); o += 13; if (next() !== 5) throw fault('kind'); return d.getUint8(o) >> 3;
  };
  const track = (t, clock) => {
    const m = inside(t.mdia[0]), film = name(m.hdlr[0], 8) === 'vide', s = inside(inside(m.minf[0]).stbl[0]), scale = m.mdhd[0].getUint32(m.mdhd[0].getUint8(0) ? 20 : 12);
    const [[coding, [e]]] = Object.entries(inside(s.stsd[0], 8)), more = o => { const x = inside(e, o); return x.wave ? inside(x.wave[0]) : x; }; if (s.stsd[0].getUint32(4) !== 1) throw fault('kind');
    let codec, entry;
    if (film && coding === 'avc1') {
      const { avcC: [c], pasp } = more(78), b = new Uint8Array(78); b.set(raw(e).subarray(24, 28), 24); b[7] = b[29] = b[33] = b[41] = 1; b[29] = b[33] = 72; b[75] = 24; b[76] = b[77] = 255;
      codec = 'avc1.' + [1, 2, 3].map(i => c.getUint8(i).toString(16).padStart(2, '0')).join(''); entry = box('avc1', b, box('avcC', raw(c)), pasp ? box('pasp', raw(pasp[0])) : []);
    } else if (!film && coding === 'mp4a') {
      const { esds: [c] } = more(28 + [0, 16][e.getUint16(8)]), b = new Uint8Array(28); b[7] = 1; b[17] = e.getUint16(16); b[19] = 16; b.set(raw(e).subarray(24, 28), 24);
      codec = 'mp4a.40.' + aac(c); entry = box('mp4a', b, box('esds', raw(c)));
    } else throw fault('kind');

    const z = s.stsz[0], n = z.getUint32(8), same = z.getUint32(4), size = i => same || z.getUint32(12 + 4 * i), off = new Float64Array(n), dts = new Float64Array(n + 1), late = new Int32Array(n);
    const runs = (d, f) => { for (let k = 0, i = 0; k < d.getUint32(4); k++) for (let c = d.getUint32(8 + 8 * k); c && i < n; c--) f(i++, d.getInt32(12 + 8 * k)); };
    runs(s.stts[0], (i, x) => { dts[i + 1] = dts[i] + x; }); if (s.ctts) runs(s.ctts[0], (i, x) => { late[i] = x; });
    const c = (s.stco || s.co64)[0], g = s.stsc[0];
    for (let k = 0, i = 0, r = 0; k < c.getUint32(4) && i < n; k++) {
      while (r + 1 < g.getUint32(4) && g.getUint32(8 + 12 * (r + 1)) <= k + 1) r++;
      for (let o = s.stco ? c.getUint32(8 + 4 * k) : big(c, 8 + 8 * k), j = g.getUint32(12 + 12 * r); j && i < n; j--) { off[i] = o; o += size(i++); }
    }
    /* What is before the beginning is only there to begin with, and shows up nowhere. */
    let shift = 0, cuts = 0; const l = t.edts && inside(t.edts[0]).elst?.[0];
    if (l) for (let k = 0, v = l.getUint8(0), o = 8; k < l.getUint32(4); k++, o += v ? 20 : 12) {
      const at = v ? l.getInt32(o + 8) * 2 ** 32 + l.getUint32(o + 12) : l.getInt32(o + 4);
      if (at < 0) shift -= Math.round((v ? big(l, o) : l.getUint32(o)) / clock * scale); else if (cuts++) throw fault('kind'); else shift += at;
    }
    const k = t.tkhd[0], place = raw(k).subarray(k.getUint8(0) ? 52 : 40), x = { film, scale, entry, place, size, off, dts, late, shift, n, type: `${film ? 'video' : 'audio'}/mp4; codecs="${codec}"`, keys: s.stss && Array.from({ length: s.stss[0].getUint32(4) }, (_, i) => s.stss[0].getUint32(8 + 4 * i) - 1) };
    x.time = i => (dts[i] + (late[i] || 0) - shift) / scale; x.end = (dts[n] - (film ? 0 : shift)) / scale;
    if (!n || film && x.time(0) < 0) throw fault('kind'); return x;
  };

  /* ---------- Cutting it ---------- */
  const n4 = (...v) => { const b = new Uint8Array(4 * v.length), d = new DataView(b.buffer); v.forEach((x, i) => d.setInt32(4 * i, x)); return b; };
  const text = s => Uint8Array.from(s, c => c.charCodeAt(0));
  const box = (what, ...parts) => { const b = join(parts); return join([n4(b.length + 8), text(what), b]); };
  /* start is what the player gets first: a film with nothing in it yet. */
  const start = t => join([box('ftyp', text('iso5'), n4(512), text('iso5iso6mp41')), box('moov',
    box('mvhd', n4(0, 0, 0, 1000, 0, 0x10000, 0x1000000, 0, 0, 0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000, 0, 0, 0, 0, 0, 0, 2)),
    box('trak', box('tkhd', n4(3, 0, 0, 1, 0, 0, 0, 0, 0, t.film ? 0 : 0x1000000), t.place),
      box('mdia', box('mdhd', n4(0, 0, 0, t.scale, 0, 0x55c40000)), box('hdlr', n4(0, 0), text(t.film ? 'vide' : 'soun'), n4(0, 0, 0), [0]),
        box('minf', t.film ? box('vmhd', n4(1, 0, 0)) : box('smhd', n4(0, 0)), box('dinf', box('dref', n4(0, 1), box('url ', n4(1)))),
          box('stbl', box('stsd', n4(0, 1), t.entry), box('stts', n4(0, 0)), box('stsc', n4(0, 0)), box('stsz', n4(0, 0, 0)), box('stco', n4(0, 0)))))),
    box('mvex', box('trex', n4(0, 1, 1, 0, 0, 0))))]);
  /* piece is what a..b of a track look like for the player. have is a part of the file, from the byte lo on. */
  const piece = (t, a, b, number, { have, lo }) => {
    const rows = new Uint8Array(16 * (b - a)), time = t.dts[a] - (t.film ? 0 : t.shift), parts = [];
    for (let i = a; i < b; i++) {
      rows.set(n4(t.dts[i + 1] - t.dts[i], t.size(i), !t.keys || t.key.has(i) ? 0x2000000 : 0x1010000, t.film ? t.late[i] - t.shift : 0), 16 * (i - a));
      parts.push(have.subarray(t.off[i] - lo, t.off[i] - lo + t.size(i)));
    }
    const head = at => box('moof', box('mfhd', n4(0, number)), box('traf', box('tfhd', n4(0x20000, 1)), box('tfdt', n4(0x1000000, Math.floor(time / 2 ** 32), time)), box('trun', n4(0x1000f01, b - a, at), rows)));
    return join([head(head(0).length + 8), box('mdat', ...parts)]);
  };
  /* film reads the index, and says what the pieces are: a second or more, and each begins with a whole picture. */
  const film = async (path, signal, first) => {
    const all = inside(await index(path, signal, first)), clock = all.mvhd[0].getUint32(all.mvhd[0].getUint8(0) ? 20 : 12), one = {};
    for (const x of all.trak) { const t = inside(x), what = name(inside(t.mdia[0]).hdlr[0], 8); if (/vide|soun/.test(what)) one[what] ||= track(t, clock); }
    const v = one.vide, tracks = [v, one.soun].filter(Boolean), at = []; if (!v) throw fault('kind');
    for (const t of tracks) t.key = new Set(t.keys);
    for (const k of v.keys || v.off.keys()) if (!at.length || v.time(k) >= v.time(at.at(-1)) + 1) at.push(k);
    const after = (t, s) => { let a = 0, b = t.n; while (a < b) { const m = (a + b) >> 1; if (t.time(m) < s - 1e-6) a = m + 1; else b = m; } return a; };
    const pieces = at.map((a, i) => ({ t: v.time(a), of: tracks.map(t => t.film ? [a, at[i + 1] ?? v.n] : [after(t, i ? v.time(a) : 0), i + 1 < at.length ? after(t, v.time(at[i + 1])) : t.n]) }));
    /* bring gets one of them, for each track. Pictures and sound lie side by side in the file, or else each comes by itself. */
    const bring = async (i, signal) => {
      const of = pieces[i].of.map(([a, b], j) => { let lo = Infinity, hi = 0, sum = 0; for (let k = a; k < b; k++) { lo = Math.min(lo, tracks[j].off[k]); hi = Math.max(hi, tracks[j].off[k] + tracks[j].size(k)); sum += tracks[j].size(k); } return { a, b, lo, hi, sum }; }), some = of.filter(x => x.b > x.a);
      const lo = Math.min(...some.map(x => x.lo)), hi = Math.max(...some.map(x => x.hi)), load = (lo, hi) => get(path, lo, hi - 1, signal).then(r => ({ have: r.b, lo }));
      const both = hi - lo < 2 * some.reduce((n, x) => n + x.sum, 0) + 1e6 && load(lo, hi);
      return Promise.all(of.map(async (x, j) => x.b > x.a ? piece(tracks[j], x.a, x.b, i + 1, await (both || load(x.lo, x.hi))) : null));
    };
    return { tracks, pieces, bring, long: Math.max(...tracks.map(t => t.end)) };
  };

  /* ---------- Playing it ---------- */
  const add = (b, data) => new Promise((ok, no) => { b.onupdateend = ok; b.onerror = () => no(fault('refused')); b.appendBuffer(data); });
  const drop = (b, from, to) => from < to && new Promise(ok => { b.onupdateend = ok; b.remove(from, to); });
  /* feed gives the player what comes next, from where somebody watches. The player may forget anything at any time. */
  const feed = async (media, f, signal, ready) => {
    const ms = new MS(), way = new Map(), url = URL.createObjectURL(ms); let wake = () => {}, jump = () => {};
    const stop = i => { way.get(i).c.abort(); way.delete(i); }, on = (o, e, f) => o.addEventListener(e, f, { signal });
    const have = t => { const b = media.buffered; for (let i = 0; i < b.length; i++) if (t >= b.start(i) - .1 && t < b.end(i)) return b.end(i); return t; };
    const behind = t => { const b = media.buffered; for (let i = 0; i < b.length; i++) if (b.start(i) > t && b.start(i) < t + 1.5) return b.start(i) + .01; };
    const want = i => { // while somebody waits, only what they wait for
      for (const k of [...way.keys()]) if (k < i || k > i + 2) stop(k);
      for (let k = i; k <= i + (media.readyState < 3 ? 0 : 2) && f.pieces[k]?.t <= media.currentTime + AHEAD; k++) if (!way.has(k)) { const c = new AbortController(), p = f.bring(k, c.signal); p.catch(() => {}); way.set(k, { c, p }); }
      return way.get(i)?.p;
    };
    signal.addEventListener('abort', () => { for (const i of [...way.keys()]) stop(i); URL.revokeObjectURL(url); wake(); });
    on(media, 'seeking', () => { jump(); wake(); }); on(media, 'timeupdate', () => wake()); on(ms, 'startstreaming', () => wake());
    const open = new Promise(ok => on(ms, 'sourceopen', ok));
    media.disableRemotePlayback = true; media.src = url; want(0); ready(t => ms.readyState === 'closed' || have(t) - t > 1 || have(t) > f.long - .3); await open;
    const to = f.tracks.map(t => ms.addSourceBuffer(t.type)); ms.duration = f.long; await Promise.all(to.map((b, i) => add(b, start(f.tracks[i]))));
    for (let last = -1, was = -1; !signal.aborted;) {
      const t = media.currentTime, end = have(t); let i = f.pieces.findLastIndex(p => p.t <= end + .05); if (i < 0) i = 0;
      // What we gave it last ends here, or it has a hole here, as when the sound begins later: next is what comes behind it.
      const hole = i <= last && Math.abs(end - was) < .05; if (hole && end - t < .3 && behind(end)) { media.currentTime = behind(end); continue; }
      if (hole || i === last && end > t) i = last + 1;
      if (i >= f.pieces.length || f.pieces[i].t > t + AHEAD || ms.streaming === false && end - t > 5) {
        if (i >= f.pieces.length && ms.readyState === 'open') ms.endOfStream();
        await new Promise(ok => { wake = ok; setTimeout(ok, 1000); }); continue;
      }
      const data = await Promise.race([want(i), new Promise(ok => { jump = ok; })]); if (!data || signal.aborted) continue;
      const no = (await Promise.allSettled(data.map((d, k) => d && add(to[k], d)))).find(r => r.reason)?.reason;
      if (no) { // it has room only for so much: for what is watched now
        if (no.name !== 'QuotaExceededError') throw no;
        for (const b of to) { await drop(b, 0, t - 5); await drop(b, end + .1, f.long); } await new Promise(ok => setTimeout(ok, 1000)); continue;
      }
      last = i; was = end; way.delete(i);
    }
  };

  /* play lets a player play a file. It ends with an error as soon as that does not work: no line, a kind of film that
     we cannot cut, a browser that is too old or refuses it, or time that stands still although everything is there.
     set is called when the player has something to play, told when it does. */
  const play = (media, path, film_, signal, set, told) => new Promise((ok, no) => {
    const mine = new AbortController(), bad = e => { mine.abort(); no(e); }; let there = () => true, at = -1, still = 0, idle = 0, ran = 0;
    signal.addEventListener('abort', () => { mine.abort(); ok(); }); media.addEventListener('error', () => bad(fault('refused')), { signal: mine.signal });
    const watch = setInterval(() => {
      const t = media.currentTime; if (!media.src || media.paused && !media.seeking) { at = -1; return; }
      if (t > at && t < at + 2 && at >= 0 && ++ran === 3) told();
      if (t !== at || media.ended || document.hidden) { at = t; still = idle = 0; return; }
      still++; if (there(t)) idle++; if (idle === 5) { media.currentTime = t + .1; at = media.currentTime; } // that helps some players
      if (idle >= 16 || still >= 50) bad(fault('stuck'));
    }, 500);
    mine.signal.addEventListener('abort', () => clearInterval(watch));
    (async () => {
      const first = await get(path, 0, (1 << 18) - 1, mine.signal), { total } = first; let f = null;
      if (film_ && total > SMALL && MS) f = await film(path, mine.signal, first).catch(e => { if (mine.signal.aborted || e.why === 'line' || e.why === 'gone' || total > MOST) throw e.why ? e : fault('kind'); });
      if (f?.tracks.every(t => MS.isTypeSupported(t.type))) return feed(media, f, mine.signal, x => { there = x; set(); });
      if (total > MOST) throw fault(film_ && !MS ? 'old' : 'kind');
      const url = await whole(path, mine.signal, MOST, first); mine.signal.addEventListener('abort', () => URL.revokeObjectURL(url)); media.src = url; set();
    })().catch(bad);
  });

  return { play, whole };
};
