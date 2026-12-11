// Gateway dashboard. Polls /status every 3 s and /api/v1/metrics/history every 10 s.
// Rules: server-provided strings (server, tool, source, error text) only ever reach the DOM
// through textContent, option text or data-* attributes; events are wired with
// addEventListener (no inline handlers); dynamic class names come from fixed allowlists.

const $ = id => document.getElementById(id);
const STATES = [
  { key: 'healthy', label: 'Healthy' },
  { key: 'degraded', label: 'Degraded' },
  { key: 'isolated', label: 'Isolated' },
  { key: 'connecting', label: 'Connecting' },
  { key: 'stopped', label: 'Stopped' },
];
const STATE_KEYS = new Set(STATES.map(s => s.key));
const SPECIAL_SERVERS = {
  '__gateway__': 'gateway (built-in)',
  '__unknown__': 'unknown tool',
  '__other__': 'other (over tracking limit)',
};
const HISTORY_CAP = 360;

const ui = {
  status: null,
  history: [],          // HistoryPoint[], oldest first
  historyInterval: 10,
  sortKey: 'calls',
  sortDesc: true,
  selectedTool: '',
  memo: {},
  ticks: 0,
};

const origin = window.location.origin;
$('epMCP').textContent = origin + '/mcp';
$('epSSE').textContent = origin + '/sse';

// ---------- helpers ----------
function h(tag, cls, txt) {
  const node = document.createElement(tag);
  if (cls) node.className = cls;
  if (txt !== undefined && txt !== null) node.textContent = String(txt);
  return node;
}
function stateClass(state) { return 'st-' + (STATE_KEYS.has(state) ? state : 'stopped'); }
function stateLabel(state) { const s = STATES.find(x => x.key === state); return s ? s.label : String(state || 'unknown'); }
function serverLabel(name) { return SPECIAL_SERVERS[name] || name; }
function pct(v) { return (v * 100).toFixed(v > 0 && v < 0.1 ? 2 : 1) + '%'; }
function swatch(cls, shape) {
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('viewBox', '0 0 12 12');
  svg.setAttribute('class', 'sw ' + cls);
  svg.setAttribute('aria-hidden', 'true');
  const s = document.createElementNS(NS, shape === 'square' ? 'rect' : 'circle');
  if (shape === 'square') { s.setAttribute('x', 1); s.setAttribute('y', 1); s.setAttribute('width', 10); s.setAttribute('height', 10); s.setAttribute('rx', 2); }
  else { s.setAttribute('cx', 6); s.setAttribute('cy', 6); s.setAttribute('r', 5); }
  s.setAttribute('class', cls);
  svg.appendChild(s);
  return svg;
}
// Re-render only when the inputs changed, so hover tooltips are not torn down every poll.
function changed(key, data) {
  const sig = JSON.stringify(data);
  if (ui.memo[key] === sig) return false;
  ui.memo[key] = sig;
  return true;
}
function fmtUptime(sec) {
  const d = Math.floor(sec / 86400), hh = Math.floor((sec % 86400) / 3600), m = Math.floor((sec % 3600) / 60);
  return d ? d + 'd ' + hh + 'h' : hh ? hh + 'h ' + m + 'm' : m + 'm ' + (sec % 60) + 's';
}

// ---------- auth ----------
function getToken() { return sessionStorage.getItem('cell_mcp_token') || ''; }
function toggleAuthBar(forceShow) {
  const bar = $('authBar');
  const show = forceShow === true ? true : bar.classList.contains('hidden');
  bar.classList.toggle('hidden', !show);
  if (show) $('authInput').value = getToken();
}
function saveToken() {
  const tok = $('authInput').value.trim();
  if (tok) sessionStorage.setItem('cell_mcp_token', tok);
  else sessionStorage.removeItem('cell_mcp_token');
  $('authMsg').textContent = 'Saved.';
  ui.memo = {};
  refreshAll(true);
}
function clearToken() {
  sessionStorage.removeItem('cell_mcp_token');
  $('authInput').value = '';
  $('authMsg').textContent = 'Cleared.';
  refreshAll(true);
}
async function authFetch(url, opts = {}) {
  const headers = Object.assign({}, opts.headers || {});
  const tok = getToken();
  if (tok) headers['Authorization'] = 'Bearer ' + tok;
  const r = await fetch(url, Object.assign({}, opts, { headers }));
  if (r.status === 401) {
    toggleAuthBar(true);
    $('authMsg').textContent = '401 Unauthorized — enter valid Bearer token.';
  }
  return r;
}

