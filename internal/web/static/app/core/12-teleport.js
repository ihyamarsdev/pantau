/* Teleport: profiles, interactive tsh login, the Kubernetes cluster switcher, the expiry banner and palette commands.
 * Every request goes to /api/teleport/* on this origin, with the session cookie. Events are delegated from data-tp
 * attributes, so there are no inline handlers and no CDN. The terminal is the vendored xterm.js. */
import { S } from './00-state.js';
import { t } from './01-i18n-auth.js';

const STATE_KEY = 'pantau_teleport_cluster_state';
const STATUS_REFRESH_MS = 60000;
const PALETTE_CLUSTER_LIMIT = 60;

const TP = {
  profiles: [],
  tsh: null,
  status: {},
  inited: false,
  login: null,
  dropdownOpen: false,
  statusTimer: null,
  editingId: null,
  cli: null,        // GET /api/teleport/cli/status
  cliCheck: null,   // last POST /api/teleport/cli/check-update answer
  cliBusy: false,   // a check or an install is running
  cliLog: '',       // install log, kept so a repaint does not lose it
};

const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

// tt translates with named {placeholders}.
function tt(key, fallback, vars) {
  return t(key, fallback).replace(/\{(\w+)\}/g, (_, k) => (vars && vars[k] !== undefined ? String(vars[k]) : ''));
}

function notify(message, type) {
  if (typeof window.showToast === 'function') window.showToast(message, type || 'info');
}

// ---------- API ----------

