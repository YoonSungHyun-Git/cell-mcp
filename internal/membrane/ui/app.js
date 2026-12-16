// cell-mcp gateway dashboard.
// Data: /status every 3 s, /api/v1/metrics/history (10 s samples) every ~9 s, the tool catalog
// (/api/v1/tools) once per catalog change, and /api/v1/errors when a drill-down opens.
// Safety rules: strings from the gateway or downstream servers (server, tool, source, error
// text, descriptions, schemas) reach the DOM only through textContent, form values, option
// text or data-* attributes. Events are attached with addEventListener. Dynamic class names
// come from fixed allowlists.

const $ = id => document.getElementById(id);
const WINDOW_S = 300;          // "last 5 min" window used by rates and percentiles
const SNAP_KEEP_MS = 7 * 60e3; // keep a little more than the window
const OVERVIEW_ROWS = 6;
const SERVER_ROWS = 5;
const STATE_ORDER = { isolated: 0, stopped: 1, degraded: 2, connecting: 3, healthy: 4 };
const STATE_LABEL = { healthy: 'Healthy', degraded: 'Degraded', isolated: 'Isolated', connecting: 'Connecting', stopped: 'Stopped' };
const SPECIAL = { '__gateway__': 'gateway (built-in)', '__unknown__': 'unknown tool', '__other__': 'other tools' };

const ui = {
  status: null,
  lastOk: 0,
  failing: '',
  history: [],
  interval: 10,
  snaps: [],
  tab: 'overview',
  filter: 'all',
  registerOpen: '',
  events: [],
  evGroups: {},
  eventsAll: false,
  metricsServer: '',
  tools: [],
  toolsTotal: undefined,
  toolGroup: 'all',
  pendingPick: '',
  metricsFailing: false,
  metricsPage: 0,
  ovPage: 0,
  srvPage: 0,
  toolsView: 'metrics',
  selServer: '',
  srvErrors: { key: '', list: [] },
  errDlg: { opts: {}, records: [], idx: 0, view: 'parsed', loading: false },
  selected: null,
  jsonMode: false,
  memo: {},
  ticks: 0,
};

// ---------- small helpers ----------
function h(tag, cls, txt) {
  const n = document.createElement(tag);
  if (cls) n.className = cls;
  if (txt !== undefined && txt !== null) n.textContent = String(txt);
  return n;
}
function changed(key, data) {
  const sig = JSON.stringify(data);
  if (ui.memo[key] === sig) return false;
  ui.memo[key] = sig;
  return true;
}
// A waiting server can skip its backoff; one that used up its retries can be restarted.
function canRetry(r) { return (r.state === 'isolated' && !!r.nextRetry) || (r.state === 'stopped' && r.exhausted); }
function retryLabel(r) { return r.state === 'stopped' ? 'Restart' : 'Retry now'; }
function knownState(s) { return Object.prototype.hasOwnProperty.call(STATE_ORDER, s) ? s : 'stopped'; }
function serverLabel(name) { return SPECIAL[name] || name; }
function plural(n, one, many) { return n + ' ' + (n === 1 ? one : (many || one + 's')); }
function clip(s, n) { s = String(s || ''); return s.length > n ? s.slice(0, n - 1) + '…' : s; }
function minutesLabel(sec) {
  if (sec >= 270) return 'last 5 min';
  if (sec >= 90) return 'last ' + Math.round(sec / 60) + ' min';
  return 'last ' + Math.max(1, Math.round(sec)) + ' s';
}
// Build versions already carry a leading v (v1.4.1); add one only to a bare number.
function versionText(v) {
  if (!v) return 'version unknown';
  return /^\d/.test(v) ? 'v' + v : v;
}

// Development builds carry a Go pseudo-version (v1.4.1-0.20261216034728-9d73e10541b5+dirty);
// the header shows "dev build 9d73e10" and keeps the full string in a tooltip.
function shortVersion(v) {
  const m = /-0\.\d{14}-([0-9a-f]{7})[0-9a-f]*(\+dirty)?$/.exec(v || '');
  return m ? 'dev build ' + m[1] + (m[2] ? '+' : '') : versionText(v);
}
function durationText(sec) {
  sec = Math.max(0, Math.round(sec));
  if (sec < 60) return sec + ' s';
  const m = Math.floor(sec / 60);
  if (m < 60) return m + ' min';
  const hrs = Math.floor(m / 60);
  if (hrs < 24) return hrs + ' h' + (m % 60 ? ' ' + (m % 60) + ' min' : '');
  const d = Math.floor(hrs / 24);
  return d + ' d' + (hrs % 24 ? ' ' + (hrs % 24) + ' h' : '');
}
// Live relative time: the text is rewritten every second by tickCountdowns.
function liveTime(kind, ts, prefix) {
  const n = h('span');
  n.dataset.live = kind;
  n.dataset.ts = String(ts);
  n.dataset.prefix = prefix || '';
  return n;
}
function stateNode(state) {
  const s = knownState(state);
  const n = h('span', 'state state-' + s);
  n.appendChild(h('i'));
  n.appendChild(document.createTextNode(STATE_LABEL[s]));
  return n;
}

// ---------- error text ----------
// Error messages come from downstream servers in many shapes: plain text, Go error chains
// ("calling x: sending y: dial tcp: refused") or JSON. These helpers turn them into a short
// headline for tables and a structured view for the drill-down. The kind labels are fixed text.
const ERR_KINDS = [
  ['Blocked by policy', /blocked by policy/i],
  ['Timed out', /deadline exceeded|timed? ?out\b|timeout/i],
  ['Unavailable', /currently unavailable|connection refused|connectex|no connection could|not connected|broken pipe|\bEOF\b|unavailable/i],
  ['Invalid input', /validat|invalid argument|unrecognized key|missing required|want "/i],
  ['Not found', /no such file|not found|enoent|does not exist|unknown tool/i],
];
function errKind(msg) {
  for (const [label, re] of ERR_KINDS) if (re.test(msg)) return label;
  return 'Tool error';
}
// A JSON object or array in the message, whole or after a text prefix.
function errJSON(msg) {
  const s = String(msg || '').trim();
  for (const open of ['{', '[']) {
    const i = s.indexOf(open);
    if (i < 0) continue;
    try {
      const v = JSON.parse(s.slice(i));
      if (v && typeof v === 'object') return { prefix: s.slice(0, i).replace(/[:\s]+$/, ''), value: v };
    } catch (e) { /* not JSON */ }
  }
  return null;
}
function jsonMessage(v) {
  if (!v || typeof v !== 'object') return '';
  const e = v.error !== undefined ? v.error : v;
  if (typeof e === 'string') return e;
  if (e && typeof e === 'object') return String(e.message || e.detail || e.reason || e.title || v.message || '');
  return String(v.message || '');
}
const ERR_PREFIX = /^(error executing tool [\w.-]+:\s*|input validation error:\s*|mcp error -?\d+:\s*)/i;
function parseError(msg) {
  msg = String(msg || '');
  const json = errJSON(msg);
  const parts = json || /^\s*[{[]/.test(msg) ? [] : msg.split(/:\s+(?=\S)/).map(x => x.trim()).filter(Boolean);
  let summary = json ? (jsonMessage(json.value) || json.prefix) : msg.replace(ERR_PREFIX, '');
  // last_error is cut at 300 bytes, which breaks JSON; still find its message field.
  const cutMsg = !json && /^\s*[{[]/.test(msg) && msg.match(/"(?:message|detail|reason)"\s*:\s*"((?:[^"\\]|\\.)*)"/);
  if (cutMsg) { try { summary = JSON.parse('"' + cutMsg[1] + '"'); } catch (e) { summary = cutMsg[1]; } }
  summary = (summary || msg).split('\n')[0].trim();
  return { kind: errKind(msg), summary, json, chain: parts.length >= 3 ? parts : [] };
}
// Flattens JSON into path/value rows for a readable key-value list.
function flattenJSON(v, path, out, depth) {
  if (out.length >= 40) return out;
  if (v && typeof v === 'object' && depth < 4) {
    const entries = Array.isArray(v) ? v.map((x, i) => [String(i), x]) : Object.entries(v);
    if (!entries.length) out.push([path || 'value', Array.isArray(v) ? '[]' : '{}']);
    entries.forEach(([k, x]) => flattenJSON(x, path ? path + '.' + k : k, out, depth + 1));
  } else {
    out.push([path || 'value', v === null ? 'null' : typeof v === 'object' ? JSON.stringify(v) : String(v)]);
  }
  return out;
}
function toolLabel(name) { return SPECIAL[name] || name; }
// One-line error for a table cell: kind, headline, and how long ago. Opens the drill-down.
function errButton(msg, ts, act, data) {
  const p = parseError(msg);
  const b = h('button', 'err-btn');
  b.type = 'button';
  b.dataset.act = act;
  Object.keys(data).forEach(k => { b.dataset[k] = data[k]; });
  b.appendChild(h('span', 'err-kind', p.kind));
  b.appendChild(h('span', 'err-msg', p.summary));
  if (ts) b.appendChild(h('span', 'err-when')).appendChild(liveTime('ago', ts));
  b.title = p.summary + ' (click for details)';
  return b;
}
function kvRows(dl, rows) {
  dl.replaceChildren();
  rows.forEach(([k, v]) => {
    dl.appendChild(h('dt', null, k));
    const dd = h('dd');
    if (v instanceof Node) dd.appendChild(v); else dd.textContent = v;
    dl.appendChild(dd);
  });
}

// ---------- auth & fetch ----------
function getToken() { return sessionStorage.getItem('cell_mcp_token') || ''; }
async function api(url, opts = {}) {
  const headers = Object.assign({}, opts.headers || {});
  const tok = getToken();
  if (tok) headers['Authorization'] = 'Bearer ' + tok;
  const r = await fetch(url, Object.assign({}, opts, { headers }));
  // While the token field is open the user is already answering the notice; showing it
  // again on the next poll would only cover the page.
  if (r.status === 401 && $('tokenPop').classList.contains('hidden')) $('authNotice').classList.remove('hidden');
  return r;
}
function postJSON(url, body) {
  return api(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}) });
}
function renderTokenButton() {
  $('btnToken').textContent = 'Token: ' + (getToken() ? 'set' : 'not set');
}

// ---------- data loading ----------
async function refreshStatus() {
  try {
    const r = await api('/status');
    if (!r.ok) { ui.failing = 'HTTP ' + r.status; renderUpdated(); return; }
    const s = await r.json();
    ui.status = s;
    ui.lastOk = Date.now();
    ui.failing = '';
    $('authNotice').classList.add('hidden');
    pushSnapshot(s);
    renderAll();
  } catch (e) {
    ui.failing = 'not reachable';
    renderUpdated();
  }
}

async function refreshHistory(full) {
  try {
    const r = await api('/api/v1/metrics/history' + (full ? '' : '?window=60'));
    if (!r.ok) return;
    const data = await r.json();
    ui.interval = data.interval_seconds || 10;
    const pts = (data.points || []).map(p => Object.assign({}, p, { ts: Date.parse(p.ts) }));
    if (full) {
      ui.history = pts;
    } else {
      const last = ui.history.length ? ui.history[ui.history.length - 1].ts : -Infinity;
      for (const p of pts) if (p.ts > last) ui.history.push(p);
      if (ui.history.length > 400) ui.history = ui.history.slice(-400);
    }
    if (ui.status) renderAll();
  } catch (e) { /* the status poll reports connectivity */ }
}

// Client-side ring of /status snapshots, used for per-server and per-tool rates over the
// last few minutes (the gateway only keeps cumulative per-tool counters).
function pushSnapshot(s) {
  const m = s.metrics || {};
  const snap = { t: Date.now(), srv: {}, tools: {}, gb: m.latency_buckets || [], gmax: 0 };
  (m.servers || []).forEach(x => { snap.srv[x.server] = { calls: x.calls, errors: x.errors }; });
  (m.tools || []).forEach(x => {
    snap.tools[x.tool] = { server: x.server, calls: x.calls, errors: x.errors, b: x.latency_buckets || [], max: x.max_latency_ms || 0, err: x.last_error || '' };
    snap.gmax = Math.max(snap.gmax, x.max_latency_ms || 0);
  });
  ui.snaps.push(snap);
  const cutoff = snap.t - SNAP_KEEP_MS;
  while (ui.snaps.length > 2 && ui.snaps[1].t <= cutoff) ui.snaps.shift();
}
function windowPair(sec) {
  const n = ui.snaps.length;
  if (n < 2) return null;
  const latest = ui.snaps[n - 1];
  const cutoff = latest.t - sec * 1000;
  let base = ui.snaps[0];
  for (const s of ui.snaps) { if (s.t <= cutoff) base = s; else break; }
  const covered = (latest.t - base.t) / 1000;
  return covered >= 5 ? { base, latest, covered } : null;
}
function deltaCounts(a, b) {
  const calls = Math.max(0, (b ? b.calls : 0) - (a ? a.calls : 0));
  const errors = Math.max(0, (b ? b.errors : 0) - (a ? a.errors : 0));
  return { calls, errors };
}
function deltaBuckets(a, b) {
  if (!b || !b.length) return [];
  return b.map((v, i) => Math.max(0, v - ((a && a[i]) || 0)));
}

// ---------- derived values ----------
function historyWindow(sec) {
  if (!ui.history.length) return null;
  const end = ui.history[ui.history.length - 1].ts;
  const pts = ui.history.filter(p => p.ts > end - sec * 1000);
  if (!pts.length) return null;
  return {
    calls: pts.reduce((a, p) => a + p.calls, 0),
    errors: pts.reduce((a, p) => a + p.errors, 0),
    seconds: pts.length * ui.interval,
  };
}

