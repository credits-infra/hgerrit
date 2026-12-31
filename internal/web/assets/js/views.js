// Home table, search filters, detail header, votes matrix, threads, and override dialog.

import {
  apiBase,
  clearStatusBanner,
  escapeHTML,
  fetchJSON,
  formatRelTime,
  formatSignedScore,
  scoreTagClass,
  showAppError,
  stateTagClass,
  writeHeaders
} from './api.js';
import { renderMarkdownElement } from './markdown.js';
import { state } from './state.js';

// Client-side search filter supporting status:, repo:, is:open, is:closed, actor:, and fuzzy text.
export function matchesSearch(item, queryStr) {
  const q = (queryStr || '').trim();
  if (!q) return true;
  const tokens = q.split(/\s+/);
  const stateLower = (item.state || '').toLowerCase();
  const repoLower = (item.repo_name || '').toLowerCase();
  const titleLower = (item.title || '').toLowerCase();
  const idLower = (item.change_id || '').toLowerCase();
  const actors = (item.actors || []).map((a) => a.toLowerCase());

  for (const rawTok of tokens) {
    const tok = rawTok.toLowerCase();
    if (tok.startsWith('status:')) {
      const want = tok.slice(7);
      if (!stateLower.includes(want)) return false;
    } else if (tok.startsWith('repo:')) {
      const want = tok.slice(5);
      if (!repoLower.includes(want)) return false;
    } else if (tok.startsWith('actor:')) {
      const want = tok.slice(6);
      if (!actors.some((a) => a.includes(want))) return false;
    } else if (tok === 'is:open') {
      if (stateLower === 'lgtm' || stateLower === 'closed') return false;
    } else if (tok === 'is:closed') {
      if (stateLower !== 'lgtm' && stateLower !== 'closed') return false;
    } else {
      if (!titleLower.includes(tok) && !idLower.includes(tok) && !repoLower.includes(tok)) {
        return false;
      }
    }
  }
  return true;
}

function renderVerifiedBadge(score) {
  if (score > 0) return '<span class="tag tag-success">+1</span>';
  if (score < 0) return '<span class="tag tag-error">-1</span>';
  return '<span class="tag">-</span>';
}

function renderCRBadge(summary) {
  if (!summary) return '<span class="tag">-</span>';
  const crNum = Number.parseInt(summary, 10);
  return `<span class="${scoreTagClass(Number.isNaN(crNum) ? 0 : crNum)}">${escapeHTML(summary)}</span>`;
}

export function renderChangesTable() {
  const tbody = document.getElementById('changes-body');
  const filtered = state.aggregatedChanges.filter((c) => matchesSearch(c, state.searchQuery));
  document.getElementById('changes-count').textContent = String(filtered.length);

  if (filtered.length === 0) {
    tbody.innerHTML = '<tr><td colspan="7" class="muted">No matching changes found.</td></tr>';
    return;
  }

  tbody.innerHTML = filtered.map((c) => {
    const isNH = c.state === 'NEEDS_HUMAN';
    const statusLabel = c.state === 'IN_REVIEW' ? `${c.state} (${c.votes_received}/${c.quorum})` : c.state;
    const hash = `#/repo/${encodeURIComponent(c.repo_id)}/change/${encodeURIComponent(c.change_id)}`;

    return `<tr class="change-row ${isNH ? 'needs-human-row' : ''}" data-href="${hash}">
      <td data-label="Subject / ID">
        <a class="subject-link" href="${hash}">${escapeHTML(c.title)}</a>
        <span class="mono muted change-id-inline">${escapeHTML(c.change_id)}</span>
      </td>
      <td data-label="Repo" class="mono">${escapeHTML(c.repo_name)}</td>
      <td data-label="Status"><span class="${stateTagClass(c.state)}">${escapeHTML(statusLabel)}</span></td>
      <td data-label="PS" class="mono">ps${c.current_ps}</td>
      <td data-label="V">${renderVerifiedBadge(c.verified_score)}</td>
      <td data-label="CR">${renderCRBadge(c.cr_summary)}</td>
      <td data-label="Updated">${escapeHTML(formatRelTime(c.updated_at))}</td>
    </tr>`;
  }).join('');

  tbody.querySelectorAll('tr.change-row').forEach((row) => {
    row.addEventListener('click', (e) => {
      if (e.target.closest('a')) return;
      window.location.hash = row.dataset.href;
    });
  });
}