async function apiJSON(method, url, body) {
  const init = { method, headers: {} };
  if (body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  const res = await fetch(url, init);
  let data = {};
  try { data = await res.json(); } catch (_) { data = {}; }
  return { ok: res.ok, status: res.status, data };
}

async function tpLoadProfiles() {
  const r = await apiJSON('GET', '/api/teleport/profiles');
  if (r.ok) {
    TP.profiles = Array.isArray(r.data.profiles) ? r.data.profiles : [];
    TP.tsh = r.data.tsh || null;
  }
  return TP.profiles;
}

async function tpStatusFor(profileId) {
  if (!profileId) return null;
  const r = await apiJSON('GET', `/api/teleport/profiles/${profileId}/status`);
  if (r.ok) TP.status[profileId] = r.data;
  else if (r.status === 503) TP.status[profileId] = { active: false, error: r.data.error };
  renderSessionBadge();
  return TP.status[profileId] || null;
}

// handleFailure reports a Teleport API failure. An expired session shows the Re-Login banner for its profile.
function handleFailure(data, fallbackProfileId) {
  if (data && data.code === 'TELEPORT_SESSION_EXPIRED') {
    showExpiredBanner(data.teleport_profile_id || fallbackProfileId);
    return;
  }
  if (data && data.code === 'TSH_NOT_INSTALLED') {
    notify(tt('tp_tsh_missing', 'tsh is not installed on this server'), 'error');
    return;
  }
  notify((data && data.error) || tt('tp_failed', 'Teleport request failed'), 'error');
}

// Kube requests that fail with an expired Teleport session are answered 401 with a code. The interceptor only reads
// the response (a clone), so every kube call keeps its own handling.
const originalFetch = window.fetch;
window.fetch = function teleportAwareFetch(input, init) {
  const p = originalFetch.apply(this, arguments);
  const url = typeof input === 'string' ? input : (input && input.url) || '';
  if (url.indexOf('/api/kube/') !== -1) {
    p.then((res) => {
      if (res.status !== 401) return;
      res.clone().json().then((d) => {
        if (d && d.code === 'TELEPORT_SESSION_EXPIRED') showExpiredBanner(d.teleport_profile_id);
      }).catch(() => {});
    }).catch(() => {});
  }
  return p;
};

// ---------- cluster state (namespace and tab per cluster, kept across reloads) ----------

function rememberClusterState() {
  try {
    const out = {};
    for (const [k, v] of Object.entries(S.kubeWsState || {})) {
      if (Number(k) < 0 && v) out[k] = { tab: v.tab, ns: v.ns };
    }
    if (S.selectedKubeHostId && Number(S.selectedKubeHostId) < 0) {
      out[S.selectedKubeHostId] = { tab: S.currentKubeTab, ns: S.currentKubeNamespace };
    }
    localStorage.setItem(STATE_KEY, JSON.stringify(out));
  } catch (_) { /* storage can be unavailable in private windows: the state is then per session only */ }
}

function restoreClusterState() {
  try {
    const saved = JSON.parse(localStorage.getItem(STATE_KEY) || '{}');
    S.kubeWsState = S.kubeWsState || {};
    for (const [k, v] of Object.entries(saved)) {
      if (Number(k) < 0 && v && typeof v === 'object') S.kubeWsState[k] = { tab: v.tab, ns: v.ns || '' };
    }
  } catch (_) { /* a damaged value is ignored */ }
}

// ---------- switcher ----------

function clusterById(id) {
  return (S.kubeClusters || []).find((c) => Number(c.id) === Number(id)) || null;
}

function profileName(profileId) {
  const p = TP.profiles.find((x) => Number(x.id) === Number(profileId));
  return p ? p.name : '';
}

function envLabel(badge) {
  return badge ? tt('tp_env_' + badge, badge) : '';
}

function envBadge(badge) {
  if (!badge) return '';
  return `<span class="tp-env tp-env-${esc(badge)}">${esc(envLabel(badge))}</span>`;
}

function policyLabel(mode) {
  return tt('tp_policy_' + String(mode || 'full').replace('-', ''), mode || 'full');
}

// groupedMatches builds the dropdown: teleport clusters by profile, external kubeconfig clusters, then SSH hosts.
function groupedMatches(query) {
  const q = String(query || '').trim().toLowerCase();
  const match = (name) => !q || String(name || '').toLowerCase().indexOf(q) !== -1;
  const groups = new Map();
  const add = (title, item) => {
    if (!groups.has(title)) groups.set(title, []);
    groups.get(title).push(item);
  };
  for (const c of S.kubeClusters || []) {
    if (!match(c.name)) continue;
    if (c.source_type === 'teleport') {
      add(tt('tp_group_teleport', 'Teleport: {name}', { name: profileName(c.teleport_profile_id) || '?' }), { kind: 'cluster', c });
    } else {
      add(tt('tp_group_external', 'External Kubeconfig'), { kind: 'cluster', c });
    }
  }
  for (const h of S.kubeHostClusters || []) {
    if (!match(h.name)) continue;
    add(tt('tp_group_ssh', 'SSH k3s/RKE2'), { kind: 'host', h });
  }
  return groups;
}

function renderDropdown() {
  const el = document.getElementById('tpDropdown');
  if (!el) return;
  const input = document.getElementById('tpSearch');
  const groups = groupedMatches(input ? input.value : '');
  if (!groups.size) {
    el.innerHTML = `<div class="tp-muted tp-pad">${esc(tt('tp_no_match', 'No cluster matches'))}</div>`;
    return;
  }
  let html = '';
  for (const [title, items] of groups) {
    html += `<div class="tp-group">${esc(title)}</div>`;
    for (const it of items) {
      if (it.kind === 'cluster') {
        const c = it.c;
        const sess = c.source_type === 'teleport' ? sessionChip(c.teleport_profile_id) : '';
        html += `<button type="button" class="tp-item" data-tp="switch" data-id="${esc(c.id)}">`
          + `<span>${esc(c.name)}</span> ${envBadge(c.env_badge)}`
          + `<span class="tp-meta">${esc(policyLabel(c.kube_mode))}</span>${sess}</button>`;
      } else {
        html += `<button type="button" class="tp-item" data-tp="switch-host" data-id="${esc(it.h.id)}">`
          + `<span>${esc(it.h.name)}</span></button>`;
      }
    }
  }
  el.innerHTML = html;
}

function sessionChip(profileId) {
  const st = TP.status[profileId];
  if (!st) return '<span class="tp-meta">—</span>';
  const cls = sessionClass(st);
  return `<span class="tp-meta tp-sess-${cls}">${esc(sessionText(st))}</span>`;
}

// sessionClass: green above one hour, yellow below, red when expired or absent.
function sessionClass(st) {
  if (!st || !st.active || st.expired) return 'red';
  return st.ttl_seconds > 3600 ? 'green' : 'yellow';
}

function sessionText(st) {
  if (!st || !st.active) return tt('tp_session_none', 'Not logged in');
  if (st.expired) return tt('tp_session_expired', 'Session expired');
  const mins = Math.floor((st.ttl_seconds || 0) / 60);
  const h = Math.floor(mins / 60);
  return tt('tp_session_ttl', 'Session {ttl}', { ttl: h > 0 ? `${h}h ${mins % 60}m` : `${mins}m` });
}

function renderSessionBadge() {
  const el = document.getElementById('tpSessionBadge');
  if (!el) return;
  const c = clusterById(-(Number(S.selectedKubeHostId) || 0));
  if (!c || c.source_type !== 'teleport') {
    el.hidden = true;
    return;
  }
  const st = TP.status[c.teleport_profile_id];
  el.hidden = false;
  el.className = `tp-badge tp-sess-${sessionClass(st)}`;
  el.innerHTML = `${esc(profileName(c.teleport_profile_id))}: ${esc(sessionText(st))}`
    + (st && st.expired || !st || !st.active
      ? ` <button type="button" class="btn btn-sm" data-tp="relogin" data-id="${esc(c.teleport_profile_id)}">${esc(tt('tp_relogin', 'Re-Login'))}</button>`
      : '');
}

function showExpiredBanner(profileId) {
  const el = document.getElementById('tpBanner');
  if (!el) return;
  el.hidden = false;
  el.innerHTML = `<span>${esc(tt('tp_banner_expired', 'Teleport session expired — click Re-Login'))}</span>`
    + ` <button type="button" class="btn btn-sm" data-tp="relogin" data-id="${esc(profileId || 0)}">${esc(tt('tp_relogin', 'Re-Login'))}</button>`;
  if (profileId) {
    TP.status[profileId] = { active: false, expired: true, ttl_seconds: 0, profile_id: profileId };
    renderSessionBadge();
  }
}

function hideExpiredBanner() {
  const el = document.getElementById('tpBanner');
  if (el) { el.hidden = true; el.innerHTML = ''; }
}

// renderTeleportSwitcher puts the cluster search, session badge and Profiles button into the Kubernetes header toolbar,
// and the expiry banner above the workspace grid. It runs after every cluster load, so both follow the current data.
function renderTeleportSwitcher() {
  const anchor = document.getElementById('kubeWorkspaceGrid') || document.getElementById('kubeClusterBar');
  const toolbar = document.getElementById('btnKubeAddCluster');
  if (!anchor || !anchor.parentNode || !toolbar) return;
  init();
  if (!document.getElementById('tpSwitcher')) {
    const bar = document.createElement('div');
    bar.id = 'tpSwitcher';
    bar.className = 'tp-switcher';
    bar.innerHTML = `<div class="tp-search-wrap">`
      + `<input id="tpSearch" class="form-input tp-search" type="search" autocomplete="off" data-tp="search"`
      + ` placeholder="${esc(tt('tp_search', 'Search clusters…'))}" aria-label="${esc(tt('tp_search', 'Search clusters…'))}">`
      + `<div id="tpDropdown" class="tp-dropdown" hidden></div></div>`
      + `<span id="tpSessionBadge" class="tp-badge" hidden></span>`
      + `<button type="button" class="btn btn-sm header-btn" data-tp="profiles">${esc(tt('tp_profiles_btn', 'Teleport Profiles'))}</button>`;
    toolbar.parentNode.insertBefore(bar, toolbar);
    const banner = document.createElement('div');
    banner.id = 'tpBanner';
    banner.className = 'tp-banner';
    banner.hidden = true;
    anchor.parentNode.insertBefore(banner, anchor);
  }
  renderSessionBadge();
  if (TP.dropdownOpen) renderDropdown();
}

function openDropdown() {
  const el = document.getElementById('tpDropdown');
  if (!el) return;
  TP.dropdownOpen = true;
  el.hidden = false;
  renderDropdown();
}

function closeDropdown() {
  const el = document.getElementById('tpDropdown');
  TP.dropdownOpen = false;
  if (el) el.hidden = true;
}

// switchToCluster selects a cluster. A Teleport cluster without a context is provisioned first (a spinner marks the
// pill), so the workloads load against a context that exists.
async function switchToCluster(c) {
  closeDropdown();
  if (c.source_type === 'teleport' && !c.kube_context_name) {
    const r = await apiJSON('POST', `/api/teleport/clusters/${c.id}/ensure`);
    if (!r.ok) {
      handleFailure(r.data, c.teleport_profile_id);
      return;
    }
    c.kube_context_name = r.data.kube_context_name || c.kube_context_name;
  }
  if (c.source_type === 'teleport') {
    apiJSON('POST', `/api/teleport/clusters/${c.id}/used`).catch(() => {});
    tpStatusFor(c.teleport_profile_id);
  }
  rememberClusterState();
  await window.onSelectKubeHost(-c.id);
  rememberClusterState();
  renderTeleportSwitcher();
}

// ---------- profiles drawer ----------

function profileFormHTML(p) {
  const v = (x) => esc(x || '');
  const pol = p && p.default_policy ? p.default_policy : 'read-only';
  const opt = (val, label) => `<option value="${val}"${pol === val ? ' selected' : ''}>${esc(label)}</option>`;
  return `<form class="tp-form" data-tp-form="${p ? esc(p.id) : 'new'}">`
    + `<div class="tp-quick"><label>${esc(tt('tp_quick_label', 'Quick Paste (tsh login command)'))}`
    + `<textarea rows="2" class="tp-mono" data-tp-quick-input spellcheck="false" autocomplete="off" placeholder="${esc(tt('tp_quick_placeholder', QUICK_PLACEHOLDER))}"></textarea></label>`
    + `<div class="tp-quick-row"><button type="button" class="btn btn-sm btn-ghost" data-tp="quick-clear">${esc(tt('tp_quick_clear', 'Clear'))}</button>`
    + `<span class="tp-muted tp-quick-status" data-tp-quick-status aria-live="polite"></span></div></div>`
    + `<label>${esc(tt('tp_name', 'Name'))}<input name="name" required maxlength="64" value="${v(p && p.name)}"></label>`
    + `<label>${esc(tt('tp_proxy', 'Proxy'))}<input name="proxy" required placeholder="teleport.example.com:443" value="${v(p && p.proxy)}"></label>`
    + `<label>${esc(tt('tp_auth', 'Auth connector'))}<input name="auth_connector" placeholder="local | oidc" value="${v(p && p.auth_connector)}"></label>`
    + `<label>${esc(tt('tp_user', 'Username'))}<input name="username" value="${v(p && p.username)}"></label>`
    + `<label>${esc(tt('tp_cluster', 'Teleport cluster'))}<input name="teleport_cluster" value="${v(p && p.teleport_cluster)}"></label>`
    + `<label>${esc(tt('tp_home', 'TELEPORT_HOME (optional)'))}<input name="teleport_home" placeholder="~/.tsh-prod" value="${v(p && p.teleport_home)}"></label>`
    + `<label>${esc(tt('tp_policy', 'Default policy'))}<select name="default_policy">`
    + opt('read-only', policyLabel('read-only')) + opt('no-exec', policyLabel('no-exec')) + opt('full', policyLabel('full'))
    + `</select></label>`
    + `<div class="tp-form-actions"><button type="submit" class="btn btn-sm">${esc(tt('tp_save', 'Save'))}</button>`
    + `<button type="button" class="btn btn-sm btn-ghost" data-tp="form-cancel">${esc(tt('tp_cancel', 'Cancel'))}</button></div>`
    + `</form>`;
}

function profilesListHTML() {
  const rows = TP.profiles.map((p) => {
    const st = TP.status[p.id];
    return `<tr><td>${esc(p.name)}</td><td>${esc(p.proxy)}</td><td>${esc(p.teleport_cluster)}</td>`
      + `<td>${esc(policyLabel(p.default_policy))}</td><td>${sessionChip(p.id)}</td><td class="tp-actions">`
      + `<button class="btn btn-sm" data-tp="relogin" data-id="${esc(p.id)}">${esc(st && st.active && !st.expired ? tt('tp_login_again', 'Login again') : tt('tp_login', 'Login'))}</button>`
      + `<button class="btn btn-sm btn-ghost" data-tp="sync" data-id="${esc(p.id)}">${esc(tt('tp_sync', 'Sync Clusters'))}</button>`
      + `<button class="btn btn-sm btn-ghost" data-tp="sync-all" data-id="${esc(p.id)}">${esc(tt('tp_sync_all', 'Sync All Contexts'))}</button>`
      + `<button class="btn btn-sm btn-ghost" data-tp="logout" data-id="${esc(p.id)}">${esc(tt('tp_logout', 'Logout'))}</button>`
      + `<button class="btn btn-sm btn-ghost" data-tp="edit" data-id="${esc(p.id)}">${esc(tt('tp_edit', 'Edit'))}</button>`
      + `<button class="btn btn-sm btn-ghost tp-danger" data-tp="delete" data-id="${esc(p.id)}">${esc(tt('tp_delete', 'Delete'))}</button>`
      + `</td></tr>`;
  }).join('');
  const table = TP.profiles.length
    ? `<table class="tp-table"><thead><tr><th>${esc(tt('tp_name', 'Name'))}</th><th>${esc(tt('tp_proxy', 'Proxy'))}</th>`
      + `<th>${esc(tt('tp_cluster', 'Teleport cluster'))}</th><th>${esc(tt('tp_policy', 'Default policy'))}</th>`
      + `<th>${esc(tt('tp_session', 'Session'))}</th><th></th></tr></thead><tbody>${rows}</tbody></table>`
    : `<p class="tp-muted">${esc(tt('tp_none', 'No Teleport profiles yet.'))}</p>`;
  return `<div id="tpCliCard" class="tp-cli-card">${cliCardInner()}</div>` + table
    + `<div class="tp-form-actions"><button class="btn btn-sm" data-tp="new">${esc(tt('tp_new', 'New profile'))}</button></div>`;
}

// ---------- Teleport CLI (tsh) card: ADR 0080 (check) and ADR 0081 (managed install) ----------

async function loadCLIStatus() {
  const r = await apiJSON('GET', '/api/teleport/cli/status');
  if (r.ok) TP.cli = r.data;
  return TP.cli;
}

// The profile whose proxy version the check reads: the one with a live session, otherwise the first one.
function profileForCLICheck() {
  const active = TP.profiles.find((p) => TP.status[p.id] && TP.status[p.id].active);
  return active || TP.profiles[0] || null;
}

function cliSourceLabel(source) {
  return { env: tt('tp_cli_src_env', 'Env'), managed: tt('tp_cli_src_managed', 'Managed'), system: tt('tp_cli_src_system', 'System') }[source] || '';
}

function cliResultHTML(c) {
  if (!c) return '';
  if (c.status === 'check_failed') {
    return `<p class="tp-warn" role="status">${esc(tt('tp_cli_check_failed', 'Check failed: {error}', { error: c.error || '' }))}</p>`;
  }
  let main = '';
  if (c.status === 'update_available') main = tt('tp_cli_update_available', 'Update available: {installed} → {latest}', { installed: c.installed || '-', latest: c.latest });
  else if (c.status === 'up_to_date') main = tt('tp_cli_up_to_date', 'Up to date (v{version})', { version: c.installed || c.latest });
  else if (c.status === 'not_installed') main = tt('tp_cli_status_not_installed', 'tsh is not installed on this server. Install it to use Teleport profiles.');
  else main = tt('tp_cli_status_unknown', 'The installed version cannot be compared with the latest release.');
  const parts = [`<p class="tp-cli-main">${esc(main)}</p>`];
  if (c.major_version_mismatch && c.proxy && c.proxy.version) {
    parts.push(`<p class="tp-warn">${esc(tt('tp_cli_major_mismatch', 'Major version differs from the proxy (v{proxy}). Pick a version that matches the proxy.', { proxy: c.proxy.version }))}</p>`);
  }
  if (c.proxy && c.proxy.error) {
    parts.push(`<p class="tp-muted">${esc(tt('tp_cli_proxy_error', 'The proxy version could not be read: {error}', { error: c.proxy.error }))}</p>`);
  }
  return parts.join('');
}

// cliCardInner renders the card body. The install log lives in TP.cliLog, so a repaint keeps it.
function cliCardInner() {
  const tsh = (TP.cli && TP.cli.tsh) || {};
  const installed = !!tsh.installed;
  const check = TP.cliCheck;
  const busy = TP.cliBusy;
  const proxyVersion = check && check.proxy && check.proxy.version ? check.proxy.version : '';
  const latest = check && check.latest ? check.latest : '';

  const badge = installed
    ? `<span class="badge badge-healthy">${esc(cliSourceLabel(tsh.source))}</span>`
    : `<span class="badge badge-danger">${esc(tt('tp_cli_not_installed', 'Not Installed'))}</span>`;
  const kv = (label, value) => `<div class="tp-cli-kv"><span>${esc(label)}</span><strong>${value}</strong></div>`;

  const rows = [
    kv(tt('tp_cli_version', 'Installed version'), esc(installed ? (tsh.version || tt('tp_cli_unknown_version', 'unknown')) : '-')),
  ];
  if (installed && tsh.path) rows.push(kv(tt('tp_cli_path', 'Path'), `<code>${esc(tsh.path)}</code>`));
  rows.push(kv(tt('tp_cli_proxy_version', 'Proxy version'), esc(proxyVersion || tt('tp_cli_no_profile', 'Add a Teleport profile to see its proxy version.'))));

  const override = tsh.override_active
    ? `<p class="tp-warn">${esc(tt('tp_cli_override', 'PANTAU_TSH_BIN is set on this server, so Pantau runs that binary and not the managed tsh. Installing here does not change what runs.'))}</p>`
    : '';

  // Install is offered when tsh is missing, when a newer release exists, or when the major version differs from the proxy.
  const needsInstall = !installed || (check && (check.status === 'update_available' || check.status === 'not_installed' || check.major_version_mismatch));
  // "Match Proxy" is offered when the proxy runs a release other than the latest and other than what is installed.
  const matchProxy = proxyVersion && proxyVersion !== latest && proxyVersion !== (tsh.version || '');

  const actions = [
    `<button type="button" class="btn btn-sm" data-tp="cli-check"${busy ? ' disabled' : ''}>${esc(busy ? tt('tp_cli_checking', 'Checking…') : tt('tp_cli_check', 'Check for updates'))}</button>`,
  ];
  if (needsInstall) {
    actions.push(`<button type="button" class="btn btn-sm btn-primary" data-tp="cli-install" data-version="${esc(latest)}"${busy ? ' disabled' : ''}>${esc(tt('tp_cli_install', 'Install / Update now'))}</button>`);
  }
  if (matchProxy) {
    actions.push(`<button type="button" class="btn btn-sm" data-tp="cli-install" data-version="${esc(proxyVersion)}"${busy ? ' disabled' : ''}>${esc(tt('tp_cli_match', 'Match Proxy v{version}', { version: proxyVersion }))}</button>`);
  }
  if (check && check.release_url) {
    actions.push(`<a class="tp-link" href="${esc(check.release_url)}" target="_blank" rel="noopener noreferrer">${esc(tt('tp_cli_release_notes', 'Release notes'))}</a>`);
  }

  return `<div class="tp-cli-head"><strong>${esc(tt('tp_cli_title', 'Teleport CLI (tsh)'))}</strong> ${badge}</div>`
    + `<div class="tp-cli-kvs">${rows.join('')}</div>`
    + override
    + `<div class="tp-cli-result">${cliResultHTML(check)}</div>`
    + `<div class="tp-cli-actions">${actions.join('')}</div>`
    + `<pre class="tp-cli-log" id="tpCliLog"${TP.cliLog ? '' : ' hidden'}>${esc(TP.cliLog)}</pre>`
    + `<p class="tp-muted">${esc(tt('tp_cli_hint', 'Check reads only: it contacts the Teleport release site and the proxy, and installs nothing. Install downloads the release, verifies its SHA-256 and only then replaces the managed tsh.'))}</p>`;
}

function renderCLICard() {
  const el = document.getElementById('tpCliCard');
  if (el) el.innerHTML = cliCardInner();
}

function appendCLILog(text) {
  TP.cliLog += text;
  const el = document.getElementById('tpCliLog');
  if (el) {
    el.hidden = false;
    el.textContent = TP.cliLog;
    el.scrollTop = el.scrollHeight;
  }
}

// checkCLIUpdate runs POST /api/teleport/cli/check-update. A failed request is shown as check_failed, never as up to date.
async function checkCLIUpdate() {
  if (TP.cliBusy) return;
  TP.cliBusy = true;
  renderCLICard();
  try {
    const profile = profileForCLICheck();
    const r = await apiJSON('POST', '/api/teleport/cli/check-update', profile ? { profile_id: profile.id } : {});
    TP.cliCheck = r.ok ? r.data : { status: 'check_failed', error: (r.data && r.data.error) || tt('tp_failed', 'Teleport request failed') };
  } catch (e) {
    TP.cliCheck = { status: 'check_failed', error: e.message };
  } finally {
    TP.cliBusy = false;
    renderCLICard();
  }
}

// readInstallStream reads the NDJSON answer of the install: {"log"} lines, then {"done":true[,"error"]}.
async function readInstallStream(body) {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buf = '';
  let failure = '';
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += decoder.decode(value, { stream: true });
    let nl = buf.indexOf('\n');
    while (nl >= 0) {
      const line = buf.slice(0, nl).trim();
      buf = buf.slice(nl + 1);
      nl = buf.indexOf('\n');
      if (!line) continue;
      let msg = null;
      try { msg = JSON.parse(line); } catch (_) { continue; }
      if (msg.log) appendCLILog(msg.log);
      if (msg.done && msg.error) failure = msg.error;
    }
  }
  return failure;
}