// ---------- data loading ----------
async function refreshStatus() {
  try {
    const r = await authFetch('/status');
    if (!r.ok) { setLive(false, 'HTTP ' + r.status); return; }
    ui.status = await r.json();
    setLive(true);
    renderStatus();
  } catch (e) {
    setLive(false, 'gateway unreachable');
  }
}

async function refreshHistory(full) {
  try {
    const win = full ? 0 : 60;
    const r = await authFetch('/api/v1/metrics/history' + (win ? '?window=' + win : ''));
    if (!r.ok) return;
    const data = await r.json();
    ui.historyInterval = data.interval_seconds || 10;
    const pts = (data.points || []).map(p => Object.assign({}, p, { ts: Date.parse(p.ts) }));
    if (full) {
      ui.history = pts;
    } else {
      const last = ui.history.length ? ui.history[ui.history.length - 1].ts : -Infinity;
      for (const p of pts) if (p.ts > last) ui.history.push(p);
      if (ui.history.length > HISTORY_CAP) ui.history = ui.history.slice(-HISTORY_CAP);
    }
    renderHistory();
    if (ui.status) renderKPIs(ui.status);
  } catch (e) { /* the status poll reports connectivity */ }
}

function refreshAll(fullHistory) {
  refreshStatus();
  refreshHistory(fullHistory);
  refreshTools();
}

function setLive(ok, why) {
  const el = $('liveState');
  if (ok) {
    const d = new Date();
    el.textContent = 'Live · updated ' + d.toLocaleTimeString();
  } else {
    el.textContent = 'Offline (' + why + ') · retrying';
  }
}

// ---------- rendering: status ----------
function renderStatus() {
  const s = ui.status;
  $('cellMeta').textContent = (s.cell_name || s.cell_id || '') + ' · v' + (s.version || '?') + ' · up ' + fmtUptime(s.uptime_seconds || 0);
  renderKPIs(s);
  renderHealth(s);
  renderTopology(s);
  renderServerBars(s);
  renderHistogram(s);
  renderDataPlane(s);
  renderMetricsTable(s);
}

function recentPoints(seconds) {
  if (!ui.history.length) return [];
  const cutoff = ui.history[ui.history.length - 1].ts - seconds * 1000;
  return ui.history.filter(p => p.ts > cutoff);
}