export function clearDetailView(placeholderText = 'Loading...') {
  document.getElementById('detail-title').textContent = '';
  for (const id of ['repo-badge', 'change-id-badge', 'state-badge', 'round-badge']) {
    const el = document.getElementById(id);
    el.textContent = '';
    el.hidden = true;
  }
  document.getElementById('from-ps').replaceChildren();
  document.getElementById('to-ps').replaceChildren();

  const votesBody = document.getElementById('votes-body');
  const tr = document.createElement('tr');
  const td = document.createElement('td');
  td.colSpan = 6;
  td.className = 'muted';
  td.textContent = placeholderText;
  tr.appendChild(td);
  votesBody.replaceChildren(tr);

  const runsEmpty = document.createElement('div');
  runsEmpty.className = 'muted';
  runsEmpty.textContent = placeholderText;
  document.getElementById('runs-container').replaceChildren(runsEmpty);

  const threadsEmpty = document.createElement('div');
  threadsEmpty.className = 'muted';
  threadsEmpty.textContent = placeholderText;
  document.getElementById('unresolved-threads').replaceChildren(threadsEmpty);
  document.getElementById('resolved-summary').textContent = 'Resolved Threads (0)';
  document.getElementById('resolved-threads').replaceChildren();

  const diffEmpty = document.createElement('div');
  diffEmpty.className = 'muted';
  diffEmpty.textContent = placeholderText;
  document.getElementById('diff-container').replaceChildren(diffEmpty);
}

export function renderDetailHeader(detail, payload) {
  const ch = detail.change;
  document.getElementById('detail-title').textContent = ch.title;
  const idBadge = document.getElementById('change-id-badge');
  idBadge.textContent = ch.id;
  idBadge.hidden = false;
  const st = document.getElementById('state-badge');
  st.textContent = ch.state;
  st.className = stateTagClass(ch.state);
  st.hidden = false;
  const roundBadge = document.getElementById('round-badge');
  roundBadge.textContent = `Round ${ch.round}/${detail.max_rounds}`;
  roundBadge.hidden = false;

  const rb = document.getElementById('repo-badge');
  rb.textContent = payload.repo_name || state.activeRepoID;
  rb.hidden = false;
  document.getElementById('mode-badge').textContent = 'DAEMON (SSE)';

  const changeKey = `${state.activeRepoID}:${ch.id}`;
  const isSameChange = changeKey === state.lastHeaderChangeKey;
  const prevLatestPS = state.lastHeaderCurrentPS;
  state.lastHeaderChangeKey = changeKey;
  state.lastHeaderCurrentPS = ch.current_ps;

  const fromSel = document.getElementById('from-ps');
  const toSel = document.getElementById('to-ps');
  const prevFrom = isSameChange ? fromSel.value : '';
  const prevTo = isSameChange ? toSel.value : '';

  const psOptions = (detail.patchsets || []).map((ps) => `<option value="${ps.ps_num}">PS${ps.ps_num}</option>`).join('');
  fromSel.innerHTML = '<option value="0">Base</option>' + psOptions;
  toSel.innerHTML = psOptions;
  fromSel.value = (prevFrom && [...fromSel.options].some((o) => o.value === prevFrom)) ? prevFrom : '0';
  const trackingLatest = isSameChange && prevTo && ch.current_ps > prevLatestPS && Number(prevTo) === prevLatestPS;
  if (trackingLatest && ch.current_ps > 0) {
    toSel.value = String(ch.current_ps);
  } else if (prevTo && [...toSel.options].some((o) => o.value === prevTo)) {
    toSel.value = prevTo;
  } else if (ch.current_ps > 0) {
    toSel.value = String(ch.current_ps);
  }
}

let voteNoteResizeObserver = null;
let lastVotesWidth = 0;
let voteNoteFontListenerBound = false;