// installCLI runs POST /api/teleport/cli/install. An empty version installs the newest release.
async function installCLI(version) {
  if (TP.cliBusy) return;
  TP.cliBusy = true;
  TP.cliLog = '';
  renderCLICard();
  let failure = '';
  try {
    const res = await fetch('/api/teleport/cli/install', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(version ? { version } : {}),
    });
    if (res.status === 409) {
      failure = tt('tp_cli_busy', 'An install is already running');
    } else if (!res.ok) {
      let d = {};
      try { d = await res.json(); } catch (_) { d = {}; }
      failure = d.error || tt('tp_failed', 'Teleport request failed');
    } else {
      failure = await readInstallStream(res.body);
    }
  } catch (e) {
    failure = e.message;
  }
  TP.cliBusy = false;
  await loadCLIStatus();
  if (failure) {
    appendCLILog(`${tt('tp_cli_install_failed', 'The install failed')}: ${failure}\n`);
    notify(failure, 'error');
    renderCLICard();
    return;
  }
  notify(tt('tp_cli_installed_ok', 'tsh {version} is installed', { version: (TP.cli && TP.cli.tsh && TP.cli.tsh.version) || '' }), 'success');
  await checkCLIUpdate();
}

function ensureOverlay(id, title) {
  let el = document.getElementById(id);
  if (!el) {
    el = document.createElement('div');
    el.id = id;
    el.className = 'modal';
    el.setAttribute('role', 'dialog');
    el.setAttribute('aria-modal', 'true');
    el.innerHTML = `<div class="modal-content modal-dialog tp-dialog">`
      + `<div class="modal-header"><h3 data-tp-title></h3>`
      + `<button type="button" class="btn btn-sm btn-ghost" data-tp="close" aria-label="${esc(tt('tp_close', 'Close'))}">×</button></div>`
      + `<div class="modal-body" data-tp-body></div></div>`;
    document.body.appendChild(el);
  }
  el.querySelector('[data-tp-title]').textContent = title;
  return el;
}

