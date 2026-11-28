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
      mig_sync: 'Sync data', mig_sync_title: 'Sync data', mig_sync_mode: 'Mode', mig_sync_dry: 'Dry run',
      mig_sync_run: 'Run sync', mig_sync_confirm: 'I have reviewed the dry run and confirm this copy. It replaces the target data.',
      mig_sync_close: 'Close', mig_sync_password_note: 'Passwords are used for this run only. They are not stored or logged.',
      mig_sync_progress: 'Bytes moved', mig_sync_done: 'Sync finished', mig_sync_failed: 'Sync failed',
      mig_sync_report: 'Report', mig_sync_db_engine: 'Engine', mig_sync_db_name: 'Database', mig_sync_password: 'Password',
      mig_sync_host: 'Host', mig_sync_port: 'Port', mig_sync_user: 'User', mig_sync_src_volume: 'Source volume',
      mig_sync_dst_volume: 'Target volume', mig_sync_image: 'Helper image', mig_sync_src_account: 'Source account (GCP)',
      mig_sync_dst_account: 'Target account (AWS)', mig_sync_src_bucket: 'Source bucket', mig_sync_src_prefix: 'Source prefix',
      mig_sync_dst_bucket: 'Target bucket', mig_sync_dst_prefix: 'Target prefix', mig_sync_src_path: 'Source path',
      mig_sync_dst_path: 'Target path', mig_sync_none_accounts: 'No matching cloud account is registered yet.',
      mig_sync_running: 'A sync is already running for this item.',
      mig_dns_cutover_btn: 'Cutover DNS', mig_dns_rollback_btn: 'Rollback DNS', mig_dns_cutover_title: 'Cut over DNS',
      mig_dns_rollback_title: 'Roll back DNS', mig_dns_account: 'Cloudflare account', mig_dns_new_content: 'New content (optional, defaults to the target)',
      mig_dns_health_port: 'Health port', mig_dns_health_path: 'Health path', mig_dns_purge: 'Purge URLs (one per line)',
      mig_dns_confirm: 'I have reviewed the preview and confirm this DNS change.', mig_dns_apply: 'Apply cutover',
      mig_dns_restore: 'Restore DNS', mig_dns_source_stopped: 'The source service was stopped during the cutover',
      mig_dns_current: 'Current record', mig_dns_next: 'New record', mig_dns_health: 'Target health', mig_dns_done: 'Done',
      mig_dns_no_plan: 'No preview yet.', mig_warn_stale: 'The parity result is out of date: a host was inspected after it.',
      mig_warn_missing: 'Missing reference:', mig_blk_verify: 'The item must be verified first.',
      mig_blk_parity: 'Run the parity check first.', mig_blk_stale: 'The parity check is out of date: run it again.',
      mig_blk_tcp: 'The target does not accept connections on the health port.', mig_blk_http: 'The target does not answer healthily over HTTP.',
      mig_blk_multi: 'More than one record has this name.', mig_blk_norec: 'No A, AAAA or CNAME record has this name.',
      mig_blk_target: 'The address is not one of this item\'s targets.', mig_blk_account: 'Choose the Cloudflare account.',
      mig_blk_approval: 'Approval is required before this change runs.',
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
      mig_sync: 'Sinkronkan data', mig_sync_title: 'Sinkronkan data', mig_sync_mode: 'Mode', mig_sync_dry: 'Simulasi',
      mig_sync_run: 'Jalankan sinkronisasi', mig_sync_confirm: 'Saya sudah meninjau simulasi dan mengonfirmasi penyalinan ini. Data target akan diganti.',
      mig_sync_close: 'Tutup', mig_sync_password_note: 'Password hanya dipakai untuk eksekusi ini. Tidak disimpan atau dicatat.',
      mig_sync_progress: 'Byte dipindahkan', mig_sync_done: 'Sinkronisasi selesai', mig_sync_failed: 'Sinkronisasi gagal',
      mig_sync_report: 'Laporan', mig_sync_db_engine: 'Engine', mig_sync_db_name: 'Database', mig_sync_password: 'Password',
      mig_sync_host: 'Host', mig_sync_port: 'Port', mig_sync_user: 'User', mig_sync_src_volume: 'Volume sumber',
      mig_sync_dst_volume: 'Volume target', mig_sync_image: 'Image pembantu', mig_sync_src_account: 'Akun sumber (GCP)',
      mig_sync_dst_account: 'Akun target (AWS)', mig_sync_src_bucket: 'Bucket sumber', mig_sync_src_prefix: 'Prefix sumber',
      mig_sync_dst_bucket: 'Bucket target', mig_sync_dst_prefix: 'Prefix target', mig_sync_src_path: 'Path sumber',
      mig_sync_dst_path: 'Path target', mig_sync_none_accounts: 'Belum ada akun cloud yang sesuai terdaftar.',
      mig_sync_running: 'Sinkronisasi untuk item ini sedang berjalan.',
      mig_dns_cutover_btn: 'Cutover DNS', mig_dns_rollback_btn: 'Rollback DNS', mig_dns_cutover_title: 'Cutover DNS',
      mig_dns_rollback_title: 'Rollback DNS', mig_dns_account: 'Akun Cloudflare', mig_dns_new_content: 'Isi baru (opsional, default target)',
      mig_dns_health_port: 'Port health check', mig_dns_health_path: 'Path health check', mig_dns_purge: 'URL untuk purge (satu per baris)',
      mig_dns_confirm: 'Saya sudah meninjau pratinjau dan mengonfirmasi perubahan DNS ini.', mig_dns_apply: 'Terapkan cutover',
      mig_dns_restore: 'Pulihkan DNS', mig_dns_source_stopped: 'Layanan sumber dihentikan selama cutover',
      mig_dns_current: 'Record saat ini', mig_dns_next: 'Record baru', mig_dns_health: 'Kesehatan target', mig_dns_done: 'Selesai',
      mig_dns_no_plan: 'Belum ada pratinjau.', mig_warn_stale: 'Hasil paritas sudah basi: sebuah host diinspeksi setelahnya.',
      mig_warn_missing: 'Referensi hilang:', mig_blk_verify: 'Item harus diverifikasi terlebih dahulu.',
      mig_blk_parity: 'Jalankan cek paritas terlebih dahulu.', mig_blk_stale: 'Cek paritas sudah basi: jalankan ulang.',
      mig_blk_tcp: 'Target tidak menerima koneksi di port health check.', mig_blk_http: 'Target tidak merespons sehat lewat HTTP.',
      mig_blk_multi: 'Ada lebih dari satu record dengan nama ini.', mig_blk_norec: 'Tidak ada record A, AAAA, atau CNAME dengan nama ini.',
      mig_blk_target: 'Alamat ini bukan salah satu target item.', mig_blk_account: 'Pilih akun Cloudflare.',
      mig_blk_approval: 'Perlu persetujuan sebelum perubahan ini dijalankan.',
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
    const warns = [];
    if (it.parity_stale) warns.push(M.t('mig_warn_stale', 'The parity result is out of date: a host was inspected after it.'));
    (it.missing_references || []).forEach((x) => warns.push(M.t('mig_warn_missing', 'Missing reference:') + ' ' + x));
    const warnHtml = warns.length ? `<div class="mig-warn">${warns.map((w) => esc(w)).join('<br>')}</div>` : '';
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
        <button class="btn btn-sm" onclick="Migrations.openSync(${it.id})">${esc(M.t('mig_sync', 'Sync data'))}</button>
        ${it.cf_zone_id && it.cf_record_name ? `<button class="btn btn-sm" onclick="Migrations.openDNS(${it.id}, 'cutover')">${esc(M.t('mig_dns_cutover_btn', 'Cutover DNS'))}</button>
        <button class="btn btn-sm btn-ghost" onclick="Migrations.openDNS(${it.id}, 'rollback')">${esc(M.t('mig_dns_rollback_btn', 'Rollback DNS'))}</button>` : ''}
        <button class="btn btn-sm btn-ghost" onclick="Migrations.askAgent(${it.id})">${esc(M.t('mig_ask_agent', 'Ask Agent'))}</button>
      </div>
      ${warnHtml}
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
    const blockers = (r.data.blockers || []).map(M.blockerText).join('; ');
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


  /* ---------- Sync data drawer (Milestone 3.1). Dry run first; an execution needs the confirm box. ---------- */
  const SYNC_MODES = { host: ['files'], database: ['db_stream'], storage: ['docker_volume', 'object_storage'] };
  const drawer = { itemId: null, kind: null, mode: null, accounts: [] };

  M.openSync = async function (itemId) {
    const it = state.items.find((x) => x.id === itemId);
    if (!it) return;
    drawer.itemId = itemId; drawer.kind = it.kind; drawer.mode = (SYNC_MODES[it.kind] || [])[0] || null;
    const acc = await api('GET', '/api/terraform/cloud-accounts');
    drawer.accounts = acc.ok && acc.data && Array.isArray(acc.data.accounts) ? acc.data.accounts : [];
    renderSync();
  };

  function syncFieldsHtml(mode) {
    const f = (id, label, type, value, extra) => `<label class="mig-field"><span>${esc(label)}</span><input id="${id}" type="${type || 'text'}" value="${esc(value || '')}" ${extra || ''} /></label>`;
    const endpoint = (side) => `<fieldset class="mig-endpoint"><legend>${esc(side === 'source' ? M.t('mig_source_side', 'Source (GCP)') : M.t('mig_target_side', 'Target (AWS)'))}</legend>
      ${f('sy-' + side + '-host', M.t('mig_sync_host', 'Host'), 'text', '127.0.0.1')}
      ${f('sy-' + side + '-port', M.t('mig_sync_port', 'Port'), 'number', '5432')}
      ${f('sy-' + side + '-user', M.t('mig_sync_user', 'User'), 'text', '')}
      ${f('sy-' + side + '-pw', M.t('mig_sync_password', 'Password'), 'password', '', 'autocomplete="new-password"')}
    </fieldset>`;
    if (mode === 'db_stream') {
      return `<label class="mig-field"><span>${esc(M.t('mig_sync_db_engine', 'Engine'))}</span><select id="sy-engine"><option value="postgres">PostgreSQL</option><option value="mysql">MySQL / MariaDB</option></select></label>
        ${f('sy-db', M.t('mig_sync_db_name', 'Database'), 'text', '')}${endpoint('source')}${endpoint('target')}
        <p class="form-hint">${esc(M.t('mig_sync_password_note', 'Passwords are used for this run only.'))}</p>`;
    }
    if (mode === 'docker_volume') {
      return f('sy-svol', M.t('mig_sync_src_volume', 'Source volume'), 'text', '') + f('sy-dvol', M.t('mig_sync_dst_volume', 'Target volume'), 'text', '')
        + f('sy-image', M.t('mig_sync_image', 'Helper image'), 'text', 'alpine:3.20');
    }
    if (mode === 'object_storage') {
      const opts = (provider) => drawer.accounts.filter((a) => a.provider === provider).map((a) => `<option value="${a.id}">${esc(a.name)}</option>`).join('');
      return `<label class="mig-field"><span>${esc(M.t('mig_sync_src_account', 'Source account (GCP)'))}</span><select id="sy-srcacct">${opts('gcp')}</select></label>
        <label class="mig-field"><span>${esc(M.t('mig_sync_dst_account', 'Target account (AWS)'))}</span><select id="sy-dstacct">${opts('aws')}</select></label>
        ${f('sy-srcbucket', M.t('mig_sync_src_bucket', 'Source bucket'), 'text', '')}${f('sy-srcprefix', M.t('mig_sync_src_prefix', 'Source prefix'), 'text', '')}
        ${f('sy-dstbucket', M.t('mig_sync_dst_bucket', 'Target bucket'), 'text', '')}${f('sy-dstprefix', M.t('mig_sync_dst_prefix', 'Target prefix'), 'text', '')}`;
    }
    if (mode === 'files') {
      return f('sy-srcpath', M.t('mig_sync_src_path', 'Source path'), 'text', '/srv/app/') + f('sy-dstpath', M.t('mig_sync_dst_path', 'Target path'), 'text', '/srv/app/');
    }
    return '';
  }

  function renderSync() {
    const root = document.getElementById('sectionMigrations');
    if (!root || drawer.itemId === null) return;
    const modes = SYNC_MODES[drawer.kind] || [];
    const modeSel = modes.length > 1
      ? `<label class="mig-field"><span>${esc(M.t('mig_sync_mode', 'Mode'))}</span><select id="sy-mode" onchange="Migrations.syncModeChanged(this.value)">${modes.map((m) => `<option value="${m}" ${m === drawer.mode ? 'selected' : ''}>${esc(m)}</option>`).join('')}</select></label>`
      : `<p class="mig-sub">${esc(drawer.mode || '')}</p>`;
    const noAcc = drawer.mode === 'object_storage' && !drawer.accounts.some((a) => a.provider === 'gcp' || a.provider === 'aws')
      ? `<p class="form-hint">${esc(M.t('mig_sync_none_accounts', 'No matching cloud account is registered yet.'))}</p>` : '';
    const html = `<div class="mig-drawer-backdrop" onclick="Migrations.closeSync()"></div>
      <aside class="mig-drawer" role="dialog" aria-modal="true" aria-label="${esc(M.t('mig_sync_title', 'Sync data'))}">
        <header class="mig-item-head"><strong>${esc(M.t('mig_sync_title', 'Sync data'))}</strong>
          <button class="btn btn-sm btn-ghost" onclick="Migrations.closeSync()">${esc(M.t('mig_sync_close', 'Close'))}</button></header>
        ${modeSel}${noAcc}
        <div class="mig-fields">${syncFieldsHtml(drawer.mode)}</div>
        <label class="mig-confirm"><input type="checkbox" id="sy-confirm" onchange="Migrations.syncConfirmChanged()" /> ${esc(M.t('mig_sync_confirm', 'I confirm this copy.'))}</label>
        <div class="mig-actions">
          <button class="btn btn-sm" onclick="Migrations.syncRun(true)">${esc(M.t('mig_sync_dry', 'Dry run'))}</button>
          <button class="btn btn-sm btn-primary" id="sy-run" disabled onclick="Migrations.syncRun(false)">${esc(M.t('mig_sync_run', 'Run sync'))}</button>
        </div>
        <div id="sy-out" class="mig-sync-out" aria-live="polite"></div>
      </aside>`;
    root.insertAdjacentHTML('beforeend', `<div id="migDrawer">${html}</div>`);
  }

  M.syncModeChanged = function (mode) { drawer.mode = mode; M.closeSync(true); renderSync(); };
  M.syncConfirmChanged = function () { const b = document.getElementById('sy-run'); if (b) b.disabled = !document.getElementById('sy-confirm').checked; };
  M.closeSync = function (keepDrawerState) {
    const d = document.getElementById('migDrawer'); if (d) d.remove();
    if (!keepDrawerState) drawer.itemId = null;
  };

  function val(id) { const el = document.getElementById(id); return el ? el.value.trim() : ''; }
  function endpointVal(side) {
    return { host: val('sy-' + side + '-host'), port: parseInt(val('sy-' + side + '-port'), 10) || 0, user: val('sy-' + side + '-user'), password: document.getElementById('sy-' + side + '-pw').value };
  }

  function buildSyncBody(dryRun) {
    const body = { mode: drawer.mode, dry_run: dryRun, approve: !dryRun };
    if (drawer.mode === 'db_stream') {
      body.db = { engine: val('sy-engine'), database: val('sy-db'), source: endpointVal('source'), target: endpointVal('target') };
    } else if (drawer.mode === 'docker_volume') {
      body.volume = { source_volume: val('sy-svol'), target_volume: val('sy-dvol'), image: val('sy-image') };
    } else if (drawer.mode === 'object_storage') {
      body.objects = { source_account_id: parseInt(val('sy-srcacct'), 10) || 0, target_account_id: parseInt(val('sy-dstacct'), 10) || 0,
        source_bucket: val('sy-srcbucket'), source_prefix: val('sy-srcprefix'), target_bucket: val('sy-dstbucket'), target_prefix: val('sy-dstprefix') };
    } else if (drawer.mode === 'files') {
      body.files = { source_path: val('sy-srcpath'), dest_path: val('sy-dstpath') };
    }
    return body;
  }

  function clearPasswords() { ['source', 'target'].forEach((s) => { const el = document.getElementById('sy-' + s + '-pw'); if (el) el.value = ''; }); }

  M.syncRun = async function (dryRun) {
    const out = document.getElementById('sy-out');
    if (!out || drawer.itemId === null) return;
    if (!dryRun && !document.getElementById('sy-confirm').checked) return;
    out.textContent = '';
    const body = buildSyncBody(dryRun);
    try {
      const res = await fetch('/api/migration/items/' + drawer.itemId + '/sync-data', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
      clearPasswords();
      if (!res.ok) {
        const d = await res.json().catch(() => ({}));
        out.textContent = (d.error || M.t('mig_sync_failed', 'Sync failed'));
        return;
      }
      if (!(res.headers.get('content-type') || '').startsWith('text/event-stream')) {
        const d = await res.json();
        out.textContent = M.t('mig_sync_report', 'Report') + ':\n' + JSON.stringify(d.report, null, 2);
        return;
      }
      await readSyncStream(res, out);
    } catch (err) {
      clearPasswords();
      out.textContent = M.t('mig_sync_failed', 'Sync failed');
    }
  };

  // readSyncStream parses the server-sent events of an execution: started, progress, then result or error.
  async function readSyncStream(res, out) {
    const reader = res.body.getReader();
    const dec = new TextDecoder();
    let buf = '';
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += dec.decode(value, { stream: true });
      let i;
      while ((i = buf.indexOf('\n\n')) >= 0) {
        const chunk = buf.slice(0, i);
        buf = buf.slice(i + 2);
        const ev = /^event: (.+)$/m.exec(chunk), data = /^data: (.+)$/m.exec(chunk);
        if (!ev || !data) continue;
        const payload = safeParse(data[1]) || {};
        if (ev[1] === 'progress') out.textContent = M.t('mig_sync_progress', 'Bytes moved') + ': ' + (payload.bytes || 0);
        else if (ev[1] === 'result') out.textContent = M.t('mig_sync_done', 'Sync finished') + ':\n' + JSON.stringify(payload.report, null, 2);
        else if (ev[1] === 'error') out.textContent = M.t('mig_sync_failed', 'Sync failed') + ': ' + (payload.message || '');
      }
    }
    // The board is not re-rendered here: that would close this drawer and drop the result. Close and reopen to refresh items.
  }

  /* ---------- DNS cutover and rollback (Milestone 3.2 UI): preview first; apply needs the confirm box. ---------- */
  const RULES = [
    ['the item must be verified before', 'mig_blk_verify'], ['a parity check (run check-parity first)', 'mig_blk_parity'],
    ['the parity check is out of date', 'mig_blk_stale'], ['does not accept TCP', 'mig_blk_tcp'],
    ['does not answer healthily', 'mig_blk_http'], ['more than one record is named', 'mig_blk_multi'],
    ['no A, AAAA or CNAME record', 'mig_blk_norec'], ['is not one of the item', 'mig_blk_target'],
    ['choose the Cloudflare account', 'mig_blk_account'], ['approval required', 'mig_blk_approval'],
  ];
  // blockerText translates the server's blocker where it is one of the known texts; any other text is shown as sent.
  M.blockerText = function (text) {
    const s = String(text || '');
    for (const [needle, key] of RULES) if (s.includes(needle)) return M.t(key, s);
    return s;
  };

  const dns = { itemId: null, mode: null, accounts: [] };
  M.openDNS = async function (itemId, mode) {
    const it = state.items.find((x) => x.id === itemId);
    if (!it) return;
    dns.itemId = itemId; dns.mode = mode;
    const acc = await api('GET', '/api/cloudflare/accounts');
    dns.accounts = acc.ok && Array.isArray(acc.data) ? acc.data : [];
    renderDNS();
  };

  function renderDNS() {
    const root = document.getElementById('sectionMigrations');
    if (!root || dns.itemId === null) return;
    const isCut = dns.mode === 'cutover';
    const accounts = dns.accounts.map((a) => `<option value="${a.id}">${esc(a.name)}</option>`).join('');
    const fields = isCut
      ? `<label class="mig-field"><span>${esc(M.t('mig_dns_new_content', 'New content (optional, defaults to the target)'))}</span><input id="dn-content" maxlength="255" autocomplete="off" /></label>
         <label class="mig-field"><span>${esc(M.t('mig_dns_health_port', 'Health port'))}</span><input id="dn-port" type="number" value="80" /></label>
         <label class="mig-field"><span>${esc(M.t('mig_dns_health_path', 'Health path'))}</span><input id="dn-path" value="/" /></label>
         <label class="mig-field"><span>${esc(M.t('mig_dns_purge', 'Purge URLs (one per line)'))}</span><textarea id="dn-purge" rows="2"></textarea></label>`
      : `<label class="mig-field"><span>${esc(M.t('mig_rollback_reason', 'Reason for rollback'))}</span><input id="dn-reason" maxlength="500" /></label>
         <label class="mig-confirm"><input type="checkbox" id="dn-stopped" /> ${esc(M.t('mig_dns_source_stopped', 'The source service was stopped during the cutover'))}</label>`;
    const title = isCut ? M.t('mig_dns_cutover_title', 'Cut over DNS') : M.t('mig_dns_rollback_title', 'Roll back DNS');
    const runLabel = isCut ? M.t('mig_dns_apply', 'Apply cutover') : M.t('mig_dns_restore', 'Restore DNS');
    root.insertAdjacentHTML('beforeend', `<div id="migDNS">
      <div class="mig-drawer-backdrop" onclick="Migrations.closeDNS()"></div>
      <aside class="mig-drawer" role="dialog" aria-modal="true" aria-label="${esc(title)}">
        <header class="mig-item-head"><strong>${esc(title)}</strong>
          <button class="btn btn-sm btn-ghost" onclick="Migrations.closeDNS()">${esc(M.t('mig_sync_close', 'Close'))}</button></header>
        <label class="mig-field"><span>${esc(M.t('mig_dns_account', 'Cloudflare account'))}</span><select id="dn-account">${accounts}</select></label>
        <div class="mig-fields">${fields}</div>
        <label class="mig-confirm"><input type="checkbox" id="dn-confirm" onchange="Migrations.dnsConfirmChanged()" /> ${esc(M.t('mig_dns_confirm', 'I have reviewed the preview and confirm this DNS change.'))}</label>
        <div class="mig-actions">
          <button class="btn btn-sm" onclick="Migrations.dnsRun(true)">${esc(M.t('mig_sync_dry', 'Dry run'))}</button>
          <button class="btn btn-sm btn-primary" id="dn-run" disabled onclick="Migrations.dnsRun(false)">${esc(runLabel)}</button>
        </div>
        <div id="dn-out" class="mig-sync-out" aria-live="polite">${esc(M.t('mig_dns_no_plan', 'No preview yet.'))}</div>
      </aside></div>`);
  }

  M.closeDNS = function () { const d = document.getElementById('migDNS'); if (d) d.remove(); dns.itemId = null; };
  M.dnsConfirmChanged = function () { const b = document.getElementById('dn-run'); if (b) b.disabled = !document.getElementById('dn-confirm').checked; };

  function dnsPreviewText(plan) {
    const st = (x) => `${x.type} ${x.content} · TTL ${x.ttl} · proxied ${x.proxied === true ? 'on' : x.proxied === false ? 'off' : 'n/a'}`;
    const lines = [`${M.t('mig_dns_current', 'Current record')}: ${st(plan.current)}`, `${M.t('mig_dns_next', 'New record')}: ${st(plan.next)}`];
    if (plan.health) lines.push(`${M.t('mig_dns_health', 'Target health')}: TCP ${plan.health.tcp_ok ? 'ok' : 'failed'}, HTTP ${plan.health.http_status || '-'}`);
    if (plan.blockers && plan.blockers.length) lines.push('', ...plan.blockers.map((b) => '• ' + M.blockerText(b)));
    return lines.join('\n');
  }

  M.dnsRun = async function (dryRun) {
    const out = document.getElementById('dn-out');
    if (!out || dns.itemId === null) return;
    if (!dryRun && !document.getElementById('dn-confirm').checked) return;
    const account = parseInt(document.getElementById('dn-account').value, 10) || 0;
    let url; let body;
    if (dns.mode === 'cutover') {
      url = '/api/migration/items/' + dns.itemId + '/cutover-dns';
      body = {
        cloudflare_account_id: account,
        new_content: document.getElementById('dn-content').value.trim(),
        health_port: parseInt(document.getElementById('dn-port').value, 10) || 80,
        health_path: document.getElementById('dn-path').value.trim() || '/',
        purge_urls: document.getElementById('dn-purge').value.split('\n').map((x) => x.trim()).filter(Boolean),
        dry_run: dryRun, approve: !dryRun,
      };
    } else {
      url = '/api/migration/items/' + dns.itemId + '/rollback';
      body = { cloudflare_account_id: account, reason: document.getElementById('dn-reason').value.trim(),
        source_stopped: document.getElementById('dn-stopped').checked, dry_run: dryRun, approve: !dryRun };
    }
    const res = await fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      const blockers = data.plan && data.plan.blockers ? '\n' + data.plan.blockers.map((b) => '• ' + M.blockerText(b)).join('\n') : '';
      out.textContent = M.blockerText(data.error || M.t('mig_failed', 'Could not complete the action')) + blockers;
      return;
    }
    if (dns.mode === 'cutover' && dryRun && data.plan) { out.textContent = dnsPreviewText(data.plan); return; }
    if (dns.mode === 'rollback' && dryRun) {
      const restore = data.restore_to ? `${M.t('mig_dns_next', 'New record')}: ${data.restore_to.type} ${data.restore_to.content}` : '';
      out.textContent = [restore, ...(data.checklist || []).map((c) => '• ' + c)].filter(Boolean).join('\n');
      return;
    }
    out.textContent = [M.t('mig_dns_done', 'Done'), ...(data.checklist || []).map((c) => '• ' + c)].join('\n');
  };

  M.init = function () { /* the board loads when its nav item is opened */ };
})();