function syncVoteNoteToggles() {
  const tbody = document.getElementById('votes-body');
  if (!tbody) return;
  const wrapper = tbody.closest('.table-wrapper');
  if (!wrapper || wrapper.getBoundingClientRect().width === 0) return;

  tbody.querySelectorAll('.vote-note').forEach((noteEl) => {
    const wrap = noteEl.parentElement;
    if (!wrap) return;
    const voteKey = noteEl.dataset.voteKey;
    const wasExpanded = state.expandedVotes.has(voteKey);

    // Always measure overflow while clamped so notes that shrink drop stale toggles.
    noteEl.classList.add('clamped');
    const overflows = noteEl.scrollHeight > noteEl.clientHeight + 1;

    let toggleBtn = wrap.querySelector('.vote-note-toggle');
    if (!overflows) {
      noteEl.classList.remove('clamped');
      state.expandedVotes.delete(voteKey);
      if (toggleBtn) toggleBtn.remove();
      return;
    }

    noteEl.classList.toggle('clamped', !wasExpanded);
    if (!toggleBtn) {
      toggleBtn = document.createElement('button');
      toggleBtn.type = 'button';
      toggleBtn.className = 'vote-note-toggle';
      toggleBtn.addEventListener('click', () => {
        const key = noteEl.dataset.voteKey;
        const routePrefix = `${state.activeRepoID}:${state.activeChangeID}:`;
        if (!key || !key.startsWith(routePrefix)) return;
        if (state.expandedVotes.has(key)) {
          state.expandedVotes.delete(key);
        } else {
          state.expandedVotes.add(key);
        }
        syncVoteNoteToggles();
      });
      wrap.appendChild(toggleBtn);
    }
    toggleBtn.setAttribute('aria-expanded', wasExpanded ? 'true' : 'false');
    toggleBtn.textContent = wasExpanded ? 'Show less' : 'Show more';
  });
}

function ensureVoteNoteObservers() {
  const wrapper = document.getElementById('votes-body')?.closest('.table-wrapper');
  if (wrapper && !voteNoteResizeObserver && typeof ResizeObserver === 'function') {
    voteNoteResizeObserver = new ResizeObserver((entries) => {
      const width = Math.round(entries[0]?.contentRect?.width || 0);
      if (width === 0 || width === lastVotesWidth) return;
      lastVotesWidth = width;
      syncVoteNoteToggles();
    });
    voteNoteResizeObserver.observe(wrapper);
  }
  if (!voteNoteFontListenerBound && document.fonts) {
    voteNoteFontListenerBound = true;
    if (document.fonts.addEventListener) {
      document.fonts.addEventListener('loadingdone', syncVoteNoteToggles);
    }
    document.fonts.ready.then(syncVoteNoteToggles);
  }
}

export function renderVotes(detail, onReloadDetail) {
  const tbody = document.getElementById('votes-body');
  const votes = detail.votes || [];
  const runs = detail.reviewer_runs || [];
  const currentPS = detail.change.current_ps;

  const targetRepo = state.activeRepoID;
  const targetChange = state.activeChangeID;
  const targetBaseURL = apiBase();
  const rows = [];
  for (const v of votes) {
    const voteKey = `${targetRepo}:${targetChange}:${v.ps_num}:${v.actor}:${v.axis}`;
    const isExpanded = state.expandedVotes.has(voteKey);
    rows.push(`<tr>
      <td class="mono">PS${v.ps_num}</td>
      <td class="mono">${escapeHTML(v.actor)}</td>
      <td>${escapeHTML(v.axis)}</td>
      <td><span class="${scoreTagClass(v.score)}">${formatSignedScore(v.score)}</span></td>
      <td>
        <div class="vote-note-wrap">
          <div class="vote-note${isExpanded ? '' : ' clamped'}" data-vote-key="${escapeHTML(voteKey)}">${escapeHTML(v.description)}</div>
        </div>
      </td>
      <td></td>
    </tr>`);
  }
  for (const r of runs) {
    const hasReviewVote = votes.some((v) => v.ps_num === r.ps_num && v.actor === r.actor && v.axis === 'Code-Review');
    if (r.ps_num === currentPS && r.driver !== 'verified' && !r.skipped && r.status !== 'DONE' && !hasReviewVote) {
      const skipAction = state.canWrite
        ? `<button type="button" class="btn btn-sm skip-btn" data-actor="${escapeHTML(r.actor)}">Skip</button>`
        : '';
      rows.push(`<tr>
        <td class="mono">PS${r.ps_num}</td>
        <td class="mono">${escapeHTML(r.actor)}</td>
        <td>Code-Review</td>
        <td><span class="tag">${escapeHTML(r.status)}</span></td>
        <td>Awaiting vote</td>
        <td>${skipAction}</td>
      </tr>`);
    }
  }
  tbody.innerHTML = rows.join('') || '<tr><td colspan="6">No votes recorded yet.</td></tr>';
  ensureVoteNoteObservers();
  syncVoteNoteToggles();
  tbody.querySelectorAll('.skip-btn').forEach((btn) => {
    btn.addEventListener('click', async () => {
      if (!targetRepo || !targetChange) return;
      if (state.activeRepoID !== targetRepo || state.activeChangeID !== targetChange) return;
      try {
        await fetchJSON(`${targetBaseURL}/reviewer-skip`, {
          method: 'POST',
          headers: writeHeaders(),
          body: JSON.stringify({ actor: btn.dataset.actor })
        });
        if (state.activeRepoID === targetRepo && state.activeChangeID === targetChange) {
          clearStatusBanner();
          await onReloadDetail(false);
        }
      } catch (err) {
        if (state.activeRepoID === targetRepo && state.activeChangeID === targetChange) {
          showAppError(err, 'action');
        }
      }
    });
  });
}