function serverRows() {
  const s = ui.status;
  const metrics = s.metrics || {};
  const since = {};
  (metrics.servers || []).forEach(x => { since[x.server] = x; });
  const win = windowPair(WINDOW_S);
  return (s.organelles || []).map(o => {
    const row = {
      name: o.name, state: knownState(o.state), tools: o.tool_count || 0, source: o.source || 'static', trust: o.trust || '',
      peer: !!o.is_peer, transport: o.transport, restarts: o.restarts || 0,
      resources: o.resource_count || 0, prompts: o.prompt_count || 0,
      synced: o.last_synced_at && !o.last_synced_at.startsWith('0001') ? Date.parse(o.last_synced_at) : 0,
      lease: o.lease_ends_at ? Date.parse(o.lease_ends_at) : 0,
      breaker: o.breaker || {}, lastError: o.last_error || '', nextRetry: o.next_retry_at ? Date.parse(o.next_retry_at) : 0,
      exhausted: !!o.exhausted,
      p95: since[o.name] ? since[o.name].p95_latency_ms : null,
      sinceCalls: since[o.name] ? since[o.name].calls : 0,
      rate: null, win: null, winSec: 0,
    };
    if (win) {
      const d = deltaCounts(win.base.srv[o.name], win.latest.srv[o.name]);
      row.win = d;
      row.winSec = win.covered;
      row.rate = d.calls / (win.covered / 60);
    }
    return row;
  });
}
function needsAttention(r) {
  if (r.state === 'isolated' || r.state === 'stopped' || r.state === 'degraded') return true;
  return !!(r.win && r.win.calls >= 5 && r.win.errors / r.win.calls >= 0.2);
}
function sortRows(rows) {
  return rows.slice().sort((a, b) => {
    const pa = needsAttention(a) ? 0 : 1, pb = needsAttention(b) ? 0 : 1;
    if (pa !== pb) return pa - pb;
    if (STATE_ORDER[a.state] !== STATE_ORDER[b.state]) return STATE_ORDER[a.state] - STATE_ORDER[b.state];
    if ((b.rate || 0) !== (a.rate || 0)) return (b.rate || 0) - (a.rate || 0);
    return a.name.localeCompare(b.name);
  });
}
// The tool of a server with the most failures in the window (or since start).
function worstTool(server) {
  const win = windowPair(WINDOW_S);
  let best = null;
  if (win) {
    for (const name in win.latest.tools) {
      const t = win.latest.tools[name];
      if (t.server !== server) continue;
      const d = deltaCounts(win.base.tools[name], t);
      if (d.errors > 0 && (!best || d.errors > best.errors)) best = { name, errors: d.errors, err: t.err };
    }
  }
  if (!best && ui.status) {
    for (const t of (ui.status.metrics || {}).tools || []) {
      if (t.server === server && t.errors > 0 && (!best || t.errors > best.errors)) best = { name: t.tool, errors: t.errors, err: t.last_error || '' };
    }
  }
  return best;
}

// ---------- header ----------
function renderHeader() {
  const s = ui.status;
  const items = [
    [s.cell_id || s.cell_name, 'mono', ''],
    [shortVersion(s.version), '', versionText(s.version)],
    [location.host, 'mono', ''],
    [s.uptime_seconds !== undefined ? 'up ' + durationText(s.uptime_seconds) : '', '', ''],
  ].filter(i => i[0]);
  if (changed('header', items)) {
    $('cellMeta').replaceChildren(...items.map(([text, cls, title]) => {
      const n = h('span', 'meta-item' + (cls ? ' ' + cls : ''), text);
      if (title && title !== text) n.title = title;
      return n;
    }));
  }
  document.title = 'cell-mcp · ' + (s.cell_name || s.cell_id || 'gateway');
}
function renderUpdated() {
  const el = $('updated');
  if (ui.failing) {
    el.textContent = 'Gateway ' + ui.failing + (ui.lastOk ? ' · last update ' + Math.round((Date.now() - ui.lastOk) / 1000) + ' s ago' : '');
    el.classList.add('txt-bad');
    return;
  }
  el.classList.remove('txt-bad');
  if (ui.lastOk) el.textContent = 'Updated ' + Math.max(0, Math.round((Date.now() - ui.lastOk) / 1000)) + ' s ago';
}

// ---------- overview ----------
function renderAttention(rows) {
  const bad = sortRows(rows.filter(needsAttention));
  updateAlertCount(bad);
  const sig = bad.map(r => [r.name, r.state, r.exhausted, r.lastError, r.nextRetry, r.breaker.state, r.breaker.consecutive_failures, r.win && r.win.errors, r.win && r.win.calls]);
  if (!changed('attention', sig)) return;
  $('alertsPop').classList.toggle('has-alerts', bad.length > 0);
  if (!bad.length) {
    $('attTitle').textContent = 'No alerts';
    $('attRows').replaceChildren(h('p', 'muted small', 'Every server is connected and answering.'));
    return;
  }
  $('attTitle').textContent = plural(bad.length, 'server needs', 'servers need') + ' attention';
  const wrap = $('attRows');
  wrap.replaceChildren();
  bad.forEach(r => {
    const row = h('div', 'att-row');
    const txt = h('div', 'att-text');
    const line = h('span');
    line.appendChild(h('b', null, r.name));
    const detail = h('span', 'att-detail');
    const winPct = r.win && r.win.calls ? Charts.pct(r.win.errors, r.win.calls) : '';
    const worst = worstTool(r.name);
    let sentence = '';
    if (r.state === 'isolated') {
      const n = r.breaker.consecutive_failures || 0;
      sentence = r.breaker.state === 'open' && n > 0
        ? ' is isolated. The circuit breaker opened after ' + plural(n, 'failed attempt') + '.'
        : ' is isolated and is not taking calls.';
      detail.appendChild(document.createTextNode(r.lastError ? 'Last error: ' + clip(r.lastError, 160) : 'No error message recorded'));
      if (r.nextRetry) {
        detail.appendChild(document.createTextNode(' · '));
        const cd = h('span');
        cd.dataset.retryAt = String(r.nextRetry);
        detail.appendChild(cd);
      }
    } else if (r.state === 'stopped') {
      sentence = r.exhausted
        ? ' stopped after using up its retries and will not reconnect on its own.'
        : ' has stopped and will not reconnect on its own.';
      detail.textContent = r.lastError ? 'Last error: ' + clip(r.lastError, 160)
        : (r.exhausted ? 'Restart it to try again.' : 'Detach it or restart the gateway to try again.');
    } else {
      sentence = r.state === 'degraded' ? ' is degraded.' : ' is failing many calls.';
      if (winPct) sentence += ' ' + winPct + ' of calls failed in the ' + minutesLabel(r.winSec) + '.';
      detail.textContent = worst ? 'Most failures: ' + worst.name + (worst.err ? ' · ' + clip(worst.err, 140) : '') : 'No failing calls recorded yet.';
    }
    line.appendChild(document.createTextNode(sentence));
    txt.appendChild(line);
    txt.appendChild(detail);
    row.appendChild(txt);

    const actions = h('div', 'att-actions');
    const view = h('button', 'btn', 'View errors');
    view.dataset.act = 'view-errors';
    view.dataset.server = r.name;
    actions.appendChild(view);
    if (canRetry(r)) {
      const retry = h('button', 'btn btn-primary', retryLabel(r));
      retry.dataset.act = 'retry';
      retry.dataset.server = r.name;
      actions.appendChild(retry);
    }
    row.appendChild(actions);
    wrap.appendChild(row);
  });
  tickCountdowns();
}

// Minimized stays minimized for the servers it was minimized for; a newly failing
// server opens the panel again. Kept per browser tab.
// The count turns red when a server starts failing that the user has not seen in the
// list yet; opening the list marks them seen. Kept per browser tab.
const SEEN_KEY = 'cell_mcp_alerts_seen';
function seenAlerts() { return (sessionStorage.getItem(SEEN_KEY) || '').split('\n').filter(Boolean); }
function updateAlertCount(bad) {
  const names = bad.map(r => r.name);
  const seen = seenAlerts().filter(n => names.includes(n)); // a recovered server is forgotten
  sessionStorage.setItem(SEEN_KEY, seen.join('\n'));
  const unseen = names.some(n => !seen.includes(n));
  const c = $('alertCount');
  c.textContent = String(bad.length);
  c.classList.toggle('hidden', !bad.length);
  c.classList.toggle('unseen', unseen);
  const label = bad.length ? plural(bad.length, 'server needs', 'servers need') + ' attention' : 'Alerts';
  $('btnAlerts').title = label;
  $('btnAlerts').setAttribute('aria-label', label);
}
function markAlertsSeen() {
  if (!ui.status) return;
  const bad = serverRows().filter(needsAttention);
  sessionStorage.setItem(SEEN_KEY, bad.map(r => r.name).join('\n'));
  updateAlertCount(bad);
}

function renderStrip(rows) {
  const total = rows.length;
  const healthy = rows.filter(r => r.state === 'healthy').length;
  const v = $('sHealthy');
  v.replaceChildren(document.createTextNode(String(healthy)), h('span', 'of', ' / ' + total));
  const counts = {};
  rows.forEach(r => { if (r.state !== 'healthy') counts[r.state] = (counts[r.state] || 0) + 1; });
  const parts = Object.keys(counts).sort((a, b) => STATE_ORDER[a] - STATE_ORDER[b]).map(k => counts[k] + ' ' + STATE_LABEL[k].toLowerCase());
  $('sHealthySub').textContent = total === 0 ? 'No servers absorbed yet' : parts.length ? parts.join(' · ') : 'All servers healthy';

  const hw = historyWindow(WINDOW_S);
  if (hw && hw.seconds >= 10) {
    $('sRate').textContent = Charts.num(hw.calls / (hw.seconds / 60));
    $('sRateSub').textContent = 'Average, ' + minutesLabel(hw.seconds);
    const e = $('sErr');
    if (hw.calls) {
      e.textContent = Charts.pct(hw.errors, hw.calls);
      e.classList.toggle('bad', hw.errors > 0);
      $('sErrSub').textContent = Charts.num(hw.errors) + ' of ' + Charts.num(hw.calls) + ' calls · ' + minutesLabel(hw.seconds);
    } else {
      e.textContent = '–';
      e.classList.remove('bad');
      $('sErrSub').textContent = 'No calls in the ' + minutesLabel(hw.seconds);
    }
  } else {
    $('sRate').textContent = '–';
    $('sRateSub').textContent = 'Waiting for the first samples';
    $('sErr').textContent = '–';
    $('sErrSub').textContent = 'Waiting for the first samples';
  }

  const m = ui.status.metrics || {};
  const bounds = m.latency_bucket_bounds_ms || [];
  const win = windowPair(WINDOW_S);
  let p50 = null, p95 = null, label = '';
  if (win && bounds.length) {
    const d = deltaBuckets(win.base.gb, win.latest.gb);
    p95 = Charts.quantile(d, bounds, 0.95, win.latest.gmax);
    p50 = Charts.quantile(d, bounds, 0.5, win.latest.gmax);
    label = minutesLabel(win.covered);
  }
  if (p95 === null && m.total_calls) {
    p95 = m.p95_latency_ms; p50 = m.p50_latency_ms; label = 'since start';
  }
  const pv = $('sP95');
  if (p95 === null) {
    pv.textContent = '–';
    $('sP95Sub').textContent = 'No calls yet';
  } else {
    const parts = Charts.ms(p95).split(' ');
    pv.replaceChildren(document.createTextNode(parts[0]), h('span', 'unit', ' ' + (parts[1] || '')));
    $('sP95Sub').textContent = 'p50 ' + Charts.ms(p50) + ' · ' + label;
  }
}

function renderCallsChart() {
  const svg = $('callsChart');
  if (!svg.getBoundingClientRect().width) return;
  const now = Date.now();
  const endMin = Math.floor(now / 60000);
  const bins = [];
  for (let i = 59; i >= 0; i--) bins.push({ ts: (endMin - i) * 60000, ok: 0, err: 0, missing: true });
  for (const p of ui.history) {
    const idx = 59 - (endMin - Math.floor(p.ts / 60000));
    if (idx < 0 || idx > 59) continue;
    bins[idx].ok += Math.max(0, p.calls - p.errors);
    bins[idx].err += p.errors;
    bins[idx].missing = false;
  }
  if (!changed('calls', [svg.getBoundingClientRect().width, bins])) return;
  Charts.calls(svg, bins);
  const total = bins.reduce((a, b) => a + b.ok + b.err, 0), failed = bins.reduce((a, b) => a + b.err, 0);
  svg.setAttribute('aria-label', 'Calls per minute over the last hour: ' + total + ' calls, ' + failed + ' failed');
}

