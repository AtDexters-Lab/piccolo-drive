/* Films, pictures and downloads ask for their content themselves, not through the page. This worker gets it a
   piece at a time: over the page's direct line, or through the relay. The page says which (way in direct.js). */
'use strict';
const HOME = location.pathname.replace(/sw\.js$/, ''), PIECE = 1 << 20;
addEventListener('install', () => skipWaiting());
addEventListener('activate', e => e.waitUntil(clients.claim()));
addEventListener('message', () => {}); // while it is needed, the page says so
addEventListener('fetch', e => {
  const r = e.request, u = new URL(r.url), what = u.pathname.slice(HOME.length);
  if (r.method !== 'GET' || u.origin !== location.origin || !u.pathname.startsWith(HOME) || !/^(f|look)\//.test(what) || u.searchParams.has('usual')) return;
  e.respondWith(answer(e, what + u.search).catch(() => fetch(r)));
});

const answer = async (e, path) => {
  const r = e.request, m = /^bytes=(\d+)-(\d*)$/.exec(r.headers.get('range') || ''), from = m ? +m[1] : 0, to = m?.[2] ? +m[2] : Infinity;
  const page = e.clientId && await clients.get(e.clientId) || (await clients.matchAll({ type: 'window' }))[0];
  let total = 0; const some = async (from, to) => { // nobody knows yet how big a picture is, so at first the relay brings only a little of it
    const most = total || r.destination !== 'image' ? PIECE : PIECE / 16, d = await direct(page, path, from, to, most);
    return d?.status ? d : usual(page, r, from, Math.min(to, from + most - 1), d);
  };
  let piece = await some(from, to);
  total = piece.status === 206 && +/\/(\d+)$/.exec(piece.headers.get('Content-Range'))?.[1]; if (!total) { piece.stop(); return fetch(r); }
  const end = Math.min(to, total - 1), h = new Headers(piece.headers); let at = from;
  h.set('Content-Length', end - from + 1); if (m) h.set('Content-Range', `bytes ${from}-${end}/${total}`); else h.delete('Content-Range');
  return new Response(new ReadableStream({
    async pull(c) {
      for (;;) {
        const b = await piece.next(); if (b) { at += b.length; return c.enqueue(b); }
        if (at > end) return c.close();
        piece = await some(at, end); if (piece.status !== 206) { piece.stop(); piece = await usual(page, r, at, Math.min(end, at + PIECE - 1)); }
      }
    },
    cancel() { piece.stop(); },
  }, { highWaterMark: 0 }), { status: m ? 206 : 200, headers: h });
};

/* direct asks the page for a part of a file. If that is to come through the relay, no says who asks, and n how much of it
   the page has counted already. */
const direct = async (page, path, from, to, most) => page && await clients.get(page.id) ? new Promise(ok => {
  const { port1: port, port2 } = new MessageChannel(), had = []; let wake = () => {}, over = false;
  const stop = () => { over = true; port.postMessage('stop'); wake(); }, late = setTimeout(() => { stop(); ok(null); }, 4000);
  const next = async () => {
    for (const end = Date.now() + 10000; !had.length && !over;) { if (Date.now() >= end) stop(); else await new Promise(f => { wake = f; setTimeout(f, end - Date.now()); }); }
    return had.shift();
  };
  port.onmessage = ({ data: d }) => {
    if (d.status) { clearTimeout(late); ok({ status: d.status, headers: new Headers(d.headers), next, stop }); }
    else if (d instanceof Uint8Array) had.push(d); else { over = true; clearTimeout(late); ok(d); }
    wake();
  };
  page.postMessage({ path, from, to, most }, [port2]);
}) : null;

/* usual gets it through the relay, and tells the page how much that is. */
const usual = async (page, r, from, to, said) => {
  let x; try { x = await fetch(r.url, { headers: { ...said?.no, Range: `bytes=${from}-${to}` }, cache: 'no-store' }); } finally { page?.postMessage({ spent: (x?.headers.get('Content-Length') || 0) - (said?.n || 0) }); }
  if (x.status !== 206) throw new Error('it is not there, or another one by now');
  const g = x.body.getReader(); return { status: 206, headers: x.headers, next: async () => (await g.read()).value, stop: () => g.cancel().catch(() => {}) };
};