function renderKPIs(s) {
  const orgs = s.organelles || [];
  const healthy = orgs.filter(o => o.state === 'healthy').length;
  const isolated = orgs.filter(o => o.state === 'isolated').length;
  const peers = orgs.filter(o => o.is_peer).length;
  $('kServers').textContent = healthy + ' / ' + orgs.length;
  $('kServersSub').textContent = peers + ' peer cells · ' + isolated + ' isolated';
  $('kTools').textContent = Charts.fmtNum(s.total_tools || 0);
  $('kToolsSub').textContent = 'Exposed in tools/list: ' + (s.exposed_tools || 0) + ' · ' + (s.total_resources || 0) + ' res / ' + (s.total_prompts || 0) + ' prompts';
  $('kMode').textContent = 'Routing: ' + (s.effective_routing_mode || s.routing_mode || '-') +
    (s.mesh && s.mesh.enabled ? ' · cluster ' + s.mesh.cluster + ' (' + s.mesh.role + ')' : '');

  const m = s.metrics || {};
  const lastMin = recentPoints(60);
  const callsMin = lastMin.reduce((a, p) => a + p.calls, 0);
  $('kRate').textContent = ui.history.length ? Charts.fmtNum(callsMin) : '-';
  $('kRateSub').textContent = Charts.fmtNum(m.total_calls || 0) + ' calls since start';

  const last5 = recentPoints(300);
  const c5 = last5.reduce((a, p) => a + p.calls, 0), e5 = last5.reduce((a, p) => a + p.errors, 0);
  $('kErr').textContent = c5 ? pct(e5 / c5) : '-';
  $('kErrSub').textContent = c5 ? e5 + ' of ' + c5 + ' calls' : 'No calls in the last 5 min · ' + (m.total_errors || 0) + ' errors total';

  $('kP95').textContent = m.total_calls ? Charts.fmtMs(m.p95_latency_ms || 0) : '-';
  $('kP95Sub').textContent = m.total_calls ? 'p50 ' + Charts.fmtMs(m.p50_latency_ms || 0) + ' · p99 ' + Charts.fmtMs(m.p99_latency_ms || 0) + ' (since start)' : 'No calls yet';

  const dp = s.dataplane || {};
  $('kTokens').textContent = Charts.fmtNum(dp.estimated_tokens_saved || 0);
  $('kTokensSub').textContent = Charts.fmtNum(dp.total_zero_copy_transfers || 0) + ' zero-copy hops · ' + (dp.active_blobs || 0) + ' handles';
}

function renderHealth(s) {
  const orgs = s.organelles || [];
  const counts = {};
  STATES.forEach(st => { counts[st.key] = 0; });
  orgs.forEach(o => { counts[STATE_KEYS.has(o.state) ? o.state : 'stopped']++; });
  $('healthSummary').textContent = orgs.length + ' servers';

  if (changed('stack', counts)) {
    Charts.stackBar($('stateBar'), STATES.map(st => ({ label: st.label, value: counts[st.key], cls: 'st-' + st.key })));
    const legend = $('stateLegend');
    legend.replaceChildren();
    STATES.forEach(st => {
      const item = h('span', 'lg');
      item.appendChild(swatch('st-' + st.key, 'square'));
      item.appendChild(document.createTextNode(st.label + ' ' + counts[st.key]));
      legend.appendChild(item);
    });
  }

  const tileData = orgs.map(o => ({
    name: o.name, state: o.state, source: o.source || 'static', transport: o.transport, peer: !!o.is_peer,
    tools: o.tool_count, restarts: o.restarts, breaker: o.breaker ? o.breaker.state : '',
    fails: o.breaker ? o.breaker.consecutive_failures : 0, err: o.last_error || '',
  }));
  if (!changed('tiles', tileData)) return;
  const wrap = $('serverTiles');
  wrap.replaceChildren();
  if (!tileData.length) {
    wrap.appendChild(h('div', 'muted', 'No MCP servers absorbed yet. Start any MCP server on Docker/LAN or absorb one below.'));
    return;
  }
  tileData.forEach(o => {
    const tile = h('div', 'tile');
    const name = h('div', 'name');
    name.appendChild(swatch(stateClass(o.state), o.peer ? 'square' : 'circle'));
    const nm = h('span', 't', o.name);
    nm.title = o.name;
    name.appendChild(nm);
    tile.appendChild(name);

    const st = h('div', 'state', stateLabel(o.state) + ' · breaker ' + (o.breaker || '-').replace('_', '-') +
      (o.fails ? ' (' + o.fails + ' fails)' : ''));
    tile.appendChild(st);
    tile.appendChild(h('div', 'meta', o.tools + ' tools · ' + o.transport + (o.peer ? ' · peer cell' : '') +
      (o.restarts ? ' · ' + o.restarts + ' restarts' : '')));
    if (o.err) {
      const err = h('div', 'err', o.err);
      err.title = o.err;
      tile.appendChild(err);
    }
    const actions = h('div', 'actions');
    actions.appendChild(h('span', 'badge', o.source));
    const btn = h('button', 'link', 'Detach');
    btn.dataset.detach = o.name;
    btn.setAttribute('aria-label', 'Detach ' + o.name);
    actions.appendChild(btn);
    tile.appendChild(actions);
    wrap.appendChild(tile);
  });
}

