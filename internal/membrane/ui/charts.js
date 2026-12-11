// SVG chart helpers and number formatting for the gateway dashboard.
// Every element is created with createElementNS and every label or tooltip is set with
// textContent, so server-provided strings are never parsed as markup.
const Charts = (() => {
  const NS = 'http://www.w3.org/2000/svg';

  function el(name, attrs, parent) {
    const node = document.createElementNS(NS, name);
    if (attrs) for (const k in attrs) node.setAttribute(k, attrs[k]);
    if (parent) parent.appendChild(node);
    return node;
  }
  function text(parent, x, y, str, cls, anchor) {
    const t = el('text', { x, y, class: cls, 'text-anchor': anchor || 'start' }, parent);
    t.textContent = str;
    return t;
  }
  function tip(node, str) {
    el('title', null, node).textContent = str;
    return node;
  }
  function prepare(svg) {
    while (svg.firstChild) svg.removeChild(svg.firstChild);
    const box = svg.getBoundingClientRect();
    const W = box.width > 120 ? Math.round(box.width) : 600;
    const H = box.height > 40 ? Math.round(box.height) : 150;
    svg.setAttribute('viewBox', '0 0 ' + W + ' ' + H);
    return { W, H };
  }
  function niceMax(v) {
    if (!(v > 0)) return 1;
    const p = Math.pow(10, Math.floor(Math.log10(v)));
    for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
    return 10 * p;
  }

  // ---- formatting ----
  function num(v) {
    if (v === null || v === undefined || isNaN(v)) return '–';
    if (Math.abs(v) >= 1e6) return (v / 1e6).toFixed(1).replace(/\.0$/, '') + ' M';
    if (Math.abs(v) >= 1e4) return Math.round(v / 1e3) + ' k';
    return Math.round(v).toLocaleString('en-US');
  }
  function ms(v) {
    if (v === null || v === undefined || isNaN(v)) return '–';
    if (v >= 1000) return (v / 1000).toFixed(v >= 10000 ? 0 : 1) + ' s';
    if (v >= 10) return Math.round(v) + ' ms';
    return (Math.round(v * 10) / 10) + ' ms';
  }
  function bytes(b) {
    if (!(b > 0)) return '0 B';
    const u = ['B', 'KB', 'MB', 'GB', 'TB'];
    const i = Math.min(u.length - 1, Math.floor(Math.log(b) / Math.log(1024)));
    const v = b / Math.pow(1024, i);
    return (i === 0 ? v : v >= 10 ? Math.round(v) : v.toFixed(1)) + ' ' + u[i];
  }
  function pct(part, whole) {
    if (!whole) return '–';
    const v = (part / whole) * 100;
    if (v === 0) return '0%';
    if (v < 0.1) return '<0.1%';
    return (v < 10 ? v.toFixed(1) : Math.round(v)) + '%';
  }
  function clock(ts) {
    const d = new Date(ts);
    return String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
  }

  // Same estimate the gateway uses: linear interpolation inside fixed latency buckets.
  function quantile(buckets, bounds, q, maxMs) {
    let total = 0;
    for (const c of buckets) total += c;
    if (!total) return null;
    const rank = q * total;
    let cum = 0;
    for (let i = 0; i < buckets.length; i++) {
      const c = buckets[i];
      if (!c) continue;
      if (cum + c >= rank) {
        const lower = i > 0 ? bounds[i - 1] : 0;
        if (i >= bounds.length) return Math.max(maxMs || 0, lower);
        let v = lower + (bounds[i] - lower) * ((rank - cum) / c);
        if (maxMs > 0 && v > maxMs) v = maxMs;
        return v;
      }
      cum += c;
    }
    return maxMs || null;
  }

  // ---- charts ----
  // Stacked columns per minute: failed calls at the bottom, succeeded on top.
  // bins: [{ts, ok, err}] oldest first, fixed length.
  function calls(svg, bins) {
    const { W, H } = prepare(svg);
    const top = 14, base = H - 1;
    const max = niceMax(Math.max(1, ...bins.map(b => b.ok + b.err)));
    const ph = base - top;
    el('line', { x1: 0, x2: W, y1: top, y2: top, class: 'c-grid' }, svg);
    text(svg, 0, top - 3, num(max) + ' / min', 'c-axis');
    const slot = W / bins.length;
    const gap = slot > 6 ? 2 : 1;
    const bw = Math.max(1, slot - gap);
    bins.forEach((b, i) => {
      const x = i * slot + gap / 2;
      const hErr = (b.err / max) * ph;
      const hOk = (b.ok / max) * ph;
      if (hErr > 0) el('rect', { x, y: base - hErr, width: bw, height: hErr, class: 'c-err' }, svg);
      if (hOk > 0) el('rect', { x, y: base - hErr - hOk, width: bw, height: hOk, class: 'c-ok' }, svg);
      const hit = el('rect', { x: i * slot, y: 0, width: slot, height: H, class: 'c-hit' }, svg);
      const total = b.ok + b.err;
      tip(hit, clock(b.ts) + ' · ' + num(total) + ' calls' + (b.err ? ', ' + num(b.err) + ' failed' : '') + (b.missing ? ' (no samples)' : ''));
    });
    el('line', { x1: 0, x2: W, y1: base, y2: base, class: 'c-base' }, svg);
  }

  // Single-series area/line over time. points: [{ts, v}] oldest first.
  function line(svg, points, fmt, windowMs) {
    const { W, H } = prepare(svg);
    const L = 64, R = 8, T = 10, B = 22;
    const pw = W - L - R, ph = H - T - B;
    const max = niceMax(Math.max(0, ...points.map(p => p.v)) * 1.1);
    const end = points.length ? points[points.length - 1].ts : Date.now();
    const start = end - windowMs;
    const xAt = ts => L + Math.max(0, Math.min(1, (ts - start) / windowMs)) * pw;
    const yAt = v => T + ph - (v / max) * ph;
    for (let k = 0; k <= 2; k++) {
      const v = (max * k) / 2;
      el('line', { x1: L, x2: W - R, y1: yAt(v), y2: yAt(v), class: k ? 'c-grid' : 'c-base' }, svg);
      text(svg, L - 8, yAt(v) + 4, fmt(v), 'c-axis', 'end');
    }
    [0, 0.5, 1].forEach((f, k) => {
      const label = k === 2 ? 'Now' : k === 1 ? '30 min ago' : '60 min ago';
      text(svg, L + f * pw, H - 6, label, 'c-axis', k === 0 ? 'start' : k === 2 ? 'end' : 'middle');
    });
    if (points.length < 2) {
      text(svg, L + pw / 2, T + ph / 2, 'Collecting samples', 'c-empty', 'middle');
      return;
    }
    const d = points.map((p, i) => (i ? 'L' : 'M') + xAt(p.ts).toFixed(1) + ',' + yAt(p.v).toFixed(1)).join('');
    el('path', { d: d + 'L' + xAt(end).toFixed(1) + ',' + yAt(0) + 'L' + xAt(points[0].ts).toFixed(1) + ',' + yAt(0) + 'Z', class: 'c-area' }, svg);
    el('path', { d, class: 'c-line' }, svg);
    const last = points[points.length - 1];
    tip(el('circle', { cx: xAt(last.ts), cy: yAt(last.v), r: 4, class: 'c-bar' }, svg), 'Now: ' + fmt(last.v));
  }

  // Latency histogram over fixed buckets with p50/p95 markers.
  function histogram(svg, buckets, bounds, markers) {
    const { W, H } = prepare(svg);
    const L = 36, R = 8, T = 30, B = 24;
    const pw = W - L - R, ph = H - T - B;
    const max = niceMax(Math.max(1, ...buckets));
    const slot = pw / buckets.length;
    const yAt = v => T + ph - (v / max) * ph;
    el('line', { x1: L, x2: W - R, y1: T, y2: T, class: 'c-grid' }, svg);
    text(svg, L - 6, T + 4, num(max), 'c-axis', 'end');
    const label = i => i < bounds.length ? '≤' + ms(bounds[i]) : '>' + ms(bounds[bounds.length - 1]);
    const total = buckets.reduce((a, b) => a + b, 0);
    const every = slot < 44 ? 2 : 1;
    buckets.forEach((c, i) => {
      const x = L + i * slot + 1;
      const h = (c / max) * ph;
      if (h > 0) el('rect', { x, y: yAt(c), width: Math.max(1, slot - 2), height: h, class: 'c-bar' }, svg);
      tip(el('rect', { x: L + i * slot, y: T, width: slot, height: ph, class: 'c-hit' }, svg),
        label(i) + ': ' + num(c) + ' calls (' + pct(c, total) + ')');
      if (i % every === 0) text(svg, x + (slot - 2) / 2, H - 6, label(i), 'c-axis', 'middle');
    });
    el('line', { x1: L, x2: W - R, y1: T + ph, y2: T + ph, class: 'c-base' }, svg);
    (markers || []).forEach((m, k) => {
      if (!(m.value > 0)) return;
      let i = bounds.findIndex(b => m.value <= b);
      if (i < 0) i = bounds.length;
      const lo = i === 0 ? 0 : bounds[i - 1];
      const hi = i < bounds.length ? bounds[i] : lo;
      const x = L + (i + (hi > lo ? (m.value - lo) / (hi - lo) : 0.5)) * slot;
      el('line', { x1: x, x2: x, y1: T - 4, y2: T + ph, class: 'c-marker' }, svg);
      const right = x > W - 90;
      text(svg, x + (right ? -4 : 4), 11 + k * 12, m.label + ' ' + ms(m.value), 'c-marker-label', right ? 'end' : 'start');
    });
  }

  return { calls, line, histogram, quantile, num, ms, bytes, pct, clock };
})();
