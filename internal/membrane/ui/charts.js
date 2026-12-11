// Minimal SVG chart helpers for the gateway dashboard.
// Every element is created with createElementNS; every label and tooltip is set with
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
    const t = el('text', { x, y, class: cls || 'ax', 'text-anchor': anchor || 'start' }, parent);
    t.textContent = str;
    return t;
  }
  function tip(node, str) {
    const t = el('title', null, node);
    t.textContent = str;
    return node;
  }
  // Draw in CSS pixels so 11px text stays 11px whatever the card width.
  function widthOf(svg) {
    const w = Math.round(svg.getBoundingClientRect().width);
    return w > 200 ? w : 640;
  }
  function clear(svg) { while (svg.firstChild) svg.removeChild(svg.firstChild); }
  function setBox(svg, w, h) {
    svg.setAttribute('viewBox', '0 0 ' + w + ' ' + h);
    svg.setAttribute('role', 'img');
  }
  // Rect with 4px rounding at the data end only (top for columns, right for rows).
  function barPath(x, y, w, h, horizontal) {
    if (w <= 0 || h <= 0) return '';
    const r = Math.min(4, horizontal ? h / 2 : w / 2, horizontal ? w : h);
    if (horizontal) {
      return 'M' + x + ',' + y + 'H' + (x + w - r) + 'Q' + (x + w) + ',' + y + ' ' + (x + w) + ',' + (y + r) +
        'V' + (y + h - r) + 'Q' + (x + w) + ',' + (y + h) + ' ' + (x + w - r) + ',' + (y + h) + 'H' + x + 'Z';
    }
    return 'M' + x + ',' + (y + h) + 'V' + (y + r) + 'Q' + x + ',' + y + ' ' + (x + r) + ',' + y +
      'H' + (x + w - r) + 'Q' + (x + w) + ',' + y + ' ' + (x + w) + ',' + (y + r) + 'V' + (y + h) + 'Z';
  }
  function niceMax(v) {
    if (!(v > 0)) return 1;
    const p = Math.pow(10, Math.floor(Math.log10(v)));
    for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
    return 10 * p;
  }
  function fmtNum(v) {
    if (v >= 1e9) return (v / 1e9).toFixed(1) + 'G';
    if (v >= 1e6) return (v / 1e6).toFixed(1) + 'M';
    if (v >= 1e4) return (v / 1e3).toFixed(0) + 'k';
    if (v >= 1e3) return (v / 1e3).toFixed(1) + 'k';
    return String(Math.round(v * 100) / 100);
  }
  function fmtBytes(b) {
    if (!(b > 0)) return '0 B';
    const u = ['B', 'KB', 'MB', 'GB', 'TB'];
    const i = Math.min(u.length - 1, Math.floor(Math.log(b) / Math.log(1024)));
    return (b / Math.pow(1024, i)).toFixed(i ? 1 : 0) + ' ' + u[i];
  }
  function fmtTime(ts) {
    const d = new Date(ts);
    return String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
  }

  // Sparkline: one series, no axes. Area fill under a 2px line.
  function sparkline(svg, values, cls) {
    clear(svg);
    const W = 120, H = 28;
    setBox(svg, W, H);
    svg.setAttribute('preserveAspectRatio', 'none');
    if (!values || values.length < 2) return;
    const max = Math.max(...values, 0) || 1;
    const step = W / (values.length - 1);
    const pts = values.map((v, i) => [i * step, H - 2 - (v / max) * (H - 4)]);
    const line = pts.map((p, i) => (i ? 'L' : 'M') + p[0].toFixed(1) + ',' + p[1].toFixed(1)).join('');
    el('path', { d: line + 'L' + W + ',' + H + 'L0,' + H + 'Z', class: 'spark-area ' + (cls || '') }, svg);
    el('path', { d: line, class: 'spark-line ' + (cls || ''), 'vector-effect': 'non-scaling-stroke' }, svg);
  }

  // Time series with one y-axis, drawn as bars (kind 'bar') or a line/area. Points are
  // right-aligned in a window of at least minSlots samples so a fresh gateway does not
  // stretch two samples across the whole width. Hover shows a crosshair and a readout.
  function timeSeries(svg, points, opts) {
    clear(svg);
    const W = widthOf(svg), H = opts.height || 160, L = 48, R = 10, T = 24, B = 22;
    setBox(svg, W, H);
    const pw = W - L - R, ph = H - T - B;
    const vals = points.map(opts.value);
    const max = niceMax(Math.max(0, ...vals) * 1.05 || (opts.minMax || 1));
    const n = points.length;
    const S = Math.max(n, opts.minSlots || 30);
    const off = S - n;
    const slot = pw / S;
    const xAt = i => opts.kind === 'bar' ? L + (i + off + 0.5) * slot : L + (S <= 1 ? pw / 2 : ((i + off) / (S - 1)) * pw);
    const yAt = v => T + ph - (v / max) * ph;

    for (let k = 0; k <= 2; k++) {
      const v = (max * k) / 2;
      el('line', { x1: L, x2: W - R, y1: yAt(v), y2: yAt(v), class: k ? 'gridline' : 'baseline' }, svg);
      text(svg, L - 6, yAt(v) + 4, (opts.axisFmt || fmtNum)(v), 'ax', 'end');
    }
    if (n === 0) {
      text(svg, L + pw / 2, T + ph / 2, opts.empty || 'Collecting samples…', 'ax empty', 'middle');
      return;
    }
    // Time ticks are spread over the whole window (including empty slots), labelled by
    // extrapolating from the newest sample with the sampling interval.
    const stepMs = opts.intervalMs || 10000;
    const lastTs = points[n - 1].ts;
    for (let k = 0; k <= 3; k++) {
      const i = Math.round((k * (S - 1)) / 3) - off;
      const ts = lastTs - (n - 1 - i) * stepMs;
      text(svg, xAt(i), H - 6, fmtTime(ts), 'ax', k === 0 ? 'start' : k === 3 ? 'end' : 'middle');
    }

    if (opts.kind === 'bar') {
      const bw = Math.max(1, Math.min(slot - 2, 24));
      points.forEach((p, i) => {
        const v = vals[i];
        const d = barPath(xAt(i) - bw / 2, yAt(v), bw, T + ph - yAt(v), false);
        if (d) el('path', { d, class: 'mark ' + opts.cls }, svg);
      });
    } else {
      const line = points.map((p, i) => (i ? 'L' : 'M') + xAt(i).toFixed(1) + ',' + yAt(vals[i]).toFixed(1)).join('');
      if (opts.kind === 'area' && n > 1) {
        el('path', { d: line + 'L' + xAt(n - 1) + ',' + (T + ph) + 'L' + xAt(0) + ',' + (T + ph) + 'Z', class: 'area ' + opts.cls }, svg);
      }
      el('path', { d: line, class: 'line ' + opts.cls }, svg);
    }

    // Hover layer: crosshair + dot + readout, driven by a transparent overlay.
    const cross = el('line', { y1: T, y2: T + ph, class: 'cross', visibility: 'hidden' }, svg);
    const dot = el('circle', { r: 4, class: 'cross-dot ' + opts.cls, visibility: 'hidden' }, svg);
    const label = text(svg, W - R, 14, '', 'readout', 'end');
    const overlay = el('rect', { x: L, y: T, width: pw, height: ph, class: 'hit' }, svg);
    const show = ev => {
      const box = svg.getBoundingClientRect();
      const x = ((ev.clientX - box.left) / box.width) * W;
      const pos = opts.kind === 'bar' ? Math.floor((x - L) / slot) : Math.round(S <= 1 ? 0 : ((x - L) / pw) * (S - 1));
      const i = Math.max(0, Math.min(n - 1, pos - off));
      const cx = xAt(i);
      cross.setAttribute('x1', cx); cross.setAttribute('x2', cx);
      dot.setAttribute('cx', cx); dot.setAttribute('cy', yAt(vals[i]));
      cross.setAttribute('visibility', 'visible'); dot.setAttribute('visibility', 'visible');
      label.textContent = fmtTime(points[i].ts) + '  ' + opts.label + ': ' + (opts.fmt || fmtNum)(vals[i]);
    };
    overlay.addEventListener('mousemove', show);
    overlay.addEventListener('mouseleave', () => {
      cross.setAttribute('visibility', 'hidden'); dot.setAttribute('visibility', 'hidden');
      label.textContent = '';
    });
  }

  // Column histogram over latency buckets with p50/p95 markers.
  function histogram(svg, buckets, bounds, markers) {
    clear(svg);
    const W = widthOf(svg), H = 180, L = 44, R = 10, T = 30, B = 26;
    setBox(svg, W, H);
    const pw = W - L - R, ph = H - T - B;
    const n = buckets.length;
    const total = buckets.reduce((a, b) => a + b, 0);
    const max = niceMax(Math.max(0, ...buckets));
    const slot = pw / n, bw = slot - 2;
    const yAt = v => T + ph - (v / max) * ph;
    for (let k = 0; k <= 2; k++) {
      const v = (max * k) / 2;
      el('line', { x1: L, x2: W - R, y1: yAt(v), y2: yAt(v), class: k ? 'gridline' : 'baseline' }, svg);
      text(svg, L - 6, yAt(v) + 4, fmtNum(v), 'ax', 'end');
    }
    const label = i => i < bounds.length ? '≤' + fmtMs(bounds[i]) : '>' + fmtMs(bounds[bounds.length - 1]);
    buckets.forEach((c, i) => {
      const x = L + i * slot + 1;
      const g = el('g', null, svg);
      const d = barPath(x, yAt(c), bw, T + ph - yAt(c), false);
      if (d) el('path', { d, class: 'mark s1' }, g);
      el('rect', { x: x - 1, y: T, width: slot, height: ph, class: 'hit' }, g);
      const pct = total ? ((c / total) * 100).toFixed(1) : '0';
      tip(g, label(i) + ': ' + c + ' calls (' + pct + '%)');
      if (i % 2 === 0 || n <= 8) text(svg, x + bw / 2, H - 8, label(i), 'ax', 'middle');
    });
    if (!total) {
      text(svg, L + pw / 2, T + ph / 2, 'No calls recorded yet', 'ax empty', 'middle');
      return;
    }
    // Markers: place by bucket position, interpolated inside the bucket.
    (markers || []).forEach(m => {
      if (!(m.value > 0)) return;
      let i = bounds.findIndex(b => m.value <= b);
      if (i < 0) i = bounds.length;
      const lo = i === 0 ? 0 : bounds[i - 1];
      const hi = i < bounds.length ? bounds[i] : lo;
      const frac = hi > lo ? (m.value - lo) / (hi - lo) : 0.5;
      const x = L + (i + frac) * slot;
      el('line', { x1: x, x2: x, y1: T - 4, y2: T + ph, class: 'marker' }, svg);
      text(svg, x + 3, T - 18 + (m.offset || 0), m.label + ' ' + fmtMs(m.value), 'marker-label');
    });
  }
  function fmtMs(ms) {
    if (ms >= 1000) return (ms / 1000).toFixed(ms % 1000 ? 1 : 0) + 's';
    return (Math.round(ms * 10) / 10) + 'ms';
  }

  // Horizontal bars: rows [{label, value, part, tipText}] where part (e.g. errors) is drawn
  // as a second segment after a 2px gap.
  function hbars(svg, rows, opts) {
    clear(svg);
    const rowH = 26, W = widthOf(svg), L = Math.min(150, Math.round(W * 0.3)), R = 70, T = 4;
    const H = Math.max(40, T * 2 + rows.length * rowH);
    setBox(svg, W, H);
    if (!rows.length) {
      text(svg, W / 2, H / 2 + 4, opts.empty || 'No data yet', 'ax empty', 'middle');
      return;
    }
    const max = Math.max(1, ...rows.map(r => r.value));
    const pw = W - L - R;
    rows.forEach((r, i) => {
      const y = T + i * rowH;
      const g = el('g', null, svg);
      text(g, L - 8, y + 17, truncate(r.label, Math.max(6, Math.floor((L - 10) / 6.5))), 'ax row-label', 'end');
      const okW = ((r.value - (r.part || 0)) / max) * pw;
      const errW = ((r.part || 0) / max) * pw;
      const h = rowH - 10;
      if (okW > 0 && errW > 0) {
        el('rect', { x: L, y: y + 5, width: Math.max(okW - 2, 1), height: h, class: 'mark ' + (opts.cls || 's1') }, g);
      } else if (okW > 0) {
        el('path', { d: barPath(L, y + 5, okW, h, true), class: 'mark ' + (opts.cls || 's1') }, g);
      }
      if (errW > 0) el('path', { d: barPath(L + okW, y + 5, Math.max(errW, 1), h, true), class: 'mark err' }, g);
      text(g, L + okW + errW + 6, y + 17, opts.valueFmt ? opts.valueFmt(r) : fmtNum(r.value), 'barval');
      el('rect', { x: 0, y, width: W, height: rowH, class: 'hit' }, g);
      tip(g, r.tipText || (r.label + ': ' + r.value));
    });
  }
  function truncate(s, n) { s = String(s); return s.length > n ? s.slice(0, n - 1) + '…' : s; }

  // Segmented bar of category counts with 2px gaps. segs: [{label, value, cls}]
  function stackBar(svg, segs) {
    clear(svg);
    const W = 640, H = 22;
    setBox(svg, W, H);
    svg.setAttribute('preserveAspectRatio', 'none');
    const total = segs.reduce((a, s) => a + s.value, 0);
    if (!total) {
      el('rect', { x: 0, y: 0, width: W, height: H, rx: 4, class: 'track' }, svg);
      return;
    }
    const live = segs.filter(s => s.value > 0);
    const gaps = 2 * (live.length - 1);
    let x = 0;
    live.forEach((s, i) => {
      const w = ((W - gaps) * s.value) / total;
      const r = el('rect', { x, y: 0, width: Math.max(w, 1), height: H, rx: i === 0 || i === live.length - 1 ? 4 : 0, class: 'mark ' + s.cls }, svg);
      tip(r, s.label + ': ' + s.value);
      x += w + 2;
    });
  }

  // Quota gauge: track + fill + threshold ticks at 80% and 95%.
  function gauge(svg, used, max) {
    clear(svg);
    const W = 640, H = 16;
    setBox(svg, W, H);
    svg.setAttribute('preserveAspectRatio', 'none');
    el('rect', { x: 0, y: 0, width: W, height: H, rx: 4, class: 'track' }, svg);
    if (!(max > 0)) return;
    const ratio = Math.min(1, used / max);
    const cls = ratio >= 0.95 ? 'st-critical' : ratio >= 0.8 ? 'st-warning' : 's1';
    if (ratio > 0) el('rect', { x: 0, y: 0, width: Math.max(2, ratio * W), height: H, rx: 4, class: 'mark ' + cls }, svg);
    [0.8, 0.95].forEach(t => el('line', { x1: t * W, x2: t * W, y1: 0, y2: H, class: 'tick' }, svg));
    tip(svg, fmtBytes(used) + ' of ' + fmtBytes(max) + ' (' + (ratio * 100).toFixed(1) + '%)');
  }

  // Star topology: this cell in the middle, servers on a ring.
  // nodes: [{id, label, cls, peer, weight, tipText}]
  function ring(svg, center, nodes) {
    clear(svg);
    const W = widthOf(svg), H = 320, cx = W / 2, cy = H / 2;
    setBox(svg, W, H);
    const n = nodes.length;
    const rx = Math.max(60, W / 2 - 100), ry = H / 2 - 40;
    const maxW = Math.max(1, ...nodes.map(d => d.weight || 0));
    const pos = nodes.map((d, i) => {
      const a = -Math.PI / 2 + (2 * Math.PI * i) / Math.max(n, 1);
      return [cx + rx * Math.cos(a), cy + ry * Math.sin(a), a];
    });
    nodes.forEach((d, i) => {
      const w = 1.5 + 4.5 * ((d.weight || 0) / maxW);
      el('line', { x1: cx, y1: cy, x2: pos[i][0], y2: pos[i][1], class: 'edge ' + d.cls, 'stroke-width': w.toFixed(1) }, svg);
    });
    const c = el('g', { class: 'node-center' }, svg);
    el('circle', { cx, cy, r: 26, class: 'center' }, c);
    text(c, cx, cy + 4, truncate(center.label, 10), 'center-label', 'middle');
    tip(c, center.tipText || center.label);
    nodes.forEach((d, i) => {
      const [x, y, a] = pos[i];
      const g = el('g', { class: 'node' }, svg);
      if (d.peer) {
        el('rect', { x: x - 11, y: y - 11, width: 22, height: 22, rx: 4, transform: 'rotate(45 ' + x + ' ' + y + ')', class: 'node-shape ' + d.cls }, g);
      } else {
        el('circle', { cx: x, cy: y, r: 11, class: 'node-shape ' + d.cls }, g);
      }
      const right = Math.cos(a) >= -0.01;
      const lx = x + (Math.abs(Math.cos(a)) < 0.3 ? 0 : right ? 18 : -18);
      const ly = y + (Math.abs(Math.cos(a)) < 0.3 ? (Math.sin(a) < 0 ? -18 : 26) : 4);
      const anchor = Math.abs(Math.cos(a)) < 0.3 ? 'middle' : right ? 'start' : 'end';
      text(g, lx, ly, truncate(d.label, 14), 'node-label', anchor);
      el('circle', { cx: x, cy: y, r: 18, class: 'hit' }, g);
      tip(g, d.tipText || d.label);
    });
    if (!n) text(svg, cx, cy + 50, 'No servers absorbed yet', 'ax empty', 'middle');
  }

  return { sparkline, timeSeries, histogram, hbars, stackBar, gauge, ring, fmtNum, fmtBytes, fmtMs };
})();
