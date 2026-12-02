/* Notes — Markdown vault folders on the Pantau server (ADR 0092); the server lists, searches and links them.
 * Three panes: file explorer / search on the left, tabbed editor with live autosave and a
 * reading view in the middle, backlinks / outgoing links / outline / tags on the right.
 * Shortcuts (while Notes is open): Ctrl+O quick switcher, Ctrl+N new note, Ctrl+E edit/read,
 * Ctrl+S save, Ctrl+Shift+F search. Plain IIFE bundle served as /app/notes.js. */
(function () {
  'use strict';

  const N = (window.Notes = {});
  const $ = (id) => document.getElementById(id);
  const esc = (s) => escapeHtml(String(s === null || s === undefined ? '' : s));
  const icon = (n, cls) => svgIcon(n, cls || 'icon-sm');
  const fill = (s, vars) => Object.keys(vars).reduce((a, k) => a.split('{' + k + '}').join(vars[k]), s);

  const I = {
    en: {
      nav_notes: 'Notes', nt_title: 'Notes', nt_desc: 'Your Markdown notes: folders, links and search, shared with the agent.',
      nt_new_note: 'New note', nt_new_folder: 'New folder', nt_import: 'Import files', nt_import_dir: 'Import folder',
      nt_daily: "Open today's daily note", nt_collapse: 'Collapse all', nt_refresh: 'Refresh', nt_files: 'Files', nt_search: 'Search',
      nt_search_ph: 'Search… (tag:#x, path:dir, "phrase")', nt_no_results: 'No results.', nt_switcher_ph: 'Find or create a note…',
      nt_switcher_create: 'Create "{name}"', nt_rename: 'Rename', nt_delete: 'Delete', nt_new_note_here: 'New note here',
      nt_new_folder_here: 'New folder here', nt_import_here: 'Import here', nt_open: 'Open',
      nt_delete_confirm: 'Move "{name}" to the trash?', nt_empty: 'No file is open', nt_empty_hint: 'Ctrl+O to find or create a note, Ctrl+N for a new note.',
      nt_backlinks: 'Backlinks', nt_links: 'Outgoing links', nt_outline: 'Outline', nt_tags: 'Tags', nt_none: 'None',
      nt_edit: 'Editing view (Ctrl+E)', nt_read: 'Reading view (Ctrl+E)', nt_ask: 'Ask agent about this note',
      nt_ask_prompt: 'Read my note "{path}" (vault {vault}) with notes_read, follow its important links, then summarize it and tell me what is outdated or missing compared with the live infrastructure.',
      nt_saving: 'Saving…', nt_saved: 'Saved', nt_unsaved: 'Unsaved', nt_words: '{n} words', nt_chars: '{n} characters',
      nt_failed: 'Notes: {why}', nt_imported: 'Imported {n} file(s)', nt_skipped: '{n} skipped: {list}',
      nt_load_failed: 'Could not open the vault',
      nt_vault_menu: 'Manage vaults', nt_vault_add: 'Add vault…', nt_vault_default: 'Make "{name}" the default', nt_vault_remove: 'Remove "{name}"…',
      nt_vault_remove_confirm: 'Remove vault "{name}" from Pantau? The folder {path} and its files stay on disk.',
      nt_vault_name_ph: 'Vault name', nt_vault_path_ph: 'Folder on the server, e.g. /home/me/notes', nt_vault_add_btn: 'Add', nt_cancel: 'Cancel',
      nt_vault_hint: 'An existing folder on the Pantau server. The default vault is the one the agent uses.',
      nt_conflict: '"{name}" was changed on disk by another app since you opened it.', nt_conflict_title: 'Note changed on disk',
      nt_overwrite: 'Overwrite with mine', nt_reload: 'Load the version on disk',
      nt_vault: 'Vault', nt_drop: 'Drop files or folders to import'
    },
    id: {
      nav_notes: 'Catatan', nt_title: 'Catatan', nt_desc: 'Catatan Markdown Anda: folder, tautan dan pencarian, terhubung dengan agent.',
      nt_new_note: 'Catatan baru', nt_new_folder: 'Folder baru', nt_import: 'Impor file', nt_import_dir: 'Impor folder',
      nt_daily: 'Buka catatan harian', nt_collapse: 'Ciutkan semua', nt_refresh: 'Muat ulang', nt_files: 'File', nt_search: 'Cari',
      nt_search_ph: 'Cari… (tag:#x, path:dir, "frasa")', nt_no_results: 'Tidak ada hasil.', nt_switcher_ph: 'Cari atau buat catatan…',
      nt_switcher_create: 'Buat "{name}"', nt_rename: 'Ganti nama', nt_delete: 'Hapus', nt_new_note_here: 'Catatan baru di sini',
      nt_new_folder_here: 'Folder baru di sini', nt_import_here: 'Impor ke sini', nt_open: 'Buka',
      nt_delete_confirm: 'Pindahkan "{name}" ke tempat sampah?', nt_empty: 'Tidak ada file terbuka', nt_empty_hint: 'Ctrl+O untuk mencari/membuat catatan, Ctrl+N untuk catatan baru.',
      nt_backlinks: 'Backlink', nt_links: 'Tautan keluar', nt_outline: 'Kerangka', nt_tags: 'Tag', nt_none: 'Tidak ada',
      nt_edit: 'Mode edit (Ctrl+E)', nt_read: 'Mode baca (Ctrl+E)', nt_ask: 'Tanya agent tentang catatan ini',
      nt_ask_prompt: 'Baca catatan saya "{path}" (vault {vault}) dengan notes_read, ikuti tautan pentingnya, lalu ringkas dan sebutkan apa yang usang atau kurang dibanding infrastruktur yang berjalan.',
      nt_saving: 'Menyimpan…', nt_saved: 'Tersimpan', nt_unsaved: 'Belum disimpan', nt_words: '{n} kata', nt_chars: '{n} karakter',
      nt_failed: 'Catatan: {why}', nt_imported: '{n} file diimpor', nt_skipped: '{n} dilewati: {list}',
      nt_load_failed: 'Vault tidak bisa dibuka',
      nt_vault_menu: 'Kelola vault', nt_vault_add: 'Tambah vault…', nt_vault_default: 'Jadikan "{name}" default', nt_vault_remove: 'Lepas "{name}"…',
      nt_vault_remove_confirm: 'Lepas vault "{name}" dari Pantau? Folder {path} dan isinya tetap ada di disk.',
      nt_vault_name_ph: 'Nama vault', nt_vault_path_ph: 'Folder di server, mis. /home/saya/catatan', nt_vault_add_btn: 'Tambah', nt_cancel: 'Batal',
      nt_vault_hint: 'Folder yang sudah ada di server Pantau. Vault default adalah yang dipakai agent.',
      nt_conflict: '"{name}" diubah di disk oleh aplikasi lain sejak Anda membukanya.', nt_conflict_title: 'Catatan berubah di disk',
      nt_overwrite: 'Timpa dengan versi saya', nt_reload: 'Muat versi di disk',
      nt_vault: 'Vault', nt_drop: 'Lepas file atau folder untuk impor'
    }
  };
  ['en', 'id'].forEach((l) => { I18N[l] = Object.assign(I18N[l] || {}, I[l]); });

  const LS = 'pantau_notes_v1';
  const saved = (() => { try { return JSON.parse(localStorage.getItem(LS)) || {}; } catch (e) { return {}; } })();
  const st = {
    vault: saved.vault || '', vaults: [], files: [], folders: [], error: '',
    expanded: new Set(saved.expanded || []), tabs: saved.tabs || [], cur: saved.cur || '',
    mode: saved.view || 'read', side: 'files', selFolder: '', docs: {}, savedText: {},
    meta: null, mtime: {}, saving: false, built: false, timers: {}
  };
  function persist() {
    try {
      localStorage.setItem(LS, JSON.stringify({ vault: st.vault, expanded: [...st.expanded], tabs: st.tabs, cur: st.cur, view: st.mode }));
    } catch (e) { /* storage blocked: state is per session only */ }
  }

  async function api(method, path, params, body) {
    const q = new URLSearchParams(Object.assign({ vault: st.vault }, params || {}));
    const opts = { method, headers: {} };
    if (body instanceof FormData) opts.body = body;
    else if (body !== undefined) { opts.headers['Content-Type'] = 'application/json'; opts.body = JSON.stringify(Object.assign({ vault: st.vault }, body)); }
    const res = await fetch('/api/notes/' + path + (method === 'GET' ? '?' + q : ''), opts);
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw Object.assign(new Error(data.error || ('HTTP ' + res.status)), { conflict: !!data.conflict });
    return data;
  }
  const fail = (e) => showToast(fill(t('nt_failed'), { why: e.message || e }), 'error');

  /* ---------- paths ---------- */
  const base = (p) => p.split('/').pop();
  const dirOf = (p) => (p.includes('/') ? p.slice(0, p.lastIndexOf('/')) : '');
  const join = (d, n) => (d ? d + '/' + n : n);
  const isMd = (p) => /\.md$/i.test(p);
  const title = (p) => base(p).replace(/\.md$/i, '');
  const rawUrl = (p) => '/api/notes/raw?' + new URLSearchParams({ vault: st.vault, path: p });

  // resolve: a path from the vault root or relative to the note, then the file name alone.
  // noteIndex.resolve in notes.go follows the same order (it rewrites links on a move).
  function resolve(target, from) {
    const t0 = target.split('#')[0].split('^')[0].trim();
    if (!t0) return from;
    const low = t0.toLowerCase();
    const cands = [low, low + '.md'];
    const rel = from ? join(dirOf(from), t0).toLowerCase() : '';
    for (const f of st.files) {
      const fl = f.toLowerCase();
      if (cands.includes(fl) || (rel && (fl === rel || fl === rel + '.md'))) return f;
    }
    const b = base(low);
    return st.files.find((f) => { const fb = base(f).toLowerCase(); return fb === b || fb === b + '.md'; }) || '';
  }

  /* ---------- shell ---------- */
  function build() {
    const root = $('notesRoot');
    if (!root || st.built) return;
    st.built = true;
    root.innerHTML = `
      <div class="nt-app">
        <aside class="nt-left">
          <div class="nt-vault-row">
            <select id="ntVault" class="nt-vault" title="${esc(t('nt_vault'))}" onchange="Notes.setVault(this.value)"></select>
            <button class="nt-ib" id="ntVaultMenu" onclick="Notes.vaultMenu(event)" title="${esc(t('nt_vault_menu'))}">${icon('ellipsis-vertical')}</button>
          </div>
          <form id="ntVaultForm" class="nt-vault-form" style="display:none" onsubmit="Notes.addVault(event)">
            <input id="ntVaultName" maxlength="64" required placeholder="${esc(t('nt_vault_name_ph'))}" autocomplete="off">
            <input id="ntVaultPath" required placeholder="${esc(t('nt_vault_path_ph'))}" autocomplete="off" spellcheck="false">
            <small class="nt-muted">${esc(t('nt_vault_hint'))}</small>
            <div><button type="submit" class="btn btn-primary btn-sm" id="ntVaultAdd">${esc(t('nt_vault_add_btn'))}</button>
              <button type="button" class="btn btn-sm" onclick="Notes.vaultForm(false)">${esc(t('nt_cancel'))}</button></div>
          </form>
          <div class="nt-ribbon">
            <button class="nt-ib" data-side="files" onclick="Notes.side('files')" title="${esc(t('nt_files'))}">${icon('folder')}</button>
            <button class="nt-ib" data-side="search" onclick="Notes.side('search')" title="${esc(t('nt_search'))}">${icon('search')}</button>
            <span class="nt-sp"></span>
            <button class="nt-ib" onclick="Notes.newNote()" title="${esc(t('nt_new_note'))}">${icon('pencil')}</button>
            <button class="nt-ib" onclick="Notes.newFolder()" title="${esc(t('nt_new_folder'))}">${icon('folder-plus')}</button>
            <button class="nt-ib" onclick="Notes.importPick(false)" title="${esc(t('nt_import'))}">${icon('upload')}</button>
            <button class="nt-ib" onclick="Notes.importPick(true)" title="${esc(t('nt_import_dir'))}">${icon('folder-open')}</button>
            <button class="nt-ib" onclick="Notes.daily()" title="${esc(t('nt_daily'))}">${icon('calendar')}</button>
            <button class="nt-ib" onclick="Notes.collapseAll()" title="${esc(t('nt_collapse'))}">${icon('chevrons-up-down')}</button>
            <button class="nt-ib" onclick="Notes.refresh()" title="${esc(t('nt_refresh'))}">${icon('refresh-cw')}</button>
          </div>
          <div id="ntTree" class="nt-tree" tabindex="0"></div>
          <div id="ntSearch" class="nt-search" style="display:none">
            <input id="ntSearchInput" type="search" placeholder="${esc(t('nt_search_ph'))}" autocomplete="off">
            <div id="ntSearchResults" class="nt-search-results"></div>
          </div>
          <input type="file" id="ntImportFiles" multiple hidden>
          <input type="file" id="ntImportDir" webkitdirectory multiple hidden>
        </aside>
        <main class="nt-center">
          <div id="ntTabs" class="nt-tabs"></div>
          <div id="ntHead" class="nt-head">
            <input id="ntTitle" class="nt-title" spellcheck="false">
            <span class="nt-sp"></span>
            <button class="nt-ib" onclick="Notes.ask()" title="${esc(t('nt_ask'))}">${icon('bot')}</button>
            <button class="nt-ib" id="ntModeBtn" onclick="Notes.toggleMode()"></button>
          </div>
          <div id="ntBody" class="nt-body">
            <div id="ntEditor" class="nt-editor"></div>
            <article id="ntPreview" class="nt-preview"></article>
            <div id="ntMedia" class="nt-media"></div>
            <div id="ntEmpty" class="nt-empty"></div>
          </div>
          <div id="ntStatus" class="nt-status"></div>
        </main>
        <aside class="nt-right" id="ntRight"></aside>
      </div>
      <div id="ntMenu" class="nt-menu" style="display:none"></div>
      <div id="ntSwitcher" class="nt-switcher" style="display:none" onclick="if(event.target===this)Notes.closeSwitcher()">
        <div class="nt-switcher-box"><input id="ntSwitcherInput" placeholder="${esc(t('nt_switcher_ph'))}" autocomplete="off"><div id="ntSwitcherList"></div></div>
      </div>`;

    st.cm = CodeMirror($('ntEditor'), { mode: 'markdown', theme: 'vscode-dark', lineWrapping: true, indentUnit: 2, tabSize: 2,
      extraKeys: { Tab: (cm) => cm.execCommand('indentMore'), 'Shift-Tab': (cm) => cm.execCommand('indentLess') } });
    st.cm.on('change', onEdit);

    const tree = $('ntTree');
    tree.addEventListener('click', onTreeClick);
    tree.addEventListener('contextmenu', onTreeMenu);
    tree.addEventListener('dragstart', (e) => { const n = e.target.closest('[data-path]'); if (n) e.dataTransfer.setData('text/x-note', n.dataset.path); });
    tree.addEventListener('dragover', (e) => { e.preventDefault(); markDrop(e.target.closest('[data-kind="dir"]') || tree); });
    tree.addEventListener('dragleave', () => markDrop(null));
    tree.addEventListener('drop', onDrop);
    $('ntTitle').addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); e.target.blur(); } if (e.key === 'Escape') { e.target.value = title(st.cur); e.target.blur(); } });
    $('ntTitle').addEventListener('blur', renameFromTitle);
    $('ntSearchInput').addEventListener('input', () => { clearTimeout(st.timers.search); st.timers.search = setTimeout(runSearch, 300); });
    $('ntSwitcherInput').addEventListener('input', renderSwitcher);
    $('ntSwitcherInput').addEventListener('keydown', onSwitcherKey);
    $('ntImportFiles').addEventListener('change', (e) => importList([...e.target.files].map((f) => ({ file: f, path: f.name })), st.selFolder).then(() => { e.target.value = ''; }));
    $('ntImportDir').addEventListener('change', (e) => importList([...e.target.files].map((f) => ({ file: f, path: f.webkitRelativePath || f.name })), st.selFolder).then(() => { e.target.value = ''; }));
    $('ntPreview').addEventListener('click', onPreviewClick);
    $('ntRight').addEventListener('click', onRightClick);
    document.addEventListener('click', (e) => { if (!e.target.closest('#ntMenu') && !e.target.closest('#ntVaultMenu')) hideMenu(); });
    document.addEventListener('keydown', onKey);
  }

  N.refresh = async function () {
    build();
    try {
      st.vaults = await api('GET', 'vaults');
      if (!st.vaults.some((v) => v.name === st.vault)) st.vault = st.vaults[0].name;
      const tr = await api('GET', 'tree');
      st.files = tr.files.sort(cmpPath); st.folders = tr.folders.sort(cmpPath); st.error = '';
    } catch (e) {
      st.error = e.message; st.files = []; st.folders = [];
    }
    st.tabs = st.tabs.filter((p) => st.files.includes(p));
    if (!st.files.includes(st.cur)) st.cur = st.tabs[0] || '';
    renderVaults(); renderSide(); renderTree(); renderTabs();
    await show(st.cur, { reload: true });
  };

  const cmpPath = (a, b) => a.localeCompare(b, undefined, { numeric: true, sensitivity: 'base' });

  N.setVault = function (v) {
    if (v === st.vault) return;
    st.vault = v; st.tabs = []; st.cur = ''; st.docs = {}; st.savedText = {}; st.mtime = {}; st.expanded = new Set();
    persist(); N.refresh();
  };

  /* ---------- vaults: folders registered on the server, the first one is the default ---------- */
  N.vaultForm = function (show) {
    $('ntVaultForm').style.display = show ? '' : 'none';
    if (show) { $('ntVaultName').value = ''; $('ntVaultPath').value = ''; $('ntVaultName').focus(); }
  };
  N.vaultMenu = function (e) {
    const r = e.currentTarget.getBoundingClientRect();
    const cur = st.vaults.find((v) => v.name === st.vault);
    const items = [['folder-plus', 'nt_vault_add', () => N.vaultForm(true)]];
    if (cur && st.vaults[0] !== cur) items.push(['star', fill(t('nt_vault_default'), { name: cur.name }), () => vaultCall('PUT', { name: cur.name })]);
    if (cur) items.push(['trash-2', fill(t('nt_vault_remove'), { name: cur.name }), async () => {
      const ok = await showConfirm({ message: fill(t('nt_vault_remove_confirm'), { name: cur.name, path: cur.path }), confirmText: fill(t('nt_vault_remove'), { name: cur.name }).replace('…', '') });
      if (ok) vaultCall('DELETE', null, cur.name);
    }]);
    showMenu(r.left, r.bottom + 4, items);
  };
  N.addVault = async function (e) {
    e.preventDefault();
    const name = $('ntVaultName').value.trim();
    if (await vaultCall('POST', { name, path: $('ntVaultPath').value.trim() })) { N.vaultForm(false); N.setVault(name); }
  };
  // The vault API takes its own body (name, path), not the current vault the note calls send.
  async function vaultCall(method, body, remove) {
    try {
      await flushAll();
      const res = await fetch('/api/notes/vaults' + (remove ? '?' + new URLSearchParams({ name: remove }) : ''),
        { method, headers: body ? { 'Content-Type': 'application/json' } : {}, body: body ? JSON.stringify(body) : undefined });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
      if (remove === st.vault) { st.vault = ''; st.tabs = []; st.cur = ''; st.docs = {}; st.savedText = {}; st.mtime = {}; st.expanded = new Set(); }
      await N.refresh();
      return true;
    } catch (err) { fail(err); return false; }
  }

  function renderVaults() {
    $('ntVault').innerHTML = st.vaults.map((v) => `<option value="${esc(v.name)}" ${v.name === st.vault ? 'selected' : ''} title="${esc(v.path)}">${esc(v.name)}</option>`).join('');
  }

  N.side = function (s) { st.side = s; renderSide(); if (s === 'search') $('ntSearchInput').focus(); };
  function renderSide() {
    document.querySelectorAll('.nt-ribbon [data-side]').forEach((b) => b.classList.toggle('active', b.dataset.side === st.side));
    $('ntTree').style.display = st.side === 'files' ? '' : 'none';
    $('ntSearch').style.display = st.side === 'search' ? '' : 'none';
  }

  /* ---------- file explorer ---------- */
  function buildTree() {
    const root = { dirs: {}, files: [] };
    const dirNode = (p) => {
      let n = root;
      if (!p) return n;
      for (const part of p.split('/')) n = n.dirs[part] || (n.dirs[part] = { dirs: {}, files: [] });
      return n;
    };
    st.folders.forEach((d) => dirNode(d));
    st.files.forEach((f) => dirNode(dirOf(f)).files.push(f));
    return root;
  }

  function renderTree() {
    const el = $('ntTree');
    if (!el) return;
    if (st.error) {
      el.innerHTML = `<div class="nt-err">${icon('circle-alert')} <b>${esc(t('nt_load_failed'))}</b><p>${esc(st.error)}</p></div>`;
      return;
    }
    const walk = (node, prefix, depth) => {
      let h = '';
      for (const name of Object.keys(node.dirs).sort(cmpPath)) {
        const p = join(prefix, name), open = st.expanded.has(p);
        h += `<div class="nt-row nt-dir${st.selFolder === p ? ' sel' : ''}" data-path="${esc(p)}" data-kind="dir" draggable="true" style="--d:${depth}">
          ${icon(open ? 'folder-open' : 'folder')}<span>${esc(name)}</span></div>`;
        if (open) h += `<div class="nt-kids" style="--d:${depth}">${walk(node.dirs[name], p, depth + 1)}</div>`;
      }
      for (const f of node.files.sort((a, b) => cmpPath(base(a), base(b)))) {
        const ext = isMd(f) ? '' : `<span class="nt-ext">${esc(f.split('.').pop())}</span>`;
        h += `<div class="nt-row nt-file${f === st.cur ? ' active' : ''}" data-path="${esc(f)}" data-kind="file" draggable="true" style="--d:${depth}">
          ${icon(isMd(f) ? 'file' : /\.(png|jpe?g|gif|webp|svg|bmp|avif)$/i.test(f) ? 'image' : 'file-text')}<span>${esc(isMd(f) ? title(f) : base(f))}</span>${ext}</div>`;
      }
      return h;
    };
    el.innerHTML = walk(buildTree(), '', 0) || `<div class="nt-muted nt-pad">${esc(t('nt_drop'))}</div>`;
  }

  function onTreeClick(e) {
    const n = e.target.closest('[data-path]');
    if (!n) { st.selFolder = ''; renderTree(); return; }
    const p = n.dataset.path;
    if (n.dataset.kind === 'dir') {
      st.selFolder = p;
      st.expanded.has(p) ? st.expanded.delete(p) : st.expanded.add(p);
      persist(); renderTree();
    } else {
      st.selFolder = dirOf(p);
      open(p);
    }
  }

  N.collapseAll = function () { st.expanded.clear(); persist(); renderTree(); };

  function expandTo(p) {
    let d = dirOf(p);
    while (d) { st.expanded.add(d); d = dirOf(d); }
  }

  /* ---------- context menu ---------- */
  function onTreeMenu(e) {
    e.preventDefault();
    const n = e.target.closest('[data-path]');
    const p = n ? n.dataset.path : '', isDir = !n || n.dataset.kind === 'dir';
    const folder = isDir ? p : dirOf(p);
    const items = [];
    if (!isDir) items.push(['file-text', 'nt_open', () => open(p)]);
    items.push(['pencil', 'nt_new_note_here', () => N.newNote(folder)]);
    items.push(['folder-plus', 'nt_new_folder_here', () => N.newFolder(folder)]);
    if (isDir) items.push(['upload', 'nt_import_here', () => { st.selFolder = folder; N.importPick(false); }]);
    if (p) {
      items.push(['text-cursor-input', 'nt_rename', () => inlineRename(n)]);
      items.push(['trash-2', 'nt_delete', () => remove(p)]);
    }
    showMenu(e.clientX, e.clientY, items);
  }

  function showMenu(x, y, items) {
    const m = $('ntMenu');
    m.innerHTML = items.map((it, i) => `<button type="button" data-i="${i}" class="${it[0] === 'trash-2' ? 'danger' : ''}">${icon(it[0])}<span>${esc(t(it[1], it[1]))}</span></button>`).join('');
    m.onclick = (ev) => { const b = ev.target.closest('[data-i]'); if (b) { hideMenu(); items[+b.dataset.i][2](); } };
    m.style.display = 'block';
    m.style.left = Math.min(x, innerWidth - 220) + 'px';
    m.style.top = Math.min(y, innerHeight - m.offsetHeight - 8) + 'px';
  }
  function hideMenu() { const m = $('ntMenu'); if (m) m.style.display = 'none'; }

  function inlineRename(row) {
    const p = row.dataset.path, isDir = row.dataset.kind === 'dir';
    const span = row.querySelector('span');
    const input = document.createElement('input');
    input.className = 'nt-rename';
    input.value = isDir || !isMd(p) ? base(p) : title(p);
    span.replaceWith(input);
    input.focus(); input.select();
    let done = false;
    const finish = async (ok) => {
      if (done) return; done = true;
      const v = input.value.trim();
      if (!ok || !v || v === input.defaultValue) { renderTree(); return; }
      await move(p, join(dirOf(p), isDir || !isMd(p) ? v : v + '.md'));
    };
    input.defaultValue = input.value;
    input.addEventListener('keydown', (e) => { if (e.key === 'Enter') finish(true); if (e.key === 'Escape') finish(false); e.stopPropagation(); });
    input.addEventListener('blur', () => finish(true));
  }

  /* ---------- file operations ---------- */
  function unique(folder, name, ext) {
    const taken = new Set([...st.files, ...st.folders].map((x) => x.toLowerCase()));
    for (let i = 0; ; i++) {
      const p = join(folder, name + (i ? ' ' + i : '') + ext);
      if (!taken.has(p.toLowerCase())) return p;
    }
  }

  N.newNote = async function (folder) {
    const dir = folder !== undefined ? folder : st.selFolder || dirOf(st.cur);
    const p = unique(dir, 'Untitled', '.md');
    try {
      await api('PUT', 'note', null, { path: p, content: '', mode: 'create' });
      addFile(p); expandTo(p);
      await open(p);
      if (st.mode !== 'edit') N.toggleMode();
      $('ntTitle').focus(); $('ntTitle').select();
    } catch (e) { fail(e); }
  };

  async function createNote(name) {
    const p = name.endsWith('.md') ? name : name + '.md';
    await api('PUT', 'note', null, { path: p, content: '', mode: 'create' });
    addFile(p); expandTo(p);
    return p;
  }

  function addFile(p) { if (!st.files.includes(p)) { st.files.push(p); st.files.sort(cmpPath); } }

  N.newFolder = async function (folder) {
    const dir = folder !== undefined ? folder : st.selFolder;
    const p = unique(dir, 'Untitled', '');
    try {
      await api('POST', 'folder', null, { path: p });
      st.folders.push(p); st.folders.sort(cmpPath); expandTo(p + '/x');
      renderTree();
      const row = [...$('ntTree').querySelectorAll('[data-kind="dir"]')].find((r) => r.dataset.path === p);
      if (row) inlineRename(row);
    } catch (e) { fail(e); }
  };

  async function move(from, to) {
    if (from === to) return;
    await flush(from);
    try {
      await api('POST', 'move', null, { path: from, to });
    } catch (e) { fail(e); renderTree(); return; }
    const remap = (p) => (p === from ? to : p.startsWith(from + '/') ? to + p.slice(from.length) : p);
    st.files = st.files.map(remap).sort(cmpPath);
    st.folders = st.folders.map(remap).sort(cmpPath);
    st.tabs = st.tabs.map(remap);
    st.expanded = new Set([...st.expanded].map(remap));
    for (const k of Object.keys(st.docs)) {
      const nk = remap(k);
      if (nk !== k) { st.docs[nk] = st.docs[k]; st.savedText[nk] = st.savedText[k]; st.mtime[nk] = st.mtime[k]; delete st.docs[k]; delete st.savedText[k]; }
    }
    st.cur = remap(st.cur);
    // The server rewrote links in other notes: drop clean cached copies so they reload.
    for (const k of Object.keys(st.docs)) if (k !== st.cur && !dirty(k)) { delete st.docs[k]; delete st.savedText[k]; }
    persist(); renderTree(); renderTabs(); renderHead(); loadMeta();
  }

  async function remove(p) {
    const ok = await showConfirm({ message: fill(t('nt_delete_confirm'), { name: base(p) }), confirmText: t('nt_delete') });
    if (!ok) return;
    try { await api('POST', 'delete', null, { path: p }); } catch (e) { fail(e); return; }
    const gone = (x) => x === p || x.startsWith(p + '/');
    st.files = st.files.filter((x) => !gone(x));
    st.folders = st.folders.filter((x) => !gone(x));
    st.tabs = st.tabs.filter((x) => !gone(x));
    Object.keys(st.docs).filter(gone).forEach((k) => { delete st.docs[k]; delete st.savedText[k]; });
    if (gone(st.cur)) st.cur = st.tabs[st.tabs.length - 1] || '';
    persist(); renderTree(); renderTabs(); show(st.cur);
  }

  function renameFromTitle() {
    const v = $('ntTitle').value.trim().replace(/[\\/:]/g, '-');
    if (!st.cur || !v || v === title(st.cur)) { renderHead(); return; }
    const ext = isMd(st.cur) ? '.md' : '';
    move(st.cur, join(dirOf(st.cur), v + (ext && !v.endsWith('.md') ? ext : '')));
  }

  N.daily = async function () {
    try { const r = await api('POST', 'daily', null, {}); addFile(r.path); expandTo(r.path); open(r.path); } catch (e) { fail(e); }
  };

  /* ---------- import (picker, OS drag & drop) ---------- */
  N.importPick = function (dir) { $(dir ? 'ntImportDir' : 'ntImportFiles').click(); };

  async function importList(list, folder) {
    // The server skips hidden paths (.git, app config folders) anyway; not sending them keeps uploads small.
    list = list.filter((x) => !x.path.split('/').some((seg) => seg.startsWith('.') || seg === '__MACOSX'));
    if (!list.length) return;
    // Go refuses a multipart form with more than 1000 parts (2 per file here) or over the 200 MiB server cap,
    // so send batches of at most 300 files / 64 MiB.
    const batches = [[]];
    let size = 0;
    for (const x of list) {
      const cur = batches[batches.length - 1];
      if (cur.length && (cur.length >= 300 || size + x.file.size > 64 << 20)) { batches.push([]); size = 0; }
      batches[batches.length - 1].push(x); size += x.file.size;
    }
    const r = { imported: [], skipped: [] };
    try {
      for (const b of batches) {
        const fd = new FormData();
        fd.append('vault', st.vault);
        fd.append('folder', folder || '');
        b.forEach((x) => { fd.append('files', x.file, base(x.path)); fd.append('paths', x.path); });
        const part = await api('POST', 'import', null, fd);
        r.imported.push(...part.imported); r.skipped.push(...part.skipped);
      }
      showToast(fill(t('nt_imported'), { n: r.imported.length }), 'success');
      if (r.skipped.length) showToast(fill(t('nt_skipped'), { n: r.skipped.length, list: r.skipped.slice(0, 3).join('; ') }), 'warning', 8000);
      if (folder) st.expanded.add(folder);
      await N.refresh();
    } catch (e) { fail(e); }
  }

  function markDrop(el) {
    document.querySelectorAll('.nt-drop').forEach((x) => x.classList.remove('nt-drop'));
    if (el) el.classList.add('nt-drop');
  }

  // readEntry walks a dropped directory (webkitGetAsEntry) into {file, path} pairs.
  function readEntry(entry, out) {
    if (entry.isFile) return new Promise((res) => entry.file((f) => { out.push({ file: f, path: entry.fullPath.replace(/^\//, '') }); res(); }, res));
    const reader = entry.createReader();
    const batch = () => new Promise((res) => reader.readEntries(async (ents) => {
      if (!ents.length) return res();
      await Promise.all(ents.map((e) => readEntry(e, out)));
      res(batch());
    }, res));
    return batch();
  }

  async function onDrop(e) {
    e.preventDefault();
    markDrop(null);
    const dirRow = e.target.closest('[data-kind="dir"]');
    const folder = dirRow ? dirRow.dataset.path : '';
    const inner = e.dataTransfer.getData('text/x-note');
    if (inner) {
      const to = join(folder, base(inner));
      if (to !== inner && !(folder + '/').startsWith(inner + '/')) await move(inner, to);
      return;
    }
    const out = [];
    const items = [...(e.dataTransfer.items || [])].map((i) => i.webkitGetAsEntry && i.webkitGetAsEntry()).filter(Boolean);
    if (items.length) await Promise.all(items.map((en) => readEntry(en, out)));
    else [...e.dataTransfer.files].forEach((f) => out.push({ file: f, path: f.name }));
    importList(out, folder);
  }

  /* ---------- tabs & editor ---------- */
  const dirty = (p) => st.docs[p] && st.docs[p].getValue() !== st.savedText[p];

  async function open(p, opts) {
    if (!p) return;
    if (!st.tabs.includes(p)) st.tabs.push(p);
    st.cur = p;
    expandTo(p);
    persist(); renderTree(); renderTabs();
    await show(p, opts);
  }
  N.open = open;
  N.state = () => ({ vault: st.vault, cur: st.cur, files: st.files }); // read by the agent panel (context + @ mentions)

  async function show(p, opts) {
    const reload = opts && opts.reload;
    ['ntEditor', 'ntPreview', 'ntMedia', 'ntEmpty'].forEach((id) => { $(id).style.display = 'none'; });
    renderHead();
    if (!p) {
      $('ntEmpty').innerHTML = `${icon('sticky-note', 'icon-lg')}<h3>${esc(t('nt_empty'))}</h3><p>${esc(t('nt_empty_hint'))}</p>`;
      $('ntEmpty').style.display = 'flex'; $('ntRight').innerHTML = ''; renderStatus();
      return;
    }
    if (!isMd(p) && !/\.(txt|canvas|base|json|ya?ml|csv|log)$/i.test(p)) {
      const box = $('ntMedia');
      box.innerHTML = /\.(png|jpe?g|gif|webp|svg|bmp|avif)$/i.test(p) ? `<img src="${esc(rawUrl(p))}" alt="${esc(base(p))}">`
        : /\.(mp4|webm|mov)$/i.test(p) ? `<video controls src="${esc(rawUrl(p))}"></video>`
        : /\.(mp3|wav|ogg|m4a|flac)$/i.test(p) ? `<audio controls src="${esc(rawUrl(p))}"></audio>`
        : /\.pdf$/i.test(p) ? `<iframe src="${esc(rawUrl(p))}" title="${esc(base(p))}"></iframe>`
        : `<a class="btn" href="${esc(rawUrl(p))}" download="${esc(base(p))}">${icon('download')} ${esc(base(p))}</a>`;
      box.style.display = 'flex'; $('ntRight').innerHTML = ''; renderStatus();
      return;
    }
    if (!st.docs[p] || (reload && !dirty(p))) {
      try {
        const r = await api('GET', 'note', { path: p });
        if (st.cur !== p) return;
        st.docs[p] = CodeMirror.Doc(r.content, 'markdown');
        st.savedText[p] = r.content; st.mtime[p] = r.mtime || '';
      } catch (e) { fail(e); return; }
    }
    if (st.cm.getDoc() !== st.docs[p]) st.cm.swapDoc(st.docs[p]);
    paintMode();
    renderStatus();
    loadMeta();
  }

  function paintMode() {
    const edit = st.mode === 'edit';
    $('ntEditor').style.display = edit ? '' : 'none';
    $('ntPreview').style.display = edit ? 'none' : '';
    $('ntModeBtn').innerHTML = icon(edit ? 'book-open' : 'pencil');
    $('ntModeBtn').title = t(edit ? 'nt_read' : 'nt_edit');
    if (edit) setTimeout(() => st.cm.refresh(), 0);
    else $('ntPreview').innerHTML = render(st.cm.getValue(), st.cur);
  }

  N.toggleMode = function () { st.mode = st.mode === 'edit' ? 'read' : 'edit'; persist(); if (st.cur && isMd(st.cur)) paintMode(); };

  function renderHead() {
    $('ntHead').style.visibility = st.cur ? '' : 'hidden';
    if (document.activeElement !== $('ntTitle')) $('ntTitle').value = st.cur ? (isMd(st.cur) ? title(st.cur) : base(st.cur)) : '';
    $('ntTitle').title = st.cur;
  }

  function renderTabs() {
    $('ntTabs').innerHTML = st.tabs.map((p) => `<div class="nt-tab${p === st.cur ? ' active' : ''}" data-path="${esc(p)}" title="${esc(p)}">
      <span>${esc(isMd(p) ? title(p) : base(p))}</span>${dirty(p) ? '<i class="nt-dot"></i>' : ''}<button type="button" class="nt-x" data-close="1">${icon('x', 'icon-xs')}</button></div>`).join('');
    $('ntTabs').onclick = (e) => {
      const tab = e.target.closest('[data-path]');
      if (!tab) return;
      if (e.target.closest('[data-close]')) closeTab(tab.dataset.path);
      else open(tab.dataset.path);
    };
    $('ntTabs').onauxclick = (e) => { const tab = e.target.closest('[data-path]'); if (tab && e.button === 1) closeTab(tab.dataset.path); };
  }

  async function closeTab(p) {
    await flush(p);
    const i = st.tabs.indexOf(p);
    st.tabs.splice(i, 1);
    delete st.docs[p]; delete st.savedText[p];
    if (st.cur === p) { st.cur = st.tabs[Math.min(i, st.tabs.length - 1)] || ''; show(st.cur); }
    persist(); renderTabs(); renderTree();
  }

  function onEdit() {
    const p = st.cur;
    if (!p) return;
    renderStatus();
    const tab = [...$('ntTabs').children].find((x) => x.dataset.path === p);
    if (tab && !tab.querySelector('.nt-dot')) renderTabs();
    clearTimeout(st.timers['s:' + p]);
    st.timers['s:' + p] = setTimeout(() => save(p), 1000); // autosave
  }

  async function save(p, force) {
    clearTimeout(st.timers['s:' + p]);
    if (!st.docs[p] || !dirty(p)) return;
    const text = st.docs[p].getValue();
    st.saving = true; renderStatus();
    try {
      const r = await api('PUT', 'note', null, { path: p, content: text, mode: 'overwrite', base: force ? '' : st.mtime[p] || '' });
      st.savedText[p] = text; st.mtime[p] = r.mtime || '';
    } catch (e) {
      if (!e.conflict) fail(e);
      else if (!st.asking) { // another app edited the file: the operator picks which version wins
        st.asking = true; st.saving = false; renderStatus();
        const pick = await showConfirm({ title: t('nt_conflict_title'), message: fill(t('nt_conflict'), { name: base(p) }), confirmText: t('nt_overwrite'), extraBtnText: t('nt_reload'), extraBtnValue: 'reload' });
        st.asking = false;
        if (pick === true) return save(p, true);
        if (pick === 'reload') { delete st.docs[p]; delete st.savedText[p]; renderTabs(); if (p === st.cur) show(p, { reload: true }); return; }
      }
    }
    st.saving = false;
    renderStatus(); renderTabs();
    if (p === st.cur) { clearTimeout(st.timers.meta); st.timers.meta = setTimeout(loadMeta, 800); }
  }
  const flush = (p) => (st.docs[p] && dirty(p) ? save(p) : Promise.resolve());
  const flushAll = () => Promise.all(Object.keys(st.docs).map(flush));
  N.saveAll = flushAll;

  function renderStatus() {
    const el = $('ntStatus');
    if (!st.cur || !st.docs[st.cur]) { el.innerHTML = ''; return; }
    const text = st.docs[st.cur].getValue();
    const words = (text.match(/\S+/g) || []).length;
    const state = st.saving ? t('nt_saving') : dirty(st.cur) ? t('nt_unsaved') : t('nt_saved');
    el.innerHTML = `<span>${esc(st.cur)}</span><span class="nt-sp"></span><span>${esc(fill(t('nt_words'), { n: words }))}</span><span>${esc(fill(t('nt_chars'), { n: text.length }))}</span><span>${esc(state)}</span>`;
  }

  /* ---------- right pane: backlinks, links, outline, tags ---------- */
  async function loadMeta() {
    const p = st.cur;
    if (!p || !isMd(p)) return;
    try {
      const m = await api('GET', 'meta', { path: p });
      if (p !== st.cur) return;
      st.meta = m;
      renderRight();
    } catch (e) { $('ntRight').innerHTML = `<div class="nt-muted nt-pad">${esc(e.message)}</div>`; }
  }

  function renderRight() {
    const m = st.meta || {};
    const sec = (key, ic, body, n) => `<section class="nt-pane"><h4>${icon(ic)} ${esc(t(key))}${n !== undefined ? ` <span class="nt-count">${n}</span>` : ''}</h4>${body || `<div class="nt-muted">${esc(t('nt_none'))}</div>`}</section>`;
    const back = (m.backlinks || []).map((b) => `<a class="nt-link" data-open="${esc(b.file)}">${esc(title(b.file))}<small>${esc(dirOf(b.file))}</small>${b.count > 1 ? `<span class="nt-count">${b.count}</span>` : ''}</a>`).join('');
    const links = (m.links || []).map((l) => {
      const r = resolve(l, st.cur);
      return `<a class="nt-link${r ? '' : ' nt-unresolved'}" data-open="${esc(r)}" data-create="${esc(r ? '' : l)}">${esc(title(l))}</a>`;
    }).join('');
    const outline = (m.outline || []).map((h) => `<a class="nt-link nt-h" style="--lvl:${h.level}" data-line="${h.line}" data-heading="${esc(h.heading)}">${esc(h.heading)}</a>`).join('');
    const tags = (m.tags || []).map((x) => `<a class="nt-tag" data-tag="${esc(x.tag)}">${esc(x.tag)}</a>`).join(' ');
    $('ntRight').innerHTML = sec('nt_backlinks', 'link', back, (m.backlinks || []).length) + sec('nt_links', 'external-link', links, (m.links || []).length)
      + sec('nt_outline', 'list', outline) + sec('nt_tags', 'hash', tags && `<div class="nt-tags">${tags}</div>`);
  }

  async function onRightClick(e) {
    const a = e.target.closest('a');
    if (!a) return;
    if (a.dataset.tag) return searchFor('tag:' + a.dataset.tag);
    if (a.dataset.line) return gotoLine(+a.dataset.line, a.dataset.heading);
    if (a.dataset.open) return open(a.dataset.open);
    if (a.dataset.create) { try { open(await createNote(a.dataset.create)); } catch (err) { fail(err); } }
  }

  function gotoLine(line, heading) {
    if (st.mode === 'edit') {
      st.cm.focus(); st.cm.setCursor({ line: Math.max(0, line - 1), ch: 0 });
      st.cm.scrollIntoView(null, 120);
    } else {
      const h = [...$('ntPreview').querySelectorAll('h1,h2,h3,h4,h5,h6')].find((x) => x.textContent.trim() === (heading || '').trim());
      if (h) h.scrollIntoView({ behavior: 'smooth', block: 'start' });
    }
  }

  /* ---------- search ---------- */
  function searchFor(q) { N.side('search'); $('ntSearchInput').value = q; runSearch(); }

  async function runSearch() {
    const q = $('ntSearchInput').value.trim();
    const box = $('ntSearchResults');
    if (!q) { box.innerHTML = ''; return; }
    box.innerHTML = `<div class="nt-muted nt-pad">${icon('loader-circle', 'icon-sm spin')}</div>`;
    try {
      const hits = await api('GET', 'search', { q });
      if ($('ntSearchInput').value.trim() !== q) return;
      box.innerHTML = hits.length ? hits.map((h) => `<div class="nt-hit"><a class="nt-hit-file" data-open="${esc(h.file)}">${esc(title(h.file))}<small>${esc(dirOf(h.file))}</small></a>`
        + (h.matches || []).slice(0, 6).map((m) => `<a class="nt-hit-line" data-open="${esc(h.file)}" data-line="${m.line}">${highlight(m.text, q)}</a>`).join('') + '</div>').join('')
        : `<div class="nt-muted nt-pad">${esc(t('nt_no_results'))}</div>`;
      box.onclick = async (e) => {
        const a = e.target.closest('[data-open]');
        if (!a) return;
        await open(a.dataset.open);
        if (a.dataset.line) { if (st.mode !== 'edit') N.toggleMode(); gotoLine(+a.dataset.line); }
      };
    } catch (e) { box.innerHTML = `<div class="nt-err">${esc(e.message)}</div>`; }
  }

  function highlight(text, q) {
    const words = q.replace(/\b(tag|path|file|line|section|block):\S*/g, '').match(/[^\s"]+/g) || [];
    let h = esc(text.length > 220 ? text.slice(0, 220) + '…' : text);
    words.forEach((w) => { const ew = esc(w).replace(/[.*+?^${}()|[\]\\]/g, '\\$&'); if (ew) h = h.replace(new RegExp(ew, 'gi'), (m) => `<mark>${m}</mark>`); });
    return h;
  }

  /* ---------- quick switcher ---------- */
  N.openSwitcher = function () {
    $('ntSwitcher').style.display = 'flex';
    $('ntSwitcherInput').value = '';
    renderSwitcher();
    $('ntSwitcherInput').focus();
  };
  N.closeSwitcher = function () { $('ntSwitcher').style.display = 'none'; };

  function fuzzy(q, s) {
    let i = 0, score = 0, last = -1;
    for (let j = 0; j < s.length && i < q.length; j++) if (s[j] === q[i]) { score += j === last + 1 ? 2 : 1; last = j; i++; }
    return i === q.length ? score - s.length / 100 : -1;
  }

  function renderSwitcher() {
    const q = $('ntSwitcherInput').value.trim();
    const ql = q.toLowerCase();
    const list = (ql ? st.files.map((f) => [f, fuzzy(ql, f.toLowerCase())]).filter((x) => x[1] >= 0).sort((a, b) => b[1] - a[1]).map((x) => x[0])
      : st.tabs.slice().reverse().concat(st.files.filter((f) => !st.tabs.includes(f)))).slice(0, 50);
    st.swList = list; st.swSel = 0;
    const exact = list.some((f) => title(f).toLowerCase() === ql);
    st.swCreate = q && !exact ? q : '';
    $('ntSwitcherList').innerHTML = list.map((f, i) => `<div class="nt-sw-item${i === 0 ? ' sel' : ''}" data-i="${i}">${esc(isMd(f) ? title(f) : base(f))}<small>${esc(dirOf(f))}</small></div>`).join('')
      + (st.swCreate ? `<div class="nt-sw-item nt-sw-create${list.length ? '' : ' sel'}" data-i="-1">${icon('plus')} ${esc(fill(t('nt_switcher_create'), { name: q }))}</div>` : '');
    $('ntSwitcherList').onclick = (e) => { const it = e.target.closest('[data-i]'); if (it) pickSwitcher(+it.dataset.i); };
    if (!list.length) st.swSel = -1;
  }

  function onSwitcherKey(e) {
    const items = [...$('ntSwitcherList').children];
    if (e.key === 'Escape') return N.closeSwitcher();
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault();
      let idx = items.findIndex((x) => x.classList.contains('sel'));
      idx = Math.max(0, Math.min(items.length - 1, idx + (e.key === 'ArrowDown' ? 1 : -1)));
      items.forEach((x, i) => x.classList.toggle('sel', i === idx));
      if (items[idx]) { items[idx].scrollIntoView({ block: 'nearest' }); st.swSel = +items[idx].dataset.i; }
    }
    if (e.key === 'Enter') { e.preventDefault(); pickSwitcher(e.shiftKey && st.swCreate ? -1 : st.swSel); }
  }

  async function pickSwitcher(i) {
    N.closeSwitcher();
    if (i >= 0 && st.swList[i]) return open(st.swList[i]);
    if (st.swCreate) { try { open(await createNote(st.swCreate)); } catch (e) { fail(e); } }
  }

  /* ---------- reading view: Markdown with wikilinks, embeds, tags and properties ---------- */
  function safeUrl(u) { return /^(https?:|mailto:|#|\/api\/notes\/raw)/i.test(u) ? u : ''; }

  function embed(target) {
    const [name, size] = target.split('|');
    const p = resolve(name, st.cur);
    if (p && /\.(png|jpe?g|gif|webp|svg|bmp|avif)$/i.test(p)) {
      const w = /^\d+/.test(size || '') ? ` width="${parseInt(size, 10)}"` : '';
      return `<img src="${esc(rawUrl(p))}" alt="${esc(name)}"${w}>`;
    }
    return `<a class="nt-wl nt-embed${p ? '' : ' nt-unresolved'}" data-wl="${esc(name)}">${icon('file-text', 'icon-xs')} ${esc(name)}</a>`;
  }

  // inline renders one line of already-raw text. Code spans are cut out first so nothing inside them is parsed.
  function inline(raw) {
    const keep = [];
    const stash = (h) => '\u0000' + (keep.push(h) - 1) + '\u0000';
    let s = raw.replace(/`([^`]+)`/g, (_, c) => stash(`<code>${esc(c)}</code>`));
    s = s.replace(/!\[\[([^\]]+)\]\]/g, (_, x) => stash(embed(x)));
    s = s.replace(/\[\[([^\]]+)\]\]/g, (_, x) => {
      const [target, alias] = x.split('|');
      const ok = resolve(target, st.cur);
      return stash(`<a class="nt-wl${ok ? '' : ' nt-unresolved'}" data-wl="${esc(target)}">${esc(alias || target)}</a>`);
    });
    s = s.replace(/!\[([^\]]*)\]\(([^)\s]+)\)/g, (_, alt, u) => {
      const local = !/^[a-z]+:/i.test(u) && resolve(decodeURI(u), st.cur);
      const src = local ? rawUrl(local) : safeUrl(u);
      return stash(src ? `<img src="${esc(src)}" alt="${esc(alt)}">` : esc(alt));
    });
    s = s.replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, (_, txt, u) => {
      if (!/^[a-z]+:/i.test(u) && !u.startsWith('#')) return stash(`<a class="nt-wl" data-wl="${esc(decodeURI(u))}">${esc(txt)}</a>`);
      const href = safeUrl(u);
      return stash(href ? `<a href="${esc(href)}" target="_blank" rel="noopener noreferrer">${esc(txt)}</a>` : esc(txt));
    });
    s = s.replace(/\bhttps?:\/\/[^\s<>()]+/g, (u) => stash(`<a href="${esc(u)}" target="_blank" rel="noopener noreferrer">${esc(u)}</a>`));
    s = s.replace(/(^|\s)#([\p{L}\p{N}_\-/]*[\p{L}_\-/][\p{L}\p{N}_\-/]*)/gu, (_, pre, tag) => pre + stash(`<a class="nt-tag" data-tag="#${esc(tag)}">#${esc(tag)}</a>`));
    s = esc(s)
      .replace(/\*\*([^*]+)\*\*|__([^_]+)__/g, (_, a, b) => `<strong>${a || b}</strong>`)
      .replace(/(^|[^*\w])\*([^*\s][^*]*)\*/g, '$1<em>$2</em>')
      .replace(/(^|[^_\w])_([^_\s][^_]*)_(?!\w)/g, '$1<em>$2</em>')
      .replace(/~~([^~]+)~~/g, '<del>$1</del>')
      .replace(/==([^=]+)==/g, '<mark>$1</mark>');
    return s.replace(/\u0000(\d+)\u0000/g, (_, i) => keep[+i]);
  }

  function table(rows) {
    const cells = (r) => r.trim().replace(/^\||\|$/g, '').split('|').map((c) => inline(c.trim()));
    const head = cells(rows[0]);
    return `<table><thead><tr>${head.map((c) => `<th>${c}</th>`).join('')}</tr></thead><tbody>${rows.slice(2).map((r) => `<tr>${cells(r).map((c) => `<td>${c}</td>`).join('')}</tr>`).join('')}</tbody></table>`;
  }

  // Property value: `[a, b]` lists become chips, and tags become clickable tag pills.
  function propVal(key, v) {
    const m = /^\[(.*)\]$/.exec(v);
    if (!m) return inline(v);
    const items = m[1].split(',').map((x) => x.trim().replace(/^["']|["']$/g, '')).filter(Boolean);
    return /^tags?$/i.test(key)
      ? items.map((x) => { const tg = '#' + x.replace(/^#/, ''); return `<a class="nt-tag" data-tag="${esc(tg)}">${esc(tg.slice(1))}</a>`; }).join(' ')
      : items.map((x) => `<span class="nt-chip">${inline(x)}</span>`).join(' ');
  }

  function render(src, path, nested) {
    let text = String(src || '').replace(/\r\n/g, '\n');
    const out = [];
    if (!nested) {
      const fm = /^---\n([\s\S]*?)\n---(\n|$)/.exec(text);
      if (fm) {
        text = text.slice(fm[0].length);
        out.push(`<div class="nt-props">${fm[1].split('\n').filter((l) => l.trim()).map((l) => {
          const i = l.indexOf(':');
          return i > 0 && !/^\s/.test(l) ? `<div><span>${esc(l.slice(0, i))}</span><span>${propVal(l.slice(0, i).trim(), l.slice(i + 1).trim())}</span></div>` : `<div><span></span><span>${inline(l.trim().replace(/^- /, ''))}</span></div>`;
        }).join('')}</div>`);
      }
      out.push(`<h1 class="nt-inline-title">${esc(title(path || ''))}</h1>`);
    }
    const lines = text.split('\n');
    let para = [], list = [];
    const flushPara = () => { if (para.length) { out.push(`<p>${para.map(inline).join('<br>')}</p>`); para = []; } };
    const flushList = () => {
      if (!list.length) return;
      const minIndent = Math.min(...list.map((l) => l.indent));
      out.push('<ul class="nt-list">' + list.map((l) => {
        const lvl = Math.round((l.indent - minIndent) / 2);
        const task = /^\[( |x|X|\/|-)\]\s(.*)$/.exec(l.body);
        const body = task ? `<input type="checkbox" ${nested ? 'disabled' : `data-line="${l.line}"`} ${task[1] !== ' ' ? 'checked' : ''}> <span class="${task[1] !== ' ' ? 'nt-done' : ''}">${inline(task[2])}</span>` : inline(l.body);
        return `<li class="${l.ordered ? 'nt-ol' : ''}${task ? ' nt-task' : ''}" style="--lvl:${lvl}"${l.ordered ? ` data-n="${esc(l.ordered)}"` : ''}>${body}</li>`;
      }).join('') + '</ul>');
      list = [];
    };
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];
      const fence = /^(\s*)(```|~~~)\s*([\w+-]*)/.exec(line);
      if (fence) {
        flushPara(); flushList();
        const body = [];
        while (++i < lines.length && !lines[i].trim().startsWith(fence[2])) body.push(lines[i]);
        out.push(`<pre class="nt-code"${fence[3] ? ` data-lang="${esc(fence[3])}"` : ''}><code>${esc(body.join('\n'))}</code></pre>`);
        continue;
      }
      if (/^\s*\|/.test(line) && /^\s*\|?[\s:|-]+\|[\s:|-]*$/.test(lines[i + 1] || '')) {
        flushPara(); flushList();
        const rows = [line];
        while (i + 1 < lines.length && /^\s*\|/.test(lines[i + 1])) rows.push(lines[++i]);
        out.push(table(rows));
        continue;
      }
      if (/^\s*>/.test(line)) {
        flushPara(); flushList();
        const q = [];
        while (i < lines.length && /^\s*>/.test(lines[i])) q.push(lines[i++].replace(/^\s*>\s?/, ''));
        i--;
        const co = /^\[!(\w+)\]([+-]?)\s*(.*)$/.exec(q[0] || '');
        if (co) {
          out.push(`<div class="nt-callout" data-type="${esc(co[1].toLowerCase())}"><div class="nt-callout-title">${esc(co[3] || co[1].charAt(0).toUpperCase() + co[1].slice(1))}</div>${render(q.slice(1).join('\n'), path, true)}</div>`);
        } else out.push(`<blockquote>${render(q.join('\n'), path, true)}</blockquote>`);
        continue;
      }
      const h = /^(#{1,6})\s+(.*?)\s*#*$/.exec(line);
      if (h) { flushPara(); flushList(); out.push(`<h${h[1].length}>${inline(h[2])}</h${h[1].length}>`); continue; }
      if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(line)) { flushPara(); flushList(); out.push('<hr>'); continue; }
      const li = /^(\s*)([-*+]|(\d+)[.)])\s+(.*)$/.exec(line);
      if (li) { flushPara(); list.push({ indent: li[1].replace(/\t/g, '  ').length, ordered: li[3] || '', body: li[4], line: i }); continue; }
      if (list.length && /^\s+\S/.test(line)) { list[list.length - 1].body += ' ' + line.trim(); continue; }
      if (/^\$\$/.test(line.trim())) { flushPara(); flushList(); const m = [line]; while (++i < lines.length && !/\$\$\s*$/.test(lines[i])) m.push(lines[i]); m.push(lines[i] || ''); out.push(`<pre class="nt-math">${esc(m.join('\n'))}</pre>`); continue; }
      if (!line.trim()) { flushPara(); flushList(); continue; }
      flushList();
      para.push(line.replace(/^\s+/, ''));
    }
    flushPara(); flushList();
    return out.join('');
  }

  async function onPreviewClick(e) {
    const cb = e.target.closest('input[type="checkbox"][data-line]');
    if (cb) { // toggling a task edits the source line
      const ln = fmOffset() + (+cb.dataset.line);
      const doc = st.docs[st.cur], text = doc.getLine(ln);
      if (text !== undefined) {
        const nt = text.replace(/\[( |x|X|\/|-)\]/, cb.checked ? '[x]' : '[ ]');
        doc.replaceRange(nt, { line: ln, ch: 0 }, { line: ln, ch: text.length });
        paintMode();
      }
      return;
    }
    const a = e.target.closest('a');
    if (!a) return;
    if (a.dataset.tag) { e.preventDefault(); return searchFor('tag:' + a.dataset.tag); }
    if (a.dataset.wl !== undefined) {
      e.preventDefault();
      const target = a.dataset.wl;
      const p = resolve(target, st.cur);
      if (p) {
        await open(p);
        const anchor = target.split('#')[1];
        if (anchor) gotoLine(0, anchor);
      } else {
        try { open(await createNote(target.split('#')[0])); } catch (err) { fail(err); }
      }
    }
  }

  // fmOffset is the number of source lines the reading view dropped as frontmatter.
  function fmOffset() {
    const fm = /^---\n([\s\S]*?)\n---(\n|$)/.exec(st.cm.getValue().replace(/\r\n/g, '\n'));
    return fm ? fm[0].split('\n').length - (fm[2] ? 1 : 0) : 0;
  }

  N.ask = function () {
    if (!st.cur || !window.AG) return;
    flush(st.cur).then(() => AG.ask(fill(t('nt_ask_prompt'), { path: st.cur, vault: st.vault })));
  };

  /* ---------- keyboard ---------- */
  function onKey(e) {
    const sec = $('sectionNotes');
    if (!sec || sec.style.display === 'none') return;
    const mod = e.ctrlKey || e.metaKey;
    if (!mod) return;
    const k = e.key.toLowerCase();
    if (k === 'o' && !e.shiftKey) { e.preventDefault(); N.openSwitcher(); }
    else if (k === 'n' && !e.shiftKey) { e.preventDefault(); N.newNote(); }
    else if (k === 'e' && !e.shiftKey) { e.preventDefault(); N.toggleMode(); }
    else if (k === 's' && !e.shiftKey) { e.preventDefault(); if (st.cur) save(st.cur); }
    else if (k === 'f' && e.shiftKey) { e.preventDefault(); N.side('search'); }
  }

  window.addEventListener('beforeunload', (e) => {
    if (Object.keys(st.docs).some(dirty)) { N.saveAll(); e.preventDefault(); e.returnValue = ''; }
  });

  N._render = render; // exposed for the UI test
})();