function splitTriageRationale(rationale) {
  const raw = String(rationale || '');
  const idx = raw.indexOf('\nFix:');
  if (idx < 0) return { reason: raw.trim(), fix: '' };
  return {
    reason: raw.slice(0, idx).trim(),
    fix: raw.slice(idx + 5).trim()
  };
}

function createTriageElement(t) {
  if (!t.triage_decision) return null;
  const box = document.createElement('div');
  box.className = 'thread-triage-box';

  const header = document.createElement('div');
  header.className = 'thread-triage-head';
  const label = document.createElement('span');
  label.textContent = 'Triage';
  const decision = document.createElement('span');
  decision.className = t.triage_decision === 'ACCEPT'
    ? 'tag tag-success'
    : t.triage_decision === 'DISPUTE'
      ? 'tag tag-warning'
      : 'tag';
  decision.textContent = t.triage_decision;
  header.append(label, decision);
  box.appendChild(header);

  const { reason, fix } = splitTriageRationale(t.triage_rationale);
  if (reason) {
    box.appendChild(renderMarkdownElement(reason, 'thread-triage-reason'));
  }
  if (fix) {
    const fixRow = document.createElement('div');
    fixRow.className = 'thread-triage-fix';
    const fixLabel = document.createElement('strong');
    fixLabel.textContent = 'Fix: ';
    fixRow.appendChild(fixLabel);
    fixRow.appendChild(renderMarkdownElement(fix));
    box.appendChild(fixRow);
  }
  if (t.triage_evidence) {
    const ev = document.createElement('div');
    ev.className = 'thread-triage-evidence mono';
    ev.textContent = `Evidence: ${t.triage_evidence}`;
    box.appendChild(ev);
  }
  return box;
}

function createThreadCardElement(t, isResolved) {
  const article = document.createElement('article');
  article.className = `thread-item ${isResolved ? 'resolved' : 'unresolved'}`;

  const head = document.createElement('div');
  head.className = 'thread-head';
  const meta = document.createElement('span');
  meta.className = 'mono';
  meta.textContent = `PS${t.ps_num} · ${t.file_path}:${t.line} · by ${t.author}`;
  const statusTag = document.createElement('span');
  statusTag.className = isResolved ? 'tag tag-success' : 'tag tag-warning';
  statusTag.textContent = t.status;
  head.append(meta, statusTag);
  article.appendChild(head);

  article.appendChild(renderMarkdownElement(t.body));

  const triageEl = createTriageElement(t);
  if (triageEl) article.appendChild(triageEl);

  for (const rep of (t.replies || [])) {
    const replyBox = document.createElement('div');
    replyBox.className = 'reply-box';
    const replyHead = document.createElement('div');
    replyHead.className = 'reply-head';
    const author = document.createElement('strong');
    author.textContent = rep.author;
    const role = document.createElement('span');
    role.className = 'muted';
    role.textContent = ` (${rep.role})`;
    replyHead.append(author, role);
    replyBox.appendChild(replyHead);
    replyBox.appendChild(renderMarkdownElement(rep.body));
    if (rep.counterexample) {
      const ce = document.createElement('div');
      ce.className = 'mono text-error mt-sm';
      ce.textContent = `Counterexample: ${rep.counterexample}`;
      replyBox.appendChild(ce);
    }
    article.appendChild(replyBox);
  }
  return article;
}