async function openProfiles() {
  await tpLoadProfiles();
  await loadCLIStatus();
  const el = ensureOverlay('tpProfilesModal', tt('tp_title', 'Teleport Profiles'));
  el.querySelector('[data-tp-body]').innerHTML = profilesListHTML();
  for (const p of TP.profiles) tpStatusFor(p.id);
  if (typeof window.openModal === 'function') window.openModal('tpProfilesModal');
  else el.classList.add('open');
}

function openProfileForm(id) {
  const p = id ? TP.profiles.find((x) => Number(x.id) === Number(id)) : null;
  TP.editingId = p ? p.id : null;
  const el = ensureOverlay('tpProfilesModal', tt('tp_title', 'Teleport Profiles'));
  el.querySelector('[data-tp-body]').innerHTML = profileFormHTML(p);
}

async function saveProfileForm(form) {
  const fd = new FormData(form);
  const body = {};
  for (const [k, v] of fd.entries()) body[k] = String(v).trim();
  const id = form.getAttribute('data-tp-form');
  const r = id && id !== 'new'
    ? await apiJSON('PUT', `/api/teleport/profiles/${id}`, body)
    : await apiJSON('POST', '/api/teleport/profiles', body);
  if (!r.ok) {
    notify((r.data && r.data.error) || tt('tp_failed', 'Teleport request failed'), 'error');
    return;
  }
  notify(tt('tp_saved', 'Profile saved'), 'success');
  await tpLoadProfiles();
  openProfiles();
}