function serverCallMap(s) {
  const map = {};
  ((s.metrics && s.metrics.servers) || []).forEach(x => { map[x.server] = x; });
  return map;
}

function renderTopology(s) {
  const orgs = s.organelles || [];
  const calls = serverCallMap(s);
  const nodes = orgs.map(o => {
    const c = calls[o.name] || { calls: 0, errors: 0 };
    return {
      label: o.name, cls: stateClass(o.state), peer: !!o.is_peer, weight: c.calls,
      tipText: o.name + ' — ' + stateLabel(o.state) + ' · ' + (o.source || 'static') + ' · ' + c.calls + ' calls, ' + c.errors + ' errors',
    };
  });
  const center = { label: s.cell_name || s.cell_id || 'cell', tipText: 'This gateway: ' + (s.cell_id || '') };
  const mesh = s.mesh || {};
  $('meshSummary').textContent = mesh.enabled
    ? 'mesh ' + mesh.cluster + ' · ' + mesh.role + (mesh.mdns_enabled ? ' · mDNS' : '') + ' · ' + (mesh.peer_count || 0) + ' peers'
    : 'single-node';
  if (changed('ring', { center, nodes })) Charts.ring($('topology'), center, nodes);

  const bySource = {};
  orgs.forEach(o => { const k = o.source || 'static'; bySource[k] = (bySource[k] || 0) + 1; });
  const rows = Object.keys(bySource).sort((a, b) => bySource[b] - bySource[a] || a.localeCompare(b))
    .map(k => ({ label: k, value: bySource[k], tipText: k + ': ' + bySource[k] + ' servers' }));
  if (changed('sources', rows)) Charts.hbars($('sourceBars'), rows, { empty: 'No servers yet' });
}

function renderServerBars(s) {
  const rows = ((s.metrics && s.metrics.servers) || []).slice(0, 12).map(x => ({
    label: serverLabel(x.server), value: x.calls, part: x.errors,
    tipText: serverLabel(x.server) + ': ' + x.calls + ' calls, ' + x.errors + ' errors · avg ' +
      Charts.fmtMs(x.avg_latency_ms) + ' · p95 ' + Charts.fmtMs(x.p95_latency_ms) + ' · ' + x.tools + ' tools',
  }));
  if (changed('serverBars', rows)) {
    Charts.hbars($('serverBars'), rows, {
      empty: 'No tool calls recorded yet',
      valueFmt: r => Charts.fmtNum(r.value) + (r.part ? ' · ' + Charts.fmtNum(r.part) + ' err' : ''),
    });
  }
}

function renderHistogram(s) {
  const m = s.metrics || {};
  const tools = (m.tools || []).map(t => t.tool);
  const sel = $('histTool');
  if (changed('histOptions', tools)) {
    const keep = ui.selectedTool;
    sel.replaceChildren(new Option('All tools', ''));
    tools.forEach(t => sel.appendChild(new Option(t, t)));
    sel.value = tools.includes(keep) ? keep : '';
    ui.selectedTool = sel.value;
  }
  const bounds = m.latency_bucket_bounds_ms || [];
  let buckets = m.latency_buckets || [], p50 = m.p50_latency_ms, p95 = m.p95_latency_ms;
  if (ui.selectedTool) {
    const t = (m.tools || []).find(x => x.tool === ui.selectedTool);
    if (t) { buckets = t.latency_buckets || []; p50 = t.p50_latency_ms; p95 = t.p95_latency_ms; }
  }
  if (!changed('hist', [ui.selectedTool, buckets, p50, p95])) return;
  if (!bounds.length) return;
  Charts.histogram($('latHist'), buckets, bounds, [
    { label: 'p50', value: p50, offset: 0 },
    { label: 'p95', value: p95, offset: 12 },
  ]);
}