export function renderThreads(detail) {
  const unresolvedEl = document.getElementById('unresolved-threads');
  const resolvedEl = document.getElementById('resolved-threads');
  const resolvedSummary = document.getElementById('resolved-summary');

  const unresolved = [];
  const resolved = [];
  for (const th of (detail.threads || [])) {
    if (th.status === 'RESOLVED' || th.status === 'WONTFIX') {
      resolved.push(th);
    } else {
      unresolved.push(th);
    }
  }

  if (unresolved.length) {
    unresolvedEl.replaceChildren(...unresolved.map((t) => createThreadCardElement(t, false)));
  } else {
    const empty = document.createElement('div');
    empty.className = 'muted';
    empty.textContent = 'No unresolved threads.';
    unresolvedEl.replaceChildren(empty);
  }
  resolvedSummary.textContent = `Resolved Threads (${resolved.length})`;
  resolvedEl.replaceChildren(...resolved.map((t) => createThreadCardElement(t, true)));
}

export function setupOverrideDialog(announcer, onReloadDetail) {
  const descInput = document.getElementById('override-desc');
  function syncDescAria(announce = false) {
    const invalid = !descInput.validity.valid;
    const interacted = descInput.matches(':user-invalid') || descInput.classList.contains('user-invalid-fallback');
    if (interacted && invalid) {
      descInput.setAttribute('aria-invalid', 'true');
      descInput.setAttribute('aria-describedby', descInput.dataset.error);
      if (announce) announcer.textContent = 'Human-Override description is required.';
    } else {
      descInput.setAttribute('aria-invalid', 'false');
      descInput.removeAttribute('aria-describedby');
      announcer.textContent = '';
    }
  }
  descInput.addEventListener('blur', () => {
    if (!CSS.supports('selector(:user-invalid)')) {
      descInput.classList.toggle('user-invalid-fallback', !descInput.validity.valid);
    }
    syncDescAria(true);
  });
  descInput.addEventListener('input', () => {
    if (descInput.classList.contains('user-invalid-fallback')) {
      descInput.classList.toggle('user-invalid-fallback', !descInput.validity.valid);
    }
    syncDescAria(false);
  });

  const dialog = document.getElementById('confirm-dialog');
  let pendingOverride = null;
  function openOverrideDialog(score) {
    if (!state.activeRepoID || !state.activeChangeID) return;
    if (!descInput.checkValidity()) {
      descInput.classList.add('user-invalid-fallback');
      syncDescAria(true);
      descInput.focus();
      return;
    }
    const description = descInput.value.trim();
    pendingOverride = {
      repoID: state.activeRepoID,
      changeID: state.activeChangeID,
      baseURL: apiBase(),
      score,
      description
    };
    document.getElementById('confirm-body').textContent =
      `Submit Human-Override ${score > 0 ? '+1 (Force LGTM)' : '-1 (Force EXECUTOR_FIXING)'} with description: "${description}"?`;
    dialog.returnValue = '';
    dialog.showModal();
  }

  document.getElementById('btn-approve').addEventListener('click', () => openOverrideDialog(1));
  document.getElementById('btn-reject').addEventListener('click', () => openOverrideDialog(-1));

  dialog.addEventListener('close', async () => {
    const choice = dialog.returnValue;
    dialog.returnValue = '';
    const target = pendingOverride;
    pendingOverride = null;
    if (choice !== 'confirm' || !target) return;
    if (target.repoID !== state.activeRepoID || target.changeID !== state.activeChangeID) return;
    try {
      const res = await fetchJSON(`${target.baseURL}/override`, {
        method: 'POST',
        headers: writeHeaders(),
        body: JSON.stringify({
          score: target.score,
          description: target.description
        })
      });
      if (state.activeRepoID !== target.repoID || state.activeChangeID !== target.changeID) return;
      document.getElementById('status-banner-text').textContent = res.auto_close
        ? `Human-Override applied (state: ${res.change.state}). Arbitration server has exited.`
        : `Human-Override applied (state: ${res.change.state}).`;
      document.getElementById('status-banner').className = 'banner tag-success show';
      delete document.getElementById('status-banner').dataset.source;
      descInput.value = '';
      descInput.classList.remove('user-invalid-fallback');
      syncDescAria(false);
      if (!res.auto_close) {
        await onReloadDetail(false);
      }
    } catch (err) {
      if (state.activeRepoID === target.repoID && state.activeChangeID === target.changeID) {
        showAppError(new Error('Override failed: ' + err.message), 'action');
      }
    }
  });
}