// ---------- quick paste: a raw `tsh login` command ----------
// Mirrors internal/teleport/command.go. Pure: it runs nothing, and it fails the whole command rather than mapping part
// of it. The Go rules are the source of truth; change both together.
const QUICK_PLACEHOLDER = 'tsh login --proxy=teleport.example.com:443 --auth=local --user=alice cluster.example.com';
const QUICK_META = /[;&|`$<>(){}\\]/;
const QUICK_ENV = /^[A-Za-z_][A-Za-z0-9_]*=/;
const QUICK_IGNORED = { browser: true, ttl: true, 'mfa-mode': true, insecure: false, 'request-id': true, 'skip-version-check': false };
const QUICK_VALUE_FLAGS = ['proxy', 'auth', 'user', 'cluster'];
const QUICK_RE = {
  proxy: /^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$/,
  auth_connector: /^[a-z0-9]([a-z0-9_-]{0,62})$/,
  username: /^[A-Za-z0-9]([A-Za-z0-9._@+-]{0,127})$/,
  teleport_cluster: /^[A-Za-z0-9]([A-Za-z0-9.-]{0,252})$/,
};
// Form field -> short label shown in the "Mapped:" status.
const QUICK_MAP = [['proxy', 'proxy'], ['auth_connector', 'auth'], ['username', 'user'], ['teleport_cluster', 'cluster'], ['teleport_home', 'home']];
const QUICK_FIELD_LABEL = {
  proxy: ['tp_proxy', 'Proxy'], auth_connector: ['tp_auth', 'Auth connector'], username: ['tp_user', 'Username'],
  teleport_cluster: ['tp_cluster', 'Teleport cluster'], teleport_home: ['tp_home', 'TELEPORT_HOME (optional)'],
};

function quickFlagLabel(name) {
  return /^[a-z][a-z-]{0,31}$/.test(name) ? `--${name}` : '(?)';
}

// quickSplitWords splits on blanks outside quotes. Quotes are removed; no escapes. It returns null on an open quote.
function quickSplitWords(s) {
  const out = [];
  let cur = '';
  let quote = '';
  let inWord = false;
  for (const ch of s) {
    if (quote) {
      if (ch === quote) quote = '';
      else cur += ch;
    } else if (ch === '"' || ch === "'") {
      quote = ch;
      inWord = true;
    } else if (ch === ' ' || ch === '\t') {
      if (inWord) {
        out.push(cur);
        cur = '';
        inWord = false;
      }
    } else {
      cur += ch;
      inWord = true;
    }
  }
  if (quote) return null;
  if (inWord) out.push(cur);
  return out;
}

// quickLogicalLines drops the "$ " prompt and joins backslash continuations.
function quickLogicalLines(text) {
  const out = [];
  let cur = '';
  for (let line of text.split('\n')) {
    line = line.trim();
    line = line.startsWith('$ ') ? line.slice(2).trim() : line;
    if (line.endsWith('\\')) {
      cur += line.slice(0, -1) + ' ';
      continue;
    }
    cur += line;
    out.push(cur);
    cur = '';
  }
  if (cur) out.push(cur);
  return out;
}

function quickHomeOK(home) {
  if (/[\u0000\r\n]/.test(home)) return false;
  if (!home.startsWith('/') && !home.startsWith('~/')) return false;
  return !home.split('/').includes('..');
}

// parseTshLogin returns { ok, fields, name, ignored } or { ok: false, code, flag?, field? }.
function parseTshLogin(raw) {
  const fail = (code, extra) => ({ ok: false, code, ...(extra || {}) });
  if (new TextEncoder().encode(String(raw || '')).length > 8192) return fail('long');
  const text = String(raw || '').replace(/\r\n/g, '\n');
  if (/[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/.test(text)) return fail('chars');

  let found = false;
  let home = '';
  let args = [];
  const setHome = (val) => {
    if (home && val && home !== val) return false;
    if (val) home = val;
    return true;
  };
  for (const line of quickLogicalLines(text)) {
    const words = line.split(/\s+/).filter(Boolean);
    if (!words.length) continue;
    const first = words[0];
    if (first !== 'export' && first !== 'tsh' && !QUICK_ENV.test(first)) continue;
    const tokens = quickSplitWords(line);
    if (tokens === null) {
      if (words.length > 1 && words[0] === 'tsh' && words[1] === 'login') return fail('quote');
      continue; // prose with an apostrophe, not a command
    }
    let i = 0;
    while (i < tokens.length && QUICK_ENV.test(tokens[i])) i++;
    if (i + 1 < tokens.length && tokens[i] === 'tsh' && tokens[i + 1] === 'login') {
      if (QUICK_META.test(line)) return fail('chars');
      if (found) return fail('multi');
      found = true;
      for (const a of tokens.slice(0, i)) {
        const eq = a.indexOf('=');
        const name = a.slice(0, eq);
        if (name === 'TELEPORT_HOME') {
          if (!setHome(a.slice(eq + 1))) return fail('home');
        } else if (name !== 'KUBECONFIG') {
          return fail('env');
        }
      }
      args = tokens.slice(i + 2);
    } else if (i === 0 && tokens.length === 2 && tokens[0] === 'export') {
      if (QUICK_META.test(line)) return fail('chars');
      const eq = tokens[1].indexOf('=');
      if (eq > 0 && tokens[1].slice(0, eq) === 'TELEPORT_HOME' && !setHome(tokens[1].slice(eq + 1))) return fail('home');
    }
  }
  if (!found) return fail('none');

  const values = {};
  const ignored = [];
  for (let i = 0; i < args.length; i++) {
    const tok = args[i];
    if (!tok.startsWith('-')) {
      if (tok === '') return fail('flag', { flag: '(?)' });
      if ('cluster' in values) return fail('flag', { flag: '--cluster' });
      values.cluster = tok;
      continue;
    }
    const long = tok.startsWith('--');
    const body = long ? tok.slice(2) : tok.slice(1);
    const eq = body.indexOf('=');
    const hasVal = eq >= 0;
    let name = hasVal ? body.slice(0, eq) : body;
    let val = hasVal ? body.slice(eq + 1) : '';
    if (!long && name !== 'u') return fail('flag', { flag: quickFlagLabel(name) });
    if (!long) name = 'user';
    if (QUICK_VALUE_FLAGS.includes(name)) {
      if (!hasVal) {
        if (i + 1 >= args.length) return fail('flag', { flag: quickFlagLabel(name) });
        i++;
        val = args[i];
      }
      if (val === '' || name in values) return fail('flag', { flag: quickFlagLabel(name) });
      values[name] = val;
      continue;
    }
    if (long && Object.prototype.hasOwnProperty.call(QUICK_IGNORED, name)) {
      if (QUICK_IGNORED[name] && !hasVal) {
        if (i + 1 >= args.length) return fail('flag', { flag: quickFlagLabel(name) });
        i++;
      }
      ignored.push(name);
      continue;
    }
    return fail('flag', { flag: quickFlagLabel(name) });
  }

  const fields = {
    proxy: values.proxy || '', auth_connector: values.auth || '', username: values.user || '',
    teleport_cluster: values.cluster || '', teleport_home: home,
  };
  if (!fields.proxy) return fail('field', { field: 'proxy' });
  for (const k of ['proxy', 'auth_connector', 'username', 'teleport_cluster']) {
    if (fields[k] && !QUICK_RE[k].test(fields[k])) return fail('field', { field: k });
  }
  if (home && !quickHomeOK(home)) return fail('field', { field: 'teleport_home' });

  const name = fields.teleport_cluster || (fields.proxy.includes(':') ? fields.proxy.slice(0, fields.proxy.lastIndexOf(':')) : fields.proxy);
  return { ok: true, fields, name, ignored };
}

function quickErrorText(res) {
  switch (res.code) {
    case 'long': return tt('tp_quick_err_long', 'Command is too long');
    case 'chars': return tt('tp_quick_err_chars', 'Command contains characters or shell syntax that are not allowed');
    case 'quote': return tt('tp_quick_err_quote', 'Unterminated quote in the tsh login command');
    case 'none': return tt('tp_quick_err_none', 'No tsh login command found');
    case 'multi': return tt('tp_quick_err_multi', 'More than one tsh login command');
    case 'flag': return tt('tp_quick_err_flag', 'Flag {flag} is unsupported, repeated, or missing its value', { flag: res.flag });
    case 'env': return tt('tp_quick_err_env', 'Unsupported environment variable before tsh login');
    case 'home': return tt('tp_quick_err_home', 'Conflicting TELEPORT_HOME values');
    case 'field': {
      const [key, fallback] = QUICK_FIELD_LABEL[res.field];
      return tt('tp_quick_err_field', 'Invalid value for {field}', { field: tt(key, fallback) });
    }
    default: return tt('tp_failed', 'Teleport request failed');
  }
}

function setQuickStatus(el, text, isError) {
  if (!el) return;
  el.textContent = text;
  el.classList.toggle('tp-quick-err', !!isError);
}

// flashField gives a field that was just filled a short highlight, so the change is visible.
function flashField(input) {
  input.classList.remove('tp-flash');
  void input.offsetWidth;
  input.classList.add('tp-flash');
  setTimeout(() => input.classList.remove('tp-flash'), 1200);
}

// applyQuickPaste fills the form from the pasted command. On a parse error it only shows the message, so fields that
// were already correct stay as they are. Name is filled only while the user has not edited it.
function applyQuickPaste(ta) {
  const form = ta.closest('form[data-tp-form]');
  if (!form) return;
  const status = form.querySelector('[data-tp-quick-status]');
  if (!ta.value.trim()) {
    setQuickStatus(status, '', false);
    return;
  }
  const res = parseTshLogin(ta.value);
  if (!res.ok) {
    setQuickStatus(status, quickErrorText(res), true);
    return;
  }
  const mapped = [];
  for (const [formName, label] of QUICK_MAP) {
    const val = res.fields[formName];
    if (!val) continue;
    mapped.push(label);
    const input = form.querySelector(`[name="${formName}"]`);
    if (input && input.value !== val) {
      input.value = val;
      flashField(input);
    }
  }
  const nameInput = form.querySelector('[name="name"]');
  if (nameInput && res.name && nameInput.dataset.manual !== '1' && nameInput.value !== res.name) {
    nameInput.value = res.name;
    flashField(nameInput);
  }
  let text = mapped.length ? tt('tp_quick_mapped', 'Mapped: {fields}', { fields: mapped.join(', ') }) : '';
  if (res.ignored.length) {
    text += (text ? ' · ' : '') + tt('tp_quick_ignored', 'Ignored: {flags}', { flags: res.ignored.join(', ') });
  }
  setQuickStatus(status, text, false);
}

let quickTimer = 0;
function onQuickInput(e) {
  const t = e.target;
  if (!t || !t.matches) return;
  if (t.matches('form[data-tp-form] input[name="name"]')) {
    t.dataset.manual = '1';
    return;
  }
  if (!t.matches('[data-tp-quick-input]')) return;
  clearTimeout(quickTimer);
  quickTimer = setTimeout(() => applyQuickPaste(t), 150);
}

async function syncProfile(profileId, withContexts) {
  const r = await apiJSON('POST', `/api/teleport/profiles/${profileId}/sync`, { sync_contexts: !!withContexts });
  if (!r.ok) {
    handleFailure(r.data, profileId);
    return null;
  }
  const added = (r.data.added || []).length;
  const removed = (r.data.removed || []).length;
  const warn = r.data.context_errors ? ' — ' + tt('tp_some_contexts_failed', 'some contexts failed') : '';
  notify(tt('tp_sync_done', 'Clusters synced: +{added} / −{removed}', { added, removed }) + warn, r.data.context_errors ? 'warning' : 'success');
  if (typeof window.loadKubeClusters === 'function') await window.loadKubeClusters();
  return r.data;
}

async function logoutProfile(profileId) {
  if (!window.confirm(tt('tp_confirm_logout', 'Log out of this profile and remove its isolated kubeconfig?'))) return;
  const r = await apiJSON('POST', `/api/teleport/profiles/${profileId}/logout`, { clean_kubeconfig: true });
  if (!r.ok) {
    handleFailure(r.data, profileId);
    return;
  }
  notify(tt('tp_logged_out', 'Logged out'), 'success');
  TP.status[profileId] = { active: false, profile_id: profileId };
  if (typeof window.loadKubeClusters === 'function') await window.loadKubeClusters();
  openProfiles();
}

async function deleteProfile(profileId) {
  if (!window.confirm(tt('tp_confirm_delete', 'Delete this profile and its clusters?'))) return;
  const r = await apiJSON('DELETE', `/api/teleport/profiles/${profileId}`);
  if (!r.ok) {
    notify((r.data && r.data.error) || tt('tp_failed', 'Teleport request failed'), 'error');
    return;
  }
  delete TP.status[profileId];
  await tpLoadProfiles();
  if (typeof window.loadKubeClusters === 'function') await window.loadKubeClusters();
  openProfiles();
}

async function syncAllProfiles() {
  await tpLoadProfiles();
  for (const p of TP.profiles) await syncProfile(p.id, false);
}

// ---------- interactive login (non-terminal form over tsh login PTY) ----------

const TP_MFA_KEY = 'pantau_tp_mfa_mode';

function stripLoginAnsi(s) {
  return String(s || '')
    .replace(/\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g, '')
    .replace(/\x1b\[[0-9;?]*[A-Za-z]/g, '')
    .replace(/\r\n/g, '\n')
    .replace(/\r/g, '\n');
}

function closeLogin() {
  const L = TP.login;
  if (!L) return;
  TP.login = null;
  try { if (L.ws && L.ws.readyState <= 1) L.ws.close(); } catch (_) { /* already closing */ }
  const el = document.getElementById('tpLoginModal');
  if (el) {
    if (typeof window.closeModal === 'function') window.closeModal('tpLoginModal');
    else el.classList.remove('open');
  }
}

function setLoginStatus(text, cls) {
  const el = document.getElementById('tpLoginStatus');
  if (!el) return;
  el.textContent = text;
  el.className = 'tp-login-status ' + (cls || '');
}

function detectLoginPrompt(tail) {
  const clean = (tail || '').trim();
  if (!clean) return null;
  const urlMatch = clean.match(/https?:\/\/[^\s<>"']+/);
  if (urlMatch && /browser|link|open|web|sso|login|mfa|127\.0\.0\.1|localhost/i.test(clean)) {
    const url = urlMatch[0].replace(/[.,;)]+$/, '');
    return { kind: 'browser', url, label: clean };
  }
  const lines = clean.split('\n').map((x) => x.trim()).filter(Boolean);
  const pwdLine = lines.find((l) => /enter password|password for/i.test(l));
  if (pwdLine) return { kind: 'password', label: pwdLine };
  const otpLine = lines.find((l) => /otp code|enter.*code|verification code/i.test(l));
  if (otpLine) return { kind: 'otp', label: otpLine };
  const tapOtpLine = lines.find((l) => /tap any security key.*otp|security key or enter a code/i.test(l));
  if (tapOtpLine) return { kind: 'otp', label: tapOtpLine };
  const keyLine = lines.find((l) => /tap any security key|tap your.*key|touch.*id|waiting for.*webauthn|insert.*security key/i.test(l));
  if (keyLine) return { kind: 'webauthn', label: keyLine };
  const last = lines[lines.length - 1] || '';
  if ((last.endsWith(':') || last.endsWith('?') || /\[y\/n\]/i.test(last)) && !/^https?:/i.test(last)) {
    return { kind: 'text', label: last };
  }
  return null;
}

function renderLoginPrompt(L) {
  const card = document.getElementById('tpLoginCard');
  if (!card || !L || L.finished) return;
  const tail = L.cleanText.slice(L.answeredAt);
  const prompt = detectLoginPrompt(tail);
  if (!prompt) {
    if (L.activeKind) {
      L.activeKind = '';
      card.innerHTML = `<p class="tp-login-prompt">${esc(tt('tp_login_waiting', 'Waiting for Teleport…'))}</p>`;
    }
    return;
  }
  if (prompt.kind === L.activeKind && prompt.label === L.activeLabel) return;
  L.activeKind = prompt.kind;
  L.activeLabel = prompt.label;
  if (prompt.kind === 'browser') {
    const safeUrl = prompt.url;
    card.innerHTML = `<p class="tp-login-prompt">${esc(tt('tp_login_browser_hint', 'Complete authentication in the opened browser tab, then wait here.'))}</p>`
      + `<div class="tp-login-sso"><a class="btn btn-primary btn-sm" href="${esc(safeUrl)}" target="_blank" rel="noopener noreferrer">${esc(tt('tp_login_open_browser', 'Open Login / MFA in Browser'))}</a>`
      + `<code style="font-size:11px;word-break:break-all">${esc(safeUrl)}</code></div>`;
    return;
  }
  if (prompt.kind === 'webauthn') {
    card.innerHTML = `<p class="tp-login-prompt">${esc(prompt.label)}</p>`
      + `<p class="tp-login-status">${esc(tt('tp_login_webauthn_hint', 'Waiting for a local key on the server. For Chrome Google Password Manager Passkey, switch to Browser / Passkey.'))}</p>`
      + `<div class="tp-login-row"><button type="button" class="btn btn-primary btn-sm" id="tpSwitchBrowserBtn">${esc(tt('tp_login_switch_browser', 'Use Browser / Passkey'))}</button></div>`;
    const swBtn = document.getElementById('tpSwitchBrowserBtn');
    if (swBtn) {
      swBtn.addEventListener('click', () => {
        localStorage.setItem(TP_MFA_KEY, 'browser');
        openLogin(L.profileId, 'browser');
      });
    }
    return;
  }
  const isPwd = prompt.kind === 'password';
  const isOtp = prompt.kind === 'otp';
  const inputType = isPwd ? 'password' : 'text';
  const ac = isPwd ? 'current-password' : (isOtp ? 'one-time-code' : 'off');
  const im = isOtp ? 'inputmode="numeric"' : '';
  const ph = isPwd
    ? tt('tp_login_password_ph', 'Enter Teleport password')
    : (isOtp ? tt('tp_login_otp_ph', 'Enter 6-digit OTP code') : '');
  const btnLabel = isOtp
    ? tt('tp_login_verify', 'Verify MFA')
    : tt('tp_login_submit', 'Submit');
  card.innerHTML = `<form id="tpLoginForm" class="tp-login-form">`
    + `<p class="tp-login-prompt">${esc(prompt.label)}</p>`
    + `<div class="tp-login-row">`
    + `<input id="tpLoginInput" type="${inputType}" autocomplete="${ac}" ${im} placeholder="${esc(ph)}" required />`
    + `<button type="submit" class="btn btn-primary btn-sm">${esc(btnLabel)}</button>`
    + `</div></form>`;
  const form = document.getElementById('tpLoginForm');
  const inp = document.getElementById('tpLoginInput');
  if (inp) setTimeout(() => inp.focus(), 20);
  if (form) {
    form.addEventListener('submit', (ev) => {
      ev.preventDefault();
      if (!inp || !L.ws || L.ws.readyState !== 1) return;
      const val = inp.value;
      L.answeredAt = L.cleanText.length;
      L.activeKind = 'waiting';
      L.activeLabel = '';
      L.ws.send(new TextEncoder().encode(val + '\r'));
      card.innerHTML = `<p class="tp-login-prompt">${esc(tt('tp_login_waiting', 'Waiting for Teleport…'))}</p>`;
    });
  }
}

function handleLoginControl(m, profileId) {
  if (!m || typeof m !== 'object') return;
  const L = TP.login;
  if (m.type === 'exit') {
    if (L) L.finished = true;
    const card = document.getElementById('tpLoginCard');
    if (m.success) {
      if (card) card.style.display = 'none';
      setLoginStatus(tt('tp_login_ok', 'Login succeeded. Syncing clusters…'), 'tp-ok');
      syncProfile(profileId, false).then(() => {
        tpStatusFor(profileId);
        hideExpiredBanner();
      });
    } else {
      const errLine = L ? (L.cleanText.split('\n').map((x) => x.trim()).reverse().find((x) => /^ERROR:/i.test(x)) || '') : '';
      const msg = errLine || tt('tp_login_fail', 'Login failed (exit {code}).', { code: m.code });
      setLoginStatus(msg, 'tp-bad');
      if (card) {
        card.style.display = '';
        card.innerHTML = `<div class="tp-login-row"><button type="button" class="btn btn-primary btn-sm" data-tp="login-retry" data-id="${profileId}">${esc(tt('tp_login_retry', 'Retry Login'))}</button></div>`;
      }
    }
    return;
  }
  if (m.type === 'error') {
    if (L) L.finished = true;
    const text = m.code === 'TELEPORT_LOGIN_IN_PROGRESS'
      ? tt('tp_login_busy', 'A login for this profile is already running.')
      : (m.error || tt('tp_failed', 'Teleport request failed'));
    setLoginStatus(text, 'tp-bad');
  }
}

// openLogin opens a clean non-terminal login form that drives `tsh login` (including MFA) over the PTY WebSocket.
function openLogin(profileId, mfaOverride) {
  closeLogin();
  const p = TP.profiles.find((x) => Number(x.id) === Number(profileId));
  const mfaMode = mfaOverride !== undefined ? String(mfaOverride) : (localStorage.getItem(TP_MFA_KEY) || '');
  const el = ensureOverlay('tpLoginModal', tt('tp_login_title', 'tsh login — {name}', { name: p ? p.name : '' }));
  const metaParts = [];
  if (p && p.proxy) metaParts.push(`<span>Proxy: <strong>${esc(p.proxy)}</strong></span>`);
  if (p && p.username) metaParts.push(`<span>User: <strong>${esc(p.username)}</strong></span>`);
  if (p && p.auth_connector) metaParts.push(`<span>Auth: <strong>${esc(p.auth_connector)}</strong></span>`);
  if (p && p.teleport_cluster) metaParts.push(`<span>Cluster: <strong>${esc(p.teleport_cluster)}</strong></span>`);

  el.querySelector('[data-tp-body]').innerHTML = `<div class="tp-login-box">`
    + (metaParts.length ? `<div class="tp-login-meta">${metaParts.join('')}</div>` : '')
    + `<div class="tp-login-mfa"><label for="tpLoginMfaMode">${esc(tt('tp_login_mfa_mode', 'MFA Method'))}</label>`
    + `<select id="tpLoginMfaMode">`
    + `<option value=""${mfaMode === '' ? ' selected' : ''}>${esc(tt('tp_login_mfa_auto', 'Auto (Default)'))}</option>`
    + `<option value="otp"${mfaMode === 'otp' ? ' selected' : ''}>${esc(tt('tp_login_mfa_otp', 'OTP (Authenticator)'))}</option>`
    + `<option value="browser"${mfaMode === 'browser' ? ' selected' : ''}>${esc(tt('tp_login_mfa_browser', 'Browser / Passkey (Chrome / SSO)'))}</option>`
    + `<option value="platform"${mfaMode === 'platform' ? ' selected' : ''}>${esc(tt('tp_login_mfa_platform', 'Local Platform Key (Server TouchID)'))}</option>`
    + `<option value="cross-platform"${mfaMode === 'cross-platform' ? ' selected' : ''}>${esc(tt('tp_login_mfa_cross', 'Local Security Key (Server FIDO2)'))}</option>`
    + `</select></div>`
    + `<div id="tpLoginCard" class="tp-login-card"><p class="tp-login-prompt">${esc(tt('tp_login_connecting', 'Connecting to Teleport…'))}</p></div>`
    + `<p id="tpLoginStatus" class="tp-login-status"></p>`
    + `<details class="tp-login-details"><summary>${esc(tt('tp_login_raw_toggle', 'Show raw output'))}</summary><pre id="tpLoginRaw" class="tp-login-raw"></pre></details>`
    + `</div>`;

  if (typeof window.openModal === 'function') window.openModal('tpLoginModal');
  else el.classList.add('open');

  const mfaSel = document.getElementById('tpLoginMfaMode');
  if (mfaSel) {
    mfaSel.addEventListener('change', () => {
      const next = mfaSel.value;
      localStorage.setItem(TP_MFA_KEY, next);
      openLogin(profileId, next);
    });
  }

  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  const qs = `cols=120&rows=30` + (mfaMode ? `&mfa_mode=${encodeURIComponent(mfaMode)}` : '');
  const url = `${proto}//${location.host}/api/teleport/profiles/${profileId}/login/ws?${qs}`;
  const ws = new WebSocket(url);
  ws.binaryType = 'arraybuffer';
  const decoder = new TextDecoder();
  const L = { ws, profileId, mfaMode, cleanText: '', answeredAt: 0, activeKind: '', activeLabel: '', finished: false };
  TP.login = L;

  ws.onmessage = (ev) => {
    if (typeof ev.data === 'string') {
      let m = null;
      try { m = JSON.parse(ev.data); } catch (_) { return; }
      handleLoginControl(m, profileId);
      return;
    }
    const chunk = stripLoginAnsi(decoder.decode(new Uint8Array(ev.data), { stream: true }));
    if (!chunk) return;
    L.cleanText += chunk;
    const rawEl = document.getElementById('tpLoginRaw');
    if (rawEl) {
      rawEl.textContent = L.cleanText;
      rawEl.scrollTop = rawEl.scrollHeight;
    }
    renderLoginPrompt(L);
  };
  ws.onclose = () => {
    if (TP.login === L && !L.finished) setLoginStatus(tt('tp_login_closed', 'Connection closed.'), '');
  };
  setLoginStatus(tt('tp_login_hint', 'Enter your credentials or MFA when prompted.'), '');
}