function renderSlowest() {
  const m = ui.status.metrics || {};
  const bounds = m.latency_bucket_bounds_ms || [];
  const win = windowPair(WINDOW_S);
  let items = [], label = '';
  if (win && bounds.length) {
    for (const name in win.latest.tools) {
      const t = win.latest.tools[name];
      const d = deltaBuckets(win.base.tools[name] && win.base.tools[name].b, t.b);
      const v = Charts.quantile(d, bounds, 0.95, t.max);
      if (v !== null) items.push({ name, v });
    }
    label = 'p95, ' + minutesLabel(win.covered);
  }
  if (!items.length) {
    items = (m.tools || []).filter(t => t.calls > 0).map(t => ({ name: t.tool, v: t.p95_latency_ms }));
    label = 'p95, since start';
  }
  items.sort((a, b) => b.v - a.v);
  items = items.slice(0, 5);
  if (!changed('slow', [label, items])) return;
  $('slowSub').textContent = items.length ? label : '';
  const list = $('slowList');
  list.replaceChildren();
  if (!items.length) { list.appendChild(h('p', 'muted small', 'No tool calls recorded yet.')); return; }
  const max = Math.max(...items.map(i => i.v), 1);
  items.forEach(i => {
    // A row opens that tool in the Tools tab: its stats, last error and inputs.
    const row = SPECIAL[i.name] ? h('div', 'slow-item') : h('button', 'slow-item as-btn');
    if (!SPECIAL[i.name]) {
      row.type = 'button';
      row.dataset.act = 'pick-tool';
      row.dataset.tool = i.name;
      row.setAttribute('aria-label', 'Open ' + i.name + ', p95 ' + Charts.ms(i.v));
    }
    const name = h('span', 'slow-name', i.name);
    name.title = i.name;
    row.appendChild(name);
    row.appendChild(h('span', 'slow-val', Charts.ms(i.v)));
    const meter = h('div', 'meter');
    const fill = h('span');
    fill.style.width = Math.max(3, (i.v / max) * 100).toFixed(1) + '%';
    meter.appendChild(fill);
    row.appendChild(meter);
    list.appendChild(row);
  });
}

function meterNode(used, max, tall) {
  const meter = h('div', 'meter' + (tall ? ' tall' : ''));
  const ratio = max > 0 ? Math.min(1, used / max) : 0;
  if (ratio >= 0.95) meter.classList.add('bad'); else if (ratio >= 0.8) meter.classList.add('warn');
  const fill = h('span');
  fill.style.width = (ratio > 0 ? Math.max(1, ratio * 100) : 0).toFixed(1) + '%';
  meter.appendChild(fill);
  meter.setAttribute('role', 'meter');
  meter.setAttribute('aria-valuemin', '0');
  meter.setAttribute('aria-valuemax', String(max || 0));
  meter.setAttribute('aria-valuenow', String(used || 0));
  return meter;
}
function renderDataPlaneSummary() {
  const dp = ui.status.dataplane || {};
  const sig = [dp.used_bytes, dp.max_bytes, dp.used_disk_bytes, dp.max_disk_bytes, dp.active_blobs, dp.disk_blobs, dp.total_blobs_stored, dp.enabled];
  if (!changed('dpSummary', sig)) return;
  document.querySelectorAll('[data-dp-summary]').forEach(box => {
    box.replaceChildren();
    if (dp.enabled === false) { box.appendChild(h('p', 'muted', 'The data plane is turned off in this gateway\'s configuration.')); return; }
    const quota = (label, used, max) => {
      const d = h('div');
      const row = h('div', 'dp-row');
      row.appendChild(h('span', null, label));
      row.appendChild(h('span', 'v', max > 0 ? Charts.bytes(used) + ' of ' + Charts.bytes(max) : Charts.bytes(used) + ' · no limit'));
      d.appendChild(row);
      const meter = meterNode(used, max, true);
      meter.setAttribute('aria-label', label + ' used');
      d.appendChild(meter);
      return d;
    };
    box.appendChild(quota('Memory', dp.used_bytes || 0, dp.max_bytes || 0));
    box.appendChild(quota('Disk spill', dp.used_disk_bytes || 0, dp.max_disk_bytes || 0));
    const nums = h('div', 'dp-nums');
    const numBlock = (label, value, sub) => {
      const b = h('div');
      b.appendChild(h('div', 'muted small', label));
      const v = h('div', 'dp-big', value);
      if (sub) v.appendChild(h('span', 'muted small', ' ' + sub));
      b.appendChild(v);
      return b;
    };
    nums.appendChild(numBlock('Active handles', Charts.num(dp.active_blobs || 0), dp.disk_blobs ? '(' + dp.disk_blobs + ' on disk)' : ''));
    nums.appendChild(numBlock('Spilled results', Charts.num(dp.total_blobs_stored || 0), ''));
    box.appendChild(nums);
  });
}

// ---------- what clients see ----------
const MODE_TEXT = { direct: 'direct', auto: 'auto', meta: 'meta', semantic: 'semantic' };
function renderClients() {
  const s = ui.status;
  const acc = s.access || {};
  const hidden = acc.hidden_by_policy || 0;
  const total = Math.max(0, (s.total_tools || 0) - hidden);
  const servers = (s.organelles || []).filter(o => o.tool_count > 0).length;
  const clientTools = s.client_tools !== undefined ? s.client_tools : s.exposed_tools;
  const set = MODE_TEXT[s.routing_mode] || 'auto';
  const eff = MODE_TEXT[s.effective_routing_mode] || set;
  const thr = acc.meta_threshold || 0;
  const sig = [total, hidden, servers, clientTools, set, eff, thr, s.total_resources, s.total_prompts, (s.dataplane || {}).estimated_tokens_saved];
  if (!changed('clients', sig)) return;

  const lead = $('ctxLead');
  lead.replaceChildren();
  const compressed = eff === 'meta' || eff === 'semantic';
  lead.appendChild(document.createTextNode(plural(total, 'tool') + ' from ' + plural(servers, 'server') + ' reach clients as '));
  lead.appendChild(h('b', null, plural(clientTools, compressed ? 'gateway tool' : 'tool')));
  lead.appendChild(document.createTextNode(compressed
    ? '. Clients find a tool with search_tools and call it through execute_tool.'
    : '. Each downstream tool is listed directly, next to the gateway\'s own tools.'));

  let routing = 'Routing is set to ' + set;
  if (set === 'auto' && thr) {
    routing += compressed
      ? ' and switched to ' + eff + ' when the catalog passed ' + thr + ' tools.'
      : ' and stays direct until the catalog passes ' + thr + ' tools.';
  } else if (set !== eff) {
    routing += ' and is running in ' + eff + ' mode.';
  } else {
    routing += '.';
  }
  const extras = [];
  if (s.total_resources) extras.push(plural(s.total_resources, 'resource'));
  if (s.total_prompts) extras.push(plural(s.total_prompts, 'prompt'));
  $('ctxSub').textContent = routing + (extras.length ? ' Also exposed: ' + extras.join(' and ') + '.' : '') +
    (hidden ? ' ' + plural(hidden, 'more tool is', 'more tools are') + ' hidden by policy.' : '');

  const meter = $('ctxMeter');
  meter.classList.toggle('hidden', !(set === 'auto' && thr));
  if (set === 'auto' && thr) {
    const scale = Math.max(thr * 2, total * 1.15, 1);
    $('ctxSize').textContent = plural(total, 'tool');
    $('ctxFill').style.width = Math.min(100, (total / scale) * 100).toFixed(1) + '%';
    const markPct = ((thr / scale) * 100).toFixed(1) + '%';
    $('ctxMark').style.left = markPct;
    const lbl = $('ctxMarkLabel');
    lbl.textContent = 'meta from ' + thr;
    lbl.style.left = markPct;
    $('ctxTrack').setAttribute('aria-label', total + ' tools; the gateway switches to meta mode at ' + thr);
  }
  $('ctxSaved').textContent = Charts.num(((s.dataplane || {}).estimated_tokens_saved) || 0);
}

// ---------- activity, mesh, access ----------
const EVENT_BAD = /fail|error|refused|unavailable|lost|opened|stopped|degraded|timeout|exceeded/i;
const EVENT_TONE = { Breaker: 'bad', Errors: 'bad', Restart: 'warn', Health: 'warn' };
async function refreshEvents() {
  try {
    const r = await api('/api/v1/events?window=3600&limit=100');
    if (!r.ok) return;
    const data = await r.json();
    ui.events = data.events || [];
    renderActivity();
    if (ui.tab === 'servers' && ui.selServer) renderServerEvents(ui.selServer);
  } catch (e) { /* the status poll reports connectivity */ }
}
// Fold runs of reconnect failures for the same server into the newest one, even when
// other servers' events sit in between. Any other event for that server ends the run.
function groupEvents(events) {
  const out = [];
  const open = {};
  events.forEach(e => {
    const repeat = e.kind === 'Restart' && /^(reconnect attempt|could not connect)/.test(e.text);
    const key = e.server || '';
    if (repeat && open[key] !== undefined) {
      const head = out[open[key]];
      head.folded = (head.folded || 0) + 1;
      head.since = e.ts;
      head.items.push(e);
      return;
    }
    out.push(Object.assign({}, e, { items: [e] }));
    if (repeat && /^reconnect attempt/.test(e.text)) open[key] = out.length - 1;
    else delete open[key];
  });
  return out;
}
// Each activity row is a button that opens the event in full, with links to its server.
function eventItem(e) {
  ui.evGroups[e.seq] = e;
  const li = h('li', 'act-li');
  const row = h('button', 'act-btn');
  row.type = 'button';
  row.dataset.act = 'event-open';
  row.dataset.seq = String(e.seq);
  li.appendChild(row);
  const t = h('time', 'act-time', Charts.clock(Date.parse(e.ts)));
  t.dateTime = e.ts;
  t.title = new Date(e.ts).toLocaleString();
  row.appendChild(t);
  const kind = Object.prototype.hasOwnProperty.call(EVENT_TONE, e.kind) && /failed|opened|lost|stopped|degraded/.test(e.text)
    ? EVENT_TONE[e.kind] : '';
  row.appendChild(h('span', 'act-kind' + (kind ? ' ' + kind : ''), e.kind));
  const cell = h('div', 'act-cell');
  const txt = h('span', 'act-text');
  if (e.server) {
    txt.appendChild(h('b', null, e.server));
    txt.appendChild(document.createTextNode(' '));
  }
  txt.appendChild(document.createTextNode(e.text));
  row.title = 'Show details';
  cell.appendChild(txt);
  if (e.folded) cell.appendChild(h('div', 'act-note', plural(e.folded, 'earlier failed attempt') + ' since ' + Charts.clock(Date.parse(e.since))));
  row.appendChild(cell);
  return li;
}
function openEvent(seq) {
  const g = ui.evGroups[seq];
  if (!g) return;
  const records = g.items.map(ev => ({ ts: ev.ts, server: ev.server, message: ev.text, label: ev.kind }));
  openErrors({
    title: g.kind + (g.server ? ' · ' + g.server : ''),
    meta: records.length > 1 ? plural(records.length, 'event') + ' folded into this row · newest first' : 'Activity event',
    records,
  });
}
function renderActivity() {
  const grouped = groupEvents(ui.events);
  const list = ui.eventsAll ? grouped : grouped.slice(0, 8);
  const sig = [ui.eventsAll, list.map(e => [e.seq, e.folded]), grouped.length];
  if (!changed('activity', sig)) return;
  const ol = $('actList');
  ol.replaceChildren();
  if (!list.length) {
    const li = h('li', 'act-empty');
    li.appendChild(h('span', 'empty', 'Nothing happened in the last hour.'));
    ol.appendChild(li);
  }
  list.forEach(e => ol.appendChild(eventItem(e)));
  const more = $('actMore');
  more.classList.toggle('hidden', grouped.length <= 8);
  more.textContent = ui.eventsAll ? 'Show fewer' : 'Show all ' + grouped.length;
  more.setAttribute('aria-expanded', String(ui.eventsAll));
  $('actSub').textContent = 'last hour' + (ui.events.length >= 100 ? ' · newest 100' : '');
}

