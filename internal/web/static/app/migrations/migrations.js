/* Migrations board (Milestone 2.2): waves and their items, each item moving through the six stages with its source and
   target hosts side by side. Every action goes through /api/migration/*. Nothing here contacts a host directly. */
(function () {
  'use strict';

  const M = (window.Migrations = window.Migrations || {});
  const STAGES = ['planned', 'provisioned', 'synced', 'verified', 'cutover', 'decommissioned'];
  const state = { waves: [], wave: null, items: [], hosts: [], parity: {}, notice: {} };

  /* ---------- i18n (EN + ID; every mig_* key needs both) ---------- */
  const DICT = {
    en: {
      mig_nav: 'Migrations', mig_title: 'Migration waves', mig_new_wave: 'New wave', mig_name: 'Name', mig_desc: 'Description',
      mig_source: 'Source provider', mig_target: 'Target provider', mig_window: 'Scheduled window', mig_create: 'Create wave',
      mig_no_waves: 'No waves yet. Create one to start a migration.', mig_no_items: 'This wave has no items yet.',
      mig_new_item: 'Add item', mig_item_title: 'Item title', mig_kind: 'Kind', mig_source_host: 'Source host (GCP)',
      mig_target_host: 'Target host (AWS)', mig_target_ref: 'Target reference', mig_add_item: 'Add item',
      mig_stage_rolled_back: 'Rolled Back', mig_check_parity: 'Check Parity', mig_dry_next: 'Dry-Run Next Step',
      mig_advance: 'Advance State', mig_rollback: 'Rollback', mig_rollback_reason: 'Reason for rollback',
      mig_ask_agent: 'Ask Agent', mig_source_side: 'Source (GCP)', mig_target_side: 'Target (AWS)', mig_unset: 'not set',
      mig_verdict_parity: 'Parity met', mig_verdict_gaps: 'Gaps found', mig_findings: 'Findings', mig_no_findings: 'Nothing to compare.',
      mig_dry_allowed: 'Dry run: the next step is allowed.', mig_dry_blocked: 'Dry run: blocked by',
      mig_done: 'Done', mig_failed: 'Could not complete the action', mig_reason_required: 'A reason is required for a rollback.',
      mig_advanced: 'Moved to {to}.', mig_rolled_back: 'Rolled back.', mig_at_end: 'Already at the final stage.',
      mig_wave_name_required: 'A wave needs a name.', mig_item_title_required: 'An item needs a title.',
      mig_ask_text: 'Check the parity of migration item {id} ({title}) and tell me what blocks the move to the next stage.',
      mig_status: 'Status', mig_no_wave_selected: 'Select a wave to see its items.', mig_area: 'Area',
      stage_planned: 'Planned', stage_provisioned: 'Provisioned', stage_synced: 'Synced', stage_verified: 'Verified',
      stage_cutover: 'Cutover', stage_decommissioned: 'Decommissioned', stage_rolled_back: 'Rolled Back',
    },
    id: {
      mig_nav: 'Migrasi', mig_title: 'Gelombang migrasi', mig_new_wave: 'Gelombang baru', mig_name: 'Nama', mig_desc: 'Deskripsi',
      mig_source: 'Provider sumber', mig_target: 'Provider target', mig_window: 'Jendela jadwal', mig_create: 'Buat gelombang',
      mig_no_waves: 'Belum ada gelombang. Buat satu untuk memulai migrasi.', mig_no_items: 'Gelombang ini belum punya item.',
      mig_new_item: 'Tambah item', mig_item_title: 'Judul item', mig_kind: 'Jenis', mig_source_host: 'Host sumber (GCP)',
      mig_target_host: 'Host target (AWS)', mig_target_ref: 'Referensi target', mig_add_item: 'Tambah item',
      mig_stage_rolled_back: 'Dikembalikan', mig_check_parity: 'Cek paritas', mig_dry_next: 'Simulasi tahap berikutnya',
      mig_advance: 'Lanjutkan tahap', mig_rollback: 'Rollback', mig_rollback_reason: 'Alasan rollback',
      mig_ask_agent: 'Tanya Agent', mig_source_side: 'Sumber (GCP)', mig_target_side: 'Target (AWS)', mig_unset: 'belum diisi',
      mig_verdict_parity: 'Paritas terpenuhi', mig_verdict_gaps: 'Ada kesenjangan', mig_findings: 'Temuan', mig_no_findings: 'Tidak ada yang dibandingkan.',
      mig_dry_allowed: 'Simulasi: tahap berikutnya diizinkan.', mig_dry_blocked: 'Simulasi: terhalang oleh',
      mig_done: 'Selesai', mig_failed: 'Aksi tidak bisa diselesaikan', mig_reason_required: 'Rollback memerlukan alasan.',
      mig_advanced: 'Pindah ke {to}.', mig_rolled_back: 'Dikembalikan.', mig_at_end: 'Sudah di tahap akhir.',
      mig_wave_name_required: 'Gelombang memerlukan nama.', mig_item_title_required: 'Item memerlukan judul.',
      mig_ask_text: 'Cek paritas item migrasi {id} ({title}) dan jelaskan apa yang menghalangi pindah ke tahap berikutnya.',
      mig_status: 'Status', mig_no_wave_selected: 'Pilih gelombang untuk melihat itemnya.', mig_area: 'Area',
      stage_planned: 'Direncanakan', stage_provisioned: 'Disediakan', stage_synced: 'Disinkronkan', stage_verified: 'Diverifikasi',
      stage_cutover: 'Cutover', stage_decommissioned: 'Dinonaktifkan', stage_rolled_back: 'Dikembalikan',
    },
  };
  if (typeof I18N !== 'undefined') {
    ['en', 'id'].forEach(function (lang) { I18N[lang] = Object.assign(I18N[lang] || {}, DICT[lang]); });
  }

  M.t = function (key, fallback, vars) {
    let s = typeof t === 'function' ? t(key, fallback) : (fallback !== undefined ? fallback : key);
    if (s === key && fallback !== undefined) s = fallback;
    if (vars) s = String(s).replace(/\{(\w+)\}/g, (m, k) => (vars[k] !== undefined ? vars[k] : m));
    return s;
  };
  M.esc = function (s) {
    return String(s === null || s === undefined ? '' : s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]);
  };
  const esc = M.esc;

  async function api(method, path, body) {
    const opts = { method, headers: {} };
    if (body !== undefined) { opts.headers['Content-Type'] = 'application/json'; opts.body = JSON.stringify(body); }
    const res = await fetch(path, opts);
    const data = await res.json().catch(() => ({}));
    return { ok: res.ok, code: res.status, data };
  }

  function hostName(id) {
    if (!id) return M.t('mig_unset', 'not set');
    const h = state.hosts.find((x) => x.id === id);
    return h ? h.name : '#' + id;
  }

  function nextStage(status) {
    const i = STAGES.indexOf(status);
    if (status === 'rolled_back') return 'planned';
    return i >= 0 && i < STAGES.length - 1 ? STAGES[i + 1] : null;
  }

  function stepperHtml(status) {
    const cur = STAGES.indexOf(status);
    const steps = STAGES.map((s, i) => {
      const cls = status === 'rolled_back' ? 'todo' : i < cur ? 'done' : i === cur ? 'current' : 'todo';
      return `<li class="mig-step ${cls}"><span class="mig-dot"></span><span>${esc(M.t('stage_' + s, s))}</span></li>`;
    }).join('');
    const rb = status === 'rolled_back' ? `<div class="mig-rolledback">${esc(M.t('mig_stage_rolled_back', 'Rolled Back'))}</div>` : '';
    return `<ol class="mig-stepper" aria-label="${esc(M.t('mig_status', 'Status'))}">${steps}</ol>${rb}`;
  }

  function findingsHtml(report) {
    if (!report) return '';
    const verdict = report.verdict === 'parity' ? M.t('mig_verdict_parity', 'Parity met') : M.t('mig_verdict_gaps', 'Gaps found');
    const rows = (report.findings || []).map((f) => `<tr class="sev-${esc(f.severity)}"><td>${esc(f.area)}</td><td>${esc(f.subject)}</td><td>${esc(f.severity)}</td><td>${esc(f.detail)}</td></tr>`).join('');
    const body = rows ? `<table class="mig-findings"><thead><tr><th>${esc(M.t('mig_area', 'Area'))}</th><th>Subject</th><th>${esc(M.t('mig_status', 'Status'))}</th><th></th></tr></thead><tbody>${rows}</tbody></table>` : `<p class="form-hint">${esc(M.t('mig_no_findings', 'Nothing to compare.'))}</p>`;
    return `<div class="mig-parity"><strong class="mig-verdict ${report.verdict}">${esc(verdict)}</strong><div class="mig-sub">${esc(M.t('mig_findings', 'Findings'))}</div>${body}</div>`;
  }

  function itemHtml(it) {
    const parity = state.parity[it.id] || (it.last_parity_json ? safeParse(it.last_parity_json) : null);
    const notice = state.notice[it.id];
    const noticeHtml = notice ? `<div class="mig-notice ${notice.kind}">${esc(notice.text)}</div>` : '';
    const next = nextStage(it.status);
    return `<article class="mig-item" data-item="${it.id}">
      <header class="mig-item-head">
        <div><strong>${esc(it.title)}</strong> <span class="badge">${esc(it.kind)}</span></div>
        <span class="mig-status-pill">${esc(M.t('stage_' + it.status, it.status))}</span>
      </header>
      <div class="mig-sides">
        <div class="mig-side"><div class="mig-side-label">${esc(M.t('mig_source_side', 'Source (GCP)'))}</div><div>${esc(hostName(it.source_host_id))}</div><div class="mig-sub">${esc(it.source_ref || '')}</div></div>
        <div class="mig-arrow" aria-hidden="true">→</div>
        <div class="mig-side"><div class="mig-side-label">${esc(M.t('mig_target_side', 'Target (AWS)'))}</div><div>${esc(hostName(it.target_host_id))}</div><div class="mig-sub">${esc(it.target_ref || '')}</div></div>
      </div>
      ${stepperHtml(it.status)}
      <div class="mig-actions">
        <button class="btn btn-sm" onclick="Migrations.checkParity(${it.id})">${esc(M.t('mig_check_parity', 'Check Parity'))}</button>
        <button class="btn btn-sm" onclick="Migrations.dryRunNext(${it.id})" ${next ? '' : 'disabled'}>${esc(M.t('mig_dry_next', 'Dry-Run Next Step'))}</button>
        <button class="btn btn-sm btn-primary" onclick="Migrations.advance(${it.id})" ${next ? '' : 'disabled'}>${esc(M.t('mig_advance', 'Advance State'))}</button>
        <span class="mig-rollback">
          <input type="text" id="mig-rb-${it.id}" maxlength="500" placeholder="${esc(M.t('mig_rollback_reason', 'Reason for rollback'))}" aria-label="${esc(M.t('mig_rollback_reason', 'Reason for rollback'))}" />
          <button class="btn btn-sm btn-danger" onclick="Migrations.rollback(${it.id})" ${it.status === 'decommissioned' ? 'disabled' : ''}>${esc(M.t('mig_rollback', 'Rollback'))}</button>
        </span>
        <button class="btn btn-sm btn-ghost" onclick="Migrations.askAgent(${it.id})">${esc(M.t('mig_ask_agent', 'Ask Agent'))}</button>
      </div>
      ${noticeHtml}
      ${parity ? findingsHtml(parity) : ''}
    </article>`;
  }

  function safeParse(s) { try { return JSON.parse(s); } catch (e) { return null; } }

  function waveListHtml() {
    if (!state.waves.length) return `<p class="form-hint">${esc(M.t('mig_no_waves', 'No waves yet.'))}</p>`;
    return `<ul class="mig-wave-list">${state.waves.map((w) => `<li><button class="mig-wave-btn ${state.wave && state.wave.id === w.id ? 'active' : ''}" onclick="Migrations.selectWave(${w.id})">
      <strong>${esc(w.name)}</strong><span class="mig-sub">${esc(w.source_provider)} → ${esc(w.target_provider)} · ${esc(M.t('stage_' + w.status, w.status))}</span></button></li>`).join('')}</ul>`;
  }

  function hostOptions(selectedId) {
    return `<option value="0">${esc(M.t('mig_unset', 'not set'))}</option>` + state.hosts.map((h) =>
      `<option value="${h.id}" ${h.id === selectedId ? 'selected' : ''}>${esc(h.name)}</option>`).join('');
  }

  function render() {
    const root = document.getElementById('sectionMigrations');
    if (!root) return;
    const newWave = `<form class="mig-new" onsubmit="event.preventDefault(); Migrations.createWave();">
      <h4>${esc(M.t('mig_new_wave', 'New wave'))}</h4>
      <input id="migWaveName" maxlength="120" placeholder="Wave 1 - API GCP→AWS" aria-label="${esc(M.t('mig_name', 'Name'))}" />
      <div class="mig-row">
        <select id="migWaveSource" aria-label="${esc(M.t('mig_source', 'Source provider'))}">${['gcp', 'aws', 'on-prem'].map((p) => `<option value="${p}" ${p === 'gcp' ? 'selected' : ''}>${p}</option>`).join('')}</select>
        <select id="migWaveTarget" aria-label="${esc(M.t('mig_target', 'Target provider'))}">${['aws', 'gcp', 'on-prem'].map((p) => `<option value="${p}" ${p === 'aws' ? 'selected' : ''}>${p}</option>`).join('')}</select>
      </div>
      <input id="migWaveWindow" maxlength="120" placeholder="Sat 22:00 WIB" aria-label="${esc(M.t('mig_window', 'Scheduled window'))}" />
      <button class="btn btn-sm btn-primary" type="submit">${esc(M.t('mig_create', 'Create wave'))}</button>
    </form>`;
    let main = `<p class="form-hint">${esc(M.t('mig_no_wave_selected', 'Select a wave to see its items.'))}</p>`;
    if (state.wave) {
      const items = state.items.length ? state.items.map(itemHtml).join('') : `<p class="form-hint">${esc(M.t('mig_no_items', 'This wave has no items yet.'))}</p>`;
      const hostOpts = hostOptions(0);
      main = `<h3>${esc(state.wave.name)}</h3>
        <div class="mig-sub">${esc(state.wave.description || '')} ${esc(state.wave.scheduled_window || '')}</div>
        ${stepperHtml(state.wave.status)}
        ${items}
        <form class="mig-new" onsubmit="event.preventDefault(); Migrations.createItem();">
          <h4>${esc(M.t('mig_new_item', 'Add item'))}</h4>
          <input id="migItemTitle" maxlength="200" placeholder="api" aria-label="${esc(M.t('mig_item_title', 'Item title'))}" />
          <div class="mig-row">
            <select id="migItemKind" aria-label="${esc(M.t('mig_kind', 'Kind'))}">${['host', 'kubernetes', 'database', 'storage', 'dns'].map((k) => `<option value="${k}">${k}</option>`).join('')}</select>
            <select id="migItemSource" aria-label="${esc(M.t('mig_source_host', 'Source host (GCP)'))}">${hostOpts}</select>
            <select id="migItemTarget" aria-label="${esc(M.t('mig_target_host', 'Target host (AWS)'))}">${hostOpts}</select>
          </div>
          <input id="migItemTargetRef" maxlength="300" placeholder="i-0abc123" aria-label="${esc(M.t('mig_target_ref', 'Target reference'))}" />
          <button class="btn btn-sm btn-primary" type="submit">${esc(M.t('mig_add_item', 'Add item'))}</button>
        </form>`;
    }
    root.innerHTML = `<div class="mig-layout">
      <aside class="mig-side-col"><h3>${esc(M.t('mig_title', 'Migration waves'))}</h3>${waveListHtml()}${newWave}</aside>
      <section class="mig-main" aria-live="polite">${main}</section>
    </div>`;
  }

  function notify(itemId, kind, text) {
    state.notice[itemId] = { kind, text };
    render();
  }

  M.refresh = async function () {
    const [waves, hosts] = await Promise.all([api('GET', '/api/migration/waves'), api('GET', '/api/hosts')]);
    state.waves = waves.ok && Array.isArray(waves.data) ? waves.data : [];
    state.hosts = hosts.ok && Array.isArray(hosts.data) ? hosts.data : [];
    if (state.wave) await M.selectWave(state.wave.id);
    else render();
  };

  M.selectWave = async function (id) {
    const r = await api('GET', '/api/migration/waves/' + id);
    if (!r.ok) return;
    state.wave = r.data.wave;
    state.items = r.data.items || [];
    state.notice = {};
    render();
  };

  M.createWave = async function () {
    const name = document.getElementById('migWaveName').value.trim();
    if (!name) { alert(M.t('mig_wave_name_required', 'A wave needs a name.')); return; }
    const body = {
      name,
      source_provider: document.getElementById('migWaveSource').value,
      target_provider: document.getElementById('migWaveTarget').value,
      scheduled_window: document.getElementById('migWaveWindow').value.trim(),
    };
    const r = await api('POST', '/api/migration/waves', body);
    if (!r.ok) { alert(r.data.error || M.t('mig_failed', 'Could not complete the action')); return; }
    await M.refresh();
    await M.selectWave(r.data.id);
  };

  M.createItem = async function () {
    const title = document.getElementById('migItemTitle').value.trim();
    if (!title) { alert(M.t('mig_item_title_required', 'An item needs a title.')); return; }
    const body = {
      title,
      kind: document.getElementById('migItemKind').value,
      source_host_id: parseInt(document.getElementById('migItemSource').value, 10) || 0,
      target_host_id: parseInt(document.getElementById('migItemTarget').value, 10) || 0,
      target_ref: document.getElementById('migItemTargetRef').value.trim(),
    };
    const r = await api('POST', '/api/migration/waves/' + state.wave.id + '/items', body);
    if (!r.ok) { alert(r.data.error || M.t('mig_failed', 'Could not complete the action')); return; }
    await M.selectWave(state.wave.id);
  };

  M.checkParity = async function (itemId) {
    const r = await api('POST', '/api/migration/items/' + itemId + '/check-parity');
    if (!r.ok) { notify(itemId, 'error', r.data.error || M.t('mig_failed', 'Could not complete the action')); return; }
    state.parity[itemId] = r.data;
    notify(itemId, 'info', M.t('mig_done', 'Done'));
  };

  // dryRunNext asks the server whether the next stage is allowed. Nothing changes; the audit trail gets the answer.
  M.dryRunNext = async function (itemId) {
    const it = state.items.find((x) => x.id === itemId);
    const to = it && nextStage(it.status);
    if (!to) { notify(itemId, 'info', M.t('mig_at_end', 'Already at the final stage.')); return; }
    const r = await api('POST', '/api/migration/items/' + itemId + '/transition', { to, dry_run: true });
    if (!r.ok) { notify(itemId, 'error', r.data.error || M.t('mig_failed', 'Could not complete the action')); return; }
    const blockers = (r.data.blockers || []).join('; ');
    notify(itemId, r.data.allowed ? 'ok' : 'warn', r.data.allowed ? M.t('mig_dry_allowed', 'Dry run: the next step is allowed.') : M.t('mig_dry_blocked', 'Dry run: blocked by') + ' ' + blockers);
  };

  M.advance = async function (itemId) {
    const it = state.items.find((x) => x.id === itemId);
    if (!it) return;
    const to = nextStage(it.status);
    if (!to) { notify(itemId, 'info', M.t('mig_at_end', 'Already at the final stage.')); return; }
    const reason = it.status === 'rolled_back' ? (document.getElementById('mig-rb-' + itemId) || {}).value || '' : '';
    const r = await api('POST', '/api/migration/items/' + itemId + '/transition', { to, reason });
    if (!r.ok) {
      const blockers = r.data.transition ? (r.data.transition.blockers || []).join('; ') : '';
      notify(itemId, 'error', (r.data.error || M.t('mig_failed', 'Could not complete the action')) + (blockers ? ': ' + blockers : ''));
      return;
    }
    await M.selectWave(state.wave.id);
    notify(itemId, 'ok', M.t('mig_advanced', 'Moved to {to}.', { to }));
  };

  M.rollback = async function (itemId) {
    const reason = (document.getElementById('mig-rb-' + itemId) || {}).value || '';
    if (!reason.trim()) { notify(itemId, 'error', M.t('mig_reason_required', 'A reason is required for a rollback.')); return; }
    if (!window.confirm(M.t('mig_rollback', 'Rollback') + '?')) return;
    const r = await api('POST', '/api/migration/items/' + itemId + '/transition', { to: 'rolled_back', reason });
    if (!r.ok) {
      const blockers = r.data.transition ? (r.data.transition.blockers || []).join('; ') : '';
      notify(itemId, 'error', (r.data.error || M.t('mig_failed', 'Could not complete the action')) + (blockers ? ': ' + blockers : ''));
      return;
    }
    await M.selectWave(state.wave.id);
    notify(itemId, 'ok', M.t('mig_rolled_back', 'Rolled back.'));
  };

  M.askAgent = function (itemId) {
    const it = state.items.find((x) => x.id === itemId);
    if (!it || !window.AG) return;
    AG.ask(M.t('mig_ask_text', 'Check the parity of migration item {id} ({title}) and tell me what blocks the move to the next stage.', { id: it.id, title: it.title }));
  };

  M.init = function () { /* the board loads when its nav item is opened */ };
})();
