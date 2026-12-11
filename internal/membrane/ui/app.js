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