function factList(dl, rows) {
  dl.replaceChildren();
  rows.forEach(([k, v]) => {
    dl.appendChild(h('dt', null, k));
    const dd = h('dd');
    (Array.isArray(v) ? v : [v]).forEach(part => dd.appendChild(typeof part === 'string' ? document.createTextNode(part) : part));
    dl.appendChild(dd);
  });
}
function codeList(items) {
  const out = [];
  items.forEach((it, i) => {
    if (i) out.push(', ');
    out.push(h('code', 'mono', it));
  });
  return out;
}
const ROLE_TEXT = {
  hub: 'Hub · absorbs peer and leaf cells',
  peer: 'Peer · announces itself and absorbs other cells by ID order',
  leaf: 'Leaf · announces itself, absorbs no other cells',
};
function renderMesh() {
  const m = ui.status.mesh || {};
  const peers = (ui.status.organelles || []).filter(o => o.is_peer);
  if (!changed('mesh', [m, peers.map(p => [p.name, p.state])])) return;
  const dl = $('meshFacts');
  if (!m.enabled) {
    factList(dl, [['Mesh', 'Off. This cell does not announce itself or absorb other cells.']]);
    return;
  }
  let peerText = [String(peers.length)];
  peers.slice(0, 5).forEach(p => {
    peerText.push(' · ');
    peerText.push(h('code', 'mono', p.name));
    peerText.push(' ' + (STATE_LABEL[knownState(p.state)] || p.state).toLowerCase());
  });
  if (peers.length > 5) peerText.push(' · ' + (peers.length - 5) + ' more');
  factList(dl, [
    ['Cluster', m.cluster ? [h('code', 'mono', m.cluster)] : 'default'],
    ['This cell', ROLE_TEXT[m.role] || String(m.role || 'peer')],
    ['Discovery', m.mdns_enabled ? 'mDNS on' : 'mDNS off'],
    ['Loop guard', 'Max ' + plural(m.max_hops || 0, 'hop')],
    ['Peers', peerText],
  ]);
}
function renderAccess() {
  const a = ui.status.access;
  const dl = $('accFacts');
  if (!a) { if (changed('access', null)) factList(dl, [['Access', 'Not reported by this gateway version.']]); return; }
  if (!changed('access', a)) return;
  const origins = a.allowed_origins || [];
  let browsers;
  if (origins.length === 1 && origins[0] === '*') browsers = 'Any origin (check turned off)';
  else if (origins.length) browsers = ['Same origin and '].concat(codeList(origins));
  else browsers = 'Same origin only';
  let token;
  if (a.token_required) token = 'Required for every API endpoint';
  else if (a.allow_unauthenticated_control) token = 'Not set · control endpoints open without a token';
  else token = 'Not set · tool calls and registration are turned off';
  const policy = [];
  if ((a.policy_allow || []).length) policy.push('Allow ', ...codeList(a.policy_allow));
  if ((a.policy_deny || []).length) { if (policy.length) policy.push(' · '); policy.push('Deny ', ...codeList(a.policy_deny)); }
  if (policy.length) policy.push(' · ');
  policy.push('read-only ' + (a.policy_read_only ? 'on' : 'off'));
  if (a.policy_min_trust) {
    policy.push(' · minimum trust ' + a.policy_min_trust);
    if ((a.policy_approved_servers || []).length) policy.push(' (approved ', ...codeList(a.policy_approved_servers), ')');
  }
  const rows = [
    ['Listening', [h('code', 'mono', a.address || '?'), a.loopback ? ' · this machine only' : ' · reachable from the network']],
    ['Token', token],
    ['Browsers', browsers],
  ];
  const hosts = a.allowed_hosts || [];
  if (hosts.length) rows.push(['Host names', hosts.length === 1 && hosts[0] === '*' ? 'Any (check turned off)' : codeList(hosts)]);
  rows.push(['Policy', policy]);
  rows.push(['Hidden', a.hidden_by_policy ? plural(a.hidden_by_policy, 'tool') + ' blocked by policy' : 'No tools blocked by policy']);
  factList(dl, rows);
}

// ---------- servers table (shared by Overview and Servers) ----------
function pagerInto(foot, act, page, total, per, always) {
  const pages = Math.max(1, Math.ceil(total / per));
  if (!changed('pager-' + act, [page, total, pages])) return;
  foot.replaceChildren();
  if (pages <= 1 && !always) return;
  const start = page * per;
  foot.appendChild(h('span', null, total ? 'Showing ' + (start + 1) + '–' + Math.min(start + per, total) + ' of ' + total : 'Nothing to show'));
  const nav = h('div', 'pager-btns');
  const btn = (label, dir, disabled) => {
    const b = h('button', 'btn btn-small', label);
    b.type = 'button';
    b.dataset.act = act;
    b.dataset.dir = String(dir);
    b.disabled = disabled;
    return b;
  };
  nav.appendChild(btn('Previous', -1, page === 0));
  nav.appendChild(h('span', null, 'Page ' + (page + 1) + ' of ' + pages));
  nav.appendChild(btn('Next', 1, page >= pages - 1));
  foot.appendChild(nav);
}

function renderServerControls(rows) {
  const problems = rows.filter(needsAttention).length;
  document.querySelectorAll('[data-server-controls]').forEach(box => {
    const sig = [rows.length, problems, ui.filter, ui.registerOpen === box.dataset.serverControls];
    if (!changed('ctl-' + box.dataset.serverControls, sig)) return;
    box.replaceChildren();
    const seg = h('div', 'seg');
    seg.setAttribute('role', 'group');
    seg.setAttribute('aria-label', 'Filter servers');
    [['all', 'All ' + rows.length], ['problems', 'Needs attention ' + problems]].forEach(([key, label]) => {
      const b = h('button', null, label);
      b.dataset.act = 'filter';
      b.dataset.filter = key;
      b.setAttribute('aria-pressed', String(ui.filter === key));
      seg.appendChild(b);
    });
    box.appendChild(seg);
    const add = h('button', 'btn btn-outline', 'Add server');
    add.dataset.act = 'open-register';
    add.dataset.slot = box.dataset.serverControls;
    add.setAttribute('aria-expanded', String(ui.registerOpen === box.dataset.serverControls));
    box.appendChild(add);
  });
}

function renderServerTables(rows) {
  const sorted = sortRows(rows);
  const shown = ui.filter === 'problems' ? sorted.filter(needsAttention) : sorted;
  document.querySelectorAll('[data-servers-table]').forEach(table => {
    const where = table.dataset.serversTable;
    const per = where === 'overview' ? OVERVIEW_ROWS : SERVER_ROWS;
    const key = where === 'overview' ? 'ovPage' : 'srvPage';
    ui[key] = Math.max(0, Math.min(ui[key], Math.ceil(shown.length / per) - 1));
    const list = shown.slice(ui[key] * per, (ui[key] + 1) * per);
    const sig = list.map(r => [r.name === ui.selServer, r.name, r.state, r.exhausted, r.tools, r.resources, r.source, r.trust, r.peer, r.rate === null ? null : Math.round(r.rate * 10), r.win, r.p95, r.nextRetry, r.sinceCalls, r.synced, r.lease, r.breaker.state, r.restarts]);
    if (!changed('tbl-' + where, [ui.filter, rows.length, ui[key], sig])) return;
    table.replaceChildren();
    const thead = h('thead');
    const hr = h('tr');
    [['Server', ''], ['State', ''], ['Source', ''], ['Calls/min', 'num'], ['Errors', 'num'], ['p95', 'num'], ['', '']].forEach(([label, cls], i) => {
      const th = h('th', cls, label);
      th.scope = 'col';
      if (i === 6) th.appendChild(h('span', 'hidden', 'Actions'));
      if (label === 'Errors') th.title = 'Failed calls, ' + minutesLabel(WINDOW_S);
      if (label === 'p95') th.title = 'p95 latency since start';
      hr.appendChild(th);
    });
    thead.appendChild(hr);
    table.appendChild(thead);
    const tbody = h('tbody');
    if (!list.length) {
      const tr = h('tr');
      const td = h('td', 'empty', rows.length ? 'No servers need attention.' : 'No servers yet. Start an MCP server on Docker or the LAN, or use Add server.');
      td.colSpan = 7;
      tr.appendChild(td);
      tbody.appendChild(tr);
    }
    list.forEach(r => {
      const tr = h('tr');
      if (where === 'servers' && r.name === ui.selServer) tr.className = 'is-selected';
      const th = h('th');
      th.scope = 'row';
      const nb = h('button', 'name-btn srv-name', r.name);
      nb.type = 'button';
      nb.dataset.act = 'select-server';
      nb.dataset.server = r.name;
      nb.title = 'Show details for ' + r.name;
      th.appendChild(nb);
      const sub = [r.peer ? 'Peer cell' : '', plural(r.tools, 'tool'), r.resources ? plural(r.resources, 'resource') : '', r.transport].filter(Boolean).join(' · ');
      const subEl = h('div', 'srv-sub', sub);
      if (r.lease) {
        subEl.appendChild(document.createTextNode(' · '));
        subEl.appendChild(liveTime('lease', r.lease));
      }
      th.appendChild(subEl);
      tr.appendChild(th);

      const st = h('td');
      st.appendChild(stateNode(r.state));
      st.appendChild(stateDetail(r));
      tr.appendChild(st);
      tr.appendChild(h('td', 'muted', r.trust ? r.source + ' · ' + r.trust : r.source));
      tr.appendChild(h('td', 'num', r.rate === null ? '–' : r.rate < 10 && r.rate > 0 ? r.rate.toFixed(1) : Charts.num(r.rate)));
      const errTd = h('td', 'num');
      if (r.win && r.win.calls) {
        const ratio = r.win.errors / r.win.calls;
        errTd.textContent = Charts.pct(r.win.errors, r.win.calls);
        if (ratio >= 0.1) errTd.classList.add('txt-bad'); else if (ratio > 0) errTd.classList.add('txt-warn');
        errTd.title = r.win.errors + ' of ' + r.win.calls + ' calls, ' + minutesLabel(r.winSec);
      } else {
        errTd.textContent = '–';
        errTd.classList.add('muted');
        errTd.title = 'No calls in the ' + minutesLabel(r.winSec || WINDOW_S);
      }
      tr.appendChild(errTd);
      tr.appendChild(h('td', 'num' + (r.p95 ? '' : ' muted'), r.p95 ? Charts.ms(r.p95) : '–'));
      const act = h('td', 'actions-cell');
      const btn = h('button', 'menu-btn', '⋯');
      btn.dataset.act = 'row-menu';
      btn.dataset.server = r.name;
      btn.dataset.canRetry = canRetry(r) ? retryLabel(r) : '';
      btn.setAttribute('aria-label', 'Actions for ' + r.name);
      btn.setAttribute('aria-haspopup', 'menu');
      btn.setAttribute('aria-expanded', 'false');
      act.appendChild(btn);
      tr.appendChild(act);
      tbody.appendChild(tr);
    });
    table.appendChild(tbody);
  });
  tickCountdowns();
  // Both lists page instead of growing. The Servers tab always shows its pager line so the
  // card keeps one height; the Overview card already matches the charts beside it.
  pagerInto($('ovSrvFoot'), 'ov-page', ui.ovPage, shown.length, OVERVIEW_ROWS, false);
  pagerInto($('srvFoot'), 'srv-page', ui.srvPage, shown.length, SERVER_ROWS, true);
  $('srvSub').textContent = rows.length ? plural(rows.length, 'server') + ' · rates over the ' + minutesLabel(WINDOW_S) : '';
}

// Second line under a server's state: why it is in that state, or when it last synced.
function stateDetail(r) {
  const sub = h('span', 'state-sub');
  const restarts = r.restarts ? plural(r.restarts, 'restart') : '';
  if (r.state === 'healthy') {
    if (r.synced) sub.appendChild(liveTime('ago', r.synced, 'Synced '));
    return sub;
  }
  const parts = [];
  if (r.nextRetry && r.nextRetry > Date.now()) parts.push(liveTime('retry', r.nextRetry, 'Retry in '));
  else if (r.breaker.state === 'open') parts.push(document.createTextNode('Breaker open'));
  else if (r.breaker.state === 'half_open') parts.push(document.createTextNode('Breaker half-open'));
  if (restarts) parts.push(document.createTextNode(restarts));
  parts.forEach((p, i) => {
    if (i) sub.appendChild(document.createTextNode(' · '));
    sub.appendChild(p);
  });
  return sub;
}

function renderRegisterSlots() {
  document.querySelectorAll('[data-register-slot]').forEach(slot => {
    const open = ui.registerOpen === slot.dataset.registerSlot;
    if (open && !slot.firstChild) {
      slot.appendChild($('tplRegister').content.cloneNode(true));
      const form = slot.querySelector('form');
      form.querySelectorAll('.reg-field').forEach((f, i) => {
        const id = 'reg-' + slot.dataset.registerSlot + '-' + i;
        f.querySelector('label').htmlFor = id;
        f.querySelector('input, select').id = id;
      });
      form.querySelector('input').focus();
    } else if (!open && slot.firstChild) {
      slot.replaceChildren();
    }
  });
}