// ---------- events ----------

function onClick(e) {
  const btn = e.target.closest('[data-tp]');
  if (!btn) {
    if (TP.dropdownOpen && !e.target.closest('.tp-search-wrap')) closeDropdown();
    return;
  }
  const action = btn.getAttribute('data-tp');
  const id = Number(btn.getAttribute('data-id')) || 0;
  switch (action) {
    case 'switch': {
      const c = clusterById(id);
      if (c) switchToCluster(c);
      break;
    }
    case 'switch-host':
      closeDropdown();
      window.onSelectKubeHost(id);
      break;
    case 'profiles':
      openProfiles();
      break;
    case 'relogin':
      openLogin(id);
      break;
    case 'login-retry':
      openLogin(id, TP.login ? TP.login.mfaMode : undefined);
      break;
    case 'sync':
      syncProfile(id, false);
      break;
    case 'sync-all':
      syncProfile(id, true);
      break;
    case 'logout':
      logoutProfile(id);
      break;
    case 'edit':
      openProfileForm(id);
      break;
    case 'cli-check':
      checkCLIUpdate();
      break;
    case 'cli-install':
      installCLI(btn.getAttribute('data-version') || '');
      break;
    case 'new':
      openProfileForm(0);
      break;
    case 'delete':
      deleteProfile(id);
      break;
    case 'form-cancel':
      openProfiles();
      break;
    case 'quick-clear': {
      const form = btn.closest('form[data-tp-form]');
      if (form) {
        form.querySelector('[data-tp-quick-input]').value = '';
        setQuickStatus(form.querySelector('[data-tp-quick-status]'), '', false);
      }
      break;
    }
    case 'close': {
      const modal = btn.closest('.modal');
      if (modal && modal.id === 'tpLoginModal') closeLogin();
      else if (modal && typeof window.closeModal === 'function') window.closeModal(modal.id);
      break;
    }
    default:
      break;
  }
}