function renderDataPlane(s) {
  const dp = s.dataplane || {};
  $('dpSummary').textContent = dp.enabled === false ? 'disabled' : 'spill threshold ' + Charts.fmtBytes(dp.threshold_bytes || 0);
  const quota = (used, max) => max > 0 ? Charts.fmtBytes(used) + ' of ' + Charts.fmtBytes(max) + ' (' + pct(used / max) + ')' : Charts.fmtBytes(used) + ' · no quota';
  $('gMemText').textContent = quota(dp.used_bytes || 0, dp.max_bytes || 0);
  $('gDiskText').textContent = quota(dp.used_disk_bytes || 0, dp.max_disk_bytes || 0);
  if (changed('gauges', [dp.used_bytes, dp.max_bytes, dp.used_disk_bytes, dp.max_disk_bytes])) {
    Charts.gauge($('gMem'), dp.used_bytes || 0, dp.max_bytes || 0);
    Charts.gauge($('gDisk'), dp.used_disk_bytes || 0, dp.max_disk_bytes || 0);
  }
  const facts = [
    ['Active handles', (dp.active_blobs || 0) + ' (' + (dp.disk_blobs || 0) + ' on disk)'],
    ['Blobs stored', Charts.fmtNum(dp.total_blobs_stored || 0)],
    ['Bytes spilled', Charts.fmtBytes(dp.total_bytes_spilled || 0)],
    ['Bytes resolved', Charts.fmtBytes(dp.total_bytes_resolved || 0)],
    ['Zero-copy hops', Charts.fmtNum(dp.total_zero_copy_transfers || 0)],
  ];
  if (changed('facts', facts)) {
    const dl = $('dpFacts');
    dl.replaceChildren();
    facts.forEach(([k, v]) => { dl.appendChild(h('dt', null, k)); dl.appendChild(h('dd', null, v)); });
  }
}

function rateBar(rate) {
  const NS = 'http://www.w3.org/2000/svg';
  const wrap = h('span', 'ratebar');
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('viewBox', '0 0 54 6');
  svg.setAttribute('aria-hidden', 'true');
  const track = document.createElementNS(NS, 'rect');
  track.setAttribute('width', 54); track.setAttribute('height', 6); track.setAttribute('rx', 3); track.setAttribute('class', 'track');
  svg.appendChild(track);
  if (rate > 0) {
    const fill = document.createElementNS(NS, 'rect');
    fill.setAttribute('width', Math.max(2, 54 * Math.min(1, rate))); fill.setAttribute('height', 6); fill.setAttribute('rx', 3);
    fill.setAttribute('class', 'mark err');
    svg.appendChild(fill);
  }
  wrap.appendChild(svg);
  wrap.appendChild(document.createTextNode(pct(rate)));
  return wrap;
}

function renderMetricsTable(s) {
  const m = s.metrics || {};
  $('stMetricsSummary').textContent = (m.total_calls || 0) + ' calls · ' + (m.total_errors || 0) + ' errors';
  const rows = (m.tools || []).map(t => Object.assign({}, t, { err_rate: t.calls ? t.errors / t.calls : 0 }));
  const key = ui.sortKey, dir = ui.sortDesc ? -1 : 1;
  rows.sort((a, b) => {
    const x = a[key], y = b[key];
    if (typeof x === 'string') return dir * x.localeCompare(y);
    return dir * ((x || 0) - (y || 0)) || a.tool.localeCompare(b.tool);
  });
  document.querySelectorAll('th[data-sort]').forEach(th => {
    const on = th.dataset.sort === key;
    th.classList.toggle('sorted', on);
    th.setAttribute('aria-sort', on ? (ui.sortDesc ? 'descending' : 'ascending') : 'none');
  });
  const view = rows.map(r => [r.tool, r.calls, r.errors, r.p95_latency_ms, r.max_latency_ms, r.last_error || '']);
  if (!changed('table', [key, ui.sortDesc, view])) return;
  const body = $('metricsBody');
  body.replaceChildren();
  if (!rows.length) {
    const tr = h('tr');
    const td = h('td', 'muted', 'No tool invocations recorded yet.');
    td.colSpan = 6;
    tr.appendChild(td);
    body.appendChild(tr);
    return;
  }
  rows.forEach(r => {
    const tr = h('tr');
    const name = h('td', 'tool');
    name.title = r.tool;
    name.appendChild(h('code', null, r.tool));
    tr.appendChild(name);
    tr.appendChild(h('td', 'num', Charts.fmtNum(r.calls)));
    const rate = h('td');
    rate.appendChild(rateBar(r.err_rate));
    rate.title = r.errors + ' errors';
    tr.appendChild(rate);
    tr.appendChild(h('td', 'num', Charts.fmtMs(r.p95_latency_ms || 0)));
    tr.appendChild(h('td', 'num', Charts.fmtMs(r.max_latency_ms || 0)));
    const err = h('td', 'errtext', r.last_error || '-');
    if (r.last_error) err.title = r.last_error;
    tr.appendChild(err);
    body.appendChild(tr);
  });
}