// ---------- tools view ----------
function toolCalls() {
  const map = {};
  ((ui.status && ui.status.metrics && ui.status.metrics.tools) || []).forEach(t => { map[t.tool] = t; });
  return map;
}
// The whole catalog, without schemas; a tool's schema is fetched when it is picked.
async function refreshTools() {
  try {
    const r = await api('/api/v1/tools?limit=5000&schema=0');
    if (!r.ok) return;
    const data = await r.json();
    ui.tools = data.tools || [];
    ui.toolsTotal = ui.status ? ui.status.total_tools : ui.tools.length;
    ui.memo.toolList = ui.memo.catGroups = null;
    if (ui.status) renderAll();
    if (ui.pendingPick) { const name = ui.pendingPick; ui.pendingPick = ''; pickTool(name); }
  } catch (e) { /* ignore */ }
}
function shortToolName(t) {
  const p = t.server + '__';
  return t.name.startsWith(p) ? t.name.slice(p.length) : t.name;
}
function toolMatches(t, q) {
  if (!q) return true;
  return t.name.toLowerCase().includes(q) || (t.title || '').toLowerCase().includes(q) || (t.description || '').toLowerCase().includes(q);
}
function renderCatGroups() {
  const counts = {};
  ui.tools.forEach(t => { counts[t.server] = (counts[t.server] || 0) + 1; });
  const servers = Object.keys(counts).sort((a, b) => counts[b] - counts[a] || a.localeCompare(b));
  if (ui.toolGroup !== 'all' && !counts[ui.toolGroup]) ui.toolGroup = 'all';
  if (!changed('catGroups', [servers.map(s => [s, counts[s]]), ui.toolGroup])) return;
  const box = $('catGroups');
  box.replaceChildren();
  [['all', 'All', ui.tools.length]].concat(servers.map(s => [s, serverLabel(s), counts[s]])).forEach(([key, label, n]) => {
    const b = h('button', null, label);
    b.type = 'button';
    b.dataset.act = 'tool-group';
    b.dataset.group = key;
    b.setAttribute('aria-pressed', String(ui.toolGroup === key));
    b.appendChild(h('span', 'cnt', n));
    box.appendChild(b);
  });
}
// Grouped by server; inside a group, tools that were called come first, busiest first.
function renderToolList() {
  const calls = toolCalls();
  const q = $('toolQuery').value.trim().toLowerCase();
  const shown = ui.tools.filter(t => (ui.toolGroup === 'all' || t.server === ui.toolGroup) && toolMatches(t, q));
  const sig = [ui.toolGroup, q, shown.map(t => t.name), ui.selected && ui.selected.name, shown.map(t => calls[t.name] ? [calls[t.name].calls, calls[t.name].errors] : 0)];
  if (!changed('toolList', sig)) return;
  const list = $('toolList');
  list.replaceChildren();
  if (!shown.length) {
    list.appendChild(h('li', 'empty', q ? 'No tools match this search.' : 'No tools available yet.'));
    return;
  }
  const groups = {};
  shown.forEach(t => { (groups[t.server] = groups[t.server] || []).push(t); });
  Object.keys(groups).sort((a, b) => groups[b].length - groups[a].length || a.localeCompare(b)).forEach(server => {
    const items = groups[server].sort((a, b) => {
      const ca = calls[a.name] ? calls[a.name].calls : 0, cb = calls[b.name] ? calls[b.name].calls : 0;
      return cb - ca || a.name.localeCompare(b.name);
    });
    const used = items.filter(t => calls[t.name]).length;
    const head = h('li', 'tl-group');
    head.appendChild(h('b', null, serverLabel(server)));
    head.appendChild(h('span', null, plural(items.length, 'tool') + (used ? ' · ' + used + ' called' : '')));
    list.appendChild(head);
    items.forEach(t => {
      const li = h('li');
      const b = h('button', 'tool-pick');
      b.type = 'button';
      b.dataset.tool = t.name;
      b.title = t.name;
      b.setAttribute('aria-pressed', String(!!(ui.selected && ui.selected.name === t.name)));
      const top = h('span', 'tp-top');
      top.appendChild(h('span', 'tp-name', shortToolName(t)));
      const c = calls[t.name];
      const failed = c && c.errors;
      top.appendChild(h('span', 'tp-calls' + (failed ? ' bad' : ''), c ? plural(c.calls, 'call') + (failed ? ' · ' + failed + ' failed' : '') : 'Not called'));
      b.appendChild(top);
      if (t.description) b.appendChild(h('span', 'tp-desc', t.description));
      li.appendChild(b);
      list.appendChild(li);
    });
  });
}
function renderToolsHeader() {
  const s = ui.status;
  if (ui.toolsTotal !== undefined && s.total_tools !== ui.toolsTotal) { ui.toolsTotal = s.total_tools; refreshTools(); }
  const servers = (s.organelles || []).filter(o => o.tool_count > 0).length;
  const used = ((s.metrics || {}).tools || []).filter(t => t.calls > 0 && !SPECIAL[t.tool]).length;
  const hidden = (s.access || {}).hidden_by_policy || 0;
  $('stMetrics').textContent = used + ' called';
  $('stCatalog').textContent = String(ui.tools.length || s.total_tools || 0);
  $('catSub').textContent = plural(ui.tools.length || s.total_tools || 0, 'tool') + ' from ' + plural(servers, 'server') + ' · ' + used + ' called'
    + (hidden ? ' · ' + hidden + ' hidden by policy' : '');
}
function renderToolSummary() {
  const s = ui.status;
  const tools = ((s.metrics || {}).tools || []);
  const calls = tools.reduce((a, t) => a + t.calls, 0);
  const errors = tools.reduce((a, t) => a + t.errors, 0);
  const failing = tools.filter(t => t.errors > 0).sort((a, b) => b.errors - a.errors);
  const used = tools.filter(t => t.calls > 0 && !SPECIAL[t.tool]).length;
  if (!changed('toolSummary', [calls, errors, used, s.total_tools, ui.tools.length, failing.map(t => [t.tool, t.errors])])) return;
  $('tUsed').textContent = Charts.num(used);
  $('tUsedSub').textContent = 'of ' + plural(ui.tools.length || s.total_tools || 0, 'tool') + ' in the catalog';
  $('tCalls').textContent = Charts.num(calls);
  const ok = $('tOk');
  ok.textContent = calls ? Charts.pct(calls - errors, calls) : '–';
  ok.classList.toggle('bad', calls > 0 && errors / calls >= 0.1);
  $('tOkSub').textContent = calls ? plural(errors, 'failed call') : 'No calls yet';
  const f = $('tFail');
  f.textContent = Charts.num(failing.length);
  f.classList.toggle('bad', failing.length > 0);
  $('tFailSub').textContent = failing.length ? 'Most: ' + clip(toolLabel(failing[0].tool), 40) : 'Nothing failed';
}

function schemaType(p) {
  let t = p && p.type;
  if (Array.isArray(t)) t = t.find(x => x !== 'null') || t[0];
  if (p && Array.isArray(p.enum) && p.enum.length) return 'enum';
  return ['string', 'number', 'integer', 'boolean', 'object', 'array'].includes(t) ? t : 'json';
}
async function selectTool(name) {
  const tool = ui.tools.find(t => t.name === name);
  if (!tool) return;
  ui.selected = tool;
  ui.jsonMode = false;
  ui.memo.toolList = ui.memo.toolStats = null;
  renderToolList();
  $('runnerEmpty').classList.add('hidden');
  $('runnerBody').classList.remove('hidden');
  $('rMeta').textContent = serverLabel(tool.server) + ' · ' + (tool.read_only ? 'read-only' : 'can change data');
  $('rName').textContent = tool.name;
  $('rDesc').textContent = tool.description || 'No description provided.';
  $('rWarn').classList.toggle('hidden', !!tool.read_only);
  $('rResult').classList.add('hidden');
  $('rJsonWrap').classList.add('hidden');
  $('rForm').classList.remove('hidden');
  $('rToggleJson').textContent = 'Edit as JSON';
  $('rForm').replaceChildren(h('p', 'no-fields', 'Loading inputs…'));
  ui.memo.toolLat = null;
  renderToolStats();
  renderToolLatency();
  $('runner').scrollTop = 0;
  let schema = tool.input_schema;
  if (!schema) {
    try {
      const r = await api('/api/v1/tools?name=' + encodeURIComponent(name));
      const data = r.ok ? await r.json() : {};
      const full = (data.tools || [])[0];
      schema = (full && full.input_schema) || {};
      tool.input_schema = schema;
    } catch (e) { schema = {}; }
  }
  if (ui.selected === tool) buildForm(schema);
}
// How the picked tool has been doing, shown above its inputs.
function renderToolStats() {
  const dl = $('rStats');
  if (!ui.selected || !ui.status) return;
  const t = toolCalls()[ui.selected.name];
  if (!changed('toolStats', [ui.selected.name, t && [t.calls, t.errors, t.p50_latency_ms, t.p95_latency_ms, t.last_error_at]])) return;
  dl.replaceChildren();
  const cell = (k, v, cls) => {
    const d = h('div', cls);
    d.appendChild(h('dt', null, k));
    const dd = h('dd');
    if (v instanceof Node) dd.appendChild(v); else dd.textContent = v;
    d.appendChild(dd);
    dl.appendChild(d);
    return dd;
  };
  cell('Calls', t ? Charts.num(t.calls) : '0');
  const ok = cell('Success', t && t.calls ? Charts.pct(t.calls - t.errors, t.calls) : '–');
  if (t && t.errors) ok.classList.add(t.errors / t.calls >= 0.1 ? 'txt-bad' : 'txt-warn');
  cell('p50', t && t.calls ? Charts.ms(t.p50_latency_ms) : '–');
  cell('p95', t && t.calls ? Charts.ms(t.p95_latency_ms) : '–');
  if (t && t.last_error) {
    cell('Last error', errButton(t.last_error, Date.parse(t.last_error_at), 'tool-errors', { tool: t.tool }), 'wide');
  }
  tickCountdowns();
}
function buildForm(schema) {
  const form = $('rForm');
  form.replaceChildren();
  const props = (schema && schema.properties) || {};
  const required = new Set(Array.isArray(schema.required) ? schema.required : []);
  const names = Object.keys(props).sort((a, b) => (required.has(b) ? 1 : 0) - (required.has(a) ? 1 : 0));
  if (!names.length) {
    form.appendChild(h('p', 'no-fields', 'This tool takes no arguments.'));
    return;
  }
  names.forEach((name, i) => {
    const p = props[name] || {};
    const kind = schemaType(p);
    const req = required.has(name);
    const id = 'f' + i;
    const fld = h('div', 'fld');
    const label = h('label', null, name + ' ');
    label.htmlFor = id;
    label.appendChild(h('span', 'hint', (kind === 'enum' ? 'one of ' + p.enum.length : kind === 'json' ? 'JSON' : kind) + ' · ' + (req ? 'required' : 'optional')));
    fld.appendChild(label);
    let input;
    if (kind === 'enum') {
      input = document.createElement('select');
      if (!req) input.appendChild(new Option('Not set', ''));
      p.enum.forEach(v => input.appendChild(new Option(String(v), JSON.stringify(v))));
    } else if (kind === 'boolean') {
      input = document.createElement('select');
      if (!req) input.appendChild(new Option('Not set', ''));
      input.appendChild(new Option('true', 'true'));
      input.appendChild(new Option('false', 'false'));
    } else if (kind === 'object' || kind === 'array' || kind === 'json') {
      input = document.createElement('textarea');
      input.rows = 3;
      input.className = 'mono';
      input.spellcheck = false;
      input.placeholder = kind === 'array' ? '[ ]' : '{ }';
      fld.classList.add('wide');
    } else {
      input = document.createElement('input');
      input.type = kind === 'number' || kind === 'integer' ? 'number' : 'text';
      if (kind === 'integer') input.step = '1';
      if (kind === 'number') input.step = 'any';
      input.autocomplete = 'off';
    }
    input.id = id;
    input.dataset.field = name;
    input.dataset.kind = kind;
    if (req) input.dataset.required = '1';
    if (p.default !== undefined) {
      if (kind === 'enum') input.value = JSON.stringify(p.default);
      else if (kind === 'object' || kind === 'array' || kind === 'json') input.value = JSON.stringify(p.default, null, 2);
      else input.value = String(p.default);
    }
    fld.appendChild(input);
    if (p.description) fld.appendChild(h('span', 'help', p.description));
    const ferr = h('span', 'ferr');
    ferr.id = id + '-err';
    input.setAttribute('aria-describedby', ferr.id);
    fld.appendChild(ferr);
    form.appendChild(fld);
  });
}
function collectArgs(strict) {
  const args = {};
  let ok = true;
  $('rForm').querySelectorAll('[data-field]').forEach(input => {
    const name = input.dataset.field, kind = input.dataset.kind;
    const err = $(input.id + '-err');
    err.textContent = '';
    const raw = input.value;
    if (raw === '' || raw === undefined) {
      if (strict && input.dataset.required) { err.textContent = 'Required'; ok = false; }
      return;
    }
    try {
      if (kind === 'number' || kind === 'integer') {
        const n = Number(raw);
        if (isNaN(n) || (kind === 'integer' && !Number.isInteger(n))) throw new Error(kind === 'integer' ? 'Enter a whole number' : 'Enter a number');
        args[name] = n;
      } else if (kind === 'boolean') {
        args[name] = raw === 'true';
      } else if (kind === 'enum' || kind === 'object' || kind === 'array' || kind === 'json') {
        args[name] = JSON.parse(raw);
      } else {
        args[name] = raw;
      }
    } catch (e) {
      if (strict) { err.textContent = e instanceof SyntaxError ? 'Not valid JSON' : e.message; ok = false; }
    }
  });
  return { args, ok };
}
function fillForm(args) {
  $('rForm').querySelectorAll('[data-field]').forEach(input => {
    const name = input.dataset.field, kind = input.dataset.kind;
    if (!(name in args)) { input.value = ''; return; }
    const v = args[name];
    if (kind === 'enum') input.value = JSON.stringify(v);
    else if (kind === 'object' || kind === 'array' || kind === 'json') input.value = JSON.stringify(v, null, 2);
    else input.value = String(v);
  });
}
function toggleJson() {
  const msg = $('rStatus');
  if (!ui.jsonMode) {
    $('rJson').value = JSON.stringify(collectArgs(false).args, null, 2);
    ui.jsonMode = true;
  } else {
    let parsed;
    try { parsed = JSON.parse($('rJson').value || '{}'); } catch (e) { parsed = null; }
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      $('rResult').classList.remove('hidden');
      msg.textContent = 'Fix the JSON before switching back to the form';
      msg.className = 'txt-bad';
      $('rOut').textContent = 'Arguments must be a JSON object.';
      return;
    }
    fillForm(parsed);
    ui.jsonMode = false;
  }
  $('rJsonWrap').classList.toggle('hidden', !ui.jsonMode);
  $('rForm').classList.toggle('hidden', ui.jsonMode);
  $('rToggleJson').textContent = ui.jsonMode ? 'Edit as form' : 'Edit as JSON';
}
function formatResult(res) {
  const content = (res && res.content) || [];
  if (content.length && content.every(c => c.type === 'text')) {
    const txt = content.map(c => c.text).join('\n');
    try { return JSON.stringify(JSON.parse(txt), null, 2); } catch (e) { return txt; }
  }
  return JSON.stringify(res, null, 2);
}
async function runTool() {
  const tool = ui.selected;
  if (!tool) return;
  let args;
  if (ui.jsonMode) {
    try { args = JSON.parse($('rJson').value || '{}'); } catch (e) { showResult('txt-bad', 'Arguments are not valid JSON', e.message); return; }
  } else {
    const c = collectArgs(true);
    if (!c.ok) { showResult('txt-bad', 'Check the highlighted fields', ''); return; }
    args = c.args;
  }
  const btn = $('rRun');
  btn.disabled = true;
  btn.textContent = 'Running…';
  const t0 = performance.now();
  try {
    const r = await postJSON('/api/v1/tools/call', { name: tool.name, arguments: args });
    const took = Charts.ms(performance.now() - t0);
    const body = await r.text();
    if (!r.ok) {
      showResult('txt-bad', 'Failed in ' + took + ' · HTTP ' + r.status, body);
    } else {
      let res;
      try { res = JSON.parse(body); } catch (e) { res = null; }
      if (res && res.isError) showResult('txt-bad', 'Tool reported an error · ' + took, formatResult(res));
      else showResult('txt-ok', 'Succeeded in ' + took, res ? formatResult(res) : body);
    }
  } catch (e) {
    showResult('txt-bad', 'Request failed', String(e));
  } finally {
    btn.disabled = false;
    btn.textContent = 'Run tool';
    setTimeout(refreshStatus, 300);
  }
}
function showResult(cls, status, out) {
  $('rResult').classList.remove('hidden');
  const s = $('rStatus');
  s.textContent = status;
  s.className = cls;
  $('rOut').textContent = out || '';
}
function renderToolLatency() {
  const wrap = $('rLatWrap');
  if (!ui.selected || !ui.status) { wrap.classList.add('hidden'); return; }
  const m = ui.status.metrics || {};
  const t = (m.tools || []).find(x => x.tool === ui.selected.name);
  if (!t || !t.calls) { wrap.classList.add('hidden'); return; }
  wrap.classList.remove('hidden');
  const svg = $('rLat');
  if (!changed('toolLat', [svg.getBoundingClientRect().width, t.tool, t.latency_buckets])) return;
  $('rLatSub').textContent = plural(t.calls, 'call') + ' · estimated from fixed buckets';
  Charts.histogram(svg, t.latency_buckets || [], m.latency_bucket_bounds_ms || [], [
    { label: 'p50', value: t.p50_latency_ms },
    { label: 'p95', value: t.p95_latency_ms },
  ]);
}