function onInput(e) {
  if (e.target && e.target.id === 'tpSearch') {
    if (!TP.dropdownOpen) openDropdown();
    else renderDropdown();
  }
}

function onSubmit(e) {
  const form = e.target.closest && e.target.closest('form[data-tp-form]');
  if (!form) return;
  e.preventDefault();
  saveProfileForm(form);
}

function onFocusSearch(e) {
  if (e.target && e.target.id === 'tpSearch') openDropdown();
}

function init() {
  if (TP.inited) return;
  TP.inited = true;
  restoreClusterState();
  document.addEventListener('click', onClick);
  document.addEventListener('input', onInput);
  document.addEventListener('submit', onSubmit);
  document.addEventListener('input', onQuickInput);
  document.addEventListener('focusin', onFocusSearch);
  window.addEventListener('beforeunload', rememberClusterState);
  tpLoadProfiles().then(() => renderTeleportSwitcher());
  TP.statusTimer = setInterval(() => {
    const c = clusterById(-(Number(S.selectedKubeHostId) || 0));
    if (c && c.source_type === 'teleport') tpStatusFor(c.teleport_profile_id);
  }, STATUS_REFRESH_MS);
}

// ---------- palette ----------

// teleportPaletteCommands returns command-palette entries: re-login per profile, sync, and one entry per cluster, so
// that typing "k8s staging" finds that cluster.
function teleportPaletteCommands() {
  const cmds = [];
  const add = (title, sub, icon, run) => cmds.push({ kind: 'command', group: 'commands', title, sub, icon, run });
  for (const p of TP.profiles) {
    add(tt('tp_cmd_relogin', 'Teleport: Re-Login {name}', { name: p.name }), p.proxy, 'plug', () => openLogin(p.id));
  }
  if (TP.profiles.length) add(tt('tp_cmd_sync', 'Teleport: Sync Clusters'), '', 'server', () => syncAllProfiles());
  for (const c of (S.kubeClusters || []).slice(0, PALETTE_CLUSTER_LIMIT)) {
    const sub = c.source_type === 'teleport' ? profileName(c.teleport_profile_id) : 'Kubeconfig';
    const badge = c.env_badge ? ' ' + envLabel(c.env_badge) : '';
    add(tt('tp_cmd_switch', 'k8s {name}', { name: c.name }) + badge, sub, 'boxes', () => switchToCluster(c));
  }
  return cmds;
}

export {
  renderTeleportSwitcher,
  openProfiles,
  openLogin,
  teleportPaletteCommands,
};

// Exposed for the palette, which reads TP through teleportPaletteCommands only.
window.TeleportPalette = { commands: teleportPaletteCommands };
