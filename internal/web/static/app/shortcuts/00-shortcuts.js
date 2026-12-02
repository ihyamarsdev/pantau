/* Shortcuts: a start page of administrator-defined links to external web addresses, grouped,
 * in the style of gethomepage/homepage (side navigation > Shortcuts, #sectionShortcuts).
 * Backed by GET /api/shortcuts and PUT /api/shortcuts (every change sends the whole list).
 * The tiles reuse the .dm-tile styles of domains.css and Domains.tileIcon (favicon or first letter).
 * The order of the tiles of a group is the order of the list; groups are sorted by name.
 * Relies on index.html globals: svgIcon, escapeHtml, t, I18N, showToast, showConfirm, openModal,
 * closeModal, langRerenderHooks, dockerFloatingMenu, copyTextToClipboard. */
(function () {
  'use strict';

  const SC = (window.Shortcuts = {});
  // editing is the index in list of the shortcut open in the dialog, -1 for a new one.
  // q is the filter text; collapsed holds the names of the folded groups (kept per browser).
  const S = { list: [], loaded: false, error: '', editing: -1, q: '', collapsed: new Set() };
  const COLLAPSED_KEY = 'pantau_sc_collapsed';
  try { S.collapsed = new Set(JSON.parse(localStorage.getItem(COLLAPSED_KEY) || '[]')); } catch (e) { /* start unfolded */ }

  const esc = (s) => escapeHtml(String(s === null || s === undefined ? '' : s));
  const icon = (n, cls) => svgIcon(n, cls || 'icon-sm');
  const fill = (s, vars) => Object.keys(vars).reduce((a, k) => a.split('{' + k + '}').join(vars[k]), s);
  const val = (id) => document.getElementById(id).value.trim();
  // A password may start or end with a space: it is sent exactly as typed.
  const rawVal = (id) => {
    const el = document.getElementById(id);
    return el ? el.value : '';
  };

  const I = {
    en: {
      sc_title: 'Shortcuts',
      sc_desc: 'Your own links to external web addresses, one click away.',
      sc_add: 'Add shortcut',
      sc_edit: 'Edit shortcut',
      sc_delete: 'Delete shortcut',
      sc_name: 'Name',
      sc_url: 'Address',
      sc_group: 'Group (optional)',
      sc_empty_title: 'No shortcuts yet',
      sc_empty_desc: 'Add the web addresses you open often: dashboards, admin panels, documentation.',
      sc_delete_confirm: 'Delete the shortcut "{name}"?',
      sc_filter: 'Filter shortcuts ( / )',
      sc_no_match: 'No shortcut matches "{q}"',
      sc_actions: 'Actions',
      sc_move_left: 'Move left',
      sc_move_right: 'Move right',
      sc_copy: 'Copy address',
      sc_load_failed: 'Could not load shortcuts: {why}',
      sc_save_failed: 'Could not save: {why}',
      sc_login: 'Sign in automatically',
      sc_login_badge: 'Opens the site already signed in',
      sc_login_hint: 'Stored on the Pantau server. A click posts these fields to the site\'s own login form, so the site must accept a plain form login (no JavaScript or 2FA step).',
      sc_login_user: 'User name (optional)',
      sc_login_pass: 'Password',
      sc_login_pass_keep: 'Saved — leave empty to keep it',
      sc_login_action: 'Login address (default: the address above)',
      sc_login_user_field: 'User field name (default: username)',
      sc_login_pass_field: 'Password field name (default: password)',
      sc_login_extra: 'Extra fields (optional, e.g. remember=1)',
      sc_login_clear: 'Forget the saved password'
    },
    id: {
      sc_title: 'Pintasan',
      sc_desc: 'Tautan Anda sendiri ke alamat web eksternal, cukup satu klik.',
      sc_add: 'Tambah pintasan',
      sc_edit: 'Ubah pintasan',
      sc_delete: 'Hapus pintasan',
      sc_name: 'Nama',
      sc_url: 'Alamat',
      sc_group: 'Grup (opsional)',
      sc_empty_title: 'Belum ada pintasan',
      sc_empty_desc: 'Tambahkan alamat web yang sering Anda buka: dashboard, panel admin, dokumentasi.',
      sc_delete_confirm: 'Hapus pintasan "{name}"?',
      sc_filter: 'Saring pintasan ( / )',
      sc_no_match: 'Tidak ada pintasan yang cocok dengan "{q}"',
      sc_actions: 'Aksi',
      sc_move_left: 'Pindah ke kiri',
      sc_move_right: 'Pindah ke kanan',
      sc_copy: 'Salin alamat',
      sc_load_failed: 'Pintasan tidak dapat dimuat: {why}',
      sc_save_failed: 'Gagal menyimpan: {why}',
      sc_login: 'Masuk otomatis',
      sc_login_badge: 'Membuka situs dalam keadaan sudah masuk',
      sc_login_hint: 'Disimpan di server Pantau. Satu klik mengirim kolom ini ke formulir login situs itu, jadi situsnya harus menerima login formulir biasa (tanpa JavaScript atau langkah 2FA).',
      sc_login_user: 'Nama pengguna (opsional)',
      sc_login_pass: 'Kata sandi',
      sc_login_pass_keep: 'Tersimpan — biarkan kosong untuk mempertahankannya',
      sc_login_action: 'Alamat login (bawaan: alamat di atas)',
      sc_login_user_field: 'Nama kolom pengguna (bawaan: username)',
      sc_login_pass_field: 'Nama kolom sandi (bawaan: password)',
      sc_login_extra: 'Kolom tambahan (opsional, mis. remember=1)',
      sc_login_clear: 'Lupakan kata sandi tersimpan'
    }
  };
  ['en', 'id'].forEach((l) => { I18N[l] = Object.assign(I18N[l] || {}, I[l]); });

  async function api(url, opts) {
    const res = await fetch(url, opts);
    const data = await res.json().catch(() => ({}));
    return { ok: res.ok, status: res.status, data };
  }

  function hostOf(x) {
    try { return new URL(x.url).host; } catch (e) { return x.url; /* keep the raw address */ }
  }

  // Every word of the filter must be in the name, the host or the group.
  function matches(x) {
    const hay = (x.name + ' ' + hostOf(x) + ' ' + x.group).toLowerCase();
    return S.q.toLowerCase().split(/\s+/).every((w) => hay.indexOf(w) !== -1);
  }

  // The index of the tile next to i in its own group (dir -1 left, 1 right), or -1 at the edge.
  function neighbor(i, dir) {
    const same = S.list.map((x, j) => j).filter((j) => S.list[j].group === S.list[i].group);
    const j = same[same.indexOf(i) + dir];
    return j === undefined ? -1 : j;
  }

  function tile(x, i) {
    const host = hostOf(x);
    // A shortcut with a saved password opens Pantau's auto login page, which posts the
    // credentials to the site's own login form; the target site still sees a plain login.
    const href = x.login_pass_set && x.id ? '/shortcut-login/' + encodeURIComponent(x.id) : x.url;
    const key = x.login_pass_set
      ? `<span style="display:inline-flex;vertical-align:-3px;margin-left:4px;color:var(--text-muted);" title="${esc(t('sc_login_badge'))}">${icon('lock', 'icon-xs')}</span>`
      : '';
    return `<div class="dm-tile">
      <a class="dm-tile-link" href="${esc(href)}" target="_blank" rel="noopener noreferrer" title="${esc(x.url)}">
        ${Domains.tileIcon(x.url, x.name)}
        <span class="dm-tile-text"><span class="dm-tile-name">${esc(x.name)}${key}</span><span class="dm-tile-host">${esc(host)}</span></span>
      </a>
      <button type="button" class="btn btn-sm btn-icon btn-ghost sc-menu-btn" data-sc-menu="${i}" onclick="Shortcuts.menu(event, ${i})" title="${esc(t('sc_actions'))}" aria-haspopup="menu" aria-label="${esc(t('sc_actions') + ': ' + x.name)}">${icon('ellipsis-vertical')}</button>
    </div>`;
  }

  SC.menu = function (e, i) {
    const x = S.list[i];
    if (!x) return;
    const left = neighbor(i, -1);
    const right = neighbor(i, 1);
    const swap = (j) => {
      const list = S.list.slice();
      [list[i], list[j]] = [list[j], list[i]];
      save(list);
    };
    dockerFloatingMenu(e, 'sc_' + i, [
      { label: t('sc_edit'), run: () => openDialog(i) },
      // Moving a tile whose neighbours the filter hides would look random, so it is offered unfiltered only.
      ...(S.q.trim() ? [] : [
        { label: t('sc_move_left'), disabled: left < 0, run: () => swap(left) },
        { label: t('sc_move_right'), disabled: right < 0, run: () => swap(right) }
      ]),
      { label: t('sc_copy'), run: () => copyTextToClipboard(x.url).then(() => showToast(t('copied', 'Copied!'), 'success')) },
      null,
      { label: t('sc_delete'), danger: true, run: async () => {
        if (!await showConfirm({ message: fill(t('sc_delete_confirm'), { name: x.name }), confirmText: t('delete', 'Delete') })) return;
        save(S.list.filter((_, j) => j !== i));
      } }
    ]);
  };

  // The tiles only: the filter box keeps its focus while they are redrawn on every keystroke.
  function renderBody() {
    const box = document.getElementById('scBody');
    if (!box) return;
    const filtering = !!S.q.trim();
    const groups = new Map();
    S.list.forEach((x, i) => {
      if (filtering && !matches(x)) return;
      if (!groups.has(x.group)) groups.set(x.group, []);
      groups.get(x.group).push(tile(x, i));
    });
    if (S.error) {
      box.innerHTML = `<div class="dm-err">${icon('circle-alert')} <span>${esc(S.error)}</span></div>`;
    } else if (!S.list.length) {
      box.innerHTML = `<div class="empty-state">
        <div class="empty-state-icon">${icon('link', 'icon-xl')}</div>
        <div class="empty-state-title">${esc(t('sc_empty_title'))}</div>
        <div class="empty-state-desc">${esc(t('sc_empty_desc'))}</div>
      </div>`;
    } else if (!groups.size) {
      box.innerHTML = `<div class="empty-state"><div class="empty-state-desc">${esc(fill(t('sc_no_match'), { q: S.q.trim() }))}</div></div>`;
    } else {
      // Shortcuts without a group come first (the empty name sorts before every other) and have
      // no heading, so they cannot be folded. A filter shows its matches in folded groups too.
      box.innerHTML = Array.from(groups.keys()).sort((a, b) => a.localeCompare(b)).map((g) => {
        const open = filtering || !S.collapsed.has(g);
        const head = g ? `<button type="button" class="sc-group" data-sc-group="${esc(g)}" aria-expanded="${open}">${icon('chevron-down', 'icon-xs grp-caret' + (open ? '' : ' collapsed'))}<span>${esc(g)}</span><span class="sc-group-count">${groups.get(g).length}</span></button>` : '';
        return head + (open || !g ? `<div class="dm-tiles">${groups.get(g).join('')}</div>` : '');
      }).join('');
    }
  }

  function render() {
    const box = document.getElementById('sectionShortcuts');
    if (!box) return;
    box.innerHTML = `<div class="section-header" style="margin-bottom:20px;">
      <div style="display:flex;align-items:center;justify-content:space-between;flex-wrap:wrap;gap:12px;">
        <div>
          <h2 style="margin:0 0 4px 0;font-size:var(--fs-xl);font-weight:600;">${esc(t('sc_title'))}</h2>
          <p style="margin:0;color:var(--text-muted);font-size:var(--fs-sm);">${esc(t('sc_desc'))}</p>
        </div>
        <div style="display:flex;align-items:center;gap:8px;flex-wrap:wrap;">
          ${S.list.length ? `<input type="search" id="scFilter" value="${esc(S.q)}" placeholder="${esc(t('sc_filter'))}" aria-label="${esc(t('sc_filter'))}" autocomplete="off" spellcheck="false" style="height:34px;width:220px;max-width:100%;" />` : ''}
          <button type="button" class="btn btn-sm btn-primary" data-sc-add style="height:34px;display:inline-flex;align-items:center;gap:6px;">${icon('plus')} <span>${esc(t('sc_add'))}</span></button>
        </div>
      </div>
    </div><div id="scBody"></div>`;
    renderBody();
  }

  SC.refresh = async function () {
    const r = await api('/api/shortcuts');
    S.loaded = true;
    S.q = ''; // opening the section starts unfiltered
    S.error = r.ok ? '' : fill(t('sc_load_failed'), { why: r.data.error || ('HTTP ' + r.status) });
    if (r.ok) S.list = r.data.shortcuts || [];
    render();
  };
  if (typeof langRerenderHooks !== 'undefined') langRerenderHooks.push(() => { if (S.loaded) render(); });

  async function save(list) {
    const r = await api('/api/shortcuts', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ shortcuts: list })
    });
    if (!r.ok) {
      showToast(fill(t('sc_save_failed'), { why: r.data.error || ('HTTP ' + r.status) }), 'error');
      return false;
    }
    S.list = r.data.shortcuts || [];
    render();
    return true;
  }

  // The dialog is rebuilt on every open, so it always shows the current language and groups.
  function openDialog(i) {
    S.editing = i;
    const x = S.list[i] || { name: '', url: '', group: '' };
    let el = document.getElementById('scModal');
    if (!el) {
      el = document.createElement('div');
      el.id = 'scModal';
      el.className = 'modal';
      document.body.appendChild(el);
    }
    const groups = Array.from(new Set(S.list.map((s) => s.group).filter(Boolean))).sort();
    el.innerHTML = `<div class="modal-content modal-dialog" style="max-width: 480px;">
      <div class="modal-header">
        <div style="display: flex; align-items: center; gap: 8px;">${icon('link')}<h3>${esc(t(i >= 0 ? 'sc_edit' : 'sc_add'))}</h3></div>
        <button type="button" class="btn btn-sm btn-icon" onclick="closeModal('scModal')">${icon('x')}</button>
      </div>
      <form id="scForm" style="display: contents;">
        <div class="modal-body">
          <div class="form-group"><label for="scName">${esc(t('sc_name'))}</label><input type="text" id="scName" maxlength="64" required value="${esc(x.name)}" placeholder="Grafana" autocomplete="off" /></div>
          <div class="form-group"><label for="scUrl">${esc(t('sc_url'))}</label><input type="text" id="scUrl" maxlength="2048" required value="${esc(x.url)}" placeholder="https://grafana.example.com" autocomplete="off" spellcheck="false" /></div>
          <div class="form-group"><label for="scGroup">${esc(t('sc_group'))}</label><input type="text" id="scGroup" maxlength="64" value="${esc(x.group)}" list="scGroups" autocomplete="off" /><datalist id="scGroups">${groups.map((g) => `<option value="${esc(g)}"></option>`).join('')}</datalist></div>
          <details id="scLoginBox"${x.login_pass_set ? ' open' : ''} style="margin-top:4px;">
            <summary style="cursor:pointer;font-size:var(--fs-sm);color:var(--text-muted);display:flex;align-items:center;gap:6px;">${icon('lock', 'icon-xs')}<span>${esc(t('sc_login'))}</span></summary>
            <p style="margin:8px 0 10px;color:var(--text-muted);font-size:var(--fs-xs);">${esc(t('sc_login_hint'))}</p>
            <div class="form-group"><label for="scLoginUser">${esc(t('sc_login_user'))}</label><input type="text" id="scLoginUser" maxlength="256" value="${esc(x.login_user || '')}" autocomplete="off" spellcheck="false" /></div>
            <div class="form-group"><label for="scLoginPass">${esc(t('sc_login_pass'))}</label><input type="password" id="scLoginPass" maxlength="1024" value="" placeholder="${x.login_pass_set ? esc(t('sc_login_pass_keep')) : ''}" autocomplete="new-password" /></div>
            ${x.login_pass_set ? `<div class="form-group"><label style="display:flex;align-items:center;gap:8px;font-weight:400;"><input type="checkbox" id="scLoginClear" style="width:auto;margin:0;" /><span>${esc(t('sc_login_clear'))}</span></label></div>` : ''}
            <div class="form-group"><label for="scLoginAction">${esc(t('sc_login_action'))}</label><input type="text" id="scLoginAction" maxlength="2048" value="${esc(x.login_action || '')}" placeholder="${esc(x.url)}" autocomplete="off" spellcheck="false" /></div>
            <div class="form-group"><label for="scLoginUserField">${esc(t('sc_login_user_field'))}</label><input type="text" id="scLoginUserField" maxlength="64" value="${esc(x.login_user_field || '')}" placeholder="username" autocomplete="off" spellcheck="false" /></div>
            <div class="form-group"><label for="scLoginPassField">${esc(t('sc_login_pass_field'))}</label><input type="text" id="scLoginPassField" maxlength="64" value="${esc(x.login_pass_field || '')}" placeholder="password" autocomplete="off" spellcheck="false" /></div>
            <div class="form-group"><label for="scLoginExtra">${esc(t('sc_login_extra'))}</label><input type="text" id="scLoginExtra" maxlength="1024" value="${esc(x.login_extra || '')}" placeholder="remember=1" autocomplete="off" spellcheck="false" /></div>
          </details>
        </div>
        <div class="modal-footer">
          <button type="button" class="btn btn-sm" onclick="closeModal('scModal')">${esc(t('cancel', 'Cancel'))}</button>
          <button type="submit" class="btn btn-primary btn-sm" id="scSave">${esc(t('save', 'Save'))}</button>
        </div>
      </form>
    </div>`;
    openModal('scModal');
    document.getElementById('scName').focus();
  }

  document.addEventListener('submit', async (e) => {
    if (e.target.id !== 'scForm') return;
    e.preventDefault();
    let url = val('scUrl');
    if (url.indexOf('://') === -1) url = 'https://' + url; // a bare domain means https
    const list = S.list.slice();
    const before = S.list[S.editing] || {};
    const item = { name: val('scName'), url, group: val('scGroup') };
    if (before.id) item.id = before.id; // keeps the id a tile links to, and the saved password with it
    // The password field is sent only when it was typed: an empty one keeps the stored
    // password (the browser never receives it), and the checkbox forgets it.
    const pass = rawVal('scLoginPass');
    const clear = document.getElementById('scLoginClear');
    if (clear && clear.checked) {
      item.login_clear = true;
    } else if (pass || before.login_pass_set) {
      item.login_user = val('scLoginUser');
      item.login_action = val('scLoginAction');
      item.login_user_field = val('scLoginUserField');
      item.login_pass_field = val('scLoginPassField');
      item.login_extra = val('scLoginExtra');
      if (pass) item.login_pass = pass;
    }
    if (S.editing >= 0) list[S.editing] = item; else list.push(item);
    if (await save(list)) closeModal('scModal');
  });

  document.addEventListener('click', (e) => {
    if (e.target.closest('[data-sc-add]')) {
      openDialog(-1);
      return;
    }
    const head = e.target.closest('[data-sc-group]');
    if (head) {
      const g = head.getAttribute('data-sc-group');
      if (!S.collapsed.delete(g)) S.collapsed.add(g);
      try { localStorage.setItem(COLLAPSED_KEY, JSON.stringify(Array.from(S.collapsed))); } catch (err) { /* folded for this visit only */ }
      renderBody();
    }
  });

  document.addEventListener('input', (e) => {
    if (e.target.id !== 'scFilter') return;
    S.q = e.target.value;
    renderBody();
  });

  document.addEventListener('keydown', (e) => {
    const filter = document.getElementById('scFilter');
    if (!filter) return;
    if (e.target === filter) {
      if (e.key === 'Enter') {
        // Opens the first match the way a click on its tile does (new tab, auto login page).
        const first = document.querySelector('#scBody a.dm-tile-link');
        if (first && S.q.trim()) first.click();
      } else if (e.key === 'Escape') {
        if (S.q) { S.q = filter.value = ''; renderBody(); } else filter.blur();
      }
      return;
    }
    // "/" focuses the filter, but only on the visible section and never while typing elsewhere
    // (a field, the terminal, the code editor) or behind an open dialog.
    if (e.key !== '/' || e.ctrlKey || e.metaKey || e.altKey || filter.offsetParent === null) return;
    const el = e.target;
    if (el && el.closest && el.closest('input, textarea, select, [contenteditable], .xterm, .CodeMirror')) return;
    if (document.querySelector('.modal.open')) return;
    e.preventDefault();
    filter.focus();
  });
})();