// One row of tool metrics. Numbers line up under right-aligned headers; the last error
// is one line and opens the drill-down.
const METRIC_PAGE = 20;
const SERVER_TOOL_ROWS = 10;
const METRIC_COLS = [['Tool', ''], ['Calls', 'num'], ['Success', 'num'], ['p50', 'num'], ['p95', 'num'], ['Last error', 'err-cell']];
function metricsHead(table, cols) {
  const thead = h('thead');
  const hr = h('tr');
  cols.forEach(([l, c]) => {
    const th = h('th', c, l);
    th.scope = 'col';
    hr.appendChild(th);
  });
  thead.appendChild(hr);
  table.appendChild(thead);
}
function metricRow(t, withP50) {
  const tr = h('tr');
  const th = h('th', 'tool-cell');
  th.scope = 'row';
  if (SPECIAL[t.tool]) th.textContent = toolLabel(t.tool);
  else {
    const b = h('button', 'name-btn mono', t.tool);
    b.type = 'button';
    b.dataset.act = 'pick-tool';
    b.dataset.tool = t.tool;
    b.title = 'Show in the tool catalog';
    th.appendChild(b);
  }
  tr.appendChild(th);
  tr.appendChild(h('td', 'num', Charts.num(t.calls)));
  const ok = h('td', 'num', t.calls ? Charts.pct(t.calls - t.errors, t.calls) : '–');
  if (t.errors) {
    ok.classList.add(t.errors / t.calls >= 0.1 ? 'txt-bad' : 'txt-warn');
    ok.appendChild(h('span', 'num-sub', plural(t.errors, 'failed', 'failed')));
  }
  tr.appendChild(ok);
  if (withP50) tr.appendChild(h('td', 'num', Charts.ms(t.p50_latency_ms)));
  tr.appendChild(h('td', 'num', Charts.ms(t.p95_latency_ms)));
  const le = h('td', 'err-cell');
  if (t.last_error) le.appendChild(errButton(t.last_error, Date.parse(t.last_error_at), 'tool-errors', { tool: t.tool }));
  else le.appendChild(h('span', 'muted', '–'));
  tr.appendChild(le);
  return tr;
}
function renderMetricsTable() {
  const m = ui.status.metrics || {};
  let rows = (m.tools || []).slice();
  if (ui.metricsServer) rows = rows.filter(t => t.server === ui.metricsServer);
  const q = $('metQuery').value.trim().toLowerCase();
  if (q) rows = rows.filter(t => toolLabel(t.tool).toLowerCase().includes(q));
  const failingCount = rows.filter(t => t.errors > 0).length;
  if (ui.metricsFailing) rows = rows.filter(t => t.errors > 0);
  rows.sort((a, b) => b.errors - a.errors || b.calls - a.calls || a.tool.localeCompare(b.tool));
  // One page at a time, so the table never runs on past the screen.
  const total = rows.length;
  const pages = Math.max(1, Math.ceil(total / METRIC_PAGE));
  ui.metricsPage = Math.max(0, Math.min(ui.metricsPage, pages - 1));
  const start = ui.metricsPage * METRIC_PAGE;
  rows = rows.slice(start, start + METRIC_PAGE);
  const sig = [ui.metricsServer, ui.metricsFailing, q, ui.metricsPage, total, failingCount, rows.map(t => [t.tool, t.calls, t.errors, t.p50_latency_ms, t.p95_latency_ms, t.last_error_at])];
  if (!changed('metrics', sig)) return;
  const fbox = $('metFilter');
  fbox.replaceChildren();
  if (ui.metricsServer) {
    const chip = h('span', 'chip', 'Server: ' + serverLabel(ui.metricsServer));
    const x = h('button', null, '×');
    x.dataset.act = 'clear-metrics-filter';
    x.setAttribute('aria-label', 'Show all servers');
    chip.appendChild(x);
    fbox.appendChild(chip);
  }
  const seg = h('div', 'seg');
  seg.setAttribute('role', 'group');
  seg.setAttribute('aria-label', 'Filter tools');
  [[false, 'All called'], [true, 'With errors ' + failingCount]].forEach(([key, label]) => {
    const b = h('button', null, label);
    b.type = 'button';
    b.dataset.act = 'met-filter';
    b.dataset.failing = key ? '1' : '';
    b.setAttribute('aria-pressed', String(ui.metricsFailing === key));
    seg.appendChild(b);
  });
  fbox.appendChild(seg);
  const table = $('metricsTable');
  table.replaceChildren();
  metricsHead(table, METRIC_COLS);
  const tbody = h('tbody');
  if (!rows.length) {
    const tr = h('tr');
    const td = h('td', 'empty', q ? 'No called tool matches this filter.' : ui.metricsFailing ? 'No tool has failed.' : ui.metricsServer ? 'No calls recorded for this server.' : 'No tool calls recorded yet.');
    td.colSpan = METRIC_COLS.length;
    tr.appendChild(td);
    tbody.appendChild(tr);
  }
  rows.forEach(t => tbody.appendChild(metricRow(t, true)));
  table.appendChild(tbody);
  const pager = $('metPager');
  pager.replaceChildren();
  if (total > METRIC_PAGE) {
    pager.appendChild(h('span', null, 'Showing ' + (start + 1) + '–' + (start + rows.length) + ' of ' + total));
    const nav = h('div', 'pager-btns');
    const btn = (label, dir, disabled) => {
      const b = h('button', 'btn btn-small', label);
      b.type = 'button';
      b.dataset.act = 'met-page';
      b.dataset.dir = String(dir);
      b.disabled = disabled;
      return b;
    };
    nav.appendChild(btn('Previous', -1, ui.metricsPage === 0));
    nav.appendChild(h('span', null, 'Page ' + (ui.metricsPage + 1) + ' of ' + pages));
    nav.appendChild(btn('Next', 1, ui.metricsPage >= pages - 1));
    pager.appendChild(nav);
  }
  tickCountdowns();
}

// ---------- server detail ----------
function renderServerDetail(rows) {
  const box = $('srvDetail');
  if (!rows.length) { box.classList.add('hidden'); return; }
  let r = rows.find(x => x.name === ui.selServer);
  if (!r) { r = sortRows(rows)[0]; ui.selServer = r.name; ui.memo['tbl-servers'] = null; }
  box.classList.remove('hidden');
  const m = ui.status.metrics || {};
  const o = (ui.status.organelles || []).find(x => x.name === r.name) || {};
  const sm = (m.servers || []).find(x => x.server === r.name) || {};
  const tools = (m.tools || []).filter(t => t.server === r.name);
  loadServerErrors(r.name, sm.errors || 0);
  renderServerEvents(r.name);
  const sig = [r.name, r.state, r.exhausted, r.lastError, r.restarts, r.breaker, r.synced, r.nextRetry, r.tools, r.resources, r.prompts,
    r.source, r.trust, o.endpoint, o.server_name, o.server_version, r.win, r.p95, r.rate === null ? null : Math.round(r.rate * 10),
    sm.calls, sm.errors, tools.map(t => [t.tool, t.calls, t.errors, t.p95_latency_ms, t.last_error_at])];
  if (!changed('srvDetail', sig)) return;

  $('sdMeta').textContent = [r.peer ? 'Peer cell' : '', r.transport, r.trust ? r.source + ' · ' + r.trust : r.source].filter(Boolean).join(' · ');
  $('sdName').textContent = r.name;
  const st = $('sdState');
  st.replaceChildren(stateNode(r.state));
  st.appendChild(stateDetail(r));

  const acts = $('sdActions');
  acts.replaceChildren();
  if (canRetry(r)) {
    const b = h('button', 'btn btn-primary', retryLabel(r));
    b.dataset.act = 'retry';
    b.dataset.server = r.name;
    acts.appendChild(b);
  }
  const ve = h('button', 'btn', 'View errors');
  ve.dataset.act = 'view-errors';
  ve.dataset.server = r.name;
  acts.appendChild(ve);
  const de = h('button', 'btn', 'Detach…');
  de.dataset.act = 'detach';
  de.dataset.server = r.name;
  acts.appendChild(de);

  const strip = $('sdStrip');
  strip.replaceChildren();
  const stat = (label, value, sub, bad) => {
    const c = h('div', 'strip-cell');
    c.appendChild(h('div', 'strip-label', label));
    c.appendChild(h('div', 'strip-value' + (bad ? ' bad' : ''), value));
    c.appendChild(h('div', 'strip-sub', sub));
    strip.appendChild(c);
  };
  stat('Calls per minute', r.rate === null ? '–' : r.rate < 10 && r.rate > 0 ? r.rate.toFixed(1) : Charts.num(r.rate), minutesLabel(r.winSec || WINDOW_S));
  const winBad = !!(r.win && r.win.calls && r.win.errors / r.win.calls >= 0.1);
  stat('Error rate', r.win && r.win.calls ? Charts.pct(r.win.errors, r.win.calls) : '–',
    r.win && r.win.calls ? r.win.errors + ' of ' + r.win.calls + ' calls · ' + minutesLabel(r.winSec) : 'No calls in the ' + minutesLabel(r.winSec || WINDOW_S), winBad);
  stat('p95 latency', r.p95 ? Charts.ms(r.p95) : '–', 'since start');
  stat('Calls', Charts.num(sm.calls || 0), sm.errors ? plural(sm.errors, 'failed call') + ' since start' : 'since start, none failed', false);

  const b = r.breaker || {};
  const breaker = [b.state ? b.state.replace('_', '-') : 'unknown'];
  if (b.consecutive_failures) breaker.push(plural(b.consecutive_failures, 'failure') + ' in a row');
  breaker.push(Charts.num(b.total_failures || 0) + ' failed / ' + Charts.num(b.total_successes || 0) + ' ok checks');
  const endpoint = o.endpoint ? h('code', null, o.endpoint) : 'Not shown';
  const facts = [
    ['Endpoint', endpoint],
    ['Reports as', o.server_name ? o.server_name + ' ' + versionText(o.server_version) : 'Not reported'],
    ['Catalog', [plural(r.tools, 'tool'), plural(r.resources, 'resource'), plural(r.prompts, 'prompt')].join(' · ')],
    ['Last synced', r.synced ? liveTime('ago', r.synced) : 'Never'],
    ['Restarts', String(r.restarts)],
    ['Circuit breaker', breaker.join(' · ')],
    ['Connection error', r.lastError ? errButton(r.lastError, 0, 'conn-error', { server: r.name }) : 'None'],
  ];
  if (r.lease) facts.push(['Lease', liveTime('lease', r.lease)]);
  kvRows($('sdFacts'), facts);

  const table = $('sdTools');
  table.replaceChildren();
  const cols = [['Tool', ''], ['Calls', 'num'], ['Success', 'num'], ['p95', 'num'], ['Last error', 'err-cell']];
  metricsHead(table, cols);
  const tbody = h('tbody');
  tools.sort((a, c) => c.errors - a.errors || c.calls - a.calls || a.tool.localeCompare(c.tool));
  if (!tools.length) {
    const tr = h('tr');
    const td = h('td', 'empty', 'No calls to this server\'s tools yet.');
    td.colSpan = cols.length;
    tr.appendChild(td);
    tbody.appendChild(tr);
  }
  tools.slice(0, SERVER_TOOL_ROWS).forEach(t => tbody.appendChild(metricRow(t, false)));
  table.appendChild(tbody);
  const foot = $('sdToolsFoot');
  foot.replaceChildren();
  if (tools.length > SERVER_TOOL_ROWS) {
    foot.appendChild(document.createTextNode('Showing the ' + SERVER_TOOL_ROWS + ' with the most errors and calls, of ' + tools.length + ' · '));
    const more = h('button', 'link-btn', 'See all in Tool metrics');
    more.type = 'button';
    more.dataset.act = 'met-server';
    more.dataset.server = r.name;
    foot.appendChild(more);
  }
  $('sdToolsSub').textContent = tools.length + ' of ' + plural(r.tools, 'tool') + ' called since start';
  tickCountdowns();
}
async function loadServerErrors(server, count) {
  const key = server + '|' + count;
  if (ui.srvErrors.key === key) return;
  ui.srvErrors.key = key;
  let list = [];
  try {
    const r = await api('/api/v1/errors?limit=20&server=' + encodeURIComponent(server));
    if (r.ok) list = (await r.json()).errors || [];
  } catch (e) { /* keep empty */ }
  if (ui.srvErrors.key !== key) return;
  ui.srvErrors.list = list;
  const ol = $('sdErrors');
  ol.replaceChildren();
  if (!list.length) {
    const li = h('li');
    li.appendChild(h('span', 'empty', 'No failed calls recorded for this server.'));
    ol.appendChild(li);
  }
  list.forEach((rec, i) => ol.appendChild(errItem(rec, i, 'srv-err-pick', false)));
  $('sdAllErrors').classList.toggle('hidden', !list.length);
}
function renderServerEvents(server) {
  const evs = groupEvents(ui.events.filter(e => e.server === server)).slice(0, 10);
  if (!changed('sdEvents', [server, evs.map(e => [e.seq, e.folded])])) return;
  const ol = $('sdEvents');
  ol.replaceChildren();
  if (!evs.length) {
    const li = h('li', 'act-empty');
    li.appendChild(h('span', 'empty', 'Nothing happened on this server in the last hour.'));
    ol.appendChild(li);
  }
  evs.forEach(e => ol.appendChild(eventItem(e, false)));
}

