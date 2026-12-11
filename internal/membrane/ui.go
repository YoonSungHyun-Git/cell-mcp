package membrane

const dashboardHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>Cell-MCP Auto-Absorption Gateway</title>
<style>
  :root {
    --bg: #0b1020; --panel: #131a2e; --panel2: #19233d; --border: #253358;
    --text: #e6edf7; --muted: #8ea0c4; --accent: #4cc9f0; --ok: #2dd4bf;
    --warn: #fbbf24; --err: #f87171; --pill: #1e2948;
  }
  * { box-sizing: border-box; }
  body { margin: 0; font-family: ui-sans-serif, system-ui, -apple-system, Segoe UI, sans-serif; background: var(--bg); color: var(--text); line-height: 1.45; }
  header { padding: 18px 24px; border-bottom: 1px solid var(--border); display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 12px; background: linear-gradient(90deg, #0e162c, #131e38); }
  header h1 { margin: 0; font-size: 18px; letter-spacing: 0.3px; display: flex; align-items: center; gap: 10px; }
  .dot { width: 10px; height: 10px; border-radius: 50%; background: var(--ok); box-shadow: 0 0 10px var(--ok); display: inline-block; }
  .endpoints { font-family: ui-monospace, SFMono-Regular, monospace; font-size: 12px; color: var(--muted); display: flex; gap: 10px; flex-wrap: wrap; }
  .endpoints code { background: var(--pill); color: var(--accent); padding: 3px 8px; border-radius: 6px; border: 1px solid var(--border); }
  main { max-width: 1280px; margin: 0 auto; padding: 20px 24px 48px; display: grid; gap: 18px; }
  .stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(170px, 1fr)); gap: 12px; }
  .stat { background: var(--panel); border: 1px solid var(--border); border-radius: 10px; padding: 14px 16px; }
  .stat .label { font-size: 12px; color: var(--muted); text-transform: uppercase; letter-spacing: 0.5px; }
  .stat .val { font-size: 24px; font-weight: 700; margin-top: 4px; }
  .stat .sub { font-size: 12px; color: var(--muted); margin-top: 2px; }
  .grid { display: grid; grid-template-columns: 1.2fr 1fr; gap: 18px; }
  @media (max-width: 960px) { .grid { grid-template-columns: 1fr; } }
  .card { background: var(--panel); border: 1px solid var(--border); border-radius: 12px; padding: 16px 18px; }
  .card h2 { margin: 0 0 12px; font-size: 15px; display: flex; justify-content: space-between; align-items: center; }
  table { width: 100%; border-collapse: collapse; font-size: 13px; }
  th, td { text-align: left; padding: 9px 8px; border-bottom: 1px solid var(--border); }
  th { color: var(--muted); font-weight: 600; font-size: 11px; text-transform: uppercase; }
  .badge { display: inline-block; padding: 2px 8px; border-radius: 999px; font-size: 11px; font-weight: 600; background: var(--pill); border: 1px solid var(--border); }
  .st-healthy { color: var(--ok); border-color: rgba(45,212,191,0.35); }
  .st-connecting, .st-degraded { color: var(--warn); border-color: rgba(251,191,36,0.35); }
  .st-isolated, .st-stopped { color: var(--err); border-color: rgba(248,113,113,0.35); }
  .src-badge { color: var(--accent); }
  input, select, textarea, button { font: inherit; color: var(--text); background: var(--panel2); border: 1px solid var(--border); border-radius: 8px; padding: 7px 10px; }
  button { cursor: pointer; background: #1e3a6e; border-color: #2f5aa8; font-weight: 600; font-size: 12px; }
  button:hover { background: #26498a; }
  button.danger { background: rgba(248,113,113,0.14); border-color: rgba(248,113,113,0.4); color: var(--err); }
  .row { display: flex; gap: 8px; flex-wrap: wrap; align-items: center; margin-bottom: 10px; }
  .row input { flex: 1; min-width: 140px; }
  .tool-list { max-height: 360px; overflow: auto; display: grid; gap: 8px; }
  .tool-item { background: var(--panel2); border: 1px solid var(--border); border-radius: 8px; padding: 10px 12px; cursor: pointer; }
  .tool-item:hover { border-color: var(--accent); }
  .tool-name { font-family: ui-monospace, SFMono-Regular, monospace; font-size: 13px; color: var(--accent); font-weight: 600; }
  .tool-desc { font-size: 12px; color: var(--muted); margin-top: 3px; }
  pre { background: #080d1a; border: 1px solid var(--border); border-radius: 8px; padding: 10px; overflow: auto; font-size: 12px; max-height: 220px; margin: 8px 0 0; }
  .muted { color: var(--muted); font-size: 12px; }
</style>
</head>
<body>
<header>
  <h1><span class="dot"></span> Cell-MCP Network Gateway <span id="cellMeta" class="muted"></span></h1>
  <div class="endpoints">
    <span>Streamable HTTP: <code id="epMCP"></code></span>
    <span>Legacy SSE: <code id="epSSE"></code></span>
    <span>Register API: <code>POST /api/v1/register</code></span>
    <button id="btnAuth" style="padding:3px 8px;">Auth</button>
  </div>
</header>
<div id="authBar" style="display:none; padding:10px 24px; background:#141e36; border-bottom:1px solid var(--border); gap:8px; align-items:center; flex-wrap:wrap;">
  <span class="muted">Bearer Token (required when auth_token is set):</span>
  <input id="authInput" type="password" placeholder="Paste bearer token..." style="min-width:240px;" />
  <button id="btnSaveToken">Save</button>
  <button id="btnClearToken" class="danger">Clear</button>
  <span id="authMsg" class="muted"></span>
</div>
<main>
  <section class="stats">
    <div class="stat"><div class="label">Absorbed Servers</div><div class="val" id="stServers">-</div><div class="sub" id="stPeers">-</div></div>
    <div class="stat"><div class="label">Merged Tools</div><div class="val" id="stTools">-</div><div class="sub" id="stExposed">-</div></div>
    <div class="stat"><div class="label">Routing Mode</div><div class="val" id="stMode">-</div><div class="sub" id="stCluster">-</div></div>
    <div class="stat"><div class="label">Zero-Copy Tokens Saved</div><div class="val" id="stTokensSaved" style="color:var(--ok)">0</div><div class="sub" id="stDataPlane">-</div></div>
    <div class="stat"><div class="label">Resources / Prompts</div><div class="val" id="stRes">-</div><div class="sub" id="stUptime">-</div></div>
  </section>

  <section class="grid">
    <div class="card">
      <h2>Absorbed MCP Servers <span class="muted">Auto-refresh 3s</span></h2>
      <div class="row">
        <input id="regName" placeholder="Server name (e.g. weather)" />
        <input id="regURL" placeholder="http://192.168.1.50:8081/mcp" />
        <select id="regTransport"><option value="http">http</option><option value="sse">sse</option></select>
        <button id="btnRegister">+ Absorb</button>
      </div>
      <table>
        <thead><tr><th>Server</th><th>Source</th><th>State</th><th>Tools</th><th>Breaker</th><th></th></tr></thead>
        <tbody id="serversBody"><tr><td colspan="6" class="muted">Loading...</td></tr></tbody>
      </table>
    </div>

    <div class="card">
      <h2>Unified Tool Catalog &amp; Live Tester</h2>
      <div class="row">
        <input id="toolQuery" placeholder="Search tools by intent or keyword (BM25 + N-gram)..." />
        <button id="btnSearch">Search</button>
      </div>
      <div class="tool-list" id="toolList"></div>
      <div id="tester" style="margin-top:12px; border-top:1px solid var(--border); padding-top:10px; display:none;">
        <div class="row">
          <strong id="selTool" style="font-family:monospace; color:var(--accent);"></strong>
          <button id="btnInvoke">Run Tool</button>
        </div>
        <textarea id="toolArgs" rows="3" style="width:100%; font-family:monospace; font-size:12px;">{}</textarea>
        <pre id="toolOut">Ready.</pre>
      </div>
    </div>
  </section>

  <section class="card" style="margin-top:16px;">
    <h2>Tool Call Metrics &amp; Recent Errors <span id="stMetricsSummary" class="muted">0 calls · 0 errors</span></h2>
    <table>
      <thead><tr><th>Tool</th><th>Calls</th><th>Errors</th><th>Avg / Max Latency</th><th>Last Error</th></tr></thead>
      <tbody id="metricsBody"><tr><td colspan="5" class="muted">No tool invocations recorded yet.</td></tr></tbody>
    </table>
  </section>
</main>
<script>
  const origin = window.location.origin;
  document.getElementById('epMCP').textContent = origin + '/mcp';
  document.getElementById('epSSE').textContent = origin + '/sse';
  let selectedToolName = '';

  function getToken() { return sessionStorage.getItem('cell_mcp_token') || ''; }
  function toggleAuthBar(forceShow) {
    const bar = document.getElementById('authBar');
    const show = forceShow === true ? true : bar.style.display === 'none';
    bar.style.display = show ? 'flex' : 'none';
    if (show) document.getElementById('authInput').value = getToken();
  }
  function saveToken() {
    const tok = document.getElementById('authInput').value.trim();
    if (tok) sessionStorage.setItem('cell_mcp_token', tok);
    else sessionStorage.removeItem('cell_mcp_token');
    document.getElementById('authMsg').textContent = 'Saved.';
    refreshStatus();
    refreshTools();
  }
  function clearToken() {
    sessionStorage.removeItem('cell_mcp_token');
    document.getElementById('authInput').value = '';
    document.getElementById('authMsg').textContent = 'Cleared.';
    refreshStatus();
  }
  async function authFetch(url, opts = {}) {
    const headers = Object.assign({}, opts.headers || {});
    const tok = getToken();
    if (tok) headers['Authorization'] = 'Bearer ' + tok;
    const r = await fetch(url, Object.assign({}, opts, { headers }));
    if (r.status === 401) {
      toggleAuthBar(true);
      document.getElementById('authMsg').textContent = '401 Unauthorized — enter valid Bearer token.';
    }
    return r;
  }

  async function refreshStatus() {
    try {
      const r = await authFetch('/status');
      if (!r.ok) return;
      const s = await r.json();
      document.getElementById('cellMeta').textContent = s.cell_id + ' · v' + s.version;
      const orgs = s.organelles || [];
      document.getElementById('stServers').textContent = orgs.length;
      document.getElementById('stPeers').textContent = 'Mesh peers: ' + (s.mesh ? s.mesh.peer_count : 0);
      document.getElementById('stTools').textContent = s.total_tools;
      document.getElementById('stExposed').textContent = 'Exposed in tools/list: ' + s.exposed_tools;
      document.getElementById('stMode').textContent = s.effective_routing_mode || s.routing_mode;
      document.getElementById('stCluster').textContent = s.mesh && s.mesh.enabled ? ('Cluster: ' + s.mesh.cluster + ' (' + s.mesh.role + ')') : 'Single-node gateway';
      if (s.dataplane) {
        document.getElementById('stTokensSaved').textContent = Number(s.dataplane.estimated_tokens_saved || 0).toLocaleString();
        document.getElementById('stDataPlane').textContent = 'Handles: ' + s.dataplane.active_blobs + ' · Zero-copy hops: ' + s.dataplane.total_zero_copy_transfers;
      }
      document.getElementById('stRes').textContent = s.total_resources + ' / ' + s.total_prompts;
      document.getElementById('stUptime').textContent = 'Uptime: ' + s.uptime_seconds + 's';

      const tbody = document.getElementById('serversBody');
      if (orgs.length === 0) {
        tbody.innerHTML = '<tr><td colspan="6" class="muted">No MCP servers absorbed yet. Start any MCP server on Docker/LAN or absorb one above.</td></tr>';
      } else {
        tbody.innerHTML = orgs.map(o =>
          '<tr>' +
          '<td><strong>' + esc(o.name) + '</strong><div class="muted">' + esc(o.transport) + (o.is_peer ? ' · peer' : '') + '</div></td>' +
          '<td><span class="badge src-badge">' + esc(o.source || 'static') + '</span></td>' +
          '<td><span class="badge st-' + esc(o.state) + '">' + esc(o.state) + '</span>' + (o.restarts ? '<div class="muted">restarts: ' + o.restarts + '</div>' : '') + '</td>' +
          '<td>' + o.tool_count + '</td>' +
          '<td>' + esc(o.breaker ? o.breaker.state : '-') + '</td>' +
          '<td><button class="danger" data-detach="' + esc(o.name) + '">Detach</button></td>' +
          '</tr>'
        ).join('');
      }

      if (s.metrics) {
        document.getElementById('stMetricsSummary').textContent = (s.metrics.total_calls || 0) + ' calls · ' + (s.metrics.total_errors || 0) + ' errors';
        const mBody = document.getElementById('metricsBody');
        const mTools = s.metrics.tools || [];
        if (mTools.length === 0) {
          mBody.innerHTML = '<tr><td colspan="5" class="muted">No tool invocations recorded yet.</td></tr>';
        } else {
          mBody.innerHTML = mTools.slice(0, 25).map(m =>
            '<tr>' +
            '<td><code>' + esc(m.tool) + '</code></td>' +
            '<td>' + m.calls + '</td>' +
            '<td style="color:' + (m.errors > 0 ? 'var(--err)' : 'var(--ok)') + '">' + m.errors + '</td>' +
            '<td>' + Number(m.avg_latency_ms || 0).toFixed(2) + 'ms / ' + (m.max_latency_ms || 0) + 'ms</td>' +
            '<td class="muted">' + esc(m.last_error || '-') + '</td>' +
            '</tr>'
          ).join('');
        }
      }
    } catch (e) {}
  }

  async function refreshTools() {
    try {
      const q = document.getElementById('toolQuery').value;
      const r = await authFetch('/api/v1/tools?limit=50&q=' + encodeURIComponent(q));
      if (!r.ok) return;
      const data = await r.json();
      const items = data.tools || [];
      const el = document.getElementById('toolList');
      if (items.length === 0) {
        el.innerHTML = '<div class="muted">No matching tools in catalog.</div>';
        return;
      }
      el.innerHTML = items.map(t =>
        '<div class="tool-item" data-tool="' + esc(t.name) + '">' +
        '<div class="tool-name">' + esc(t.name) + (t.score ? ' <span class="muted">(' + t.score + ')</span>' : '') + '</div>' +
        '<div class="tool-desc">' + esc(t.description || '') + '</div>' +
        '</div>'
      ).join('');
    } catch (e) {}
  }

  function selectTool(name) {
    selectedToolName = name;
    document.getElementById('selTool').textContent = name;
    document.getElementById('tester').style.display = 'block';
    document.getElementById('toolOut').textContent = 'Ready to invoke ' + name;
  }

  async function invokeSelected() {
    if (!selectedToolName) return;
    let args = {};
    try { args = JSON.parse(document.getElementById('toolArgs').value || '{}'); }
    catch (e) { document.getElementById('toolOut').textContent = 'Invalid JSON: ' + e.message; return; }
    document.getElementById('toolOut').textContent = 'Calling...';
    const r = await authFetch('/api/v1/tools/call', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ name: selectedToolName, arguments: args })
    });
    const txt = await r.text();
    try { document.getElementById('toolOut').textContent = JSON.stringify(JSON.parse(txt), null, 2); }
    catch { document.getElementById('toolOut').textContent = txt; }
  }

  async function registerServer() {
    const name = document.getElementById('regName').value.trim();
    const url = document.getElementById('regURL').value.trim();
    const transport = document.getElementById('regTransport').value;
    if (!name || !url) return;
    const r = await authFetch('/api/v1/register', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ name, url, transport })
    });
    if (r.ok) {
      document.getElementById('regName').value = '';
      document.getElementById('regURL').value = '';
      setTimeout(() => { refreshStatus(); refreshTools(); }, 400);
    } else {
      alert('Failed: ' + await r.text());
    }
  }

  async function removeServer(name) {
    await authFetch('/api/v1/register/' + encodeURIComponent(name), { method: 'DELETE' });
    setTimeout(() => { refreshStatus(); refreshTools(); }, 200);
  }

  function esc(s) {
    return String(s ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
  }

  // Event wiring: no inline handlers, so the dashboard runs under a nonce-based CSP and
  // server-provided names are only ever read back from data-* attributes, never evaluated.
  document.getElementById('btnAuth').addEventListener('click', () => toggleAuthBar());
  document.getElementById('btnSaveToken').addEventListener('click', saveToken);
  document.getElementById('btnClearToken').addEventListener('click', clearToken);
  document.getElementById('btnRegister').addEventListener('click', registerServer);
  document.getElementById('btnSearch').addEventListener('click', refreshTools);
  document.getElementById('btnInvoke').addEventListener('click', invokeSelected);
  document.getElementById('toolQuery').addEventListener('input', refreshTools);
  document.getElementById('serversBody').addEventListener('click', ev => {
    const btn = ev.target.closest('[data-detach]');
    if (btn) removeServer(btn.dataset.detach);
  });
  document.getElementById('toolList').addEventListener('click', ev => {
    const item = ev.target.closest('[data-tool]');
    if (item) selectTool(item.dataset.tool);
  });

  refreshStatus();
  refreshTools();
  setInterval(refreshStatus, 3000);
</script>
</body>
</html>`
