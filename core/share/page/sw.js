/* Films, pictures and downloads ask for their content themselves, not through the page. This worker gets it a
   piece at a time: over the page's direct line (direct.js), and through the relay only while there is none. */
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
  let piece = await direct(page, path, from, to) || await usual(r, from, to);
  const total = piece.status === 206 && +/\/(\d+)$/.exec(piece.headers.get('Content-Range'))?.[1]; if (!total) { piece.stop(); return fetch(r); }
  const end = Math.min(to, total - 1), h = new Headers(piece.headers); let at = from;
  h.set('Content-Length', end - from + 1); if (m) h.set('Content-Range', `bytes ${from}-${end}/${total}`); else h.delete('Content-Range');
  return new Response(new ReadableStream({
    async pull(c) {
      for (;;) {
        const b = await piece.next(); if (b) { at += b.length; return c.enqueue(b); }
        if (at > end) return c.close();
        piece = await direct(page, path, at, end); if (piece?.status !== 206) { piece?.stop(); piece = await usual(r, at, end); }
      }
    },
    cancel() { piece.stop(); },
  }, { highWaterMark: 0 }), { status: m ? 206 : 200, headers: h });
};

/* direct asks the page for a part of a file. There is nothing if it has no direct line. */
const direct = async (page, path, from, to) => page && await clients.get(page.id) ? new Promise(ok => {
  const { port1: port, port2 } = new MessageChannel(), had = []; let wake = () => {}, over = false;
  const stop = () => { over = true; port.postMessage('stop'); wake(); }, late = setTimeout(() => { stop(); ok(null); }, 4000);
  const next = async () => {
    for (const end = Date.now() + 10000; !had.length && !over;) { if (Date.now() >= end) stop(); else await new Promise(f => { wake = f; setTimeout(f, end - Date.now()); }); }
    return had.shift();
  };
  port.onmessage = ({ data: d }) => {
    if (d.status) { clearTimeout(late); ok({ status: d.status, headers: new Headers(d.headers), next, stop }); }
    else if (d instanceof Uint8Array) had.push(d); else { over = true; clearTimeout(late); ok(null); }
    wake();
  };
  page.postMessage({ path, from, to }, [port2]);
}) : null;

/* usual gets it through the relay. */
const usual = async (r, from, to) => {
  const x = await fetch(r.url, { headers: { Range: `bytes=${from}-${Math.min(to, from + PIECE - 1)}` }, cache: 'no-store' }); if (x.status !== 206) throw new Error('it is not there, or another one by now');
  const g = x.body.getReader(); return { status: 206, headers: x.headers, next: async () => (await g.read()).value, stop: () => g.cancel().catch(() => {}) };
};