// ---------- rendering: history ----------
function renderHistory() {
  const pts = ui.history;
  const sig = pts.length ? [pts.length, pts[pts.length - 1].ts] : [0];
  if (!changed('history', sig)) return;
  Charts.sparkline($('spServers'), pts.map(p => p.healthy), 'good');
  Charts.sparkline($('spCalls'), pts.map(p => p.calls));
  Charts.sparkline($('spErrors'), pts.map(p => p.errors), 'err');
  Charts.sparkline($('spP95'), pts.map(p => p.p95_latency_ms));
  Charts.sparkline($('spTokens'), pts.map(p => p.tokens_saved), 'good');

  const step = (ui.historyInterval || 10) + ' s';
  const intervalMs = (ui.historyInterval || 10) * 1000;
  Charts.timeSeries($('tsCalls'), pts, { kind: 'bar', cls: 's1', intervalMs, value: p => p.calls, label: 'calls / ' + step });
  Charts.timeSeries($('tsErrors'), pts, { kind: 'bar', cls: 'err', intervalMs, value: p => p.errors, label: 'errors / ' + step });
  Charts.timeSeries($('tsMem'), pts, {
    kind: 'area', cls: 's1', intervalMs, value: p => p.used_bytes, label: 'memory', fmt: Charts.fmtBytes, axisFmt: Charts.fmtBytes,
  });
  const total = pts.reduce((a, p) => a + p.calls, 0), errs = pts.reduce((a, p) => a + p.errors, 0);
  $('trafficSummary').textContent = pts.length
    ? total + ' calls · ' + errs + ' errors over ' + Math.round((pts.length * ui.historyInterval) / 60) + ' min'
    : 'collecting samples';
}

// ---------- tool catalog & tester ----------
let toolTimer = null;
function scheduleToolSearch() {
  clearTimeout(toolTimer);
  toolTimer = setTimeout(refreshTools, 200);
}
async function refreshTools() {
  try {
    const q = $('toolQuery').value;
    const r = await authFetch('/api/v1/tools?limit=50&q=' + encodeURIComponent(q));
    if (!r.ok) return;
    const data = await r.json();
    const items = data.tools || [];
    const list = $('toolList');
    list.replaceChildren();
    if (!items.length) {
      list.appendChild(h('div', 'muted', 'No matching tools in catalog.'));
      return;
    }
    items.forEach(t => {
      const item = h('div', 'tool-item');
      item.dataset.tool = t.name;
      item.tabIndex = 0;
      item.setAttribute('role', 'button');
      const name = h('div', 'tool-name', t.name);
      if (t.score) name.appendChild(h('span', 'muted', ' (' + t.score + ')'));
      item.appendChild(name);
      item.appendChild(h('div', 'tool-desc', t.description || ''));
      list.appendChild(item);
    });
  } catch (e) { /* ignore */ }
}

