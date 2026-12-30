/* The direct line: this browser and the box speak to each other without the relay in between. The relay only
   carries the two short texts with which they find each other. core/direct/talk.go is the other end.
   Whatever cannot go over the line goes through the relay, and the line is tried again. */
window.DirectLine = (base, lookup, who, tell) => {
  'use strict';
  const LAST = 2 ** 31, MESSAGE = 60 << 10, WORKER = navigator.serviceWorker, all = new Map();
  let pc = null, ch = null, on = false, next = 0, bad = 0, again = 0, rate = 5e5, pinged = 0, hopes = [], low = [], hopeless = !WORKER, soonest = true, until = 0, tried = 0;
  const newID = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, '0')).join('');
  const wake = some => some.splice(0).forEach(f => f());

  const set = yes => {
    if (on === yes) return; on = yes; wake(hopes); wake(low);
    if (!yes) for (const x of [...all.values()]) x.fail(); // it comes the usual way
    tell();
  };
  const shut = my => {
    if (pc !== my) return; pc = ch = null; set(false); wake(hopes); my.close();
    clearTimeout(again); again = setTimeout(open, [300, 4000, 30000, 120000][Math.min(3, bad++)]);
  };
  const within = (ms, p) => Promise.race([p, new Promise(ok => setTimeout(ok, ms))].filter(Boolean)); // or just so long

  /* found waits until the browser knows where it can be reached, but not for its slowest question. */
  const found = my => new Promise(ok => {
    let t = setTimeout(ok, 1500);
    my.onicegatheringstatechange = () => my.iceGatheringState === 'complete' && ok();
    my.onicecandidate = e => { if (/ typ srflx /.test(e.candidate?.candidate)) { clearTimeout(t); t = setTimeout(ok, 150); } };
  });
  const make = certificate => {
    const my = new RTCPeerConnection({ iceServers: [{ urls: lookup.map(s => 'stun:' + s) }], bundlePolicy: 'max-bundle', ...(certificate && { certificates: [certificate] }) });
    my.ch = my.createDataChannel('piccolo', { negotiated: true, id: 0 }); my.ch.binaryType = 'arraybuffer';
    my.opened = new Promise(ok => my.ch.onopen = () => ok(my)); return my;
  };
  /* say tells the box where we are, and gets where it is. */
  const say = async (my, id, part = '') => {
    const c = new AbortController(), t = setTimeout(() => c.abort(), 10000); my.told = my.localDescription.sdp;
    try { const r = await fetch(`${base}v1/direct/${id}${part}`, { method: 'PUT', headers: who(), body: my.told, signal: c.signal }); if (!r.ok) throw r; return (await r.json()).answer; } finally { clearTimeout(t); }
  };
  const meet = async (my, id, part) => {
    const ready = found(my); await my.setLocalDescription(await my.createOffer()); await ready;
    const sdp = await say(my, id, part); await my.setRemoteDescription({ type: 'answer', sdp }); return sdp;
  };
  /* Some networks give every conversation another port, so nobody can tell the box ours. Then it opens some thousand
     ports for our address, and we come with many lines at once, until one has a port that is open. If the box has not
     heard of it, that was no try. */
  const withMany = async (first, id) => {
    const certificate = await RTCPeerConnection.generateCertificate({ name: 'ECDSA', namedCurve: 'P-256' });
    for (let round = 0, tries = 0; tries < 3 && round < 6 && pc === first; round++) {
      const lines = []; let over = false, known = false;
      const some = Promise.any(Array.from({ length: 24 }, async (_, i) => {
        await within(25 * i); if (over) throw 0; // all in one moment is too much for Safari
        const l = make(certificate); lines.push(l); await meet(l, `${id}-${24 * round + i}`, '?box=opens'); known = true; return l.opened;
      }));
      const won = await within(4000, Promise.race([first.opened, some])).catch(() => {}); over = true;
      for (const l of lines) if (l !== won) l.close();
      if (won) return won;
      if (known) tries++, tried = Date.now(); else await within(2000);
    }
  };
  /* use takes a line that has opened. */
  const use = my => {
    const c = my.ch; let away = 0; pc = my; ch = c;
    c.bufferedAmountLowThreshold = 256 << 10; c.onbufferedamountlow = () => wake(low); c.onmessage = e => heard(e.data); c.onclose = c.onerror = () => shut(my);
    my.oniceconnectionstatechange = () => {
      const s = my.iceConnectionState; clearTimeout(away); if (pc !== my) return;
      if (s === 'failed' || s === 'closed') shut(my);
      else if (s === 'disconnected') { set(false); away = setTimeout(() => shut(my), 2500); } // perhaps it is another network now
      else set(true);
    };
    if (c.readyState !== 'open') return shut(my);
    c.send('{"only":true}'); // so the box can forget what else we have tried
    soonest = true; set(true); setTimeout(() => { if (pc === my) bad = 0; }, 20000);
  };
  const open = async () => {
    clearTimeout(again); if (pc || !lookup?.length || !window.RTCPeerConnection) return;
    let my, won; const id = newID(); until = soonest ? Date.now() + 4000 : 0; soonest = false;
    try {
      my = pc = make(); const sdp = await meet(my, id); if (pc !== my) return my.close();
      let t = 0; const later = () => { clearTimeout(t); if (!ch && my.localDescription.sdp !== my.told) t = setTimeout(() => pc === my && say(my, id).catch(() => {}), 100); };
      my.onicecandidate = later; later();
      won = await within(2000, my.opened);
      if (!won && Date.now() - tried > 6e5 && pc === my && / typ srflx /.test(my.told) && !/^a=piccolo:(changes|usual)/m.test(sdp)) won = await withMany(my, id);
      won ||= await within(10000, my.opened);
    } catch { }
    if (pc !== my) return my?.close(), won?.close();
    if (!won) return my ? shut(my) : void (pc = null);
    if (won !== my) { my.close(); tried = 0; } // that helps here, so also the next time
    use(won);
  };

  const heard = d => {
    if (typeof d === 'string') { const a = JSON.parse(d), x = all.get(a.i); if (x) a.e ? x.fail() : x.head(a.s, a.h); return; }
    const n = new DataView(d).getUint32(0), last = n >= LAST, x = all.get(last ? n - LAST : n); if (!x) return;
    if (d.byteLength > 4) x.part(new Uint8Array(d, 4)); if (last) x.end();
  };
  const bring = async (i, b) => {
    for (let at = 0; at < b.byteLength; at += MESSAGE) {
      while (ch && ch.bufferedAmount > 1 << 20) await new Promise(ok => low.push(ok));
      if (!ch || !all.has(i)) return;
      const m = new Uint8Array(4 + Math.min(MESSAGE, b.byteLength - at)); new DataView(m.buffer).setUint32(0, i); m.set(new Uint8Array(b, at, m.length - 4), 4); ch.send(m);
    }
  };
  /* go asks the box, like fetch. head and part get the answer while it comes. */
  const go = (path, { method = 'GET', headers = {}, body, signal, head, part } = {}) => new Promise((ok, no) => {
    if (!on || signal?.aborted) return no(new DOMException('', 'AbortError'));
    const i = next = next % (LAST - 2) + 1, parts = []; let r = null;
    const over = () => { all.delete(i); signal?.removeEventListener('abort', stop); };
    const stop = () => { over(); if (ch?.readyState === 'open') ch.send(JSON.stringify({ i, x: true })); no(new DOMException('', 'AbortError')); };
    all.set(i, {
      head(status, h) { r = { status, ok: status >= 200 && status < 300, headers: h, json: async () => JSON.parse(await new Blob(parts).text()) }; head?.(r); },
      part(b) { part ? part(b) : parts.push(b); },
      end() { over(); ok(r); },
      fail() { over(); no(new Error('the direct line broke')); },
    });
    signal?.addEventListener('abort', stop);
    try { ch.send(JSON.stringify({ i, m: method, p: path, h: headers, n: body?.byteLength || 0 })); if (body) bring(i, body).catch(() => {}); } catch (e) { over(); no(e); }
  });

  /* sw.js asks here for films, pictures and downloads, a piece at a time: about what the line carries in a second,
     so that a jump in a film does not wait for what nobody wants any more. */
  const serve = async ({ path, from, to }, port) => {
    if (!on && !/\/[ts]\.jpg/.test(path)) await soon(2500);
    if (!on) return port.postMessage({ no: true });
    const c = new AbortController(), size = Math.min(4 << 20, Math.max(256 << 10, rate)), t = performance.now(); let n = 0;
    port.onmessage = () => c.abort();
    if (Date.now() - pinged > 15000) { pinged = Date.now(); WORKER.controller?.postMessage('stay awake'); }
    try {
      await go(path, { headers: { Range: `bytes=${from}-${Math.min(to, from + Math.floor(size) - 1)}` }, signal: c.signal, head: r => port.postMessage({ status: r.status, headers: r.headers }), part: b => { n += b.length; port.postMessage(b, [b.buffer]); } });
      port.postMessage({ end: true }); if (n > 1e5) rate = .5 * rate + .5 * n / (performance.now() - t) * 1000;
    } catch { port.postMessage({ no: true }); }
  };
  /* soon waits a moment for a line that is about to open, and for the worker. Where the first try did not work,
     nobody waits for the next one, and nobody waits at all where films cannot use the line. */
  const soon = async ms => {
    if (hopeless && !WORKER?.controller) return;
    const end = Date.now() + ms, left = to => new Promise(ok => { hopes.push(ok); setTimeout(ok, to - Date.now()); });
    for (;;) {
      const to = on ? hopeless || WORKER.controller ? 0 : end : Math.min(end, until); if (Date.now() >= to) break;
      await left(to);
    }
    if (on && !WORKER?.controller) hopeless = true; // the browser does not want it, so nobody waits for it again
  };
  /* ready says whether there is a line, and waits so long for one. */
  const ready = async ms => { for (const end = window.RTCPeerConnection ? Date.now() + ms : 0; !on && Date.now() < end;) await new Promise(ok => { hopes.push(ok); setTimeout(ok, end - Date.now()); }); return on; };
  if (lookup?.length && WORKER) {
    WORKER.register(base + 'sw.js', { scope: base.slice(0, -1) }).catch(() => hopeless = true);
    WORKER.oncontrollerchange = () => wake(hopes); WORKER.onmessage = e => serve(e.data, e.ports[0]);
  }
  const retry = () => { if (!pc) { bad = 0; open(); } };
  addEventListener('online', () => { tried = 0; retry(); }); document.addEventListener('visibilitychange', () => document.hidden || retry());
  addEventListener('pagehide', () => pc?.close()); addEventListener('pageshow', e => { if (e.persisted && pc) shut(pc); });
  open();
  /* alone: here is no worker, and there will be none. Then the page brings films itself (pieces.js). */
  return { go, soon, ready, again: retry, get on() { return on; }, get worker() { return on && !!WORKER?.controller; }, get alone() { return !!lookup?.length && hopeless && !WORKER?.controller; } };
};
