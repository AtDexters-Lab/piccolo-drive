/* All that a page shows, plays or saves comes through here, so that whoever adds something to it need not think about how
   it gets there. That is decided in one place, way() in direct.js: over the direct line, and through the relay only until
   there is one, or if none comes.
   Where the browser has our worker (sw.js), an ordinary address is enough, because the worker brings what is behind it
   by the same rule. Where there is none, as in every browser inside another app on an iPhone, or none yet, the page
   brings it itself. There strict says that the relay may do no more than bridge the time until the line is open. */
window.Loader = (base, lookup, who, tell, strict) => {
  'use strict';
  const PART = 4 << 20, BRIDGED = 1 << 20, FIRST = 64 << 10, MOST = 20e6, HELD = 60e6, SAVED = navigator.maxTouchPoints > 1 ? 100e6 : 250e6, PATIENCE = 8000, SAFARI = /^((?!chrom|android).)*safari/i.test(navigator.userAgent);
  const line = DirectLine(base, lookup, who, tell, strict && !!lookup?.length), own = src => !!lookup?.length && !line.worker && src.startsWith(base);
  const fault = why => Object.assign(new Error(why), { why }), rest = ms => new Promise(ok => setTimeout(ok, ms));
  const join = parts => { const b = new Uint8Array(parts.reduce((n, p) => n + p.length, 0)); let at = 0; for (const p of parts) { b.set(p, at); at += p.length; } return b; };

  /* get brings the bytes from..to of a file, if it has no more than most. When a way ends, it goes on from there by the
     next one. seen hears how far it is. */
  const get = async (path, from, to, signal, most = Infinity, seen) => {
    const out = []; let at = from, total = Infinity, kind = '', tries = 0;
    while (at <= Math.min(to, total - 1)) {
      const last = Math.min(to, total - 1), bit = last < Infinity ? BRIDGED : FIRST, n = Math.min(bit, last - at + 1), by = ++tries < 9 && await line.way(PATIENCE, n); if (!by) throw fault('line');
      let status = 0, good = false; const was = at, end = Math.min(last, at + (by === line.go ? PART : bit) - 1);
      await by(path, {
        signal, headers: { ...who(), Range: `bytes=${at}-${end}` }, counted: n,
        head: r => { const h = new Headers(r.headers); status = r.status; good = status === 206; if (good) { total = +h.get('Content-Range').split('/')[1]; kind = h.get('Content-Type') || ''; } },
        part: b => { if (good) { out.push(b); at += b.length; seen?.(at); } },
      }).catch(e => { if (signal?.aborted) throw e; return rest(tries < 2 ? 200 : 1000); });
      if (status && !good) throw fault('gone');
      if (total < Infinity && total > most) throw fault('big');
      if (at > was) tries = 0;
    }
    return { b: join(out), total, kind };
  };

  /* near gives use an address for what lies at src, for any element or style: at once, if the browser or our worker
     brings it, or if it is here already. If we cannot bring it, the browser tries, where the relay may. keep is for
     what is needed again later without asking. */
  const held = new Map(); let weight = 0;
  const near = (src, use, no = () => {}, keep = false) => {
    if (!own(src)) return use(src);
    const x = held.get(src) || { keep, there: get(src.slice(base.length), 0, Infinity, null, MOST).then(({ b, kind }) => { weight += x.n = b.length; return x.url = URL.createObjectURL(new Blob([b], { type: kind })); }).catch(e => { held.delete(src); throw e; }) };
    held.delete(src); held.set(src, x); // what was used last is the last to go
    for (const [k, o] of held) { if (weight <= HELD) break; if (o.url && o !== x && !o.keep) { held.delete(k); weight -= o.n; URL.revokeObjectURL(o.url); } }
    if (x.url) use(x.url); else x.there.then(use, e => strict ? no(e) : use(src));
  };
  /* picture lets an image show what lies at src, a lazy one when somebody gets to see it. no hears why it cannot. */
  const eyes = window.IntersectionObserver && new IntersectionObserver(all => { for (const { isIntersecting, target } of all) if (isIntersecting) { eyes.unobserve(target); target.bring(); } });
  const picture = (img, src, lazy, no) => {
    img.onerror = () => no?.('broken'); img.bring = () => near(src, url => img.src = url, e => no?.(e.why));
    if (lazy) img.loading = 'lazy';
    if (lazy && eyes && own(src) && !held.get(src)?.url) eyes.observe(img); else img.bring();
  };
  /* bytes brings what is in a small file. */
  const bytes = async (src, signal) => (await get(src.slice(base.length), 0, Infinity, signal, MOST)).b;

  /* play lets a player play a film or a sound. set is called when it has something to play, and told when it does, where
     the page brings it itself. It ends with a fault as soon as that does not work: "not" says that the browser does
     not play this file, the others are in pieces.js, and then usual is another try with an ordinary address. */
  const pieces = Pieces({ get, fault, join, MOST });
  const play = async (media, src, { film, usual, signal, set, told }) => {
    if (lookup?.length && src.startsWith(base)) await line.hands(2500);
    if (signal.aborted) return;
    if (!usual && own(src)) return pieces.play(media, src.slice(base.length), film, signal, set, told);
    return new Promise((ok, no) => {
      const mine = new AbortController(); let kept = 0; signal.addEventListener('abort', () => { mine.abort(); ok(); });
      media.addEventListener('error', async () => {
        const at = media.currentTime || kept; if (media.error?.code === 4 && !at) { mine.abort(); return no(fault('not')); }
        kept = at; await rest(1500); if (mine.signal.aborted) return; // the line broke: go on from there
        media.src = src; media.currentTime = kept; media.play().catch(() => {});
      }, { signal: mine.signal });
      media.src = src; set();
    });
  };

  /* save puts a file into the downloads. Our worker hears of that only if the browser goes there, and in Safari not even
     then. So there the page collects the file first, if there is a line and the file is not too big for the memory.
     told hears how much of it is here, from 0 to 1. Without a line the browser does it all by itself, because our worker
     would lose the file as soon as the relay is away for a moment. */
  const save = async (src, name, size, signal, told) => {
    await line.soon(); if (line.on && line.worker && !SAFARI) return void (location.href = src);
    const a = document.createElement('a'), all = []; a.href = src + '&usual=1'; a.download = name;
    if (line.on && src.startsWith(base) && size <= SAVED) {
      told(0); for (let at = 0; at < size; at += PART) all.push(new Blob([(await get(src.slice(base.length), at, at + PART - 1, signal, Infinity, n => told(n / size))).b]));
      a.href = URL.createObjectURL(new Blob(all, { type: 'application/octet-stream' })); setTimeout(() => URL.revokeObjectURL(a.href), 60000);
    }
    document.body.append(a); a.click(); a.remove();
  };

  return { near, picture, bytes, play, save, go: line.go, again: line.again, get on() { return line.on; }, get worker() { return line.worker; } };
};