let selectedToolName = '';
function selectTool(name) {
  selectedToolName = name;
  $('selTool').textContent = name;
  $('tester').classList.remove('hidden');
  $('toolOut').textContent = 'Ready to invoke ' + name;
}
async function invokeSelected() {
  if (!selectedToolName) return;
  let args = {};
  try { args = JSON.parse($('toolArgs').value || '{}'); }
  catch (e) { $('toolOut').textContent = 'Invalid JSON: ' + e.message; return; }
  $('toolOut').textContent = 'Calling...';
  const r = await authFetch('/api/v1/tools/call', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name: selectedToolName, arguments: args }),
  });
  const txt = await r.text();
  try { $('toolOut').textContent = JSON.stringify(JSON.parse(txt), null, 2); }
  catch { $('toolOut').textContent = txt; }
  refreshStatus();
}

async function registerServer() {
  const name = $('regName').value.trim();
  const url = $('regURL').value.trim();
  const transport = $('regTransport').value;
  if (!name || !url) return;
  const r = await authFetch('/api/v1/register', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name, url, transport }),
  });
  if (r.ok) {
    $('regName').value = '';
    $('regURL').value = '';
    setTimeout(() => { refreshStatus(); refreshTools(); }, 400);
  } else {
    alert('Failed: ' + await r.text());
  }
}
async function removeServer(name) {
  if (!confirm('Detach server "' + name + '"?')) return;
  await authFetch('/api/v1/register/' + encodeURIComponent(name), { method: 'DELETE' });
  setTimeout(() => { refreshStatus(); refreshTools(); }, 200);
}

// ---------- event wiring ----------
$('btnAuth').addEventListener('click', () => toggleAuthBar());
$('btnSaveToken').addEventListener('click', saveToken);
$('btnClearToken').addEventListener('click', clearToken);
$('btnRegister').addEventListener('click', registerServer);
$('btnSearch').addEventListener('click', refreshTools);
$('btnInvoke').addEventListener('click', invokeSelected);
$('toolQuery').addEventListener('input', scheduleToolSearch);
$('serverTiles').addEventListener('click', ev => {
  const btn = ev.target.closest('[data-detach]');
  if (btn) removeServer(btn.dataset.detach);
});
$('toolList').addEventListener('click', ev => {
  const item = ev.target.closest('[data-tool]');
  if (item) selectTool(item.dataset.tool);
});
$('toolList').addEventListener('keydown', ev => {
  const item = ev.target.closest('[data-tool]');
  if (item && (ev.key === 'Enter' || ev.key === ' ')) { ev.preventDefault(); selectTool(item.dataset.tool); }
});
$('histTool').addEventListener('change', ev => {
  ui.selectedTool = ev.target.value;
  if (ui.status) renderHistogram(ui.status);
});
document.querySelector('thead').addEventListener('click', ev => {
  const th = ev.target.closest('th[data-sort]');
  if (!th) return;
  const key = th.dataset.sort;
  if (ui.sortKey === key) ui.sortDesc = !ui.sortDesc;
  else { ui.sortKey = key; ui.sortDesc = key !== 'tool'; }
  if (ui.status) renderMetricsTable(ui.status);
});
document.addEventListener('visibilitychange', () => { if (!document.hidden) refreshAll(true); });

// ---------- polling ----------
refreshAll(true);
setInterval(() => {
  if (document.hidden) return;
  ui.ticks++;
  refreshStatus();
  if (ui.ticks % 100 === 0) refreshHistory(true);       // resync every 5 min
  else if (ui.ticks % 3 === 0) refreshHistory(false);   // new samples every ~9 s
}, 3000);

// Charts are drawn in CSS pixels; redraw them when the layout width changes.
let resizeTimer = null;
window.addEventListener('resize', () => {
  clearTimeout(resizeTimer);
  resizeTimer = setTimeout(() => {
    ui.memo = {};
    if (ui.status) renderStatus();
    renderHistory();
  }, 150);
});
