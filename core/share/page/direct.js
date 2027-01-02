/* The direct line: this browser and the box speak to each other without the relay in between. The relay only
   carries the two short texts with which they find each other. core/direct/talk.go is the other end.
   A page does not use this itself: load.js brings all that it shows. */
window.DirectLine = (base, lookup, who, tell, strict) => {
  'use strict';
  const LAST = 2 ** 31, MESSAGE = 60 << 10, BRIDGE = 2e6, WORKER = navigator.serviceWorker, all = new Map();
  let pc = null, ch = null, on = false, next = 0, bad = 0, again = 0, rate = 5e5, pinged = 0, hopes = [], low = [], hopeless = !WORKER, soonest = true, until = 0, tried = 0, spent = 0;
  const newID = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, '0')).join('');
  const wake = some => some.splice(0).forEach(f => f());

  const set = yes => {
    if (on === yes) return; on = yes; wake(hopes); wake(low);
    if (!yes) { until = Date.now() + 4000; for (const x of [...all.values()]) x.fail(); } // mostly it is back in a second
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

  /* usual asks for the same through the relay. So much of it way has counted already. */
  const usual = async (path, { headers, signal, head, part, counted }) => {
    let r; try { r = await fetch(base + path, { headers, signal, cache: 'no-store' }); } finally { count((r?.headers.get('Content-Length') || 0) - counted); }
    head(r); for (const g = r.body?.getReader(); g;) { const { value, done } = await g.read(); if (done) return; part(value); }
  };

  /* way is the one rule for how the next bytes of a file come: by go, by usual, or not at all (null). On the relay every
     byte costs money, on the line none does. But nobody knows how long the line will take, or whether it comes. So
     until then the relay brings what is asked for, BRIDGE bytes on one visit. After that we wait for the line as long as
     moment says, and then the relay goes on. Where there is no worker it may stop at strict bytes: then only the line
     can bring more, and we wait for it for ms. n is how much somebody is about to ask for. It counts at once, because
     many things can be asked for in the same moment. */
  const way = async (ms, n) => {
    const most = !WORKER?.controller && strict || Infinity, soon = moment(), late = window.RTCPeerConnection ? Date.now() + ms : 0;
    const end = () => spent + n > most ? late : spent + n > BRIDGE ? soon : 0;
    while (!on && Date.now() < end()) await nap(end()); // nobody else gets in between this and the count
    if (on) return go; if (spent + n > most) return null; spent += n; return usual;
  };
  const count = n => { spent += n; if (n < 0) wake(hopes); };
  const nap = end => new Promise(ok => { hopes.push(ok); setTimeout(ok, end - Date.now()); }); // until something has changed
  /* moment is how long to wait for a line that is about to open, or that has just broken. Where the first try did not
     work, nobody waits for the next. */
  const moment = () => Math.min(Date.now() + 2500, until);
  const soon = async () => { for (const end = moment(); !on && Date.now() < end;) await nap(end); };
  /* hands waits until it is clear who brings films: our worker, or the page if there is none. */
  const hands = async ms => {
    for (const end = Date.now() + ms; !hopeless && !WORKER.controller && Date.now() < end;) await nap(end);
    hopeless = !WORKER?.controller; // the browser does not want it, so nobody waits for it again
  };

  /* sw.js asks here for films, pictures and downloads, a piece at a time: about what the line carries in a second,
     so that a jump in a film does not wait for what nobody wants any more. What comes through the relay it gets itself,
     most bytes at a time. n of them have been counted here. (An older worker knows nothing of that.) */
  const serve = async ({ path, from, to, most = 0 }, port) => {
    if (Date.now() - pinged > 15000) { pinged = Date.now(); WORKER.controller?.postMessage('stay awake'); }
    const n = Math.min(most, to - from + 1); if (await way(0, n) !== go) return port.postMessage({ no: who(), n });
    const c = new AbortController(), size = Math.min(4 << 20, Math.max(256 << 10, rate)), t = performance.now(); let got = 0;
    port.onmessage = () => c.abort();
    try {
      await go(path, { headers: { ...who(), Range: `bytes=${from}-${Math.min(to, from + Math.floor(size) - 1)}` }, signal: c.signal, head: r => port.postMessage({ status: r.status, headers: r.headers }), part: b => { got += b.length; port.postMessage(b, [b.buffer]); } });
      port.postMessage({ end: true }); if (got > 1e5) rate = .5 * rate + .5 * got / (performance.now() - t) * 1000;
    } catch { port.postMessage({ no: who() }); }
  };
  if (WORKER) {
    if (lookup?.length) WORKER.register(base + 'sw.js', { scope: base.slice(0, -1) }).catch(() => { hopeless = true; wake(hopes); });
    WORKER.oncontrollerchange = () => wake(hopes); WORKER.onmessage = ({ data, ports }) => 'spent' in data ? count(data.spent) : serve(data, ports[0]);
  }
  const retry = () => { if (!pc) { bad = 0; open(); } };
  addEventListener('online', () => { tried = 0; retry(); }); document.addEventListener('visibilitychange', () => document.hidden || retry());
  addEventListener('pagehide', () => pc?.close()); addEventListener('pageshow', e => { if (e.persisted && pc) shut(pc); });
  open();
  return { go, way, soon, hands, again: retry, get on() { return on; }, get worker() { return !!WORKER?.controller; } };
};