// ---------- error drill-down ----------
function errItem(rec, i, act, current) {
  const li = h('li');
  const b = h('button', 'err-item');
  b.type = 'button';
  b.dataset.act = act;
  b.dataset.idx = String(i);
  if (current) b.setAttribute('aria-current', 'true');
  const t = h('time', 'act-time', rec.ts ? Charts.clock(Date.parse(rec.ts)) : 'now');
  if (rec.ts) t.dateTime = rec.ts;
  b.appendChild(t);
  const p = parseError(rec.message);
  const top = h('span', 'ei-top');
  top.appendChild(h('span', 'err-kind' + (rec.label && !EVENT_BAD.test(rec.message) ? ' plain' : ''), rec.label || p.kind));
  top.appendChild(h('span', 'ei-tool', rec.tool ? toolLabel(rec.tool) : serverLabel(rec.server || '')));
  b.appendChild(top);
  b.appendChild(h('span', 'err-msg', p.summary));
  b.title = p.summary;
  li.appendChild(b);
  return li;
}
// Opens the dialog with errors from the gateway (by server or tool) or with given records.
async function openErrors(opts) {
  const d = ui.errDlg;
  d.opts = opts;
  d.idx = opts.idx || 0;
  d.records = opts.records || [];
  d.loading = !opts.records;
  $('edTitle').textContent = opts.title || (opts.tool ? toolLabel(opts.tool) : opts.server ? 'Errors from ' + serverLabel(opts.server) : 'Recent errors');
  const dlg = $('errDlg');
  if (!dlg.open) dlg.showModal();
  renderErrDialog();
  if (opts.records) return;
  const params = new URLSearchParams({ limit: '100' });
  if (opts.server) params.set('server', opts.server);
  if (opts.tool) params.set('tool', opts.tool);
  try {
    const r = await api('/api/v1/errors?' + params);
    d.records = r.ok ? ((await r.json()).errors || []) : [];
  } catch (e) { d.records = []; }
  if (d.opts !== opts) return;
  d.loading = false;
  renderErrDialog();
}
function renderErrDialog() {
  const d = ui.errDlg;
  const n = d.records.length;
  $('edMeta').textContent = d.loading ? 'Loading…' : d.opts.records ? (d.opts.meta || '') : n ? plural(n, 'failed call') + ' kept · newest first' : '';
  const ol = $('edList');
  ol.replaceChildren();
  if (!n && !d.loading) {
    const li = h('li');
    li.appendChild(h('span', 'empty', 'No failed calls kept. The gateway keeps the newest 200 across all tools.'));
    ol.appendChild(li);
  }
  d.records.forEach((rec, i) => ol.appendChild(errItem(rec, i, 'err-pick', i === d.idx)));
  renderErrDetail(d.records[d.idx]);
}
function renderErrDetail(rec) {
  const box = $('edParsed');
  const raw = $('edRaw');
  box.replaceChildren();
  $('edDetail').classList.toggle('hidden', !rec);
  if (!rec) return;
  const p = parseError(rec.message);
  box.appendChild(h('p', 'err-headline', p.summary));
  const facts = [];
  if (rec.label) facts.push(['Event', rec.label]);
  if (!rec.label || EVENT_BAD.test(rec.message)) facts.push(['Kind', p.kind]);
  if (rec.tool) facts.push(['Tool', toolLabel(rec.tool)]);
  if (rec.server) facts.push(['Server', serverLabel(rec.server)]);
  if (rec.ts) facts.push(['When', new Date(rec.ts).toLocaleString()]);
  if (rec.latency_ms !== undefined) facts.push(['Took', Charts.ms(rec.latency_ms)]);
  const dl = h('dl', 'kv');
  kvRows(dl, facts);
  box.appendChild(dl);
  if (p.json) {
    const sec = h('div');
    sec.appendChild(h('h3', 'h3', 'Fields'));
    if (p.json.prefix) sec.appendChild(h('p', 'err-note', p.json.prefix));
    const f = h('dl', 'kv');
    kvRows(f, flattenJSON(p.json.value, '', [], 0).map(([k, v]) => [k.replace(/^error\./, ''), clip(v, 600)]));
    f.querySelectorAll('dt').forEach(dt => dt.classList.add('mono', 'small'));
    sec.appendChild(f);
    box.appendChild(sec);
  } else if (p.chain.length) {
    const sec = h('div');
    sec.appendChild(h('h3', 'h3', 'Error chain'));
    sec.appendChild(h('p', 'err-note', 'Outermost step first. The last step is the root cause.'));
    const ol = h('ol', 'err-chain');
    p.chain.forEach(c => ol.appendChild(h('li', null, c)));
    sec.appendChild(ol);
    box.appendChild(sec);
  }
  if (rec.truncated) box.appendChild(h('p', 'err-note', 'The message was longer than 8 KB, so its end was cut.'));
  // Where to go next: the server's detail page and its failed calls.
  const srv = rec.server && (ui.status.organelles || []).some(o => o.name === rec.server) ? rec.server : '';
  if (srv || rec.tool) {
    const links = h('div', 'err-links');
    const link = (label, act, data) => {
      const b = h('button', 'btn btn-small', label);
      b.type = 'button';
      b.dataset.act = act;
      Object.keys(data).forEach(k => { b.dataset[k] = data[k]; });
      links.appendChild(b);
    };
    if (srv) link('Open ' + srv + ' details', 'select-server', { server: srv });
    if (srv && !ui.errDlg.opts.server) link('Failed calls on ' + srv, 'view-errors', { server: srv });
    if (rec.tool && !SPECIAL[rec.tool]) link('Open tool', 'pick-tool', { tool: rec.tool });
    box.appendChild(links);
  }
  raw.textContent = rec.message || '';
  const v = ui.errDlg.view;
  box.classList.toggle('hidden', v !== 'parsed');
  raw.classList.toggle('hidden', v !== 'raw');
  document.querySelectorAll('#edDetail [data-act="err-view"]').forEach(b => b.setAttribute('aria-pressed', String(b.dataset.mode === v)));
}

// ---------- data plane view ----------
function renderDataPlaneView() {
  const dp = ui.status.dataplane || {};
  $('dpSub').textContent = dp.enabled === false ? 'off' : 'results over ' + Charts.bytes(dp.threshold_bytes || 0) + ' are stored as handles';
  const svg = $('memChart');
  if (svg.getBoundingClientRect().width) {
    const pts = ui.history.map(p => ({ ts: p.ts, v: p.used_bytes }));
    if (changed('mem', [svg.getBoundingClientRect().width, pts.length, pts.length && pts[pts.length - 1]])) {
      Charts.line(svg, pts, Charts.bytes, 60 * 60e3);
    }
  }
  const facts = [
    ['Blobs stored', Charts.num(dp.total_blobs_stored || 0)],
    ['Bytes spilled to handles', Charts.bytes(dp.total_bytes_spilled || 0)],
    ['Bytes resolved back', Charts.bytes(dp.total_bytes_resolved || 0)],
    ['Zero-copy transfers', Charts.num(dp.total_zero_copy_transfers || 0)],
    ['Handles on disk', Charts.num(dp.disk_blobs || 0)],
  ];
  if (changed('facts', facts)) {
    const dl = $('dpFacts');
    dl.replaceChildren();
    facts.forEach(([k, v]) => { dl.appendChild(h('dt', null, k)); dl.appendChild(h('dd', null, v)); });
  }
}

// ---------- render loop ----------
function renderAll() {
  if (!ui.status) return;
  renderHeader();
  renderUpdated();
  const rows = serverRows();
  renderAttention(rows);
  renderStrip(rows);
  renderClients();
  renderServerControls(rows);
  renderServerTables(rows);
  renderRegisterSlots();
  renderDataPlaneSummary();
  if (ui.tab === 'overview') { renderCallsChart(); renderSlowest(); renderActivity(); renderMesh(); renderAccess(); }
  if (ui.tab === 'servers') renderServerDetail(rows);
  if (ui.tab === 'tools') { renderToolsHeader(); renderToolSummary(); renderCatGroups(); renderToolList(); renderMetricsTable(); renderToolStats(); renderToolLatency(); }
  if (ui.tab === 'dataplane') renderDataPlaneView();
}

function tickCountdowns() {
  document.querySelectorAll('[data-retry-at]').forEach(el => {
    const sec = Math.round((Number(el.dataset.retryAt) - Date.now()) / 1000);
    el.textContent = sec > 0 ? 'next retry in ' + (sec >= 120 ? Math.round(sec / 60) + ' min' : sec + ' s') : 'retrying now';
  });
  document.querySelectorAll('[data-live]').forEach(el => {
    const delta = (Number(el.dataset.ts) - Date.now()) / 1000;
    const kind = el.dataset.live;
    if (kind === 'ago') {
      el.textContent = el.dataset.prefix + (-delta < 45 ? 'just now' : durationText(-delta) + ' ago');
    } else if (kind === 'retry') {
      el.textContent = delta >= 1 ? el.dataset.prefix + durationText(Math.ceil(delta)) : 'Retrying now';
    } else if (kind === 'lease') {
      el.textContent = delta > 0 ? 'lease ends in ' + durationText(delta) : 'lease expired';
    }
  });
}

// ---------- tabs ----------
function showTab() {
  const [tab, sub] = (location.hash || '#overview').slice(1).split('/');
  ui.tab = ['overview', 'servers', 'tools', 'dataplane'].includes(tab) ? tab : 'overview';
  ui.toolsView = sub === 'catalog' ? 'catalog' : 'metrics';
  document.querySelectorAll('[data-tools-view]').forEach(v => v.classList.toggle('hidden', v.dataset.toolsView !== ui.toolsView));
  document.querySelectorAll('[data-subtab]').forEach(a => {
    if (a.dataset.subtab === ui.toolsView) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  });
  document.querySelectorAll('[data-view]').forEach(v => v.classList.toggle('hidden', v.dataset.view !== ui.tab));
  document.querySelectorAll('[data-tab]').forEach(a => {
    if (a.dataset.tab === ui.tab) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  });
  closeMenus();
  ['calls', 'slow', 'mem', 'toolLat', 'metrics', 'toolList', 'facts', 'activity', 'mesh', 'access', 'srvDetail', 'sdEvents',
    'toolSummary', 'catGroups', 'toolStats'].forEach(k => { ui.memo[k] = null; });
  if (ui.tab === 'servers') { ui.srvErrors.key = ''; refreshEvents(); }
  if (ui.tab === 'tools' && !ui.tools.length) refreshTools();
  renderAll();
}

