/* Repositories: Remote Forge UI (Issues & Pull Requests for GitHub, GitLab, Gitea). */
(function () {
  'use strict';
  const R = window.Repos;
  const F = { id: 0, repo: null, tab: 'issues', state: 'open', q: '', forge: '', mode: 'list', num: 0, provider: '', items: [], detail: null, loading: false };

  function stateBadge(st, draft) {
    if (st === 'merged') return `<span class="badge badge-info">${R.esc(R.tx('rp_fg_merged'))}</span>`;
    if (st === 'closed') return `<span class="badge badge-warning">${R.esc(R.tx('rp_fg_closed'))}</span>`;
    return `<span class="badge badge-healthy">${R.esc(R.tx('rp_fg_open'))}</span>` + (draft ? `<span class="badge">${R.esc(R.tx('rp_fg_draft'))}</span>` : '');
  }

  function tokenNotice() {
    if (F.repo && F.repo.auth === 'token' && F.repo.token_set) return '';
    return `<div class="dk-hint" style="margin-bottom:10px;">${R.esc(R.tx('rp_fg_no_token'))}</div>`;
  }

  function tabsHTML() {
    const forgeSel = `<select id="rpFgProvider" class="form-input" style="width:auto;height:28px;margin-left:auto;font-size:var(--fs-xs);" onchange="Repos.fgForge(this.value)" title="Forge provider">
      <option value=""${F.forge === '' ? ' selected' : ''}>Auto${F.provider ? ' (' + R.esc(F.provider) + ')' : ''}</option>
      <option value="github"${F.forge === 'github' ? ' selected' : ''}>GitHub</option>
      <option value="gitlab"${F.forge === 'gitlab' ? ' selected' : ''}>GitLab</option>
      <option value="gitea"${F.forge === 'gitea' ? ' selected' : ''}>Gitea</option>
    </select>`;
    return `<div class="rp-fg-tabs">
      <button type="button" class="rp-fg-tab${F.tab === 'issues' ? ' active' : ''}" onclick="Repos.fgTab('issues')">${svgIcon('circle-dot', 'icon-xs')} ${R.esc(R.tx('rp_issues'))}</button>
      <button type="button" class="rp-fg-tab${F.tab === 'pulls' ? ' active' : ''}" onclick="Repos.fgTab('pulls')">${svgIcon('git-compare', 'icon-xs')} ${R.esc(R.tx('rp_pulls'))}</button>
      ${forgeSel}
    </div>`;
  }

  function listHTML() {
    const isIssues = F.tab === 'issues';
    const states = ['open', 'closed', 'all'].map(st =>
      `<button type="button" class="btn btn-sm${F.state === st ? ' btn-primary' : ''}" onclick="Repos.fgState('${st}')">${R.esc(R.tx('rp_fg_' + st))}</button>`
    ).join('');
    const search = isIssues
      ? `<input type="text" id="rpFgQ" class="form-input" style="width:200px;height:30px;" value="${R.esc(F.q)}" placeholder="${R.esc(R.tx('rp_fg_search_ph'))}" onkeydown="if(event.key==='Enter'){event.preventDefault();Repos.fgSearch();}" />`
      : '';
    const newBtn = `<button type="button" class="btn btn-sm btn-primary" onclick="Repos.fgNew()">${svgIcon('plus', 'icon-xs')} ${R.esc(R.tx(isIssues ? 'rp_fg_new_issue' : 'rp_fg_new_pr'))}</button>`;

    let rows = '';
    if (F.loading) {
      rows = `<div style="padding:20px;">${SP.loading(R.tx('rp_loading'))}</div>`;
    } else if (!F.items.length) {
      rows = `<div style="padding:24px;text-align:center;color:var(--text-muted);font-size:var(--fs-sm);">${R.esc(R.tx(isIssues ? 'rp_fg_no_issues' : 'rp_fg_no_prs'))}</div>`;
    } else {
      rows = `<div class="rp-fg-list">${F.items.map(it => {
        const labels = (it.labels || []).map(l => `<span class="badge">${R.esc(l)}</span>`).join('');
        const branch = !isIssues && it.head_branch ? `<span class="mono">${R.esc(it.head_branch)} → ${R.esc(it.base_branch)}</span>` : '';
        const when = it.updated_at ? formatRelativeTime(it.updated_at).relative : '';
        return `<button type="button" class="rp-fg-item" onclick="Repos.fgOpen(${Number(it.number)})">
          <div style="min-width:0;flex:1;">
            <div class="rp-fg-item-title"><span class="mono" style="color:var(--text-muted);">#${Number(it.number)}</span>${R.esc(it.title)}${labels}</div>
            <div class="rp-fg-item-meta">${stateBadge(it.state, it.draft)}${it.author ? `<span>@${R.esc(it.author)}</span>` : ''}${branch}${when ? `<span>${R.esc(when)}</span>` : ''}</div>
          </div>
          <span class="rp-meta">${Number(it.comments_count || 0)} ${svgIcon('corner-up-left', 'icon-xs')}</span>
        </button>`;
      }).join('')}</div>`;
    }

    return tabsHTML() + tokenNotice() +
      `<div class="rp-fg-toolbar"><div class="rp-fg-filters">${states}${search}</div><div style="display:flex;gap:6px;">
        <button type="button" class="btn btn-sm" onclick="Repos.fgReload()" title="${R.esc(R.tx('rp_ed_refresh'))}">${svgIcon('refresh-cw', 'icon-xs')}</button>${newBtn}
      </div></div>` + rows;
  }

  function createHTML() {
    const isIssues = F.tab === 'issues';
    const baseBranch = (F.repo && F.repo.status && F.repo.status.branch) || 'main';
    const fields = isIssues
      ? R.field(R.tx('rp_fg_title'), R.input('rpFgTitle', '', 'autocomplete="off"'), '', true) +
        R.field(R.tx('rp_fg_body'), `<textarea id="rpFgBody" class="form-input" rows="5" style="width:100%;box-sizing:border-box;"></textarea>`, '', true) +
        R.field(R.tx('rp_fg_labels'), R.input('rpFgLabels', '', 'placeholder="bug, infra"'), '', true)
      : R.field(R.tx('rp_fg_title'), R.input('rpFgTitle', '', 'autocomplete="off"'), '', true) +
        `<div class="dk-grid">${R.field(R.tx('rp_fg_head'), R.input('rpFgHead', baseBranch, 'autocomplete="off"'))}${R.field(R.tx('rp_fg_base'), R.input('rpFgBase', 'main', 'autocomplete="off"'))}</div>` +
        R.field(R.tx('rp_fg_body'), `<textarea id="rpFgBody" class="form-input" rows="5" style="width:100%;box-sizing:border-box;"></textarea>`, '', true) +
        `<label class="rp-chk" style="margin-top:4px;"><input type="checkbox" id="rpFgDraft" /><span>${R.esc(R.tx('rp_fg_draft'))}</span></label>`;

    return tabsHTML() + tokenNotice() +
      `<div style="margin-bottom:10px;"><button type="button" class="btn btn-sm" onclick="Repos.fgBack()">${svgIcon('chevron-left', 'icon-xs')} ${R.esc(R.tx('rp_fg_back'))}</button></div>` +
      fields +
      `<div style="margin-top:12px;display:flex;justify-content:flex-end;gap:8px;">
        <button type="button" class="btn btn-sm" onclick="Repos.fgBack()">${R.esc(t('cancel', 'Cancel'))}</button>
        <button type="button" id="rpFgCreateBtn" class="btn btn-sm btn-primary" onclick="Repos.fgDoCreate(this)">${R.esc(R.tx('rp_fg_create'))}</button>
      </div>`;
  }

  function detailHTML() {
    if (F.loading || !F.detail) return tabsHTML() + `<div style="padding:20px;">${SP.loading(R.tx('rp_loading'))}</div>`;
    const isIssues = F.tab === 'issues';
    const item = isIssues ? F.detail.issue : F.detail.pull_request;
    const comments = F.detail.comments || [];
    const files = F.detail.files || [];
    if (!item) return tabsHTML();

    const extLink = item.url ? `<a class="btn btn-sm" href="${R.esc(item.url)}" target="_blank" rel="noopener noreferrer">${svgIcon('external-link', 'icon-xs')} ${R.esc(R.tx('rp_fg_external'))}</a>` : '';
    const toggleBtn = item.state === 'open'
      ? `<button type="button" class="btn btn-sm" onclick="Repos.fgSetState('closed', this)">${svgIcon('circle-x', 'icon-xs')} ${R.esc(R.tx('rp_fg_close'))}</button>`
      : (item.state === 'closed' ? `<button type="button" class="btn btn-sm" onclick="Repos.fgSetState('open', this)">${svgIcon('circle-dot', 'icon-xs')} ${R.esc(R.tx('rp_fg_reopen'))}</button>` : '');

    let prControls = '';
    if (!isIssues && item.state === 'open') {
      prControls = `<div class="rp-fg-actions-bar">
        <select id="rpFgReviewEv" class="form-input" style="width:auto;height:30px;">
          <option value="APPROVE">Approve</option>
          <option value="COMMENT">Comment</option>
          <option value="REQUEST_CHANGES">Request changes</option>
        </select>
        <input type="text" id="rpFgReviewBody" class="form-input" style="flex:1;min-width:140px;height:30px;" placeholder="${R.esc(R.tx('rp_fg_comment_ph'))}" />
        <button type="button" class="btn btn-sm" onclick="Repos.fgReview(this)">${R.esc(R.tx('rp_fg_review'))}</button>
        <span style="width:1px;height:20px;background:var(--border);"></span>
        <select id="rpFgMergeMethod" class="form-input" style="width:auto;height:30px;">
          <option value="merge">Merge</option>
          <option value="squash">Squash</option>
          <option value="rebase">Rebase</option>
        </select>
        <button type="button" class="btn btn-sm btn-primary" onclick="Repos.fgMerge(this)">${svgIcon('check', 'icon-xs')} ${R.esc(R.tx('rp_fg_merge'))}</button>
      </div>`;
    }

    const filesHTML = !isIssues && files.length
      ? `<div class="rp-fg-section"><div class="rp-fg-section-title">${R.esc(R.tx('rp_fg_files', { n: files.length }))}</div>` +
        files.map(f => `<div class="rp-fg-diff">
          <div class="rp-fg-diff-head"><span>${R.esc(f.filename)} <span class="badge">${R.esc(f.status)}</span></span><span>+${Number(f.additions || 0)} / -${Number(f.deletions || 0)}</span></div>
          ${f.patch ? `<pre class="rp-fg-diff-patch">${R.esc(f.patch)}</pre>` : ''}
        </div>`).join('') + `</div>`
      : '';

    const commentsHTML = `<div class="rp-fg-section">
      <div class="rp-fg-section-title">${R.esc(R.tx('rp_fg_comments', { n: comments.length }))}</div>
      ${comments.map(c => `<div class="rp-fg-comment">
        <div class="rp-fg-comment-head"><b>@${R.esc(c.author || 'user')}</b><span>${c.created_at ? R.esc(formatRelativeTime(c.created_at).relative) : ''}</span></div>
        <div class="rp-fg-comment-body">${R.esc(c.body || '')}</div>
      </div>`).join('')}
      <div style="display:flex;gap:8px;margin-top:8px;">
        <textarea id="rpFgComment" class="form-input" rows="2" style="flex:1;" placeholder="${R.esc(R.tx('rp_fg_comment_ph'))}"></textarea>
        <button type="button" class="btn btn-sm btn-primary" style="align-self:flex-end;" onclick="Repos.fgComment(this)">${svgIcon('send', 'icon-xs')} ${R.esc(R.tx('rp_fg_comment_send'))}</button>
      </div>
    </div>`;

    return tabsHTML() + tokenNotice() +
      `<div class="rp-fg-detail-head">
        <div style="display:flex;align-items:center;gap:8px;flex-wrap:wrap;">
          <button type="button" class="btn btn-sm" onclick="Repos.fgBack()">${svgIcon('chevron-left', 'icon-xs')} ${R.esc(R.tx('rp_fg_back'))}</button>
          <h3 class="rp-fg-detail-title">#${Number(item.number)} ${R.esc(item.title)}</h3>
          ${stateBadge(item.state, item.draft)}
        </div>
        <div style="display:flex;gap:6px;">${toggleBtn}${extLink}</div>
      </div>` +
      (!isIssues && item.head_branch ? `<div class="rp-meta" style="margin-bottom:8px;">${R.esc(item.head_branch)} → ${R.esc(item.base_branch)} · @${R.esc(item.author || '')}</div>` : `<div class="rp-meta" style="margin-bottom:8px;">@${R.esc(item.author || '')}</div>`) +
      (item.body ? `<div class="rp-fg-body-box">${R.esc(item.body)}</div>` : '') +
      prControls + filesHTML + commentsHTML;
  }

  function render() {
    const body = R.el('repoDlgBody');
    if (!body) return;
    if (F.mode === 'create') body.innerHTML = createHTML();
    else if (F.mode === 'detail') body.innerHTML = detailHTML();
    else body.innerHTML = listHTML();
  }

  function forgeParam() {
    return F.forge ? '&forge=' + encodeURIComponent(F.forge) : '';
  }

  async function loadList() {
    F.loading = true;
    R.dlgErr('');
    render();
    const sub = F.tab === 'issues'
      ? `/issues?state=${encodeURIComponent(F.state)}&q=${encodeURIComponent(F.q)}${forgeParam()}`
      : `/pulls?state=${encodeURIComponent(F.state)}${forgeParam()}`;
    const r = await R.api('GET', `/api/repos/${F.id}${sub}`);
    F.loading = false;
    if (!r.ok) { F.items = []; render(); R.dlgErr(r.data.error || 'Error'); return; }
    F.provider = r.data.provider || '';
    F.items = (F.tab === 'issues' ? r.data.issues : r.data.pull_requests) || [];
    render();
  }

  async function loadDetail(num) {
    F.mode = 'detail';
    F.num = num;
    F.loading = true;
    F.detail = null;
    R.dlgErr('');
    render();
    const fq = F.forge ? '?forge=' + encodeURIComponent(F.forge) : '';
    const sub = (F.tab === 'issues' ? `/issues/${num}` : `/pulls/${num}`) + fq;
    const r = await R.api('GET', `/api/repos/${F.id}${sub}`);
    F.loading = false;
    if (!r.ok) { render(); R.dlgErr(r.data.error || 'Error'); return; }
    F.provider = r.data.provider || F.provider;
    F.detail = r.data;
    render();
  }

  async function openForge(id, tab) {
    const repo = R.state.list.find(x => x.id === id);
    if (!repo) return;
    F.id = id;
    F.repo = repo;
    F.tab = tab === 'pulls' ? 'pulls' : 'issues';
    F.state = 'open';
    F.q = '';
    F.forge = '';
    F.provider = '';
    F.mode = 'list';
    F.items = [];
    F.detail = null;
    R.dlg((F.tab === 'issues' ? R.tx('rp_issues') : R.tx('rp_pulls')) + ' — ' + repo.name, '', R.foot(''), 860);
    await loadList();
  }

  async function fgDoCreate(btn) {
    const title = R.val('rpFgTitle').trim();
    const body = R.val('rpFgBody');
    if (!title) { R.dlgErr(R.tx('rp_fg_title') + ' is required'); return; }
    const fq = F.forge ? '?forge=' + encodeURIComponent(F.forge) : '';
    const restore = SP.busy(btn, R.tx('rp_fg_creating'));
    let r;
    try {
      if (F.tab === 'issues') {
        const labels = R.val('rpFgLabels').split(',').map(s => s.trim()).filter(Boolean);
        r = await R.api('POST', `/api/repos/${F.id}/issues${fq}`, { title, body, labels });
      } else {
        const head = R.val('rpFgHead').trim();
        const base = R.val('rpFgBase').trim();
        const draft = !!(R.el('rpFgDraft') && R.el('rpFgDraft').checked);
        r = await R.api('POST', `/api/repos/${F.id}/pulls${fq}`, { title, body, head, base, draft });
      }
    } finally { restore(); }
    if (!r.ok) { R.dlgErr(r.data.error || 'Error'); return; }
    const created = F.tab === 'issues' ? r.data.issue : r.data.pull_request;
    showToast(R.tx(F.tab === 'issues' ? 'rp_fg_issue_created' : 'rp_fg_pr_created', { n: created.number }), 'success');
    await loadDetail(created.number);
  }

  async function fgComment(btn) {
    const body = R.val('rpFgComment').trim();
    if (!body) return;
    const fq = F.forge ? '?forge=' + encodeURIComponent(F.forge) : '';
    const restore = SP.busy(btn, '…');
    let r;
    try {
      const sub = F.tab === 'issues' ? `/issues/${F.num}/comments` : `/pulls/${F.num}/comments`;
      r = await R.api('POST', `/api/repos/${F.id}${sub}${fq}`, { body });
    } finally { restore(); }
    if (!r.ok) { R.dlgErr(r.data.error || 'Error'); return; }
    await loadDetail(F.num);
  }

  async function fgSetState(state, btn) {
    const fq = F.forge ? '?forge=' + encodeURIComponent(F.forge) : '';
    const restore = SP.busy(btn, '…');
    let r;
    try {
      const sub = F.tab === 'issues' ? `/issues/${F.num}` : `/pulls/${F.num}`;
      r = await R.api('PATCH', `/api/repos/${F.id}${sub}${fq}`, { state });
    } finally { restore(); }
    if (!r.ok) { R.dlgErr(r.data.error || 'Error'); return; }
    await loadDetail(F.num);
  }

  async function fgReview(btn) {
    const fq = F.forge ? '?forge=' + encodeURIComponent(F.forge) : '';
    const event = R.val('rpFgReviewEv');
    const body = R.val('rpFgReviewBody').trim();
    const restore = SP.busy(btn, '…');
    let r;
    try {
      r = await R.api('POST', `/api/repos/${F.id}/pulls/${F.num}/review${fq}`, { event, body });
    } finally { restore(); }
    if (!r.ok) { R.dlgErr(r.data.error || 'Error'); return; }
    showToast(R.tx('rp_fg_review_ok'), 'success');
    await loadDetail(F.num);
  }

  async function fgMerge(btn) {
    const fq = F.forge ? '?forge=' + encodeURIComponent(F.forge) : '';
    const method = R.val('rpFgMergeMethod') || 'merge';
    const base = (F.detail && F.detail.pull_request && F.detail.pull_request.base_branch) || 'main';
    if (!(await showConfirm({ title: R.tx('rp_fg_merge'), message: R.tx('rp_fg_merge_confirm', { n: F.num, base, method }), confirmText: R.tx('rp_fg_merge') }))) return;
    const restore = SP.busy(btn, '…');
    let r;
    try {
      r = await R.api('POST', `/api/repos/${F.id}/pulls/${F.num}/merge${fq}`, { method });
    } finally { restore(); }
    if (!r.ok) { R.dlgErr(r.data.error || 'Error'); return; }
    showToast(R.tx('rp_fg_merged_ok', { n: F.num }), 'success');
    await loadDetail(F.num);
  }

  Object.assign(R, {
    openForge,
    fgTab: (tab) => { F.tab = tab; F.mode = 'list'; F.detail = null; R.el('repoDlgTitle').textContent = (tab === 'issues' ? R.tx('rp_issues') : R.tx('rp_pulls')) + ' — ' + F.repo.name; loadList(); },
    fgForge: (v) => { F.forge = v || ''; if (F.mode === 'detail') loadDetail(F.num); else loadList(); },
    fgState: (st) => { F.state = st; loadList(); },
    fgSearch: () => { F.q = R.val('rpFgQ').trim(); loadList(); },
    fgReload: () => loadList(),
    fgNew: () => { F.mode = 'create'; R.dlgErr(''); render(); },
    fgBack: () => { F.mode = 'list'; loadList(); },
    fgOpen: (num) => loadDetail(num),
    fgDoCreate, fgComment, fgSetState, fgReview, fgMerge,
  });
})();