// ---------- menus & popovers ----------
let openMenu = null;
function closeMenus() {
  if (openMenu) {
    openMenu.menu.remove();
    openMenu.button.setAttribute('aria-expanded', 'false');
    openMenu = null;
  }
}
function openRowMenu(button) {
  closeMenus();
  const server = button.dataset.server;
  const menu = h('div', 'menu');
  menu.setAttribute('role', 'menu');
  const item = (label, act, cls) => {
    const b = h('button', cls || null, label);
    b.setAttribute('role', 'menuitem');
    b.dataset.act = act;
    b.dataset.server = server;
    menu.appendChild(b);
  };
  if (button.dataset.canRetry) item(button.dataset.canRetry, 'retry');
  item('View errors', 'view-errors');
  item('Detach…', 'detach', 'danger');
  document.body.appendChild(menu);
  const r = button.getBoundingClientRect();
  const w = menu.offsetWidth, hgt = menu.offsetHeight;
  menu.style.left = Math.max(8, Math.min(window.innerWidth - w - 8, r.right - w)) + 'px';
  menu.style.top = (r.bottom + hgt + 8 > window.innerHeight ? Math.max(8, r.top - hgt - 4) : r.bottom + 4) + 'px';
  button.setAttribute('aria-expanded', 'true');
  openMenu = { menu, button };
  menu.querySelector('button').focus();
}
function togglePopover(btn, pop) {
  const open = pop.classList.contains('hidden');
  closePopovers();
  if (open) {
    pop.classList.remove('hidden');
    btn.setAttribute('aria-expanded', 'true');
    const first = pop.querySelector('input, button');
    if (first && first.id === 'authInput') { first.value = getToken(); first.focus(); }
  }
}
function closePopovers() {
  [['btnAlerts', 'alertsPop'], ['btnConnect', 'connectPop'], ['btnToken', 'tokenPop']].forEach(([b, p]) => {
    $(p).classList.add('hidden');
    $(b).setAttribute('aria-expanded', 'false');
  });
}

// ---------- actions ----------
async function retryServer(name, btn) {
  if (btn) { btn.disabled = true; btn.textContent = 'Retrying…'; }
  try {
    const r = await postJSON('/api/v1/servers/' + encodeURIComponent(name) + '/retry', {});
    if (btn && !r.ok) btn.textContent = r.status === 409 ? 'Already reconnecting' : 'Retry failed (' + r.status + ')';
  } catch (e) {
    if (btn) btn.textContent = 'Retry failed';
  }
  setTimeout(() => { ui.memo.attention = null; refreshStatus(); }, 1200);
}
async function detachServer(name) {
  if (!confirm('Detach "' + name + '" from the gateway? Its tools stop being available to clients.')) return;
  const r = await api('/api/v1/register/' + encodeURIComponent(name), { method: 'DELETE' });
  if (!r.ok) alert('Could not detach: ' + (await r.text()));
  setTimeout(refreshStatus, 300);
}
async function submitRegister(form) {
  const msg = form.querySelector('.reg-msg');
  const name = form.elements.name.value.trim();
  const url = form.elements.url.value.trim();
  if (!name || !url) { msg.textContent = 'Enter a name and a URL.'; return; }
  msg.textContent = '';
  const btn = form.querySelector('[type="submit"]');
  btn.disabled = true;
  try {
    const r = await postJSON('/api/v1/register', { name, url, transport: form.elements.transport.value });
    if (r.ok) {
      ui.registerOpen = '';
      ui.memo['ctl-overview'] = ui.memo['ctl-servers'] = null;
      setTimeout(refreshStatus, 400);
      renderAll();
    } else {
      msg.textContent = (await r.text()).trim() || 'Registration failed (' + r.status + ').';
    }
  } finally {
    btn.disabled = false;
  }
}
function viewErrors(server) {
  openErrors({ server });
}
function selectServer(name) {
  ui.selServer = name;
  ui.srvErrors.key = '';
  ui.memo.srvDetail = ui.memo.sdEvents = ui.memo['tbl-servers'] = null;
  if (location.hash !== '#servers') { location.hash = '#servers'; return; }
  renderAll();
  $('srvDetail').scrollIntoView({ block: 'start', behavior: 'smooth' });
}
// Jumps from a metrics row to the tool in the catalog, so it can be inspected or run.
function pickTool(name) {
  const tool = ui.tools.find(t => t.name === name);
  if (!tool) {
    // The catalog loads when the Tools tab first opens; pick the tool once it arrives.
    if (!ui.tools.length) ui.pendingPick = name;
    if (location.hash !== '#tools/catalog') location.hash = '#tools/catalog';
    return;
  }
  if (ui.toolGroup !== 'all' && ui.toolGroup !== tool.server) ui.toolGroup = tool.server;
  if (!toolMatches(tool, $('toolQuery').value.trim().toLowerCase())) $('toolQuery').value = '';
  ui.memo.catGroups = ui.memo.toolList = null;
  if (location.hash !== '#tools/catalog') location.hash = '#tools/catalog';
  renderAll();
  selectTool(name);
  // Scroll after the tab switch has laid out; a smooth scroll started earlier gets cut off.
  setTimeout(() => {
    $('catTitle').scrollIntoView({ block: 'start' });
    const list = $('toolList');
    const item = list.querySelector('[data-tool="' + CSS.escape(name) + '"]');
    if (item) list.scrollTop = item.offsetTop - list.offsetTop - 40;
  }, 80);
}

document.addEventListener('click', ev => {
  const t = ev.target;
  if (openMenu && !openMenu.menu.contains(t) && t !== openMenu.button) closeMenus();
  if (!t.closest('.pop-anchor')) closePopovers();
  const el = t.closest('[data-act]');
  if (!el) return;
  const act = el.dataset.act;
  if ((act === 'view-errors' || act === 'retry') && el.closest('#alertsPop')) closePopovers();
  if (act === 'filter') {
    ui.filter = el.dataset.filter;
    ui.ovPage = ui.srvPage = 0;
    renderAll();
  } else if (act === 'open-register') {
    ui.registerOpen = ui.registerOpen === el.dataset.slot ? '' : el.dataset.slot;
    ui.memo['ctl-overview'] = ui.memo['ctl-servers'] = null;
    renderAll();
  } else if (act === 'cancel-register') {
    ui.registerOpen = '';
    ui.memo['ctl-overview'] = ui.memo['ctl-servers'] = null;
    renderAll();
  } else if (act === 'row-menu') {
    if (openMenu && openMenu.button === el) closeMenus(); else openRowMenu(el);
  } else if (act === 'retry') {
    closeMenus();
    retryServer(el.dataset.server, el.closest('.menu') ? null : el);
  } else if (act === 'view-errors') {
    closeMenus();
    viewErrors(el.dataset.server);
  } else if (act === 'detach') {
    closeMenus();
    detachServer(el.dataset.server);
  } else if (act === 'clear-metrics-filter') {
    ui.metricsServer = '';
    ui.metricsPage = 0;
    ui.memo.metrics = null;
    renderAll();
  } else if (act === 'met-filter') {
    ui.metricsFailing = !!el.dataset.failing;
    ui.metricsPage = 0;
    renderAll();
  } else if (act === 'ov-page') {
    ui.ovPage += Number(el.dataset.dir) || 0;
    renderAll();
  } else if (act === 'srv-page') {
    ui.srvPage += Number(el.dataset.dir) || 0;
    renderAll();
  } else if (act === 'met-page') {
    ui.metricsPage += Number(el.dataset.dir) || 0;
    renderAll();
    $('metTitle').scrollIntoView({ block: 'nearest' });
  } else if (act === 'met-server') {
    ui.metricsServer = el.dataset.server;
    ui.metricsPage = 0;
    ui.memo.metrics = null;
    if (location.hash === '#tools') renderAll(); else location.hash = '#tools';
    window.scrollTo(0, 0);
  } else if (act === 'event-open') {
    openEvent(el.dataset.seq);
  } else if (act === 'select-server') {
    if ($('errDlg').open) $('errDlg').close();
    selectServer(el.dataset.server);
  } else if (act === 'pick-tool') {
    if ($('errDlg').open) $('errDlg').close();
    pickTool(el.dataset.tool);
  } else if (act === 'tool-group') {
    ui.toolGroup = el.dataset.group;
    renderAll();
    $('toolList').scrollTop = 0;
  } else if (act === 'tool-errors') {
    openErrors({ tool: el.dataset.tool });
  } else if (act === 'conn-error') {
    const r = (ui.status.organelles || []).find(o => o.name === el.dataset.server);
    if (r && r.last_error) openErrors({ title: 'Connection error · ' + r.name, records: [{ server: r.name, message: r.last_error }] });
  } else if (act === 'srv-err-pick') {
    openErrors({ server: ui.selServer, records: ui.srvErrors.list, idx: Number(el.dataset.idx) || 0, title: 'Errors from ' + serverLabel(ui.selServer) });
  } else if (act === 'err-pick') {
    ui.errDlg.idx = Number(el.dataset.idx) || 0;
    renderErrDialog();
    const cur = $('edList').querySelector('[aria-current="true"]');
    if (cur) cur.focus();
  } else if (act === 'err-view') {
    ui.errDlg.view = el.dataset.mode === 'raw' ? 'raw' : 'parsed';
    renderErrDetail(ui.errDlg.records[ui.errDlg.idx]);
  }
});
document.addEventListener('submit', ev => {
  ev.preventDefault();
  if (ev.target.classList.contains('register')) submitRegister(ev.target);
});
document.addEventListener('keydown', ev => {
  if (ev.key !== 'Escape') return;
  if (openMenu) { const b = openMenu.button; closeMenus(); b.focus(); }
  closePopovers();
});
window.addEventListener('scroll', () => closeMenus(), { passive: true });

$('btnAlerts').addEventListener('click', () => {
  togglePopover($('btnAlerts'), $('alertsPop'));
  if (!$('alertsPop').classList.contains('hidden')) markAlertsSeen();
});
$('btnConnect').addEventListener('click', () => togglePopover($('btnConnect'), $('connectPop')));
$('btnToken').addEventListener('click', () => {
  togglePopover($('btnToken'), $('tokenPop'));
  if (!$('tokenPop').classList.contains('hidden')) $('authNotice').classList.add('hidden');
});
$('btnSaveToken').addEventListener('click', () => {
  const tok = $('authInput').value.trim();
  if (tok) sessionStorage.setItem('cell_mcp_token', tok); else sessionStorage.removeItem('cell_mcp_token');
  renderTokenButton();
  closePopovers();
  ui.memo = {};
  refreshStatus(); refreshHistory(true); refreshTools(); refreshEvents();
});
$('btnClearToken').addEventListener('click', () => {
  sessionStorage.removeItem('cell_mcp_token');
  $('authInput').value = '';
  renderTokenButton();
  $('authMsg').textContent = 'Token cleared for this tab.';
});
$('authInput').addEventListener('keydown', ev => { if (ev.key === 'Enter') $('btnSaveToken').click(); });
document.querySelectorAll('[data-copy]').forEach(b => b.addEventListener('click', async () => {
  const src = $(b.dataset.copy);
  try {
    await navigator.clipboard.writeText(src.textContent);
    b.textContent = 'Copied';
  } catch (e) {
    const range = document.createRange();
    range.selectNodeContents(src);
    const sel = window.getSelection();
    sel.removeAllRanges();
    sel.addRange(range);
    b.textContent = 'Selected';
  }
  setTimeout(() => { b.textContent = 'Copy'; }, 1500);
}));
$('toolQuery').addEventListener('input', () => renderToolList());
$('metQuery').addEventListener('input', () => { ui.metricsPage = 0; renderMetricsTable(); });
$('sdAllErrors').addEventListener('click', () => openErrors({ server: ui.selServer }));
$('edClose').addEventListener('click', () => $('errDlg').close());
$('errDlg').addEventListener('click', ev => { if (ev.target === $('errDlg')) $('errDlg').close(); });
$('edCopy').addEventListener('click', async () => {
  const rec = ui.errDlg.records[ui.errDlg.idx];
  if (!rec) return;
  try { await navigator.clipboard.writeText(rec.message || ''); $('edCopy').textContent = 'Copied'; } catch (e) { $('edCopy').textContent = 'Copy failed'; }
  setTimeout(() => { $('edCopy').textContent = 'Copy raw'; }, 1500);
});
$('toolList').addEventListener('click', ev => {
  const b = ev.target.closest('[data-tool]');
  if (b) selectTool(b.dataset.tool);
});
$('rToggleJson').addEventListener('click', toggleJson);
$('authFix').addEventListener('click', ev => {
  ev.stopPropagation(); // the document handler would close the popover again
  $('authNotice').classList.add('hidden');
  window.scrollTo(0, 0);
  const pop = $('tokenPop');
  if (pop.classList.contains('hidden')) togglePopover($('btnToken'), pop);
  $('authInput').focus();
});
$('actMore').addEventListener('click', () => { ui.eventsAll = !ui.eventsAll; renderActivity(); });
$('rRun').addEventListener('click', runTool);
$('rForm').addEventListener('keydown', ev => {
  if (ev.key === 'Enter' && ev.target.tagName === 'INPUT') { ev.preventDefault(); runTool(); }
});
window.addEventListener('hashchange', showTab);
let resizeTimer = null;
window.addEventListener('resize', () => {
  clearTimeout(resizeTimer);
  resizeTimer = setTimeout(() => { ['calls', 'mem', 'toolLat'].forEach(k => { ui.memo[k] = null; }); renderAll(); }, 150);
});
document.addEventListener('visibilitychange', () => { if (!document.hidden) { refreshStatus(); refreshHistory(true); refreshEvents(); } });

// ---------- start ----------
$('epMCP').textContent = location.origin + '/mcp';
$('epSSE').textContent = location.origin + '/sse';
$('epReg').textContent = 'POST ' + location.origin + '/api/v1/register';
renderTokenButton();
showTab();
refreshStatus();
refreshHistory(true);
refreshEvents();
setInterval(() => { renderUpdated(); tickCountdowns(); }, 1000);
setInterval(() => {
  if (document.hidden) return;
  ui.ticks++;
  refreshStatus();
  if (ui.ticks % 100 === 0) refreshHistory(true);
  else if (ui.ticks % 3 === 0) refreshHistory(false);
  if (ui.ticks % 3 === 1 && (ui.tab === 'overview' || ui.tab === 'servers')) refreshEvents();
}, 3000);
